package bump

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/templates"
	recipesfs "github.com/hatch-work/hatchyard/recipes"
)

var now = time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

func digestOf(s string) string {
	return "sha256:" + strings.Repeat(fmt.Sprintf("%x", len(s)%16), 48) + fmt.Sprintf("%016x", hash(s))
}

func hash(s string) uint64 {
	var h uint64 = 1469598103934665603
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= 1099511628211
	}
	return h
}

// fakes stands in for the registries, GitHub and the chart repositories,
// on one server on 127.0.0.1.
type fakes struct {
	mu       sync.Mutex
	digests  map[string]string    // repo:tag -> digest
	tags     map[string][]string  // repo -> tags
	created  map[string]time.Time // repo:tag -> build date
	releases map[string][]map[string]any
	charts   string // the chart index served at /index.yaml
	asked    []string
}

func (f *fakes) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.asked = append(f.asked, r.Method+" "+r.URL.Path)
		p := r.URL.Path
		switch {
		case p == "/index.yaml":
			fmt.Fprint(w, f.charts)
		case strings.HasPrefix(p, "/repos/") && strings.HasSuffix(p, "/releases"):
			repo := strings.TrimSuffix(strings.TrimPrefix(p, "/repos/"), "/releases")
			rels, ok := f.releases[repo]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(rels)
		case strings.HasPrefix(p, "/v2/") && strings.HasSuffix(p, "/tags/list"):
			repo := strings.TrimSuffix(strings.TrimPrefix(p, "/v2/"), "/tags/list")
			_ = json.NewEncoder(w).Encode(map[string]any{"tags": f.tags[repo]})
		case strings.HasPrefix(p, "/v2/") && strings.Contains(p, "/manifests/"):
			repo, tag, _ := strings.Cut(strings.TrimPrefix(p, "/v2/"), "/manifests/")
			d, ok := f.digests[repo+":"+tag]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Docker-Content-Digest", d)
			if r.Method == http.MethodGet {
				ann := map[string]string{}
				if c, ok := f.created[repo+":"+tag]; ok {
					ann["org.opencontainers.image.created"] = c.Format(time.RFC3339)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"manifests": []any{map[string]any{"annotations": ann}}})
			}
		default:
			t.Errorf("unexpected request %s %s", r.Method, p)
			http.NotFound(w, r)
		}
	})
}

func release(tag string, age time.Duration, pre bool) map[string]any {
	return map[string]any{
		"tag_name":     tag,
		"prerelease":   pre,
		"draft":        false,
		"published_at": now.Add(-age).Format(time.RFC3339),
		"html_url":     "https://github.com/example/app/releases/tag/" + tag,
	}
}

// setup copies the shipped recipes and bundles to a temporary folder and
// starts the fakes, with every pinned image's current tag resolving to its
// pinned digest.
func setup(t *testing.T) (string, *fakes, Options) {
	t.Helper()
	dir := t.TempDir()
	if err := os.CopyFS(filepath.Join(dir, "recipes"), recipesfs.FS); err != nil {
		t.Fatal(err)
	}
	if err := os.CopyFS(filepath.Join(dir, "bundles"), bundlesfs.FS); err != nil {
		t.Fatal(err)
	}
	c, err := bundles.NewCatalog(bundlesfs.FS)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bundles", "index.yaml"), c.Index(), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakes{digests: map[string]string{}, tags: map[string][]string{}, created: map[string]time.Time{}, releases: map[string][]map[string]any{}}
	entries, failed := load(Options{Dir: dir})
	if len(failed) > 0 {
		t.Fatalf("shipped entries failed to load: %+v", failed)
	}
	for _, e := range entries {
		for _, tg := range e.targets {
			data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(path.Join(e.dir, tg.File))))
			if err != nil {
				t.Fatal(err)
			}
			p, err := locate(data, tg.File, tg.Image.Image, strings.ReplaceAll(tg.tag, "{version}", e.version))
			if err != nil {
				t.Fatal(err)
			}
			_, repo, _ := templates.SplitImage(tg.Image.Image)
			f.digests[repo+":"+strings.ReplaceAll(tg.digestTag, "{version}", e.version)] = p.digest
		}
		if e.update.Repo != "" {
			f.releases[e.update.Repo] = []map[string]any{release("v"+e.version, 400*24*time.Hour, false)}
		}
	}
	f.tags["library/postgres"] = []string{"16.9", "17.12", "latest"}
	f.created["library/postgres:17.12"] = now.Add(-100 * 24 * time.Hour)
	srv := httptest.NewServer(f.handler(t))
	t.Cleanup(srv.Close)
	opts := Options{
		Dir:        dir,
		CoolingOff: DefaultCoolingOff,
		Now:        func() time.Time { return now },
		Registry:   templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }},
		GitHub:     GitHub{Client: srv.Client(), Base: srv.URL},
		Charts:     Charts{Client: srv.Client(), Base: func(string) string { return srv.URL }},
	}
	return dir, f, opts
}

