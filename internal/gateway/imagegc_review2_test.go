package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/registrygc"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// A Jenkins-built template install records its releases with no image,
// only the commit: its previous live version is kept by the commit's tag
// all the same, and counts among the newest.
func TestImageCleanupKeepsJenkinsReleases(t *testing.T) {
	h := newImageGCHarness(t)
	tpl := h.app(t, "tpl", "running", false)
	start := h.g.now()
	h.reg.push("yard/tpl", "c1", dgst(80)) // the previous live version
	// A template install's change names no repository; its plan does.
	if err := h.g.saveRun(&templateRun{App: tpl.ID, Plan: &templates.Plan{Steps: []templates.Step{{Repo: &templates.RepoStep{Org: "yard", Name: "tpl"}}}}}); err != nil {
		t.Fatal(err)
	}
	n1 := h.openChange(t, model.Change{Kind: model.ChangeKindInstall, State: model.ChangeLive, AppID: tpl.ID, AppName: tpl.Name})
	if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: tpl.ID, Change: n1, Commit: "c1", At: start}}); err != nil {
		t.Fatal(err)
	}
	// Six newer builds that never went live.
	for i := range 6 {
		h.reg.push("yard/tpl", fmt.Sprintf("x%d", i), dgst(90+i))
	}
	h.reg.push("yard/tpl", "c2", dgst(81)) // live now
	n2 := h.openChange(t, model.Change{Kind: model.ChangeKindCode, State: model.ChangeLive, AppID: tpl.ID, AppName: tpl.Name, Repo: "yard/tpl", Commit: "c2"})
	if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: tpl.ID, Change: n2, Commit: "c2", At: start.Add(time.Hour)}}); err != nil {
		t.Fatal(err)
	}
	h.clean(t)
	h.advance(registrygc.Grace + time.Hour)
	h.clean(t)
	if !h.reg.has("yard/tpl", dgst(80)) || !h.reg.has("yard/tpl", dgst(81)) {
		t.Fatalf("a Jenkins release's image was deleted: %v", h.reg.repos["yard/tpl"])
	}
	if h.reg.has("yard/tpl", dgst(90)) {
		t.Fatal("an old build nothing needs stayed")
	}
}

// A rollback to a version whose image the cleanup deleted is refused,
// saying which and what can be rolled back to; one whose image is there,
// or a registry that cannot answer, is not.
func TestRollbackToCleanedImageRefused(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	h.policy(t, 2, func(p *model.ChangePolicy) { p.AnyTime = true })
	reg := &memRegistry{repos: map[string]map[string]string{}, created: map[string]time.Time{}}
	h.g.SetImageCleanup(ImageCleanup{Registry: reg, InUse: func(context.Context) ([]string, error) { return nil, nil }})
	var live []int64
	for i, c := range []string{commitA, commitB} {
		cand := []model.ChangeCandidate{{Component: "web", Image: img("yard/site--c-web"), Digest: dgst(i + 1), Scan: model.ChangeScanPassed}}
		reg.push("yard/site--c-web", c, dgst(i+1))
		ch := h.request(t, admin1, "code", "site", map[string]any{"commit": c})
		if err := h.g.OfferCandidates(ctx, ch.Repo, c, cand); err != nil {
			t.Fatal(err)
		}
		h.tick(t)
		live = append(live, ch.Number)
		// This harness's releaser records nothing: the release a real
		// one would have.
		if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: ch.AppID, Component: "web", Change: ch.Number, Commit: c, Image: cand[0].Image, Digest: cand[0].Digest, At: h.g.now()}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := reg.Delete(ctx, "yard/site--c-web", dgst(1)); err != nil {
		t.Fatal(err)
	}
	code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": admin1, "kind": "rollback", "app": "site", "summary": "back", "rollback_to": live[0]})
	if code != http.StatusConflict || !strings.Contains(raw, "cleaned up") || !strings.Contains(raw, commitA[:12]) || !strings.Contains(raw, "newest 5") {
		t.Fatalf("rollback to a cleaned image: %d %s", code, raw)
	}
	reg.push("yard/site--c-web", commitA, dgst(1))
	if code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": admin1, "kind": "rollback", "app": "site", "summary": "back", "rollback_to": live[0]}); code >= 300 {
		t.Fatalf("rollback to an image that is there: %d %s", code, raw)
	}
}

// The Health page says to apply the gateway's permissions again when the
// cleanup keeps failing because it may not read the cluster.
func TestImageCleanupHealthNoRights(t *testing.T) {
	h := newImageGCHarness(t)
	ctx := context.Background()
	h.inErr = fmt.Errorf("%w: the CronJobs could not be listed: forbidden", ErrClusterRights)
	for range registrygc.FailuresBeforeProblem {
		if _, err := h.g.CleanImages(ctx, false); !errors.Is(err, ErrClusterRights) {
			t.Fatalf("err %v", err)
		}
	}
	found, _ := h.g.findImageCleanupProblems(ctx, h.g.now(), nil)
	if len(found) != 1 || !strings.Contains(found[0].detail, "permissions") || !strings.Contains(found[0].detail, "Upgrade the gateway") || strings.Contains(found[0].detail, "registry runs") {
		t.Fatalf("problems %+v", found)
	}
}

// hangRegistry never answers Exists until its context ends.
type hangRegistry struct{ memRegistry }

