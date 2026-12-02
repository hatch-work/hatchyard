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

// chartRepo serves a chart repository with one gitea chart. It
// returns the repo URL. digest overrides the digest in index.yaml when set.
func chartRepo(t *testing.T, digest string) string {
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
	if digest == "" {
		sum := sha256.Sum256(data)
		digest = hex.EncodeToString(sum[:])
	}
	var index []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/charts/index.yaml":
			w.Write(index)
		case "/charts/" + filepath.Base(tgz):
			w.Write(data)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	idx := repo.NewIndexFile()
	if err := idx.MustAdd(testChart("10.6.0").Metadata, filepath.Base(tgz), srv.URL+"/charts", digest); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "index.yaml")
	if err := idx.WriteFile(out, 0o644); err != nil {
		t.Fatal(err)
	}
	if index, err = os.ReadFile(out); err != nil {
		t.Fatal(err)
	}
	return srv.URL + "/charts/"
}

func TestDownloadChart(t *testing.T) {
	hh := newHelmHarness(t)
	url := chartRepo(t, "")
	ch, err := hh.helm.downloadChart(context.Background(), bundles.HelmSpec{Repo: url, Chart: "gitea", Version: "10.6.0"})
	if err != nil {
		t.Fatalf("downloadChart: %v", err)
	}
	if ch.Metadata.Name != "gitea" || ch.Metadata.Version != "10.6.0" || len(ch.Templates) != 1 {
		t.Fatalf("chart = %+v", ch.Metadata)
	}
}

func TestDownloadChartMissingVersion(t *testing.T) {
	hh := newHelmHarness(t)
	url := chartRepo(t, "")
	_, err := hh.helm.downloadChart(context.Background(), bundles.HelmSpec{Repo: url, Chart: "gitea", Version: "9.9.9"})
	if err == nil || !strings.Contains(err.Error(), "9.9.9") {
		t.Fatalf("err = %v, want it to name the missing version", err)
	}
}

func TestDownloadChartBadDigest(t *testing.T) {
	hh := newHelmHarness(t)
	url := chartRepo(t, strings.Repeat("0", 64))
	_, err := hh.helm.downloadChart(context.Background(), bundles.HelmSpec{Repo: url, Chart: "gitea", Version: "10.6.0"})
	if err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("err = %v, want a checksum error", err)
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
