package cluster

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"helm.sh/helm/v4/pkg/action"
	"helm.sh/helm/v4/pkg/chart/common"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	chartutil "helm.sh/helm/v4/pkg/chart/v2/util"
	"helm.sh/helm/v4/pkg/kube"
	kubefake "helm.sh/helm/v4/pkg/kube/fake"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	repo "helm.sh/helm/v4/pkg/repo/v1"
	"helm.sh/helm/v4/pkg/storage"
	"helm.sh/helm/v4/pkg/storage/driver"

	"github.com/hatch-work/hatchyard/internal/bundles"
)

var giteaSpec = bundles.HelmSpec{Repo: "https://dl.gitea.com/charts/", Chart: "gitea", Version: "1.0.0"}

// testChart is a minimal chart with one ConfigMap template.
func testChart(version string) *chartv2.Chart {
	return &chartv2.Chart{
		Metadata: &chartv2.Metadata{APIVersion: chartv2.APIVersionV2, Name: "gitea", Version: version},
		Templates: []*common.File{{
			Name: "templates/cm.yaml",
			Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}\ndata:\n  greeting: {{ .Values.greeting | quote }}\n"),
		}},
		Values: map[string]any{"greeting": "hello"},
	}
}

// helmHarness is a Helm backed by the memory storage driver and a kube
// client that only prints, so no cluster is needed.
type helmHarness struct {
	helm  *Helm
	store *storage.Storage
	kube  *kubefake.FailingKubeClient
}

func newHelmHarness(t *testing.T) *helmHarness {
	t.Helper()
	mem := driver.NewMemory()
	hh := &helmHarness{
		store: storage.Init(mem),
		kube:  &kubefake.FailingKubeClient{PrintingKubeClient: kubefake.PrintingKubeClient{Out: io.Discard}},
	}
	hh.helm = &Helm{
		cacheDir: t.TempDir(),
		newConfig: func(ns string) (*action.Configuration, error) {
			mem.SetNamespace(ns)
			cfg := action.NewConfiguration(action.ConfigurationSetLogger(slog.DiscardHandler))
			cfg.Releases = hh.store
			cfg.KubeClient = hh.kube
			cfg.Capabilities = common.DefaultCapabilities
			return cfg, nil
		},
		loadChart: func(_ context.Context, spec bundles.HelmSpec) (*chartv2.Chart, error) {
			return testChart(spec.Version), nil
		},
	}
	return hh
}

func (hh *helmHarness) deployed(t *testing.T, name string) *releasev1.Release {
	t.Helper()
	ri, err := hh.store.Deployed(name)
	if err != nil {
		t.Fatalf("no deployed release %s: %v", name, err)
	}
	rel, ok := ri.(*releasev1.Release)
	if !ok {
		t.Fatalf("release is a %T", ri)
	}
	return rel
}

func TestUpgradeInstallTwice(t *testing.T) {
	hh := newHelmHarness(t)
	ctx := context.Background()
	if err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, []byte("greeting: hi\n"), time.Minute); err != nil {
		t.Fatalf("first UpgradeInstall: %v", err)
	}
	rel := hh.deployed(t, "gitea")
	if rel.Version != 1 || rel.Namespace != "gitea" {
		t.Fatalf("after install: revision %d in %q, want 1 in gitea", rel.Version, rel.Namespace)
	}
	if rel.Config["greeting"] != "hi" {
		t.Fatalf("install values = %v, want greeting: hi", rel.Config)
	}

	spec := giteaSpec
	spec.Version = "1.1.0"
	if err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", spec, []byte("greeting: hey\n"), time.Minute); err != nil {
		t.Fatalf("second UpgradeInstall: %v", err)
	}
	rel = hh.deployed(t, "gitea")
	if rel.Version != 2 {
		t.Fatalf("after upgrade: revision %d, want 2", rel.Version)
	}
	if rel.Config["greeting"] != "hey" {
		t.Fatalf("upgrade values = %v, want greeting: hey", rel.Config)
	}
	if !strings.Contains(rel.Manifest, `greeting: "hey"`) {
		t.Fatalf("upgrade manifest does not use the new values:\n%s", rel.Manifest)
	}

	version, deployed, err := hh.helm.Status(ctx, "gitea", "gitea")
	if err != nil || !deployed || version != "1.1.0" {
		t.Fatalf("Status = (%q, %v, %v), want (1.1.0, true, nil)", version, deployed, err)
	}

	waits := hh.kube.RecordedWaitStrategies
	if len(waits) == 0 || waits[0] != kube.StatusWatcherStrategy {
		t.Fatalf("wait strategies = %v, want the status watcher (Wait=true)", waits)
	}
}