func byName(t *testing.T, rs []Result, name string) Result {
	t.Helper()
	for _, r := range rs {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no result for %s in %+v", name, rs)
	return Result{}
}

func read(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestShippedEntriesAreUpToDateWithNothingNew(t *testing.T) {
	dir, _, opts := setup(t)
	before := read(t, dir, "recipes/postgres/recipe.yaml")
	rs, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"postgres": true, "uptime-kuma": true, "open-webui": true, "gitea": true, "jenkins": true, "argocd": true, "registry": true, "rollouts": true}
	for _, r := range rs {
		if r.Status != StatusCurrent {
			t.Errorf("%s: status %s (%s %v), want current", r.Name, r.Status, r.Error, r.Notes)
		}
		delete(want, r.Name)
	}
	if len(want) > 0 {
		t.Errorf("no update: block, or no result, for %v", want)
	}
	if read(t, dir, "recipes/postgres/recipe.yaml") != before {
		t.Error("a run with nothing new changed a file")
	}
}

func TestGitHubReleaseWaitsForTheCoolingOff(t *testing.T) {
	dir, f, opts := setup(t)
	f.releases["louislam/uptime-kuma"] = []map[string]any{
		release("3.0.0", 1*time.Hour, false),          // another major: outside the 2.x pattern
		release("2.7.0", 24*time.Hour, false),         // too new
		release("2.6.1-beta.1", 8*24*time.Hour, true), // a pre-release
		release("2.6.0", 8*24*time.Hour, false),       // the one
		release("2.5.13", 90*24*time.Hour, false),
	}
	f.digests["louislam/uptime-kuma:2.6.0-rootless"] = digestOf("kuma 2.6.0")
	f.digests["louislam/uptime-kuma:2.7.0-rootless"] = digestOf("kuma 2.7.0")
	opts.Only = []string{"uptime-kuma"}
	rs, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	r := byName(t, rs, "uptime-kuma")
	if r.Status != StatusUpdated || r.ToVersion != "2.6.0" || r.ToRevision != 1 {
		t.Fatalf("got %+v", r)
	}
	if r.ReleaseURL != "https://github.com/example/app/releases/tag/2.6.0" {
		t.Errorf("release url %q", r.ReleaseURL)
	}
	if len(r.Notes) == 0 || !strings.Contains(r.Notes[0], "2.7.0 came out on 2026-12-06; it waits until 2026-12-13, 7 days after its release") {
		t.Errorf("notes %q", r.Notes)
	}
	if r.AgeDays == nil || *r.AgeDays != 8 || r.CoolingOff != "7 days" || r.SecurityFix {
		t.Errorf("age %v, cooling-off %q, security %v", r.AgeDays, r.CoolingOff, r.SecurityFix)
	}
	got := read(t, dir, "recipes/uptime-kuma/recipe.yaml")
	for _, want := range []string{
		`version: "2.6.0"`,
		"revision: 1\n",
		"image: docker.io/louislam/uptime-kuma:2.6.0-rootless@" + digestOf("kuma 2.6.0"),
		"# Upstream's rootless image runs as its own user", // comments stay
	} {
		if !strings.Contains(got, want) {
			t.Errorf("recipe.yaml lacks %q", want)
		}
	}
	if strings.Join(r.Files, ",") != "recipes/uptime-kuma/recipe.yaml" {
		t.Errorf("files %v", r.Files)
	}

	// With no cooling-off, the newest release in the pattern wins.
	opts.CoolingOff = 0
	rs, _ = Run(context.Background(), opts)
	if r := byName(t, rs, "uptime-kuma"); r.Status != StatusUpdated || r.FromVersion != "2.6.0" || r.ToVersion != "2.7.0" {
		t.Fatalf("no cooling-off: got %+v", r)
	}
}

func TestDefaultCoolingOffIsSevenDays(t *testing.T) {
	if DefaultCoolingOff != 7*24*time.Hour || DefaultSecurityCoolingOff != 2*24*time.Hour {
		t.Fatalf("defaults %s and %s", DefaultCoolingOff, DefaultSecurityCoolingOff)
	}
	dir, f, opts := setup(t)
	// Six days and 23 hours: one hour short of the cooling-off.
	f.releases["louislam/uptime-kuma"] = []map[string]any{release("2.6.0", 7*24*time.Hour-time.Hour, false)}
	f.digests["louislam/uptime-kuma:2.6.0-rootless"] = digestOf("kuma 2.6.0")
	before := read(t, dir, "recipes/uptime-kuma/recipe.yaml")
	opts.Only = []string{"uptime-kuma"}
	rs, _ := Run(context.Background(), opts)
	if r := byName(t, rs, "uptime-kuma"); r.Status != StatusWaiting || r.ToVersion != "" {
		t.Fatalf("got %+v", r)
	}
	if read(t, dir, "recipes/uptime-kuma/recipe.yaml") != before {
		t.Error("a waiting entry was changed")
	}
	// An hour later it is due.
	opts.Now = func() time.Time { return now.Add(time.Hour) }
	rs, _ = Run(context.Background(), opts)
	if r := byName(t, rs, "uptime-kuma"); r.Status != StatusUpdated || r.ToVersion != "2.6.0" || r.AgeDays == nil || *r.AgeDays != 7 {
		t.Fatalf("got %+v", r)
	}
}

// withScan gives the copied uptime-kuma recipe a last scan with the given
// counts, as CI writes it.
func withScan(t *testing.T, dir string, critical, high int) {
	t.Helper()
	file := filepath.Join(dir, "recipes", "uptime-kuma", "recipe.yaml")
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile(`uptime-kuma:[0-9.]+-rootless@(sha256:[0-9a-f]{64})`).FindStringSubmatch(string(data))
	if m == nil {
		t.Fatal("no pinned uptime-kuma image")
	}
	scan := fmt.Sprintf("  scan: { scanner: trivy, date: \"2026-12-01\", digest: %q, critical: %d, high: %d, medium: 0, low: 0 }\n", m[1], critical, high)
	s := strings.Replace(string(data), "  docs_url: https://github.com/louislam/uptime-kuma/wiki\n", "  docs_url: https://github.com/louislam/uptime-kuma/wiki\n"+scan, 1)
	if s == string(data) {
		t.Fatal("the uptime-kuma listing changed; update withScan")
	}
	if err := os.WriteFile(file, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSecurityFixWaitsLessButNeverZero(t *testing.T) {
	dir, f, opts := setup(t)
	withScan(t, dir, 0, 2)
	f.releases["louislam/uptime-kuma"] = []map[string]any{
		release("2.6.1", 12*time.Hour, false),   // too new even for a fix
		release("2.6.0", 3*24*time.Hour, false), // past the two days
	}
	f.digests["louislam/uptime-kuma:2.6.0-rootless"] = digestOf("kuma 2.6.0")
	opts.Only, opts.DryRun = []string{"uptime-kuma"}, true
	rs, _ := Run(context.Background(), opts)
	r := byName(t, rs, "uptime-kuma")
	if r.Status != StatusUpdated || r.ToVersion != "2.6.0" || !r.SecurityFix || r.CoolingOff != "2 days" || r.AgeDays == nil || *r.AgeDays != 3 {
		t.Fatalf("got %+v", r)
	}
	notes := strings.Join(r.Notes, "\n")
	for _, want := range []string{"0 critical and 2 high findings", "waits 2 days instead of 7 days", "2.6.1 came out on 2026-12-07; it waits until 2026-12-09"} {
		if !strings.Contains(notes, want) {
			t.Errorf("notes lack %q:\n%s", want, notes)
		}
	}

	// A zero security wait means the default two days, not none.
	opts.SecurityCoolingOff = 0
	f.releases["louislam/uptime-kuma"] = []map[string]any{release("2.6.0", 12*time.Hour, false)}
	rs, _ = Run(context.Background(), opts)
	if r := byName(t, rs, "uptime-kuma"); r.Status != StatusWaiting || r.CoolingOff != "2 days" {
		t.Fatalf("zero security wait: got %+v", r)
	}

	// The security wait never makes the cooling-off longer.
	opts.CoolingOff, opts.SecurityCoolingOff = 6*time.Hour, 48*time.Hour
	rs, _ = Run(context.Background(), opts)
	if r := byName(t, rs, "uptime-kuma"); r.Status != StatusUpdated || r.SecurityFix || r.CoolingOff != "6h0m0s" {
		t.Fatalf("short cooling-off: got %+v", r)
	}
}

func TestCleanScanIsNoSecurityFix(t *testing.T) {
	dir, f, opts := setup(t)
	withScan(t, dir, 0, 0)
	f.releases["louislam/uptime-kuma"] = []map[string]any{release("2.6.0", 3*24*time.Hour, false)}
	f.digests["louislam/uptime-kuma:2.6.0-rootless"] = digestOf("kuma 2.6.0")
	opts.Only, opts.DryRun = []string{"uptime-kuma"}, true
	rs, _ := Run(context.Background(), opts)
	if r := byName(t, rs, "uptime-kuma"); r.Status != StatusWaiting || r.SecurityFix || r.CoolingOff != "7 days" {
		t.Fatalf("got %+v", r)
	}
}

func TestDryRunWritesNothing(t *testing.T) {
	dir, f, opts := setup(t)
	f.releases["open-webui/open-webui"] = []map[string]any{release("v0.14.0", 10*24*time.Hour, false)}
	f.digests["open-webui/open-webui:v0.14.0"] = digestOf("webui")
	before := read(t, dir, "recipes/open-webui/recipe.yaml")
	opts.DryRun, opts.Only = true, []string{"open-webui"}
	rs, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	r := byName(t, rs, "open-webui")
	if r.Status != StatusUpdated || r.ToVersion != "0.14.0" || len(r.Images) != 1 || r.Images[0].ToTag != "v0.14.0" {
		t.Fatalf("got %+v", r)
	}
	if read(t, dir, "recipes/open-webui/recipe.yaml") != before {
		t.Error("--dry-run wrote the recipe")
	}
}

func TestSameTagNewDigestIsFlaggedAndLeftAlone(t *testing.T) {
	dir, f, opts := setup(t)
	f.digests["gitea/gitea:1.22.6-rootless"] = digestOf("someone else's image")
	before := read(t, dir, "bundles/gitea/values.yaml")
	opts.Only = []string{"gitea"}
	rs, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	r := byName(t, rs, "gitea")
	if r.Status != StatusSwap || len(r.Images) != 1 || r.Images[0].ToDigest != digestOf("someone else's image") {
		t.Fatalf("got %+v", r)
	}
	if !strings.Contains(strings.Join(r.Notes, " "), "Nothing was changed") {
		t.Errorf("notes %q", r.Notes)
	}
	if read(t, dir, "bundles/gitea/values.yaml") != before {
		t.Error("a possible image swap changed values.yaml")
	}
}

func TestBundleSplitValuesAndIndex(t *testing.T) {
	dir, f, opts := setup(t)
	f.releases["go-gitea/gitea"] = []map[string]any{
		release("v1.23.0", 30*24*time.Hour, false), // another minor: outside the 1.22 pattern
		release("v1.22.7", 10*24*time.Hour, false),
	}
	f.digests["gitea/gitea:1.22.7-rootless"] = digestOf("gitea 1.22.7 rootless")
	f.digests["gitea/gitea:1.22.7"] = digestOf("gitea 1.22.7 root")
	opts.Only = []string{"gitea"}
	rs, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	r := byName(t, rs, "gitea")
	if r.Status != StatusUpdated || r.ToVersion != "1.22.7" {
		t.Fatalf("got %+v", r)
	}
	values := read(t, dir, "bundles/gitea/values.yaml")
	if !strings.Contains(values, `tag: "1.22.7"`) || !strings.Contains(values, "digest: "+digestOf("gitea 1.22.7 rootless")) {
		t.Errorf("values.yaml not moved to the rootless digest:\n%s", values)
	}
	man := read(t, dir, "bundles/gitea/hatchyard.yaml")
	if !strings.Contains(man, "\nversion: 1.22.7\nrevision: 1\n") {
		t.Errorf("hatchyard.yaml:\n%s", man[:120])
	}
	if !strings.Contains(read(t, dir, "bundles/index.yaml"), "  - name: gitea\n    version: 1.22.7\n    revision: 1\n") {
		t.Error("bundles/index.yaml does not list the new version")
	}
	if !strings.Contains(strings.Join(r.Files, ","), "bundles/index.yaml") {
		t.Errorf("files %v", r.Files)
	}
	// The comments in values.yaml and hatchyard.yaml that name 1.22.6 are
	// for a person to read again.
	if !strings.Contains(strings.Join(r.Notes, " "), "still names 1.22.6") {
		t.Errorf("notes %q", r.Notes)
	}
	if _, err := bundles.NewCatalog(os.DirFS(filepath.Join(dir, "bundles"))); err != nil {
		t.Errorf("the bumped bundles no longer load: %v", err)
	}
}

func TestChartFollowsTheRelease(t *testing.T) {
	dir, f, opts := setup(t)
	f.releases["argoproj/argo-rollouts"] = []map[string]any{release("v1.10.3", 10*24*time.Hour, false)}
	f.digests["argoproj/argo-rollouts:v1.10.3"] = digestOf("rollouts")
	old := now.Add(-9 * 24 * time.Hour).Format(time.RFC3339)
	f.charts = `apiVersion: v1
entries:
  argo-rollouts:
    - { version: 2.43.14, appVersion: v1.10.3, created: "` + now.Add(-time.Hour).Format(time.RFC3339) + `" }
    - { version: 2.43.13, appVersion: v1.10.3, created: "` + old + `" }
    - { version: 2.44.0-rc1, appVersion: v1.10.3, created: "` + old + `" }
    - { version: 2.43.12, appVersion: v1.10.2, created: "` + old + `" }
`
	opts.Only = []string{"rollouts"}
	rs, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	r := byName(t, rs, "rollouts")
	if r.Status != StatusUpdated || r.FromChart != "2.43.12" || r.ToChart != "2.43.13" {
		t.Fatalf("got %+v", r)
	}
	man := read(t, dir, "bundles/rollouts/hatchyard.yaml")
	if !strings.Contains(man, "    version: 2.43.13\n") || !strings.Contains(man, "\nversion: 1.10.3\n") {
		t.Errorf("hatchyard.yaml:\n%s", man)
	}
	if !strings.Contains(read(t, dir, "bundles/rollouts/values.yaml"), `tag: "v1.10.3@`+digestOf("rollouts")+`"`) {
		t.Error("values.yaml tag not moved")
	}
}

func TestChartMissingWaits(t *testing.T) {
	dir, f, opts := setup(t)
	f.releases["argoproj/argo-cd"] = []map[string]any{release("v3.2.0", 10*24*time.Hour, false)}
	f.charts = "entries: {argo-cd: [{version: 8.3.0, appVersion: v3.1.0}]}\n"
	before := read(t, dir, "bundles/argocd/hatchyard.yaml")
	opts.Only = []string{"argocd"}
	rs, _ := Run(context.Background(), opts)
	r := byName(t, rs, "argocd")
	if r.Status != StatusWaiting || !strings.Contains(strings.Join(r.Notes, " "), "no argo-cd chart") {
		t.Fatalf("got %+v", r)
	}
	if read(t, dir, "bundles/argocd/hatchyard.yaml") != before {
		t.Error("a waiting entry was changed")
	}
}

func TestRegistryTagsUseTheBuildDate(t *testing.T) {
	dir, f, opts := setup(t)
	f.tags["library/postgres"] = []string{"16.9", "17.12", "17.13", "17.14", "18.1", "17.15-rc1", "latest"}
	f.digests["library/postgres:17.13"] = digestOf("pg 17.13")
	f.digests["library/postgres:17.14"] = digestOf("pg 17.14")
	f.created["library/postgres:17.14"] = now.Add(-time.Hour)
	f.created["library/postgres:17.13"] = now.Add(-8 * 24 * time.Hour)
	opts.Only = []string{"postgres"}
	rs, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	r := byName(t, rs, "postgres")
	if r.Status != StatusUpdated || r.ToVersion != "17.13" || r.Released == nil {
		t.Fatalf("got %+v", r)
	}
	got := read(t, dir, "recipes/postgres/recipe.yaml")
	if !strings.Contains(got, `version: "17.13"`) || !strings.Contains(got, "postgres:17.13@"+digestOf("pg 17.13")) || !strings.Contains(got, "\nrevision: 1\n") {
		t.Errorf("recipe.yaml not moved:\n%s", got[:400])
	}
}

func TestRegistryTagsWithoutADateFail(t *testing.T) {
	dir, f, opts := setup(t)
	f.tags["library/postgres"] = []string{"17.12", "17.13"}
	f.digests["library/postgres:17.13"] = digestOf("pg 17.13")
	before := read(t, dir, "recipes/postgres/recipe.yaml")
	opts.Only = []string{"postgres"}
	rs, _ := Run(context.Background(), opts)
	r := byName(t, rs, "postgres")
	if r.Status != StatusFailed || !strings.Contains(r.Error, "gives no build date") || !strings.Contains(r.Error, "--cooling-off 0") {
		t.Fatalf("got %+v", r)
	}
	if read(t, dir, "recipes/postgres/recipe.yaml") != before {
		t.Error("a failed entry was changed")
	}
}

func TestMissingImageTagFailsAndWritesNothing(t *testing.T) {
	dir, f, opts := setup(t)
	f.releases["distribution/distribution"] = []map[string]any{release("v3.2.0", 10*24*time.Hour, false)}
	before := read(t, dir, "bundles/registry/hatchyard.yaml")
	opts.Only = []string{"registry"}
	rs, _ := Run(context.Background(), opts)
	r := byName(t, rs, "registry")
	if r.Status != StatusFailed || !strings.Contains(r.Error, "404") {
		t.Fatalf("got %+v", r)
	}
	if read(t, dir, "bundles/registry/hatchyard.yaml") != before {
		t.Error("a failed entry was changed")
	}
}

func TestOnlyUnknownName(t *testing.T) {
	_, _, opts := setup(t)
	opts.Only = []string{"nope"}
	rs, err := Run(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if r := byName(t, rs, "nope"); r.Status != StatusFailed || !strings.Contains(r.Error, "no recipe, template or building block") {
		t.Fatalf("got %+v", r)
	}
}

func TestGitHubErrorsInPlainWords(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer tok" {
			t.Errorf("token not sent: %q", r.Header.Get("Authorization"))
		}
		if strings.Contains(r.URL.Path, "limited") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	g := GitHub{Client: srv.Client(), Base: srv.URL, Token: "tok"}
	if _, err := g.Releases(context.Background(), "a/limited"); err == nil || !strings.Contains(err.Error(), "set GITHUB_TOKEN") {
		t.Errorf("rate limit: %v", err)
	}
	if _, err := g.Releases(context.Background(), "a/missing"); err == nil || !strings.Contains(err.Error(), "check update.repo") {
		t.Errorf("missing: %v", err)
	}
}

func TestGitHubCapsTheAnswer(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "["+strings.Repeat(" ", maxReleasesBody)+"]")
	}))
	defer srv.Close()
	if _, err := (GitHub{Client: srv.Client(), Base: srv.URL}).Releases(context.Background(), "a/b"); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("got %v", err)
	}
}

