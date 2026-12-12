package console

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

func (g *fakeGateway) setProposals(ps []gateway.GiteaProposal) {
	g.mu.Lock()
	g.proposals = ps
	g.mu.Unlock()
}

func prNeed(t *testing.T, e *testEnv, team int64, ref string) needItem {
	t.Helper()
	it, err := e.store.NeedBySourceRef(team, sourceHatchyard, ref)
	if err != nil {
		t.Fatalf("%s: %v", ref, err)
	}
	return it
}

// An open proposed pull request becomes an approval for the team's admins,
// linking to it in Gitea; merged or closed, the approval closes.
func TestProposalSweepOpensAndClosesReviews(t *testing.T) {
	e, g, in := checkinSetup(t)
	team := in.TeamID
	admin := in.AccountID
	g.setProposals([]gateway.GiteaProposal{
		{Repo: "team/site", Number: 3, URL: "https://git.example.com/team/site/pulls/3", State: gateway.ProposalOpen},
		{Repo: "team/site", Number: 4, URL: "https://git.192-0-2-10.example.test/team/site/pulls/4", State: gateway.ProposalOpen},
		{Repo: "team/api", Number: 9, State: gateway.ProposalOpen},
		// Never shown open: nothing to close, nothing made.
		{Repo: "team/site", Number: 5, State: gateway.ProposalMerged},
		// Names no Gitea repository has: skipped.
		{Repo: "../x", Number: 1, State: gateway.ProposalOpen},
		{Repo: "team/site", Number: 0, State: gateway.ProposalOpen},
	})
	e.srv.SweepProposals(context.Background())
	it := prNeed(t, e, team, "gitea-pr:team/site#3")
	if it.Kind != needApproval || it.Title != "Review pull request team/site#3" || it.Link != "https://git.example.com/team/site/pulls/3" ||
		it.State != needOpen || !slices.Equal(it.Approvers, []int64{admin}) || it.CreatedBy != 0 {
		t.Fatalf("item %+v", it)
	}
	if it := prNeed(t, e, team, "gitea-pr:team/site#4"); it.Link != "" {
		t.Errorf("an IP-based link was kept: %q", it.Link)
	}
	if it := prNeed(t, e, team, "gitea-pr:team/api#9"); it.Link != "" || it.State != needOpen {
		t.Errorf("no-link item %+v", it)
	}
	open, err := e.store.OpenNeeds(team)
	if err != nil || len(open) != 3 {
		t.Fatalf("open items %d %v %+v", len(open), err, open)
	}
	// A second sweep makes no new items.
	e.srv.SweepProposals(context.Background())
	if open, _ := e.store.OpenNeeds(team); len(open) != 3 {
		t.Fatalf("a second sweep made items: %d", len(open))
	}
	// Merged and closed.
	g.setProposals([]gateway.GiteaProposal{
		{Repo: "team/site", Number: 3, State: gateway.ProposalMerged},
		{Repo: "team/site", Number: 4, State: gateway.ProposalClosed},
		{Repo: "team/api", Number: 9, State: gateway.ProposalOpen},
	})
	e.srv.SweepProposals(context.Background())
	if it := prNeed(t, e, team, "gitea-pr:team/site#3"); it.State != needApproved || it.ClosedBy != 0 {
		t.Errorf("merged: %+v", it)
	}
	if it := prNeed(t, e, team, "gitea-pr:team/site#4"); it.State != needDismissed || !strings.Contains(it.Reason, "closed without being merged") {
		t.Errorf("closed: %+v", it)
	}
	if it := prNeed(t, e, team, "gitea-pr:team/api#9"); it.State != needOpen {
		t.Errorf("still open: %+v", it)
	}
	// An approver cannot decide it in the queue: it is decided in Gitea.
	err = e.srv.decideBind(httptest.NewRequest("POST", "/", nil), needsCaller{}, prNeed(t, e, team, "gitea-pr:team/api#9"), needApproved)
	var nr needsRefusal
	if !errors.As(err, &nr) || nr.status != http.StatusConflict || !strings.Contains(nr.message, "in Gitea") {
		t.Errorf("decide: %v", err)
	}
	// A review someone closed is not opened again while the pull request
	// stays open.
	if _, err := e.store.ChangeNeed(team, prNeed(t, e, team, "gitea-pr:team/api#9").ID, e.clock.Now(), func(it *needItem) (needEvent, error) {
		closeNeed(it, needDismissed, admin, false, "test", e.clock.Now())
		return needEvent{Action: needEventClose, Actor: admin}, nil
	}); err != nil {
		t.Fatal(err)
	}
	e.srv.SweepProposals(context.Background())
	if it := prNeed(t, e, team, "gitea-pr:team/api#9"); it.State != needDismissed {
		t.Errorf("reopened: %+v", it)
	}
}

// A gateway older than the list answers 404: skipped quietly.
func TestProposalSweepSkipsOldGateway(t *testing.T) {
	e, g, in := checkinSetup(t)
	g.setProposals(nil)
	e.log.Reset()
	if err := e.srv.syncProposals(context.Background(), &in); err != nil {
		t.Fatalf("an old gateway is an error: %v", err)
	}
	e.srv.SweepProposals(context.Background())
	if open, _ := e.store.OpenNeeds(in.TeamID); len(open) != 0 {
		t.Fatalf("items from an old gateway: %d", len(open))
	}
	if s := e.log.String(); strings.Contains(s, "pull request") {
		t.Fatalf("an old gateway was logged:\n%s", s)
	}
	// A gateway that does not answer is an error for the sweep to retry.
	g.srv.Close()
	if err := e.srv.syncProposals(context.Background(), &in); err == nil {
		t.Fatal("an unreachable gateway was no error")
	}
}

func TestPRNeedLink(t *testing.T) {
	for raw, want := range map[string]string{
		"https://git.example.com/a/b/pulls/1":        "https://git.example.com/a/b/pulls/1",
		"http://git.example.com/a/b/pulls/1":         "",
		"https://203.0.113.5/a/b/pulls/1":            "",
		"https://git.203-0-113-5.example.test/a/b/1": "",
		"https://user@git.example.com/a":             "",
		"javascript:alert(1)":                        "",
		"":                                           "",
	} {
		if got := prNeedLink(raw); got != want {
			t.Errorf("%q: %q, want %q", raw, got, want)
		}
	}
	long := "Review pull request " + strings.Repeat("a", 100) + "/" + strings.Repeat("b", 100) + "#1"
	if got := prNeedTitle(strings.Repeat("a", 100)+"/"+strings.Repeat("b", 100), 1); got != long[:maxNeedTitle] {
		t.Errorf("long title %q", got)
	}
}