func (*hangRegistry) Exists(ctx context.Context, _, _ string) (bool, error) {
	<-ctx.Done()
	return false, ctx.Err()
}

// A registry that hangs does not hold up the check of an image for long,
// and does not count as the image gone.
func TestImageGoneTimesOut(t *testing.T) {
	h := newImageGCHarness(t)
	h.g.SetImageCleanup(ImageCleanup{Registry: &hangRegistry{}, InUse: func(context.Context) ([]string, error) { return nil, nil }})
	done := make(chan bool, 1)
	go func() { done <- h.g.imageGone(context.Background(), img("yard/site"), dgst(1)) }()
	select {
	case gone := <-done:
		if gone {
			t.Fatal("a registry that did not answer said the image is gone")
		}
	case <-time.After(imageCheckTimeout + 5*time.Second):
		t.Fatal("the check waited on a hung registry")
	}
}

// An install plan that cannot be read fails the cleanup: a Jenkins
// release it would name is not skipped, nothing is deleted.
func TestImageCleanupPlanUnreadable(t *testing.T) {
	h := newImageGCHarness(t)
	tpl := h.app(t, "tpl", "running", false)
	h.reg.push("yard/tpl", "c1", dgst(70))
	for i := range 6 {
		h.reg.push("yard/tpl", fmt.Sprintf("x%d", i), dgst(71+i))
	}
	n1 := h.openChange(t, model.Change{Kind: model.ChangeKindInstall, State: model.ChangeLive, AppID: tpl.ID, AppName: tpl.Name})
	if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: tpl.ID, Change: n1, Commit: "c1", At: h.g.now()}}); err != nil {
		t.Fatal(err)
	}
	if err := h.g.store.SaveTemplateRun(tpl.ID, "{not json", h.g.now()); err != nil {
		t.Fatal(err)
	}
	h.advance(registrygc.Grace + time.Hour)
	if _, err := h.g.CleanImages(context.Background(), false); err == nil || !strings.Contains(err.Error(), "install plan") {
		t.Fatalf("err %v", err)
	}
	for i := range 7 {
		if !h.reg.has("yard/tpl", dgst(70+i)) {
			t.Fatalf("image %d deleted with the plan unread", i)
		}
	}
}

// failRegistry answers Digest with an error.
type failRegistry struct{ *memRegistry }

func (failRegistry) Digest(context.Context, string, string) (string, error) {
	return "", errors.New("registry down")
}

// A rollback to a Jenkins-built version (named by commit only) whose tag
// is gone from every repository of its family is refused; one whose tag
// is in any of them, or a registry that cannot answer, is not.
func TestRollbackToCleanedJenkinsRelease(t *testing.T) {
	h := newChangesHarness(t)
	ctx := context.Background()
	h.policy(t, 2, func(p *model.ChangePolicy) { p.AnyTime = true })
	reg := &memRegistry{repos: map[string]map[string]string{}, created: map[string]time.Time{}}
	h.g.SetImageCleanup(ImageCleanup{Registry: reg, InUse: func(context.Context) ([]string, error) { return nil, nil }})
	var live []model.Change
	for _, c := range []string{commitA, commitB} {
		ch := h.request(t, admin1, "code", "site", map[string]any{"commit": c})
		if err := h.g.OfferCandidates(ctx, ch.Repo, c, []model.ChangeCandidate{{Component: "web", Image: img("yard/x"), Digest: dgst(9), Scan: model.ChangeScanPassed}}); err != nil {
			t.Fatal(err)
		}
		h.tick(t)
		live = append(live, ch)
		if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: ch.AppID, Component: "web", Change: ch.Number, Commit: c, At: h.g.now()}}); err != nil {
			t.Fatal(err)
		}
	}
	// This harness's app has no plan: give it one naming its repository.
	if err := h.g.saveRun(&templateRun{App: live[0].AppID, Plan: &templates.Plan{Steps: []templates.Step{{Repo: &templates.RepoStep{Org: "yard", Name: "site"}}}}}); err != nil {
		t.Fatal(err)
	}
	fam := familyOfRepo("yard/site")
	web := fam + "--c-web"
	other := fam + "--c-api"
	reg.push(web, commitB, dgst(41))
	reg.push(other, commitB, dgst(42))
	rollback := func() (int, string) {
		code, _, raw := h.change(t, "POST", "/api/changes", map[string]any{"acting": admin1, "kind": "rollback", "app": "site", "summary": "back", "rollback_to": live[0].Number})
		return code, raw
	}
	if code, raw := rollback(); code != http.StatusConflict || !strings.Contains(raw, "cleaned up") || !strings.Contains(raw, commitA[:12]) {
		t.Fatalf("rollback to a cleaned Jenkins release: %d %s", code, raw)
	}
	reg.push(other, commitA, dgst(43))
	if code, raw := rollback(); code >= 300 {
		t.Fatalf("rollback to a tag one repository still holds: %d %s", code, raw)
	}
	if err := reg.Delete(ctx, other, dgst(43)); err != nil {
		t.Fatal(err)
	}
	h.g.SetImageCleanup(ImageCleanup{Registry: failRegistry{reg}, InUse: func(context.Context) ([]string, error) { return nil, nil }})
	if code, raw := rollback(); code >= 300 {
		t.Fatalf("a registry that cannot answer blocked: %d %s", code, raw)
	}
}
