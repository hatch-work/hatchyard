package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/action"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/kube"
	rcommon "helm.sh/helm/v4/pkg/release/common"
	releasev1 "helm.sh/helm/v4/pkg/release/v1"
	repo "helm.sh/helm/v4/pkg/repo/v1"
	"helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/cli-runtime/pkg/genericclioptions"
	sigsyaml "sigs.k8s.io/yaml"

	"github.com/hatch-work/hatchyard/internal/bundles"
)

// helmDriver is where Helm keeps its release records: Secrets in the
// release's namespace, Helm's own default.
const helmDriver = "secrets"

// uninstallTimeout bounds the hooks Helm runs while uninstalling.
const uninstallTimeout = 5 * time.Minute

// Size caps for what a chart repository may send.
const (
	defaultMaxIndexBytes = 20 << 20 // index.yaml
	defaultMaxChartBytes = 50 << 20 // chart archive
)

// downloadTimeout bounds each HTTP request to a chart repository.
const downloadTimeout = 2 * time.Minute

var _ bundles.Helm = (*Helm)(nil)

// Helm applies a chart's objects server-side under a field manager named
// after the running program unless one is set. A copy of the binary under
// another name would then conflict with the fields the installed one owns
// (an upgrade fails with "conflict with \"hatchyard\""), so the name is
// fixed.
func init() { kube.ManagedFieldsManager = fieldManager }

// Helm installs, upgrades and removes Helm releases with the Helm SDK.
type Helm struct {
	// cacheDir holds downloaded, checksum-verified chart archives. It is
	// Hatchyard's own, so the user's helm settings and caches are never read
	// or changed.
	cacheDir string
	// newConfig builds the action configuration for one namespace.
	newConfig func(ns string) (*action.Configuration, error)
	// loadChart fetches the chart a HelmSpec names.
	loadChart func(ctx context.Context, spec bundles.HelmSpec) (*chartv2.Chart, error)
	// httpClient fetches from chart repositories; nil means a default
	// client with downloadTimeout.
	httpClient *http.Client
	// maxIndexBytes and maxChartBytes cap downloads; 0 means the default.
	maxIndexBytes int64
	maxChartBytes int64
}

// NewHelm returns a Helm that talks to the cluster in the kubeconfig file.
func NewHelm(kubeconfig string) (*Helm, error) {
	if kubeconfig == "" {
		return nil, errors.New("Helm needs the path of a kubeconfig file")
	}
	cache, err := helmCacheDir()
	if err != nil {
		return nil, err
	}
	h := &Helm{cacheDir: cache}
	h.newConfig = func(ns string) (*action.Configuration, error) {
		flags := genericclioptions.NewConfigFlags(true)
		flags.KubeConfig = &kubeconfig
		flags.Namespace = &ns
		cfg := action.NewConfiguration(action.ConfigurationSetLogger(slog.DiscardHandler))
		if err := cfg.Init(flags, ns, helmDriver); err != nil {
			return nil, fmt.Errorf("could not set up Helm for namespace %s: %w", ns, err)
		}
		return cfg, nil
	}
	h.loadChart = h.downloadChart
	return h, nil
}

// helmCacheDir is Hatchyard's Helm cache: <user cache dir>/hatchyard/helm.
func helmCacheDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return "", fmt.Errorf("could not find a cache folder for Helm downloads: %w", err)
	}
	return filepath.Join(base, "hatchyard", "helm"), nil
}

