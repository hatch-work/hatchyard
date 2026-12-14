package store

import (
	"errors"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

func TestChangesRoundTrip(t *testing.T) {
	s := open(t)
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	ch := model.Change{Kind: model.ChangeKindCode, State: model.ChangeBuilding, AppID: "a1", AppName: "site", Repo: "yard/site", Commit: "c1",
		Summary: "New front page", Risk: model.ChangeRiskDesign, Pages: []string{"/"}, ClientID: "hatch", ClientRef: "r1",
		RequestedBy: model.ChangeActor{Member: "3", Role: model.RoleDeveloper}, ApprovalNeeded: true, ApproverSet: model.ChangeApproversAny, OpenedAt: now}
	err := s.Changes(func(tx *ChangeTx) error {
		if err := tx.Insert(&ch); err != nil {
			return err
		}
		if err := tx.PutCandidates(ch.Number, []model.ChangeCandidate{{Component: "web", Image: "i", Digest: "d", Scan: model.ChangeScanPassed}}); err != nil {
			return err
		}
		return tx.Event(model.ChangeEvent{Change: ch.Number, At: now, What: model.ChangeEventOpened, Actor: &ch.RequestedBy})
	})
	if err != nil || ch.Number != 1 {
		t.Fatalf("insert: %d %v", ch.Number, err)
	}
	got, err := s.Change(1)
	if err != nil || got.Summary != ch.Summary || got.Pages[0] != "/" || len(got.Candidates) != 1 || got.RequestedBy.Member != "3" || !got.OpenedAt.Equal(now) || got.DecidedBy != nil {
		t.Fatalf("read: %+v %v", got, err)
	}
	if byRef, err := s.ChangeByClientRef("hatch", "r1"); err != nil || byRef.Number != 1 {
		t.Fatalf("by ref: %+v %v", byRef, err)
	}
	dup := ch
	if err := s.Changes(func(tx *ChangeTx) error { return tx.Insert(&dup) }); !errors.Is(err, ErrChangeRefTaken) {
		t.Fatalf("the same ref twice: %v", err)
	}
	// An update is made only from the state it was read in.
	got.State = model.ChangeWaitingApproval
	if err := s.Changes(func(tx *ChangeTx) error { return tx.Update(got, model.ChangeScheduled) }); !errors.Is(err, ErrChangeMoved) {
		t.Fatalf("update from the wrong state: %v", err)
	}
	if err := s.Changes(func(tx *ChangeTx) error { return tx.Update(got, model.ChangeBuilding) }); err != nil {
		t.Fatal(err)
	}
	if list, err := s.ListChanges(ChangeFilter{Open: true, Member: "3"}); err != nil || len(list) != 1 || list[0].State != model.ChangeWaitingApproval {
		t.Fatalf("list: %+v %v", list, err)
	}
	if list, _ := s.ListChanges(ChangeFilter{Repo: "yard/site", Commit: "c1"}); len(list) != 1 {
		t.Fatalf("by commit: %+v", list)
	}
	if list, _ := s.ListChanges(ChangeFilter{Since: 1}); len(list) != 0 {
		t.Fatalf("since the last event: %+v", list)
	}
	if seq, err := s.ChangeSeq(); err != nil || seq != 1 {
		t.Fatalf("seq %d %v", seq, err)
	}
	if evs, err := s.ChangeEvents(1); err != nil || len(evs) != 1 || evs[0].Actor.Member != "3" {
		t.Fatalf("events %+v %v", evs, err)
	}
}

func TestKeyChangeColumns(t *testing.T) {
	s := open(t)
	k, err := s.InsertKey("claude", "h1", []string{"changes:propose"})
	if err != nil || k.ChangeMode != model.ChangeModeAdmin {
		t.Fatalf("insert: %+v %v", k, err)
	}
	k, err = s.SetKeyChange("claude", KeyChange{Owner: "7", Mode: model.ChangeModeRequest, Apps: []string{"site"}, ApproverSet: model.ChangeApproversAdmins, MayApprove: true})
	if err != nil || k.Owner != "7" || k.ChangeMode != model.ChangeModeRequest || k.ChangeApps[0] != "site" || !k.MayApprove {
		t.Fatalf("set: %+v %v", k, err)
	}
	if k, _ := s.KeyByHash("h1"); k.ChangeApproverSet != model.ChangeApproversAdmins {
		t.Fatalf("by hash: %+v", k)
	}
	if _, err := s.SetKeyChange("nobody", KeyChange{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("no such key: %v", err)
	}
}
