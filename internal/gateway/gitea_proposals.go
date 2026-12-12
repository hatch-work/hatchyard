package gateway

// Proposed pull requests. A propose-only caller (proposesOnly: gitea:propose
// and no grant that may write to a default branch) can open pull requests,
// which a person with merge access must review. The gateway records each
// one it opens through the MCP tools, and the console reads the list with
// GET /api/admin/gitea-proposals (operator key) to keep a "Review pull
// request" item in the team's Needs you queue until it is merged or closed.
//
// The gateway learns a pull request ended when it sees the merge or the
// close go through its own tools (gitea.repo_merge_pull_request,
// gitea.repo_edit_pull_request, whoever calls them), and otherwise from a
// light check: each read of the list asks Gitea (gitea.repo_get_pull_request)
// for a few open ones not read in proposalCheckEvery, within
// proposalCheckBudget, so a pull request merged in Gitea's own pages is
// found too.
//
// The console pulls rather than the gateway pushing: the gateway keeps
// only hashes of its keys, so it holds no secret it could sign a message
// to the console with, while the console already reaches every gateway
// with the operator key.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// GiteaProposal is a recorded pull request (model.GiteaProposal).
type GiteaProposal = model.GiteaProposal

const (
	ProposalOpen   = model.ProposalOpen
	ProposalMerged = model.ProposalMerged
	ProposalClosed = model.ProposalClosed
)

// GiteaProposals is the body of GET /api/admin/gitea-proposals.
type GiteaProposals struct {
	// Proposals are the open pull requests and those that ended in the
	// last ProposalsListedClosed, the oldest first.
	Proposals []GiteaProposal `json:"proposals"`
}

const (
	giteaCreatePR = "gitea.repo_create_pull_request"
	giteaMergePR  = "gitea.repo_merge_pull_request"
	giteaEditPR   = "gitea.repo_edit_pull_request"
	giteaGetPR    = "gitea.repo_get_pull_request"

	// ProposalsListedClosed is how long an ended pull request stays in
	// the list, so a console that was away still closes its item.
	ProposalsListedClosed = 7 * 24 * time.Hour
	// proposalsKept is how long an ended pull request is kept at all.
	proposalsKept = 30 * 24 * time.Hour
	// MaxProposalsListed caps the list.
	MaxProposalsListed = 500
	// proposalCheckEvery is how often an open pull request's state is
	// read from Gitea, at most.
	proposalCheckEvery = 5 * time.Minute
	// proposalChecksPerRead and proposalCheckBudget bound the Gitea reads
	// one read of the list makes.
	proposalChecksPerRead = 10
	proposalCheckBudget   = 4 * time.Second
	// maxProposalURL is the longest pull request address kept.
	maxProposalURL = 2048
)

// repoPartRe is one part of a Gitea "owner/repo" name.
var repoPartRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)

// proposalRepo is "owner/repo" in lower case, or false for names Gitea
// would not have.
func proposalRepo(owner, repo string) (string, bool) {
	if !repoPartRe.MatchString(owner) || !repoPartRe.MatchString(repo) || strings.Trim(owner, ".") == "" || strings.Trim(repo, ".") == "" {
		return "", false
	}
	return strings.ToLower(owner + "/" + repo), true
}

// giteaPR is what the gateway reads of a Gitea pull request.
type giteaPR struct {
	Number  int64  `json:"number"`
	HTMLURL string `json:"html_url"`
	State   string `json:"state"`
	Merged  bool   `json:"merged"`
}

// proposalState is the pull request's state, or "" when Gitea's answer
// gave none.
func (p giteaPR) proposalState() string {
	switch {
	case p.Merged:
		return ProposalMerged
	case p.State == "closed":
		return ProposalClosed
	case p.State == "open":
		return ProposalOpen
	}
	return ""
}

// proposalURL is u when it is a plain http(s) address, else "".
func proposalURL(u string) string {
	if u == "" || len(u) > maxProposalURL {
		return ""
	}
	p, err := url.Parse(u)
	if err != nil || (p.Scheme != "https" && p.Scheme != "http") || p.Host == "" || p.User != nil || p.Opaque != "" {
		return ""
	}
	return u
}

// prArgs are the arguments the pull request tools take.
type prArgs struct {
	Owner string `json:"owner"`
	Repo  string `json:"repo"`
	Index int64  `json:"index"`
}