// UpgradeInstall installs the chart when the release does not exist (or was
// uninstalled), and upgrades it otherwise. It waits for the release's
// resources to be ready. The namespace must already exist.
func (h *Helm) UpgradeInstall(ctx context.Context, release, ns string, spec bundles.HelmSpec, values []byte, timeout time.Duration) error {
	vals := map[string]any{}
	if err := sigsyaml.Unmarshal(values, &vals); err != nil {
		return fmt.Errorf("the rendered Helm values for %s are not valid YAML: %v", release, err)
	}
	if vals == nil {
		vals = map[string]any{}
	}
	ch, err := h.loadChart(ctx, spec)
	if err != nil {
		return err
	}
	cfg, err := h.newConfig(ns)
	if err != nil {
		return err
	}

	last, err := lastRelease(cfg, release)
	if err != nil {
		return fmt.Errorf("Installing %s did not finish: %w", release, err)
	}
	// A pending record is left behind when an earlier run was interrupted
	// (Ctrl-C, a lost connection): Helm returns on a cancelled context
	// without marking the release failed. The caller (the installer) holds
	// a per-bundle lock, so no other Hatchyard operation on this release is
	// live, and the record is stale. Mark it failed so this run can go on:
	// a failed install is retried as an upgrade, as is a failed upgrade.
	if s := releaseStatus(last); s.IsPending() {
		last.Info.Status = rcommon.StatusFailed
		last.Info.Description = fmt.Sprintf("Hatchyard marked this %s as failed: it was interrupted", s)
		if err := cfg.Releases.Update(last); err != nil {
			return fmt.Errorf("Installing %s did not finish: an earlier run was interrupted and its record could not be cleared: %w", release, err)
		}
	}

	if s := releaseStatus(last); s == "" || s == rcommon.StatusUninstalled {
		in := newInstall(cfg, release, ns, last != nil, timeout)
		_, err = in.RunWithContext(ctx, ch, vals)
	} else {
		up := newUpgrade(cfg, ns, timeout)
		_, err = up.RunWithContext(ctx, release, ch, vals)
	}
	if err != nil {
		return fmt.Errorf("Installing %s did not finish: %w", release, err)
	}
	return nil
}

// A building block's chart is applied with server-side apply, forcing
// conflicts, so the apply takes ownership of every field the chart renders
// from whichever manager held it before. Without force, one field held by
// another manager stops the upgrade: a server upgraded from v0.3.29 failed
// with "conflict with \"before-first-apply\" ... checksum/config", because
// the API server files every field an object already has under
// before-first-apply when the object reaches its first apply with no
// managed fields recorded (written by a path that did not track them, or
// whose record was cleared).
//
// Forcing is safe here, and only here:
//   - Helm applies only the objects the chart renders, into the building
//     block's own namespace (the release and namespace are the catalog
//     name, which no customer app may use), and it refuses to touch an
//     existing object that does not carry this release's Helm annotations.
//     Customer objects never go through Helm.
//   - Force moves only the fields in the applied object. Fields that other
//     managers own and the chart does not render, such as the restart
//     annotation hatchyard.dev/restarted-at, keep their owner and value.
//   - The chart is the source of truth for the fields it renders: an
//     upgrade that leaves a stale value in place is the bug.
//
// Forcing needs server-side apply, so upgrades use it always rather than
// Helm's "auto" (the method of the previous revision); a release once made
// with client-side apply is moved over by Helm.
func newInstall(cfg *action.Configuration, release, ns string, replace bool, timeout time.Duration) *action.Install {
	in := action.NewInstall(cfg)
	in.ReleaseName = release
	in.Namespace = ns
	in.CreateNamespace = false
	in.Replace = replace
	in.ServerSideApply = true
	in.ForceConflicts = true
	in.WaitStrategy = kube.StatusWatcherStrategy
	in.Timeout = timeout
	return in
}

// newUpgrade is the upgrade of a building block's release; see newInstall
// for why it forces conflicts.
func newUpgrade(cfg *action.Configuration, ns string, timeout time.Duration) *action.Upgrade {
	up := action.NewUpgrade(cfg)
	up.Install = true
	up.Namespace = ns
	up.ResetValues = true
	up.ServerSideApply = "true"
	up.ForceConflicts = true
	up.WaitStrategy = kube.StatusWatcherStrategy
	up.Timeout = timeout
	return up
}