func TestRealClientsRefuseLoopback(t *testing.T) {
	// Without the test hooks the clients are the guarded ones: a chart
	// repository on 127.0.0.1 is refused at dial time, and plain http is
	// refused before that.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	if _, err := (Charts{}).Versions(context.Background(), srv.URL, "x"); err == nil || !strings.Contains(err.Error(), "not a public address") {
		t.Errorf("loopback chart repository: %v", err)
	}
	if _, err := (Charts{}).Versions(context.Background(), "http://example.com/charts", "x"); err == nil || !strings.Contains(err.Error(), "not an https address") {
		t.Errorf("http chart repository: %v", err)
	}
}

func TestTemplateMovesItsBaseImage(t *testing.T) {
	dir := t.TempDir()
	tdir := filepath.Join(dir, "templates", "site")
	if err := os.MkdirAll(filepath.Join(tdir, "starter"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := digestOf("nginx 1.27.1")
	files := map[string]string{
		"template.yaml": `template: 1
name: site
version: "1.0.0"
revision: 3
title: Site
summary: A site.
category: website
needs_platform: [gitea, registry, argocd, rollouts]
source:
  starter: starter
components:
  - name: web
    build: { from: source, dockerfile: Dockerfile, context: . }
    size: small
    expose: { host: www, port: 8080 }
    health: { path: / }
update:
  watch: github-releases
  repo: nginx/nginx
  tag: '^release-(\d+\.\d+\.\d+)$'
  image_tag: '{version}-alpine'
  images:
    - file: starter/Dockerfile
      image: docker.io/library/nginx
`,
		"starter/Dockerfile": "FROM nginx:1.27.1-alpine@" + old + "\nCOPY . /usr/share/nginx/html\n",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(tdir, filepath.FromSlash(name)), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := &fakes{digests: map[string]string{
		"library/nginx:1.27.1-alpine": old,
		"library/nginx:1.27.2-alpine": digestOf("nginx 1.27.2"),
	}, releases: map[string][]map[string]any{"nginx/nginx": {release("release-1.27.2", 10*24*time.Hour, false)}}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	rs, err := Run(context.Background(), Options{
		Dir: dir, CoolingOff: DefaultCoolingOff, Now: func() time.Time { return now },
		Registry: templates.Registry{Client: srv.Client(), Base: func(string) string { return srv.URL }},
		GitHub:   GitHub{Client: srv.Client(), Base: srv.URL},
	})
	if err != nil {
		t.Fatal(err)
	}
	r := byName(t, rs, "site")
	if r.Status != StatusUpdated || r.FromVersion != "1.27.1" || r.ToVersion != "1.27.2" || r.ToRevision != 4 {
		t.Fatalf("got %+v", r)
	}
	if got := read(t, dir, "templates/site/starter/Dockerfile"); !strings.HasPrefix(got, "FROM nginx:1.27.2-alpine@"+digestOf("nginx 1.27.2")+"\n") {
		t.Errorf("Dockerfile: %s", got)
	}
	got := read(t, dir, "templates/site/template.yaml")
	if !strings.Contains(got, `version: "1.0.0"`) || !strings.Contains(got, "revision: 4\n") {
		t.Errorf("template.yaml: the version must stay and the revision go up:\n%s", got[:80])
	}
}

func TestBumpTakesOutTheOldScan(t *testing.T) {
	dir, f, opts := setup(t)
	withScan(t, dir, 1, 0)
	f.releases["louislam/uptime-kuma"] = []map[string]any{release("2.6.0", 3*24*time.Hour, false)}
	f.digests["louislam/uptime-kuma:2.6.0-rootless"] = digestOf("kuma 2.6.0")
	opts.Only = []string{"uptime-kuma"}
	rs, _ := Run(context.Background(), opts)
	r := byName(t, rs, "uptime-kuma")
	if r.Status != StatusUpdated || !r.SecurityFix || !strings.Contains(strings.Join(r.Notes, "\n"), "taken out of listing.scan") {
		t.Fatalf("got %+v", r)
	}
	got := read(t, dir, "recipes/uptime-kuma/recipe.yaml")
	if strings.Contains(got, "scan:") || !strings.Contains(got, "docs_url: https://github.com/louislam/uptime-kuma/wiki\n\n# Where the update bot") {
		t.Errorf("recipe.yaml:\n%s", got)
	}
}