// noteProposal records what a tool call that went through did to a
// proposed pull request. A failure is logged only: the call stands.
func (g *Gateway) noteProposal(ctx context.Context, key Key, name string, args, out json.RawMessage) {
	if name != giteaCreatePR && name != giteaMergePR && name != giteaEditPR {
		return
	}
	var a prArgs
	if json.Unmarshal(args, &a) != nil {
		return
	}
	repo, ok := proposalRepo(a.Owner, a.Repo)
	if !ok {
		return
	}
	var pr giteaPR
	_ = json.Unmarshal(out, &pr)
	var err error
	switch name {
	case giteaCreatePR:
		if !proposesOnly(key) || pr.Number <= 0 {
			return
		}
		err = g.store.AddGiteaProposal(GiteaProposal{Repo: repo, Number: pr.Number, URL: proposalURL(pr.HTMLURL), KeyName: key.Name, OpenedAt: g.now()})
	case giteaMergePR:
		// Gitea answers a merge with no body: it went through.
		if a.Index > 0 {
			_, err = g.store.SetGiteaProposalState(repo, a.Index, ProposalMerged, g.now())
		}
	case giteaEditPR:
		if st := pr.proposalState(); st != "" && a.Index > 0 {
			_, err = g.store.SetGiteaProposalState(repo, a.Index, st, g.now())
		}
	}
	if err != nil {
		slog.Default().WarnContext(ctx, "a proposed pull request could not be recorded", "tool", name, "repo", repo, "err", err)
	}
}

// checkProposals reads from Gitea the state of a few open pull requests
// not read lately. Errors are logged and leave the rows as they were.
func (g *Gateway) checkProposals(ctx context.Context) {
	tool, ok := g.Tool(giteaGetPR)
	if !ok {
		return
	}
	now := g.now()
	stale, err := g.store.StaleGiteaProposals(now.Add(-proposalCheckEvery), proposalChecksPerRead)
	if err != nil {
		slog.Default().WarnContext(ctx, "the proposed pull requests could not be read", "err", err)
		return
	}
	ctx, cancel := context.WithTimeout(ctx, proposalCheckBudget)
	defer cancel()
	for _, p := range stale {
		if ctx.Err() != nil {
			return
		}
		owner, repo, _ := strings.Cut(p.Repo, "/")
		in, _ := json.Marshal(prArgs{Owner: owner, Repo: repo, Index: p.Number})
		out, err := g.Execute(ctx, tool, in)
		st := ProposalOpen
		if err != nil {
			var ue *UpstreamError
			if !errors.As(err, &ue) || ue.Status != http.StatusNotFound {
				slog.Default().InfoContext(ctx, "a proposed pull request could not be checked in Gitea", "repo", p.Repo, "number", p.Number, "err", scrubError(err.Error()))
				continue
			}
			// The pull request, or its repository, is gone.
			st = ProposalClosed
		} else {
			var pr giteaPR
			if json.Unmarshal(out, &pr) != nil || pr.proposalState() == "" {
				continue
			}
			st = pr.proposalState()
		}
		if _, err := g.store.SetGiteaProposalState(p.Repo, p.Number, st, g.now()); err != nil {
			slog.Default().WarnContext(ctx, "a proposed pull request could not be recorded", "repo", p.Repo, "err", err)
		}
	}
}

// ListGiteaProposals checks a few open pull requests in Gitea, removes
// long-ended ones, and lists the rest.
func (g *Gateway) ListGiteaProposals(ctx context.Context) ([]GiteaProposal, error) {
	g.checkProposals(ctx)
	now := g.now()
	if err := g.store.PruneGiteaProposals(now.Add(-proposalsKept)); err != nil {
		slog.Default().WarnContext(ctx, "old proposed pull requests could not be removed", "err", err)
	}
	return g.store.GiteaProposals(now.Add(-ProposalsListedClosed), MaxProposalsListed)
}

// apiGiteaProposals is GET /api/admin/gitea-proposals (operator key).
func (g *Gateway) apiGiteaProposals(w http.ResponseWriter, r *http.Request) {
	ps, err := g.ListGiteaProposals(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "the proposed pull requests could not be read")
		return
	}
	writeJSON(w, http.StatusOK, GiteaProposals{Proposals: ps})
}