// Uninstall removes the release and its resources. A release that does not
// exist is not an error.
func (h *Helm) Uninstall(ctx context.Context, release, ns string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	cfg, err := h.newConfig(ns)
	if err != nil {
		return err
	}
	un := action.NewUninstall(cfg)
	un.IgnoreNotFound = true
	un.WaitStrategy = kube.HookOnlyStrategy
	un.Timeout = uninstallTimeout
	if _, err := un.Run(release); err != nil {
		if errors.Is(err, driver.ErrReleaseNotFound) {
			return nil
		}
		return fmt.Errorf("could not uninstall %s: %w", release, err)
	}
	return nil
}

// Status reports the chart version of the newest revision of the release
// and whether that revision is deployed. A release that does not exist, or
// was uninstalled, gives ("", false, nil).
func (h *Helm) Status(ctx context.Context, release, ns string) (string, bool, error) {
	if err := ctx.Err(); err != nil {
		return "", false, err
	}
	cfg, err := h.newConfig(ns)
	if err != nil {
		return "", false, err
	}
	last, err := lastRelease(cfg, release)
	if err != nil {
		return "", false, fmt.Errorf("could not read the Helm status of %s: %w", release, err)
	}
	s := releaseStatus(last)
	if s == "" || s == rcommon.StatusUninstalled {
		return "", false, nil
	}
	version := ""
	if last.Chart != nil && last.Chart.Metadata != nil {
		version = last.Chart.Metadata.Version
	}
	return version, s == rcommon.StatusDeployed, nil
}

// releaseStatus is the status of rel, or "" when there is no record (or
// the record has no status).
func releaseStatus(rel *releasev1.Release) rcommon.Status {
	if rel == nil || rel.Info == nil {
		return ""
	}
	return rel.Info.Status
}

