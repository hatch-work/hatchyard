package cluster

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"helm.sh/helm/v4/pkg/action"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	"helm.sh/helm/v4/pkg/chart/v2/loader"
	"helm.sh/helm/v4/pkg/getter"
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

var _ bundles.Helm = (*Helm)(nil)

// Helm installs, upgrades and removes Helm releases with the Helm SDK.
type Helm struct {
	// cacheDir holds downloaded repo indexes. It is Hatchyard's own, so the
	// user's helm settings and caches are never read or changed.
	cacheDir string
	// newConfig builds the action configuration for one namespace.
	newConfig func(ns string) (*action.Configuration, error)
	// loadChart fetches the chart a HelmSpec names.
	loadChart func(ctx context.Context, spec bundles.HelmSpec) (*chartv2.Chart, error)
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
	if last == nil || last.Info.Status == rcommon.StatusUninstalled {
		in := action.NewInstall(cfg)
		in.ReleaseName = release
		in.Namespace = ns
		in.CreateNamespace = false
		in.Replace = last != nil
		in.WaitStrategy = kube.StatusWatcherStrategy
		in.Timeout = timeout
		_, err = in.RunWithContext(ctx, ch, vals)
	} else {
		up := action.NewUpgrade(cfg)
		up.Install = true
		up.Namespace = ns
		up.ResetValues = true
		up.WaitStrategy = kube.StatusWatcherStrategy
		up.Timeout = timeout
		_, err = up.RunWithContext(ctx, release, ch, vals)
	}
	if err != nil {
		return fmt.Errorf("Installing %s did not finish: %w", release, err)
	}
	return nil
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
	if last == nil || last.Info == nil || last.Info.Status == rcommon.StatusUninstalled {
		return "", false, nil
	}
	version := ""
	if last.Chart != nil && last.Chart.Metadata != nil {
		version = last.Chart.Metadata.Version
	}
	return version, last.Info.Status == rcommon.StatusDeployed, nil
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

// downloadChart fetches spec.Chart at spec.Version from the repository at
// spec.Repo, checks it against the digest in the repository index, and
// loads it. It never reads a chart from a local path, and never uses the
// user's helm repositories or caches.
func (h *Helm) downloadChart(ctx context.Context, spec bundles.HelmSpec) (*chartv2.Chart, error) {
	fail := func(err error) error {
		return fmt.Errorf("Could not download the %s chart from %s. Check this machine can reach the internet. %w", spec.Chart, spec.Repo, err)
	}
	if err := ctx.Err(); err != nil {
		return nil, fail(err)
	}
	u, err := url.Parse(spec.Repo)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return nil, fmt.Errorf("the chart repository %q is not an http(s) URL", spec.Repo)
	}
	getters := getter.Getters()

	r, err := repo.NewChartRepository(&repo.Entry{Name: "hatchyard-" + spec.Chart, URL: spec.Repo}, getters)
	if err != nil {
		return nil, fail(err)
	}
	r.CachePath = filepath.Join(h.cacheDir, "repository")
	indexPath, err := r.DownloadIndexFile()
	if err != nil {
		return nil, fail(err)
	}
	index, err := repo.LoadIndexFile(indexPath)
	if err != nil {
		return nil, fail(err)
	}
	cv, err := index.Get(spec.Chart, spec.Version)
	if err != nil || cv.Version != spec.Version {
		return nil, fmt.Errorf("the chart repository %s has no %s chart at version %s", spec.Repo, spec.Chart, spec.Version)
	}
	if len(cv.URLs) == 0 {
		return nil, fmt.Errorf("the chart repository %s lists the %s chart %s without a download link", spec.Repo, spec.Chart, spec.Version)
	}
	chartURL, err := repo.ResolveReferenceURL(spec.Repo, cv.URLs[0])
	if err != nil {
		return nil, fail(err)
	}
	cu, err := url.Parse(chartURL)
	if err != nil {
		return nil, fail(err)
	}
	g, err := getters.ByScheme(cu.Scheme)
	if err != nil {
		return nil, fmt.Errorf("the %s chart is served from %s, which Hatchyard cannot download from", spec.Chart, chartURL)
	}
	buf, err := g.Get(chartURL, getter.WithURL(spec.Repo), getter.WithAcceptHeader("application/gzip,application/octet-stream"))
	if err != nil {
		return nil, fail(err)
	}
	if want := strings.TrimPrefix(cv.Digest, "sha256:"); want != "" {
		sum := sha256.Sum256(buf.Bytes())
		if !strings.EqualFold(hex.EncodeToString(sum[:]), want) {
			return nil, fmt.Errorf("the %s chart %s downloaded from %s does not match the checksum in the repository index", spec.Chart, spec.Version, chartURL)
		}
	}
	ch, err := loader.LoadArchive(bytes.NewReader(buf.Bytes()))
	if err != nil {
		return nil, fmt.Errorf("the %s chart %s from %s could not be read: %v", spec.Chart, spec.Version, spec.Repo, err)
	}
	if ch.Metadata == nil || ch.Metadata.Name != spec.Chart || ch.Metadata.Version != spec.Version {
		return nil, fmt.Errorf("the chart downloaded from %s is not %s %s", chartURL, spec.Chart, spec.Version)
	}
	return ch, nil
}
