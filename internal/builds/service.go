// Package builds is the gateway's build queue: a push to a repository of
// the stack's Gitea, or a builds.start call, queues a build; a worker runs
// it as short-lived Kubernetes Jobs in namespace hatchyard-build (the
// hardened clone, kaniko and trivy pods of internal/engine/build), pushes
// the image to the stack's registry and scans it. The image goes live
// only when the commit's change does: the gateway's release calls
// ReleaseImage, which pins the repository's ArgoCD application to the
// commit and the image's digest. Nothing runs between builds. The queue
// lives in the gateway's store, so a restart picks up what was running.
package builds

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"k8s.io/client-go/kubernetes"

	"github.com/hatch-work/hatchyard/internal/engine/build"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/templates"
)

// Gateway is what the queue uses of the gateway, in-process.
type Gateway interface {
	BundleSecret(ctx context.Context, bundle, name string) ([]byte, error)
	PutBundleSecret(ctx context.Context, bundle, name string, value []byte) error
	MintRegistryToken(ctx context.Context, repository string, actions []string, ttl time.Duration) (string, error)
	HasBundle(name string) bool
	Record(ctx context.Context, c gateway.Call) error
	// RecordScan stores a scan result where scans.latest and the console
	// read it (Gateway.RecordScan).
	RecordScan(ctx context.Context, sc gateway.Scan) (gateway.Scan, error)
	// OpenCodeChange opens the change that puts a pushed commit live, or
	// finds the one already open for it (Gateway.OpenCodeChange).
	OpenCodeChange(ctx context.Context, p gateway.CodePush) (model.Change, error)
	// BuildEnded gives the change of repo at commit what its builds made,
	// once they all ended (Gateway.BuildEnded).
	BuildEnded(ctx context.Context, repo, commit string) error
	// BuildSettings are the app settings a build of repo's component is
	// offered as build args; secrets by name only
	// (Gateway.BuildSettings).
	BuildSettings(ctx context.Context, repo, component string) ([]gateway.BuildSetting, error)
}

const (
	// MaxConcurrency is the most builds at once: the build namespace's
	// quota holds about two.
	MaxConcurrency = 2
	// defaultScanTimeout bounds the image scan, as the engine's does.
	defaultScanTimeout = 15 * time.Minute
	// jobGrace is how much longer than a Job's own deadline the worker
	// follows it, for the pod to be scheduled and its result read.
	jobGrace = 2 * time.Minute
	// maxAttempts is how many Jobs one phase may start, counting restarts
	// of the gateway in between.
	maxAttempts = 3
	// keepBuilds is how many ended builds the store keeps.
	keepBuilds = 1000
	// bundleName is the gateway's own building block for these tools and
	// secrets.
	bundleName = "builds"
	// statusContext is the commit status a build sets in Gitea, the same
	// as the Jenkins pipeline's, so branch protection and the console's
	// template installs work with either.
	statusContext = "hatchyard/build"
	// cloneUser is the Gitea user of the read-only token the clone uses.
	cloneUser = "hatchyard-deploy"
)