// lastRelease returns the newest revision of release, or nil when Helm has
// no record of it.
func lastRelease(cfg *action.Configuration, release string) (*releasev1.Release, error) {
	ri, err := cfg.Releases.Last(release)
	if errors.Is(err, driver.ErrReleaseNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	switch r := ri.(type) {
	case *releasev1.Release:
		return r, nil
	case releasev1.Release:
		return &r, nil
	default:
		return nil, fmt.Errorf("Helm returned a release record Hatchyard cannot read (%T)", ri)
	}
}

// downloadChart fetches spec.Chart at spec.Version from the https chart
// repository at spec.Repo, checks the archive against the sha256 digest in
// the repository index, and loads it. It never reads a chart from a path
// the user gave, and never uses the user's helm repositories or caches.
// Verified archives are kept in cacheDir and reused while the index lists
// the same digest.
func (h *Helm) downloadChart(ctx context.Context, spec bundles.HelmSpec) (*chartv2.Chart, error) {
	if !isHTTPS(spec.Repo) {
		return nil, fmt.Errorf("The %s building block names a chart repository that is not an https address: %s", spec.Chart, spec.Repo)
	}
	fail := func(err error) error {
		return fmt.Errorf("Could not download the %s chart from %s. Check this machine can reach the internet. %w", spec.Chart, spec.Repo, err)
	}

	indexURL, err := repo.ResolveReferenceURL(spec.Repo, "index.yaml")
	if err != nil {
		return nil, fail(err)
	}
	raw, err := h.fetch(ctx, indexURL, h.limit(h.maxIndexBytes, defaultMaxIndexBytes), "the chart repository index at "+indexURL)
	if err != nil {
		return nil, fail(err)
	}
	var index repo.IndexFile
	if err := sigsyaml.Unmarshal(raw, &index); err != nil {
		return nil, fmt.Errorf("the chart repository index at %s could not be read: %v", indexURL, err)
	}
	var cv *repo.ChartVersion
	for _, v := range index.Entries[spec.Chart] {
		if v != nil && v.Metadata != nil && v.Version == spec.Version {
			cv = v
			break
		}
	}
	if cv == nil {
		return nil, fmt.Errorf("the chart repository %s has no %s chart at version %s", spec.Repo, spec.Chart, spec.Version)
	}
	if len(cv.URLs) == 0 {
		return nil, fmt.Errorf("the chart repository %s lists the %s chart %s without a download link", spec.Repo, spec.Chart, spec.Version)
	}
	chartURL, err := repo.ResolveReferenceURL(spec.Repo, cv.URLs[0])
	if err != nil || !isHTTPS(chartURL) {
		return nil, fmt.Errorf("The chart repository lists %s %s at an address that is not https, so it was not downloaded", spec.Chart, spec.Version)
	}
	want := strings.ToLower(strings.TrimPrefix(cv.Digest, "sha256:"))
	if want == "" {
		return nil, fmt.Errorf("The chart repository lists %s %s without a checksum, so it was not installed", spec.Chart, spec.Version)
	}

	cached := filepath.Join(h.cacheDir, "charts", chartCacheName(spec.Repo, spec.Chart, spec.Version))
	data, err := os.ReadFile(cached)
	if err != nil || sha256Hex(data) != want {
		data, err = h.fetch(ctx, chartURL, h.limit(h.maxChartBytes, defaultMaxChartBytes), fmt.Sprintf("the %s chart %s archive", spec.Chart, spec.Version))
		if err != nil {
			return nil, fail(err)
		}
		if sha256Hex(data) != want {
			return nil, fmt.Errorf("the %s chart %s downloaded from %s does not match the checksum in the repository index", spec.Chart, spec.Version, chartURL)
		}
		// The cache is only a speed-up; a failed write is not an error.
		if os.MkdirAll(filepath.Dir(cached), 0o755) == nil {
			_ = os.WriteFile(cached, data, 0o644)
		}
	}

	ch, err := loader.LoadArchive(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("the %s chart %s from %s could not be read: %v", spec.Chart, spec.Version, spec.Repo, err)
	}
	if ch.Metadata == nil || ch.Metadata.Name != spec.Chart || ch.Metadata.Version != spec.Version {
		return nil, fmt.Errorf("the chart downloaded from %s is not %s %s", chartURL, spec.Chart, spec.Version)
	}
	return ch, nil
}

// fetch GETs u and returns at most limit bytes of its body. A larger body
// is an error that names what was too large.
func (h *Helm) fetch(ctx context.Context, u string, limit int64, what string) ([]byte, error) {
	return httpsGet(ctx, h.httpClient, u, limit, what)
}

// httpsGet GETs u with a copy of base (nil means a default client with
// downloadTimeout) and returns at most limit bytes of its body. Redirects
// away from https are refused. A larger body is an error that names what
// was too large.
func httpsGet(ctx context.Context, base *http.Client, u string, limit int64, what string) ([]byte, error) {
	client := &http.Client{Timeout: downloadTimeout}
	if base != nil {
		c := *base
		client = &c
	}
	// Never follow a redirect away from https.
	client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" {
			return fmt.Errorf("%s redirected to %s, which is not https", u, req.URL.Redacted())
		}
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "hatchyard")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s answered %s", u, resp.Status)
	}
	return readCapped(resp.Body, limit, what)
}

// readCapped reads all of r, failing if it holds more than limit bytes.
func readCapped(r io.Reader, limit int64, what string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is too large (over %d bytes)", what, limit)
	}
	return data, nil
}

func (h *Helm) limit(set, def int64) int64 {
	if set > 0 {
		return set
	}
	return def
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// chartCacheName is the cache file name of a chart archive: a short hash
// of the repository URL, so two repositories with a chart of the same name
// never share an entry, then the chart name and version.
func chartCacheName(repoURL, chart, version string) string {
	sum := sha256.Sum256([]byte(repoURL))
	return fmt.Sprintf("%s-%s-%s.tgz", hex.EncodeToString(sum[:6]), unsafeName.ReplaceAllString(chart, "_"), unsafeName.ReplaceAllString(version, "_"))
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func isHTTPS(s string) bool {
	u, err := url.Parse(s)
	return err == nil && u.Scheme == "https" && u.Host != ""
}
