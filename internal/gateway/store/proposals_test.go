package store

import (
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func TestGiteaProposals(t *testing.T) {
	s := open(t)
	t0 := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	p := model.GiteaProposal{Repo: "team/site", Number: 3, URL: "https://git.example.com/team/site/pulls/3", KeyName: "hatch", OpenedAt: t0}
	if err := s.AddGiteaProposal(p); err != nil {
		t.Fatal(err)
	}
	// A retried record changes nothing.
	p2 := p
	p2.URL = "https://other.example.com/x"
	if err := s.AddGiteaProposal(p2); err != nil {
		t.Fatal(err)
	}
	if err := s.AddGiteaProposal(model.GiteaProposal{Repo: "team/site", Number: 4, URL: "", KeyName: "hatch", OpenedAt: t0.Add(time.Minute)}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GiteaProposals(t0, 100)
	if err != nil || len(got) != 2 || got[0].URL != p.URL || got[0].State != model.ProposalOpen || !got[0].OpenedAt.Equal(t0) || !got[0].ClosedAt.IsZero() {
		t.Fatalf("list %+v %v", got, err)
	}
	stale, err := s.StaleGiteaProposals(t0.Add(30*time.Second), 10)
	if err != nil || len(stale) != 1 || stale[0].Number != 3 {
		t.Fatalf("stale %+v %v", stale, err)
	}
	// Merged: closed_at set, checked_at moved on.
	t1 := t0.Add(time.Hour)
	if changed, err := s.SetGiteaProposalState("team/site", 3, model.ProposalMerged, t1); err != nil || !changed {
		t.Fatalf("merge: %v %v", changed, err)
	}
	if changed, err := s.SetGiteaProposalState("team/site", 3, model.ProposalMerged, t1); err != nil || changed {
		t.Fatalf("merge again: %v %v", changed, err)
	}
	if changed, err := s.SetGiteaProposalState("team/other", 9, model.ProposalClosed, t1); err != nil || changed {
		t.Fatalf("unknown: %v %v", changed, err)
	}
	stale, err = s.StaleGiteaProposals(t1, 10)
	if err != nil || len(stale) != 1 || stale[0].Number != 4 {
		t.Fatalf("stale after merge %+v %v", stale, err)
	}
	got, err = s.GiteaProposals(t1, 100)
	if err != nil || len(got) != 2 || got[0].State != model.ProposalMerged || !got[0].ClosedAt.Equal(t1) {
		t.Fatalf("list after merge %+v %v", got, err)
	}
	// Closed before closedSince: no longer listed, then pruned.
	got, err = s.GiteaProposals(t1.Add(time.Second), 100)
	if err != nil || len(got) != 1 || got[0].Number != 4 {
		t.Fatalf("list later %+v %v", got, err)
	}
	// Opened again: open, closed_at cleared.
	if changed, err := s.SetGiteaProposalState("team/site", 3, model.ProposalOpen, t1.Add(time.Minute)); err != nil || !changed {
		t.Fatalf("reopen: %v %v", changed, err)
	}
	if changed, err := s.SetGiteaProposalState("team/site", 3, model.ProposalClosed, t1.Add(2*time.Minute)); err != nil || !changed {
		t.Fatalf("close: %v %v", changed, err)
	}
	if err := s.PruneGiteaProposals(t1.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	got, err = s.GiteaProposals(time.Time{}, 100)
	if err != nil || len(got) != 1 || got[0].Number != 4 {
		t.Fatalf("after prune %+v %v", got, err)
	}
}