// Config tunes a Service. Zero values are the defaults.
type Config struct {
	// Domain is the stack's domain; the queue runs in domain mode only.
	Domain string
	// BlockOn is the install policy's scans.block_on.
	BlockOn string
	// Concurrency is how many builds run at once: 1 or 2, default 2.
	Concurrency int
	// GiteaURL and ArgoURL are the APIs; default https://gitea.<domain>
	// and https://argocd.<domain>.
	GiteaURL, ArgoURL string
	// JenkinsURL is the jenkins building block, where it builds pushes;
	// default https://jenkins.<domain>.
	JenkinsURL string
	// HookURL is where Gitea delivers pushes, without /<org>/<repo>;
	// default the gateway's Service inside the cluster.
	HookURL string
	// HTTP is the client for Gitea and ArgoCD; nil never follows redirects.
	HTTP *http.Client
	// Poll is how often a running Job is checked (default 3 s), LogEvery
	// how often its log is stored (default 10 s), HookEvery how often new
	// repositories get their webhook (default 30 s), Idle how often an
	// empty queue is looked at again (default 5 s).
	Poll, LogEvery, HookEvery, Idle time.Duration
	// BuildTimeout and ScanTimeout bound the two Jobs; defaults 20 and 15
	// minutes.
	BuildTimeout, ScanTimeout time.Duration
	// HandoverWait is how long the hand-over to ArgoCD tries again while
	// ArgoCD cannot reach the application's repository; default 3 minutes.
	HandoverWait time.Duration
	// CheckRegistry refuses a build when the registry is not ready; nil
	// reads its StatefulSet.
	CheckRegistry func(ctx context.Context) error
	// OnEnd, when set, is told how each build ended, and whether a failure
	// was the platform's rather than the code's (the gateway's health
	// check, Gateway.NoteBuildEnd).
	OnEnd func(b model.Build, platform bool)
	// Logger gets one line per build event; nil is slog.Default.
	Logger *slog.Logger
	// InstallID is the gateway's install id, for the lines about a
	// failure.
	InstallID string
}

// Service is the build queue.
type Service struct {
	// summaries sets one summary status of a repository at a time
	// (runner.summary): read and posted under the one lock, so a later
	// end's summary is never overtaken by an earlier one's. Other
	// repositories' are not held up.
	summaries repoLocks
	cfg       Config
	gw        Gateway
	st        *store.Store
	kube      kubernetes.Interface
	gitea     gitea
	argo      argo
	log       *slog.Logger
	wake      chan struct{}

	hookMu sync.Mutex
	hooked map[string]time.Time // repositories known to have the webhook
	kick   chan struct{}        // asks the hook keeper to look now
}

// New makes the queue. It refuses a server without a domain: the queue
// needs the stack's Gitea and ArgoCD by name.
func New(gw Gateway, st *store.Store, kube kubernetes.Interface, cfg Config) (*Service, error) {
	if cfg.Domain == "" {
		return nil, errors.New("the build queue needs the stack's domain")
	}
	if gw == nil || st == nil || kube == nil {
		return nil, errors.New("the build queue needs the gateway, its store and the cluster")
	}
	if cfg.Concurrency <= 0 {
		cfg.Concurrency = MaxConcurrency
	}
	if cfg.Concurrency > MaxConcurrency {
		return nil, fmt.Errorf("at most %d builds can run at once: the build namespace's quota holds no more", MaxConcurrency)
	}
	if cfg.GiteaURL == "" {
		cfg.GiteaURL = "https://gitea." + cfg.Domain
	}
	if cfg.ArgoURL == "" {
		cfg.ArgoURL = "https://argocd." + cfg.Domain
	}
	if cfg.JenkinsURL == "" {
		cfg.JenkinsURL = "https://jenkins." + cfg.Domain
	}
	cfg.JenkinsURL = strings.TrimRight(cfg.JenkinsURL, "/")
	if cfg.HookURL == "" {
		cfg.HookURL = "http://hatchyard.hatchyard.svc.cluster.local/hooks/builds"
	}
	cfg.HookURL = strings.TrimRight(cfg.HookURL, "/")
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&cfg.Poll, 3*time.Second)
	def(&cfg.LogEvery, 10*time.Second)
	def(&cfg.HookEvery, 30*time.Second)
	def(&cfg.Idle, 5*time.Second)
	def(&cfg.BuildTimeout, build.DefaultTimeout)
	def(&cfg.ScanTimeout, defaultScanTimeout)
	def(&cfg.HandoverWait, 3*time.Minute)
	if cfg.BlockOn == "" {
		cfg.BlockOn = "none"
	}
	s := &Service{cfg: cfg, gw: gw, st: st, kube: kube,
		gitea: gitea{base: cfg.GiteaURL, http: cfg.HTTP}, argo: argo{base: cfg.ArgoURL, http: cfg.HTTP},
		log: cfg.Logger, wake: make(chan struct{}, 1), hooked: map[string]time.Time{}, kick: make(chan struct{}, 1)}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.cfg.CheckRegistry == nil {
		s.cfg.CheckRegistry = s.registryReady
	}
	return s, nil
}