func TestUpgradeInstallBadValues(t *testing.T) {
	hh := newHelmHarness(t)
	err := hh.helm.UpgradeInstall(context.Background(), "gitea", "gitea", giteaSpec, []byte("greeting: [unclosed\n"), time.Minute)
	if err == nil || !strings.Contains(err.Error(), "values") {
		t.Fatalf("err = %v, want an error about the values", err)
	}
}

func TestUpgradeInstallFailurePlain(t *testing.T) {
	hh := newHelmHarness(t)
	hh.kube.WaitError = errors.New("the server is on fire")
	err := hh.helm.UpgradeInstall(context.Background(), "gitea", "gitea", giteaSpec, nil, time.Minute)
	if err == nil || !strings.HasPrefix(err.Error(), "Installing gitea did not finish: ") || !strings.Contains(err.Error(), "the server is on fire") {
		t.Fatalf("err = %v, want Installing gitea did not finish: ...the server is on fire", err)
	}
}

func TestUpgradeFailurePlain(t *testing.T) {
	hh := newHelmHarness(t)
	ctx := context.Background()
	if err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, nil, time.Minute); err != nil {
		t.Fatalf("install: %v", err)
	}
	hh.kube.WaitError = errors.New("conflict on the server")
	err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, nil, time.Minute)
	if err == nil || !strings.HasPrefix(err.Error(), "Installing gitea did not finish: ") || !strings.Contains(err.Error(), "conflict on the server") {
		t.Fatalf("err = %v, want Installing gitea did not finish: ...conflict on the server", err)
	}
}

func TestUninstallAbsent(t *testing.T) {
	hh := newHelmHarness(t)
	if err := hh.helm.Uninstall(context.Background(), "gitea", "gitea"); err != nil {
		t.Fatalf("Uninstall of an absent release: %v", err)
	}
}

func TestUninstallInstalled(t *testing.T) {
	hh := newHelmHarness(t)
	ctx := context.Background()
	if err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, nil, time.Minute); err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := hh.helm.Uninstall(ctx, "gitea", "gitea"); err != nil {
		t.Fatalf("Uninstall: %v", err)
	}
	version, deployed, err := hh.helm.Status(ctx, "gitea", "gitea")
	if err != nil || deployed || version != "" {
		t.Fatalf("Status after uninstall = (%q, %v, %v), want (\"\", false, nil)", version, deployed, err)
	}
	// Installing again after an uninstall starts over at revision 1.
	if err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, nil, time.Minute); err != nil {
		t.Fatalf("install after uninstall: %v", err)
	}
	if rel := hh.deployed(t, "gitea"); rel.Version != 1 {
		t.Fatalf("revision after reinstall = %d, want 1", rel.Version)
	}
}

func TestStatusAbsent(t *testing.T) {
	hh := newHelmHarness(t)
	version, deployed, err := hh.helm.Status(context.Background(), "gitea", "gitea")
	if err != nil || deployed || version != "" {
		t.Fatalf("Status = (%q, %v, %v), want (\"\", false, nil)", version, deployed, err)
	}
}

