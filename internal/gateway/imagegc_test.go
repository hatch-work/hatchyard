package gateway

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/registrygc"
)

// memRegistry is a registry in memory: repository -> tag -> digest.
type memRegistry struct {
	mu        sync.Mutex
	repos     map[string]map[string]string
	deleted   []string
	deleteOff bool
	// created is each digest's creation time; a digest not in it has
	// none that can be read.
	created map[string]time.Time
}

func (m *memRegistry) Exists(_ context.Context, repo, digest string) (bool, error) {
	return m.has(repo, digest), nil
}

func (m *memRegistry) Created(_ context.Context, _, digest string) (time.Time, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t, ok := m.created[digest]; ok {
		return t, nil
	}
	return time.Time{}, errors.New("no config")
}

func (m *memRegistry) Repositories(context.Context) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for r := range m.repos {
		out = append(out, r)
	}
	slices.Sort(out)
	return out, nil
}

func (m *memRegistry) Tags(_ context.Context, repo string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for t := range m.repos[repo] {
		out = append(out, t)
	}
	slices.Sort(out)
	return out, nil
}

func (m *memRegistry) Digest(_ context.Context, repo, tag string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.repos[repo][tag], nil
}

func (m *memRegistry) Delete(_ context.Context, repo, digest string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.deleteOff {
		return registrygc.ErrDeleteOff
	}
	for t, d := range m.repos[repo] {
		if d == digest {
			delete(m.repos[repo], t)
		}
	}
	m.deleted = append(m.deleted, repo+"@"+digest)
	return nil
}

func (m *memRegistry) push(repo, tag, digest string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.repos[repo] == nil {
		m.repos[repo] = map[string]string{}
	}
	m.repos[repo][tag] = digest
	// Made in the order pushed.
	if _, ok := m.created[digest]; !ok {
		m.created[digest] = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(len(m.created)) * time.Minute)
	}
}

func (m *memRegistry) has(repo, digest string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, d := range m.repos[repo] {
		if d == digest {
			return true
		}
	}
	return false
}

func dgst(n int) string { return fmt.Sprintf("sha256:%064x", n) }

func img(repo string) string { return registrygc.Host + "/" + repo }

type imageGCHarness struct {
	g     *Gateway
	reg   *memRegistry
	inUse []string
	inErr error
	now   time.Time
	mu    sync.Mutex
	// looks counts the reads of the cluster; onLook runs at each, under mu.
	looks  int
	onLook func(n int)
}

func newImageGCHarness(t *testing.T) *imageGCHarness {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "gateway.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h := &imageGCHarness{reg: &memRegistry{repos: map[string]map[string]string{}, created: map[string]time.Time{}}, now: time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)}
	g, err := New(s, Options{Now: func() time.Time { h.mu.Lock(); defer h.mu.Unlock(); return h.now }})
	if err != nil {
		t.Fatal(err)
	}
	h.g = g
	g.SetImageCleanup(ImageCleanup{
		Registry: h.reg,
		InUse: func(context.Context) ([]string, error) {
			h.mu.Lock()
			defer h.mu.Unlock()
			h.looks++
			if h.onLook != nil {
				h.onLook(h.looks)
			}
			return slices.Clone(h.inUse), h.inErr
		},
		Installed: func(context.Context) (bool, error) { return true, nil },
	})
	return h
}

func (h *imageGCHarness) advance(d time.Duration) {
	h.mu.Lock()
	h.now = h.now.Add(d)
	h.mu.Unlock()
}

func (h *imageGCHarness) app(t *testing.T, name, state string, dataKept bool) App {
	t.Helper()
	now := h.g.now()
	a := App{ID: randomHex(16), Name: name, Template: "website", Namespace: AppNamespace(name), State: state, DataKept: dataKept, CreatedAt: now, UpdatedAt: now}
	if err := h.g.store.InsertApp(a, randomHex(16)); err != nil {
		t.Fatal(err)
	}
	return a
}

// release records that change n put digest of repo live for app, at.
func (h *imageGCHarness) release(t *testing.T, app, repo string, n int64, commit, digest string, at time.Time) {
	t.Helper()
	if err := h.g.store.PutReleases([]model.ReleaseRecord{{AppID: app, Change: n, Commit: commit, Image: img(repo), Digest: digest, At: at}}); err != nil {
		t.Fatal(err)
	}
}