// Wake tells the workers a build was queued.
func (s *Service) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run works the queue until ctx ends: first the builds that were running
// when the gateway stopped, then queued builds, at most Concurrency at
// once. It also keeps the repositories' webhooks. When ctx ends, running
// builds are left as they are: their Jobs keep going, and the next Run
// picks them up.
func (s *Service) Run(ctx context.Context) {
	sem := make(chan struct{}, s.cfg.Concurrency)
	var wg sync.WaitGroup
	defer wg.Wait()
	start := func(b model.Build) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			s.run(ctx, b) // recovers a panic of its own
		}()
	}
	resumed, err := s.st.BuildsInState(model.BuildRunning)
	if err != nil {
		s.log.Error("build queue: could not read the running builds", "kind", "build", "install", s.cfg.InstallID, "err", err.Error())
	}
	for _, b := range resumed {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		s.log.Info("build queue: picking up a build that was running", "build", b.ID)
		start(b)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		obs.KeepRunning(ctx, "build queue: the webhook keeper", s.keepHooks)
	}()
	lastPrune := time.Time{}
	for {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			return
		}
		if time.Since(lastPrune) > time.Hour {
			lastPrune = time.Now()
			if _, err := s.st.PruneBuilds(keepBuilds); err != nil {
				s.log.Warn("build queue: could not prune old builds", "err", err.Error())
			}
		}
		b, ok, err := s.st.ClaimBuild()
		if err != nil {
			s.log.Error("build queue: could not take a build", "kind", "build", "install", s.cfg.InstallID, "err", err.Error())
		}
		if !ok {
			<-sem
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			case <-time.After(s.cfg.Idle):
			}
			continue
		}
		start(b)
	}
}

// registryReady refuses a build when the registry's StatefulSet is not
// ready. The node's mirror is checked by the installer (hatchyard add
// registry), which the gateway cannot read.
func (s *Service) registryReady(ctx context.Context) error {
	sts, err := s.kube.AppsV1().StatefulSets("registry").Get(ctx, "registry", metaGet)
	if err != nil {
		return fmt.Errorf("%w (it is not installed or cannot be read)", build.ErrNoRegistry)
	}
	if sts.Status.ReadyReplicas < 1 {
		return fmt.Errorf("%w (it is installed but not ready)", build.ErrNoRegistry)
	}
	return nil
}

// secret reads a building block's secret as text.
func (s *Service) secret(ctx context.Context, bundle, name string) (string, error) {
	v, err := s.gw.BundleSecret(ctx, bundle, name)
	if err != nil || len(v) == 0 {
		return "", fmt.Errorf("the %s building block's %s is not stored in the gateway; install %s first", bundle, name, bundle)
	}
	return string(v), nil
}

// watched refuses repo (org/name) unless it is in one of the organisations
// the queue builds (templates.BuildOwners): a member's personal
// repository never builds.
func watched(repo string) error { return templates.CheckBuildRepo(repo) }

// repoLocks is a lock per repository, dropped when no one holds or waits
// for it.
type repoLocks struct {
	mu    sync.Mutex
	locks map[string]*repoLock
}

type repoLock struct {
	mu    sync.Mutex
	users int
}

// lock takes repo's lock and answers its unlock.
func (l *repoLocks) lock(repo string) (unlock func()) {
	l.mu.Lock()
	if l.locks == nil {
		l.locks = map[string]*repoLock{}
	}
	k := l.locks[repo]
	if k == nil {
		k = &repoLock{}
		l.locks[repo] = k
	}
	k.users++
	l.mu.Unlock()
	k.mu.Lock()
	return func() {
		k.mu.Unlock()
		l.mu.Lock()
		if k.users--; k.users == 0 {
			delete(l.locks, repo)
		}
		l.mu.Unlock()
	}
}