func TestStatusFailedRelease(t *testing.T) {
	hh := newHelmHarness(t)
	hh.kube.WaitError = errors.New("boom")
	ctx := context.Background()
	_ = hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, nil, time.Minute)
	version, deployed, err := hh.helm.Status(ctx, "gitea", "gitea")
	if err != nil || deployed || version != "1.0.0" {
		t.Fatalf("Status of a failed release = (%q, %v, %v), want (1.0.0, false, nil)", version, deployed, err)
	}
	// A failed first install can be retried; the retry is an upgrade.
	hh.kube.WaitError = nil
	if err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, nil, time.Minute); err != nil {
		t.Fatalf("retry after a failed install: %v", err)
	}
	if _, deployed, _ := hh.helm.Status(ctx, "gitea", "gitea"); !deployed {
		t.Fatal("retry did not deploy the release")
	}
	if rel, _ := hh.store.Last("gitea"); rel.(*releasev1.Release).Info.Status != rcommon.StatusDeployed {
		t.Fatalf("last release status = %v", rel.(*releasev1.Release).Info.Status)
	}
}

func TestChartFetchErrorPlain(t *testing.T) {
	hh := newHelmHarness(t)
	hh.helm.loadChart = hh.helm.downloadChart
	spec := bundles.HelmSpec{Repo: "https://127.0.0.1:1/charts/", Chart: "gitea", Version: "10.6.0"}
	err := hh.helm.UpgradeInstall(context.Background(), "gitea", "gitea", spec, nil, time.Minute)
	want := "Could not download the gitea chart from https://127.0.0.1:1/charts/. Check this machine can reach the internet."
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("err = %v\nwant it to start with %q", err, want)
	}
	if errors.Unwrap(err) == nil {
		t.Fatal("the download error does not wrap its cause")
	}
}

// repoOpts shapes the chart repository chartRepo serves.
type repoOpts struct {
	digest   string // digest in index.yaml; "" means the real one
	noDigest bool   // leave the digest out of index.yaml
	chartURL string // absolute chart URL in index.yaml; "" means the served tgz
	padIndex int    // bytes of padding added to index.yaml
}

// testRepo is a chart repository with one gitea chart, served over HTTPS.
type testRepo struct {
	url    string
	client *http.Client
	// tgzHits counts downloads of the chart archive.
	tgzHits int
	// tgzGone makes the chart archive 404.
	tgzGone bool
}

func chartRepo(t *testing.T, o repoOpts) *testRepo {
	t.Helper()
	dir := t.TempDir()
	tgz, err := chartutil.Save(testChart("10.6.0"), dir)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(tgz)
	if err != nil {
		t.Fatal(err)
	}
	digest := o.digest
	if digest == "" && !o.noDigest {
		sum := sha256.Sum256(data)
		digest = hex.EncodeToString(sum[:])
	}
	tr := &testRepo{}
	var index []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/charts/index.yaml":
			w.Write(index)
		case "/charts/" + filepath.Base(tgz):
			tr.tgzHits++
			if tr.tgzGone {
				http.NotFound(w, r)
				return
			}
			w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	tr.url, tr.client = srv.URL+"/charts/", srv.Client()
	idx := repo.NewIndexFile()
	if err := idx.MustAdd(testChart("10.6.0").Metadata, filepath.Base(tgz), srv.URL+"/charts", digest); err != nil {
		t.Fatal(err)
	}
	if o.chartURL != "" {
		idx.Entries["gitea"][0].URLs = []string{o.chartURL}
	}
	out := filepath.Join(dir, "index.yaml")
	if err := idx.WriteFile(out, 0o644); err != nil {
		t.Fatal(err)
	}
	if index, err = os.ReadFile(out); err != nil {
		t.Fatal(err)
	}
	if o.padIndex > 0 {
		index = append(index, []byte("\n#"+strings.Repeat("x", o.padIndex)+"\n")...)
	}
	return tr
}

// download runs the real chart download against tr.
func download(hh *helmHarness, tr *testRepo, version string) (*chartv2.Chart, error) {
	hh.helm.httpClient = tr.client
	return hh.helm.downloadChart(context.Background(), bundles.HelmSpec{Repo: tr.url, Chart: "gitea", Version: version})
}

