package console

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

// Pull requests to review in the "Needs you" queue. A key or sign-in that
// may only propose changes to a Gitea repository (gitea:propose without
// write, merge or admin; gateway/gitea_guard.go) opens pull requests that a
// person must review. Each gateway records the ones it opened for such a
// caller (gateway/gitea_proposals.go), and the proposal sweep reads that
// list from every server that may answer, with the operator key the
// console holds: an open pull request gets an approval for the team's
// admins (source "hatchyard", source_ref "gitea-pr:<owner/repo>#<n>"),
// linking to the pull request in Gitea, and one merged or closed closes
// it. A gateway older than the list answers 404 and is skipped quietly.
//
// The console reads rather than the gateway posting: a gateway keeps only
// hashes of its keys, so it has nothing to sign a message to the console
// with.

const (
	// prNeedPrefix starts the source_ref of a pull request review.
	prNeedPrefix = "gitea-pr:"
	// proposalSweepEvery is how often every server's list is read.
	proposalSweepEvery = 2 * time.Minute
	// maxProposalsTaken caps the pull requests taken from one server per
	// read.
	maxProposalsTaken = gateway.MaxProposalsListed
)

// prRepoRe is the "owner/repo" a gateway reports, in lower case.
var prRepoRe = regexp.MustCompile(`^[a-z0-9._-]{1,100}/[a-z0-9._-]{1,100}$`)

// prRepoOK says repo is an "owner/repo" a gateway may report: neither
// part "." or "..".
func prRepoOK(repo string) bool {
	if !prRepoRe.MatchString(repo) {
		return false
	}
	owner, name, _ := strings.Cut(repo, "/")
	return strings.Trim(owner, ".") != "" && strings.Trim(name, ".") != ""
}

func prNeedRef(repo string, number int64) string {
	return prNeedPrefix + repo + "#" + strconv.FormatInt(number, 10)
}

// prNeedTitle is "Review pull request owner/repo#n", cut to maxNeedTitle.
func prNeedTitle(repo string, number int64) string {
	t := "Review pull request " + repo + "#" + strconv.FormatInt(number, 10)
	for utf8.RuneCountInString(t) > maxNeedTitle {
		_, size := utf8.DecodeLastRuneInString(t)
		t = t[:len(t)-size]
	}
	return t
}

// prNeedLink is the pull request's page in Gitea when the queue may link
// to it: an https address under a name, never one made from the server's
// IP. "" otherwise: the item then has no link.
func prNeedLink(raw string) string {
	if raw == "" || checkLink(raw) != nil {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || ipBasedHost(raw) {
		return ""
	}
	return raw
}

// teamAdminIDs is the account ids of teamID's turned-on admins, at most
// maxNeedApprovers.
func (s *Server) teamAdminIDs(teamID int64) ([]int64, error) {
	ms, err := s.store.TeamMembers(teamID)
	if err != nil {
		return nil, err
	}
	var out []int64
	for _, m := range ms {
		if m.Role == RoleAdmin && len(out) < maxNeedApprovers {
			out = append(out, m.AccountID)
		}
	}
	return out, nil
}

// SweepProposals is one proposal sweep over every server that may answer
// (linkInstalls). A server that does not answer is tried at the next
// sweep.
func (s *Server) SweepProposals(ctx context.Context) {
	ins, err := s.store.linkInstalls()
	if err != nil {
		s.log.ErrorContext(ctx, "the proposal sweep could not list the servers", "err", err)
		return
	}
	for i := range ins {
		if ctx.Err() != nil {
			return
		}
		if err := s.syncProposals(ctx, &ins[i]); err != nil {
			s.log.DebugContext(ctx, "a server's pull requests could not be read; the proposal sweep tries again", "install", ins[i].ID, "err", err)
		}
		if err := s.syncChangeNeeds(ctx, &ins[i]); err != nil {
			s.log.DebugContext(ctx, "a server's changes could not be read for the queue; the proposal sweep tries again", "install", ins[i].ID, "err", err)
		}
	}
}

// syncProposals reads in's pull requests and brings the team's queue in
// step. A gateway older than the list (404) is no error.
func (s *Server) syncProposals(ctx context.Context, in *Install) error {
	c, ok := s.installClient(in)
	if !ok {
		return errKeyUnopened
	}
	rctx, cancel := context.WithTimeout(ctx, gatewayTimeout)
	ps, err := c.GiteaProposals(rctx)
	cancel()
	if client.StatusCode(err) == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	var admins []int64
	for i, p := range ps {
		if i >= maxProposalsTaken {
			break
		}
		if !prRepoOK(p.Repo) || p.Number <= 0 {
			continue
		}
		ref := prNeedRef(p.Repo, p.Number)
		switch p.State {
		case gateway.ProposalOpen:
			if admins == nil {
				if admins, err = s.teamAdminIDs(in.TeamID); err != nil {
					return err
				}
			}
			if _, _, err := s.store.CreateNeed(needItem{TeamID: in.TeamID, Kind: needApproval, Title: prNeedTitle(p.Repo, p.Number),
				Link: prNeedLink(p.URL), Source: sourceHatchyard, SourceRef: ref, Approvers: admins}, 0, s.now()); err != nil {
				s.log.ErrorContext(ctx, "a pull request review could not be added to the queue", "install", in.ID, "err", err)
			}
		case gateway.ProposalMerged, gateway.ProposalClosed:
			s.closePRNeed(ctx, in.TeamID, ref, p.State)
		}
	}
	return nil
}

// closePRNeed closes the team's open review for ref: approved when the
// pull request was merged, dismissed when it was closed without merging.
// The console (actor 0) closes it.
func (s *Server) closePRNeed(ctx context.Context, teamID int64, ref, prState string) {
	it, err := s.store.NeedBySourceRef(teamID, sourceHatchyard, ref)
	if errors.Is(err, ErrNotFound) {
		return
	}
	if err == nil && it.State == needOpen {
		state, reason, detail := needApproved, "", "merged in Gitea"
		if prState == gateway.ProposalClosed {
			state, reason, detail = needDismissed, "The pull request was closed without being merged.", "closed in Gitea"
		}
		action := needEventClose
		if state == needApproved {
			action = needEventDecide
		}
		_, err = s.store.ChangeNeed(teamID, it.ID, s.now(), func(it *needItem) (needEvent, error) {
			if it.State != needOpen {
				return needEvent{}, errNeedNotOpen
			}
			closeNeed(it, state, 0, false, reason, s.now())
			return needEvent{Action: action, Detail: detail}, nil
		})
	}
	if err != nil && !errors.Is(err, errNeedNotOpen) {
		s.log.ErrorContext(ctx, "a pull request review in the queue could not be closed", "err", err)
	}
}

// RunProposalSweep runs SweepProposals at start and every
// proposalSweepEvery until ctx ends.
func (s *Server) RunProposalSweep(ctx context.Context) {
	t := time.NewTicker(proposalSweepEvery)
	defer t.Stop()
	for {
		s.SweepProposals(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