func (h *imageGCHarness) change(t *testing.T, app App, state model.ChangeState, repo, commit string, cands []model.ChangeCandidate) {
	t.Helper()
	ch := model.Change{Kind: model.ChangeKindCode, State: state, AppID: app.ID, AppName: app.Name, Repo: repo, Commit: commit,
		Summary: "Put commit live.", Risk: model.ChangeRiskUnknown, ClientID: model.ChangePushClient,
		RequestedBy: model.ChangeActor{Role: model.ChangeRequesterUnknown}, ApproverSet: model.ChangeApproversAny, OpenedAt: h.g.now(),
		Candidates: []model.ChangeCandidate{}}
	if err := h.g.store.Changes(func(tx *store.ChangeTx) error {
		if err := tx.Insert(&ch); err != nil {
			return err
		}
		return tx.PutCandidates(ch.Number, cands)
	}); err != nil {
		t.Fatal(err)
	}
}

func (h *imageGCHarness) clean(t *testing.T) ImageCleanupResult {
	t.Helper()
	res, err := h.g.CleanImages(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// The daily cleanup keeps what runs, what a waiting change or a build in
// flight needs, each app's newest released versions (with the previous
// live one), an app removed without its data, and anything new; it
// deletes the rest.
func TestImageCleanupDaily(t *testing.T) {
	h := newImageGCHarness(t)
	site := h.app(t, "site", "running", false)
	kept := h.app(t, "kept", "running", false)
	start := h.g.now()

	// site: seven releases of yard/site, oldest first.
	for i := 1; i <= 7; i++ {
		h.reg.push("yard/site", fmt.Sprintf("c%d", i), dgst(i))
		h.release(t, site.ID, "yard/site", int64(i), fmt.Sprintf("c%d", i), dgst(i), start.Add(time.Duration(i)*time.Hour))
	}
	h.inUse = []string{img("yard/site") + "@" + dgst(1), "docker.io/library/postgres:17"} // a pod still runs the oldest
	// A scheduled change's candidate, and a change still building (no
	// candidate yet: its commit keeps the image).
	h.reg.push("yard/site", "c8", dgst(8))
	h.change(t, site, model.ChangeScheduled, "yard/site", "c8", []model.ChangeCandidate{{Image: img("yard/site") + ":c8", Digest: dgst(8), Scan: model.ChangeScanPassed}})
	h.reg.push("yard/site--c-api", "c9", dgst(9))
	h.change(t, site, model.ChangeBuilding, "yard/site", "c9", nil)
	// A change that ended keeps nothing.
	h.reg.push("yard/site", "c12", dgst(12))
	h.change(t, site, model.ChangeDeclined, "yard/site", "c12", []model.ChangeCandidate{{Image: img("yard/site") + ":c12", Digest: dgst(12), Scan: model.ChangeScanPassed}})
	// Nothing keeps this one but its age.
	h.reg.push("yard/site", "c11", dgst(11))
	// A build in flight keeps its whole repository.
	h.reg.push("yard/busy", "old", dgst(40))
	if _, err := h.g.store.InsertBuild(model.Build{Repo: "yard/busy", Commit: "cx", Image: img("yard/busy") + ":cx", Trigger: model.TriggerPush, State: model.BuildQueued}); err != nil {
		t.Fatal(err)
	}
	// kept: removed without its data, its live image kept.
	h.reg.push("yard/kept", "k1", dgst(20))
	h.release(t, kept.ID, "yard/kept", 100, "k1", dgst(20), start)
	if _, err := h.g.ReportApp(context.Background(), "agent", kept.ID, AppStatus{State: "removed", Hosts: []string{}}); err != nil {
		t.Fatal(err)
	}
	// A repository no release names keeps its newest images.
	for i := range 7 {
		h.reg.push("yard/tool", fmt.Sprintf("t%d", i), dgst(50+i))
	}

	// The first look only notes when each image was seen: all are new.
	if res := h.clean(t); res.Deleted != 0 {
		t.Fatalf("the first cleanup deleted %d: %v", res.Deleted, h.reg.deleted)
	}
	// A week and a day later; one image pushed since is in its grace.
	h.advance(registrygc.Grace + 24*time.Hour)
	h.reg.push("yard/site", "c10", dgst(10))
	res := h.clean(t)

	gone := []string{"yard/site@" + dgst(2), "yard/site@" + dgst(11), "yard/site@" + dgst(12)}
	var site2 []string
	for _, d := range h.reg.deleted {
		if !strings.HasPrefix(d, "yard/tool@") {
			site2 = append(site2, d)
		}
	}
	slices.Sort(site2)
	if !slices.Equal(site2, gone) {
		t.Fatalf("deleted %v, want %v", h.reg.deleted, gone)
	}
	// yard/tool: no release names it, so its five newest stay.
	if n := len(h.reg.repos["yard/tool"]); n != registrygc.KeepReleases {
		t.Fatalf("yard/tool kept %d", n)
	}
	if res.Deleted != len(gone)+7-registrygc.KeepReleases {
		t.Fatalf("result %+v", res)
	}
	for _, d := range []int{1, 3, 4, 5, 6, 7, 8, 10} {
		if !h.reg.has("yard/site", dgst(d)) {
			t.Errorf("yard/site lost %d", d)
		}
	}
	for repo, d := range map[string]int{"yard/site--c-api": 9, "yard/busy": 40, "yard/kept": 20} {
		if !h.reg.has(repo, dgst(d)) {
			t.Errorf("%s lost its image", repo)
		}
	}
}

// An unreleased repository keeps exactly its KeepReleases newest images.
func TestImageCleanupUnreleasedRepository(t *testing.T) {
	h := newImageGCHarness(t)
	for i := range 7 {
		h.reg.push("yard/tool", fmt.Sprintf("t%d", i), dgst(50+i))
		h.clean(t) // each seen on its own day
		h.advance(24 * time.Hour)
	}
	h.advance(registrygc.Grace)
	h.clean(t)
	if n := len(h.reg.repos["yard/tool"]); n != registrygc.KeepReleases {
		t.Fatalf("%d images left: %v", n, h.reg.repos["yard/tool"])
	}
	for _, d := range []int{50, 51} {
		if h.reg.has("yard/tool", dgst(d)) {
			t.Errorf("an older image %d stayed", d)
		}
	}
}

// A purge deletes the app's images once it is gone, with an audit row; a
// plain removal keeps them. A repository another app's changes name is
// left to the daily rules.
func TestImageCleanupPurge(t *testing.T) {
	h := newImageGCHarness(t)
	ctx := context.Background()
	gone := h.app(t, "gone", "running", false)
	plain := h.app(t, "plain", "running", false)
	shared := h.app(t, "shared", "running", false)
	other := h.app(t, "other", "running", false)
	now := h.g.now()
	h.reg.push("yard/gone", "g1", dgst(30))
	h.reg.push("yard/gone", "g2", dgst(31))
	h.reg.push("yard/gone--c-web", "g2", dgst(32))
	h.release(t, gone.ID, "yard/gone", 1, "g1", dgst(30), now)
	h.release(t, gone.ID, "yard/gone", 2, "g2", dgst(31), now.Add(time.Minute))
	h.change(t, gone, model.ChangeLive, "yard/gone", "g2", nil)
	h.reg.push("yard/plain", "p1", dgst(33))
	h.release(t, plain.ID, "yard/plain", 3, "p1", dgst(33), now)
	// shared's repository is named by another app's change too.
	h.reg.push("yard/shared", "s1", dgst(34))
	h.release(t, shared.ID, "yard/shared", 4, "s1", dgst(34), now)
	h.change(t, other, model.ChangeLive, "yard/shared", "s1", nil)
	h.clean(t) // the images are seen before the removal
	h.advance(time.Hour)

	if _, err := h.g.ReportApp(ctx, "agent", plain.ID, AppStatus{State: "removed", Hosts: []string{}, DataKept: true}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []App{gone, shared} {
		if _, err := h.g.ReportApp(ctx, "agent", a.ID, AppStatus{State: "removed", Hosts: []string{}, Purged: true}); err != nil {
			t.Fatal(err)
		}
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if !h.g.WaitBackground(wctx) {
		t.Fatal("the purge's cleanup did not end")
	}
	// No grace period for a purge: its images go at once.
	if len(h.reg.repos["yard/gone"]) != 0 || len(h.reg.repos["yard/gone--c-web"]) != 0 {
		t.Fatalf("the purged app's images stayed: %v %v", h.reg.repos["yard/gone"], h.reg.repos["yard/gone--c-web"])
	}
	if !h.reg.has("yard/plain", dgst(33)) {
		t.Fatal("an app removed without its data lost its image")
	}
	if !h.reg.has("yard/shared", dgst(34)) {
		t.Fatal("a repository another app names was purged")
	}
	calls, err := h.g.store.ListCalls(CallFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	var audited []string
	for _, c := range calls {
		if c.Tool == "registry.purge" && c.Status == StatusOK {
			audited = append(audited, c.ArgsSummary)
		}
	}
	// One row: shared's repository is another app's, so it is left alone.
	if len(audited) != 1 || !strings.Contains(strings.Join(audited, " "), `"deleted":3`) {
		t.Fatalf("audit rows %v", audited)
	}
	// Done: a later cleanup does not purge again, and the daily rules do
	// not bring back a purged app's releases as protection.
	purges, _ := h.g.store.RegistryPurges()
	for _, p := range purges {
		if p.Done.IsZero() {
			t.Fatalf("purge of %s not done", p.AppID)
		}
	}
	h.advance(registrygc.Grace + time.Hour)
	h.reg.push("yard/gone", "g3", dgst(35)) // pushed after the purge
	h.clean(t)
	h.advance(registrygc.Grace + time.Hour)
	h.clean(t)
	if h.reg.has("yard/gone", dgst(35)) {
		t.Fatal("an old image of a purged app's repository stayed")
	}
	if !h.reg.has("yard/plain", dgst(33)) {
		t.Fatal("the kept app's image went with time")
	}
}

// A purge that cannot finish is tried again by the next cleanup; the
// cluster that cannot be read deletes nothing; three failures in a row
// make a problem for the operators, and a success clears it.
func TestImageCleanupFailures(t *testing.T) {
	h := newImageGCHarness(t)
	ctx := context.Background()
	gone := h.app(t, "gone", "running", false)
	h.reg.push("yard/gone", "g1", dgst(30))
	h.release(t, gone.ID, "yard/gone", 1, "g1", dgst(30), h.g.now())
	h.clean(t) // seen before the removal
	h.advance(time.Hour)
	h.reg.deleteOff = true
	if _, err := h.g.ReportApp(ctx, "agent", gone.ID, AppStatus{State: "removed", Hosts: []string{}, Purged: true}); err != nil {
		t.Fatal(err)
	}
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	h.g.WaitBackground(wctx)
	if !h.reg.has("yard/gone", dgst(30)) {
		t.Fatal("deleted with deletes off")
	}
	for range 2 {
		if _, err := h.g.CleanImages(ctx, false); !errors.Is(err, registrygc.ErrDeleteOff) {
			t.Fatalf("err %v", err)
		}
	}
	found, _ := h.g.findImageCleanupProblems(ctx, h.g.now(), nil)
	if len(found) != 1 || found[0].kind != model.ProblemImageCleanup || !strings.Contains(found[0].detail, "deletes off") {
		t.Fatalf("problems %+v", found)
	}
	if problemMessages[model.ProblemImageCleanup] == "" {
		t.Fatal("no alert message for the kind")
	}

	// The cluster cannot be read: nothing is deleted, even a purge's.
	h.reg.deleteOff = false
	h.inErr = errors.New("forbidden")
	if _, err := h.g.CleanImages(ctx, false); err == nil || !h.reg.has("yard/gone", dgst(30)) {
		t.Fatalf("cleaned without the cluster's view: %v", err)
	}
	h.inErr = nil
	if _, err := h.g.CleanImages(ctx, false); err != nil {
		t.Fatal(err)
	}
	if h.reg.has("yard/gone", dgst(30)) {
		t.Fatal("the purge was not tried again")
	}
	if found, _ := h.g.findImageCleanupProblems(ctx, h.g.now(), nil); len(found) != 0 {
		t.Fatalf("the problem stayed after a cleanup worked: %+v", found)
	}
}

// Without the cleanup set (IP mode, the Docker edition, tests), nothing
// is deleted and a purge is only recorded.
func TestImageCleanupOff(t *testing.T) {
	g := newTestGateway(t)
	if res, err := g.CleanImages(context.Background(), false); err != nil || res.Deleted != 0 {
		t.Fatal(res, err)
	}
}