func TestDownloadChart(t *testing.T) {
	hh := newHelmHarness(t)
	ch, err := download(hh, chartRepo(t, repoOpts{}), "10.6.0")
	if err != nil {
		t.Fatalf("downloadChart: %v", err)
	}
	if ch.Metadata.Name != "gitea" || ch.Metadata.Version != "10.6.0" || len(ch.Templates) != 1 {
		t.Fatalf("chart = %+v", ch.Metadata)
	}
}

func TestDownloadChartMissingVersion(t *testing.T) {
	hh := newHelmHarness(t)
	_, err := download(hh, chartRepo(t, repoOpts{}), "9.9.9")
	if err == nil || !strings.Contains(err.Error(), "9.9.9") {
		t.Fatalf("err = %v, want it to name the missing version", err)
	}
}

func TestDownloadChartBadDigest(t *testing.T) {
	hh := newHelmHarness(t)
	_, err := download(hh, chartRepo(t, repoOpts{digest: strings.Repeat("0", 64)}), "10.6.0")
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("err = %v, want a checksum error", err)
	}
}

func TestDownloadChartNoDigest(t *testing.T) {
	hh := newHelmHarness(t)
	_, err := download(hh, chartRepo(t, repoOpts{noDigest: true}), "10.6.0")
	want := "The chart repository lists gitea 10.6.0 without a checksum, so it was not installed"
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestDownloadChartRepoNotHTTPS(t *testing.T) {
	hh := newHelmHarness(t)
	for _, r := range []string{"http://dl.gitea.com/charts/", "oci://registry.example/charts", "dl.gitea.com/charts"} {
		_, err := hh.helm.downloadChart(context.Background(), bundles.HelmSpec{Repo: r, Chart: "gitea", Version: "10.6.0"})
		want := "The gitea building block names a chart repository that is not an https address: " + r
		if err == nil || err.Error() != want {
			t.Fatalf("repo %s: err = %v, want %q", r, err, want)
		}
	}
}

func TestDownloadChartURLNotHTTPS(t *testing.T) {
	for _, u := range []string{"http://127.0.0.1:1/charts/gitea-10.6.0.tgz", "oci://registry.example/charts/gitea"} {
		hh := newHelmHarness(t)
		_, err := download(hh, chartRepo(t, repoOpts{chartURL: u}), "10.6.0")
		want := "The chart repository lists gitea 10.6.0 at an address that is not https, so it was not downloaded"
		if err == nil || err.Error() != want {
			t.Fatalf("chart url %s: err = %v, want %q", u, err, want)
		}
	}
}

func TestDownloadIndexTooLarge(t *testing.T) {
	hh := newHelmHarness(t)
	tr := chartRepo(t, repoOpts{padIndex: 4096})
	hh.helm.maxIndexBytes = 2048
	_, err := download(hh, tr, "10.6.0")
	if err == nil || !strings.Contains(err.Error(), "index") || !strings.Contains(err.Error(), "too large") {
		t.Fatalf("err = %v, want an index too large error", err)
	}
}

func TestDownloadChartTooLarge(t *testing.T) {
	hh := newHelmHarness(t)
	tr := chartRepo(t, repoOpts{})
	hh.helm.maxChartBytes = 64
	_, err := download(hh, tr, "10.6.0")
	if err == nil || !strings.Contains(err.Error(), "chart") || !strings.Contains(err.Error(), "too large") || strings.Contains(err.Error(), "index") {
		t.Fatalf("err = %v, want a chart archive too large error", err)
	}
}

func TestReadCapped(t *testing.T) {
	if b, err := readCapped(strings.NewReader("12345"), 5, "thing"); err != nil || string(b) != "12345" {
		t.Fatalf("at the cap: %q, %v", b, err)
	}
	if _, err := readCapped(strings.NewReader("123456"), 5, "thing"); err == nil || !strings.Contains(err.Error(), "thing") {
		t.Fatalf("one byte over: err = %v, want it to name the thing", err)
	}
}

func TestDownloadChartUsesCache(t *testing.T) {
	hh := newHelmHarness(t)
	tr := chartRepo(t, repoOpts{})
	if _, err := download(hh, tr, "10.6.0"); err != nil {
		t.Fatal(err)
	}
	tr.tgzGone = true
	if _, err := download(hh, tr, "10.6.0"); err != nil {
		t.Fatalf("second download did not use the cache: %v", err)
	}
	if tr.tgzHits != 1 {
		t.Fatalf("archive fetched %d times, want 1", tr.tgzHits)
	}
}

func TestChartCacheName(t *testing.T) {
	a := chartCacheName("https://a.example/charts/", "gitea", "1.0.0")
	b := chartCacheName("https://b.example/charts/", "gitea", "1.0.0")
	if a == b {
		t.Fatalf("two repos share the cache name %s", a)
	}
	if !strings.Contains(a, "gitea") || !strings.Contains(a, "1.0.0") || strings.ContainsAny(a, "/:\\") {
		t.Fatalf("cache name %q should name the chart and version and be a plain file name", a)
	}
}

func TestHelmCacheDir(t *testing.T) {
	dir, err := helmCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if filepath.Base(dir) != "helm" || filepath.Base(filepath.Dir(dir)) != "hatchyard" {
		t.Fatalf("cache dir = %s, want .../hatchyard/helm", dir)
	}
}

// seed stores a release record directly, as an interrupted helm run leaves it.
func (hh *helmHarness) seed(t *testing.T, version int, status rcommon.Status) {
	t.Helper()
	rel := &releasev1.Release{
		Name: "gitea", Namespace: "gitea", Version: version,
		Info:  &releasev1.Info{Status: status},
		Chart: testChart("1.0.0"),
	}
	if err := hh.store.Create(rel); err != nil {
		t.Fatal(err)
	}
}

func TestUpgradeInstallRecoversPendingInstall(t *testing.T) {
	hh := newHelmHarness(t)
	hh.seed(t, 1, rcommon.StatusPendingInstall)
	if err := hh.helm.UpgradeInstall(context.Background(), "gitea", "gitea", giteaSpec, nil, time.Minute); err != nil {
		t.Fatalf("UpgradeInstall after an interrupted install: %v", err)
	}
	if rel := hh.deployed(t, "gitea"); rel.Version != 2 {
		t.Fatalf("deployed revision = %d, want 2", rel.Version)
	}
	old, _ := hh.store.Get("gitea", 1)
	if s := old.(*releasev1.Release).Info.Status; s.IsPending() {
		t.Fatalf("revision 1 is still %s", s)
	}
}

func TestUpgradeInstallRecoversPendingUpgrade(t *testing.T) {
	for _, s := range []rcommon.Status{rcommon.StatusPendingUpgrade, rcommon.StatusPendingRollback} {
		hh := newHelmHarness(t)
		ctx := context.Background()
		if err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, nil, time.Minute); err != nil {
			t.Fatal(err)
		}
		hh.seed(t, 2, s)
		if err := hh.helm.UpgradeInstall(ctx, "gitea", "gitea", giteaSpec, nil, time.Minute); err != nil {
			t.Fatalf("UpgradeInstall after an interrupted %s: %v", s, err)
		}
		if rel := hh.deployed(t, "gitea"); rel.Version != 3 {
			t.Fatalf("%s: deployed revision = %d, want 3", s, rel.Version)
		}
	}
}

// Helm's field manager is "hatchyard" whatever the binary is called, so a
// renamed copy can upgrade what the installed one applied.
func TestHelmFieldManagerIsFixed(t *testing.T) {
	if kube.ManagedFieldsManager != "hatchyard" {
		t.Errorf("kube.ManagedFieldsManager = %q, want hatchyard", kube.ManagedFieldsManager)
	}
}
