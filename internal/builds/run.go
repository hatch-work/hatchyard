package builds

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine/build"
	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
	"github.com/hatch-work/hatchyard/internal/obs"
	"github.com/hatch-work/hatchyard/internal/templates"
)

var metaGet = metav1.GetOptions{}

// maxMessage caps a build's stored message; clip keeps its start and end.
const maxMessage = 1500

var (
	commitRe = regexp.MustCompile(`^[0-9a-f]{40}$`)
	repoRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}/[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)
	refRe    = regexp.MustCompile(`^refs/[A-Za-z0-9_./-]{1,200}$`)
	// jwtRe is the shape of a registry token: a build that resumes after a
	// restart no longer knows the tokens the first run minted.
	jwtRe = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}`)
)

// platformNames are the stack's own names and namespaces: never a deploy
// target (pipeline.py's PLATFORM and PLATFORM_PREFIX).
var (
	platformNames = []string{"gitea", "argocd", "argo-rollouts", "rollouts", "jenkins", "registry", "traefik", "cert-manager",
		"default", "hatchyard", "vault", "monitoring", "uptime-kuma"}
	platformPrefixes = []string{"kube-", "hatchyard", "argocd", "argo-", "gitea", "jenkins", "traefik", "cert-manager"}
	nsRe             = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
)

func isPlatform(name string) bool {
	for _, n := range platformNames {
		if name == n {
			return true
		}
	}
	for _, p := range platformPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// stop ends a build early: state and a message in plain words, and the
// commit status to set (state "" sets none).
type stop struct {
	state, message, status string
	// platform says the build failed for a reason of the platform, not
	// of the code it builds: a Job that could not be started, a timeout,
	// an eviction, a hand-over to ArgoCD that gave up. A commit status of
	// "error" says the same.
	platform bool
}

func (e *stop) Error() string { return e.message }

func failed(format string, args ...any) *stop {
	return &stop{state: model.BuildFailed, message: fmt.Sprintf(format, args...), status: "failure"}
}

// errGone is a gateway that is stopping: the build is left running for the
// next start to pick up.
var errGone = errors.New("the gateway is stopping")

// run takes one build from where it is to its end. Its lines carry the
// request ID of the request that queued it. A panic in it ends the build
// as failed, with the stack in the log.
func (s *Service) run(ctx context.Context, b model.Build) {
	ctx = obs.WithRequestID(ctx, b.RequestID)
	r := &runner{s: s, b: b}
	var err error
	if obs.Safely(ctx, "build "+strconv.FormatInt(b.ID, 10), func() { err = r.do(ctx) }) {
		err = errors.New("the build stopped unexpectedly; the gateway's log has the details. Start it again with builds.start")
	}
	if errors.Is(err, errGone) || ctx.Err() != nil {
		return
	}
	end := &stop{state: model.BuildSucceeded, message: r.done, status: "success"}
	var st *stop
	switch {
	case errors.As(err, &st):
		end = st
	case err != nil:
		// Not a stop of the build's own: the cluster, the store or a
		// token failed it.
		end = failed("%s", err.Error())
		end.platform = true
	}
	bg := context.WithoutCancel(ctx)
	if r.job != "" {
		r.deleteJob(bg, r.job)
	}
	// The commit status is set before the build shows as ended, so whoever
	// waits on the build finds Gitea already up to date.
	cur, gerr := s.st.GetBuild(b.ID)
	if gerr != nil {
		s.log.ErrorContext(ctx, "build queue: could not read a build to end it", "build", b.ID, "repo", b.Repo, "install", s.cfg.InstallID, "err", gerr.Error())
		return
	}
	if cur.State != model.BuildRunning {
		return
	}
	r.b.State = end.state
	end.message = clip(end.message, maxMessage)
	if end.status != "" && (b.Planned || r.planned) {
		r.status(bg, end.status, end.message)
	}
	if end.state == model.BuildFailed {
		r.logFailure(ctx, end)
	}
	ended, ferr := s.st.FinishBuild(b.ID, end.state, end.message)
	if ferr != nil {
		s.log.ErrorContext(ctx, "build queue: could not record how a build ended", "build", b.ID, "repo", b.Repo, "state", end.state, "install", s.cfg.InstallID, "err", ferr.Error())
	}
	// Two components may end at once, each seeing the other still open:
	// the summary is set again from what is stored now, one at a time, so
	// the last one set is never older than the last end. It is set before
	// the change queue hears of the end, as the commit's statuses are.
	if r.b.Component != "" && (b.Planned || r.planned) {
		if tok, err := s.secret(bg, "gitea", "ci-token"); err == nil {
			unlock := s.summaries.lock(strings.ToLower(b.Repo))
			err := r.summary(bg, tok)
			unlock()
			if err != nil {
				s.log.WarnContext(ctx, "build queue: could not set the commit's summary status", "build", b.ID, "repo", b.Repo, "err", err.Error())
			}
		}
	}
	if ferr == nil && ended {
		s.log.InfoContext(ctx, "build queue: build ended", "build", b.ID, "repo", b.Repo, "state", end.state)
		// The change of this commit gets its candidates once every
		// component's build has ended, or fails with the first that failed.
		if err := s.gw.BuildEnded(bg, b.Repo, b.Commit); err != nil {
			s.log.WarnContext(ctx, "build queue: could not tell the change queue a build ended", "build", b.ID, "repo", b.Repo, "err", err.Error())
		}
		if s.cfg.OnEnd != nil {
			last := r.b
			last.Message = end.message
			s.cfg.OnEnd(last, end.state == model.BuildFailed && (end.platform || end.status == "error"))
		}
	}
}

// logFailure writes one Error line for a failed build: what it was
// (kind build, scan or handover, by the phase it failed in), the build,
// its repository, commit, ArgoCD application and the message.
func (r *runner) logFailure(ctx context.Context, end *stop) {
	kind := "build"
	switch r.phase {
	case model.PhaseScan:
		kind = "scan"
	case model.PhaseDeploy:
		kind = "handover"
	}
	r.s.log.ErrorContext(ctx, "build queue: a build failed", "kind", kind, "build", r.b.ID, "repo", r.b.Repo, "commit", r.b.Commit,
		"component", r.b.Component, "argocd_app", r.b.App, "phase", r.phase, "platform", end.platform || end.status == "error",
		"install", r.s.cfg.InstallID, "err", end.message)
}

// deleteJob deletes a phase's Job; a failure only leaves it for the
// cluster's TTL, so it is a warning.
func (r *runner) deleteJob(ctx context.Context, name string) {
	if err := build.DeleteJob(ctx, r.s.kube, name); err != nil {
		r.s.log.WarnContext(ctx, "build queue: could not delete a build's Job; the cluster deletes it later", "build", r.b.ID, "job", name, "err", err.Error())
	}
}

type runner struct {
	s *Service
	b model.Build
	// job is the current phase's Job, deleted when the build ends.
	job string
	// prefix is the log of the phases that have ended.
	prefix string
	// secrets are taken out of everything stored.
	secrets []string
	// done is the success message.
	done    string
	planned bool
	// phase is the phase this run is in, for the failure's log line.
	phase string
	// jobLog is the log of the last Job that ended, scrubbed.
	jobLog string
}

func (r *runner) do(ctx context.Context) error {
	// Checked again here, whatever queued the build.
	if err := watched(r.b.Repo); err != nil {
		return failed("%s", err.Error())
	}
	if !r.b.Planned {
		if err := r.plan(ctx); err != nil {
			return err
		}
		r.planned = true
	}
	if r.b.Image == "" || r.b.App == "" {
		return failed("this build has no image or application; start it again")
	}
	// A cancel is honoured between phases, and inside a Job's phase.
	if st := r.cancelled(); st != nil {
		return st
	}
	if r.b.Phase == "" || r.b.Phase == model.PhasePlan || r.b.Phase == model.PhaseBuild {
		if err := r.buildPhase(ctx); err != nil {
			return err
		}
	} else if old, err := r.s.st.BuildLog(r.b.ID); err == nil {
		r.prefix = old
	}
	if r.b.Phase != model.PhaseDeploy {
		if st := r.cancelled(); st != nil {
			return st
		}
		if err := r.scanPhase(ctx); err != nil {
			return err
		}
	}
	// A build ends here: built and scanned. Its image goes live only when
	// its change does (the gateway's release, ReleaseImage), never from the
	// build itself.
	r.done = BuiltMessage
	return nil
}

// BuiltMessage is a successful build's message.
const BuiltMessage = "built and scanned: it goes live when its change does (changes.list)"

// cancelled reads the build again and returns the end of a cancelled
// build, or nil when no cancel was asked for.
func (r *runner) cancelled() *stop {
	b, err := r.s.st.GetBuild(r.b.ID)
	if err != nil || !b.CancelRequested {
		return nil
	}
	msg := b.Message
	if !strings.HasPrefix(msg, "the build was cancelled") {
		msg = "the build was cancelled"
	}
	return &stop{state: model.BuildCancelled, message: msg, status: "error"}
}

// note stores what the build is doing. A failure to store it only leaves
// an older message, so it is a warning.
func (r *runner) note(msg string) {
	if err := r.s.st.SetBuildMessage(r.b.ID, msg); err != nil {
		r.s.log.Warn("build queue: could not store a build's message", "build", r.b.ID, "err", err.Error())
	}
}

func (r *runner) scrub(text string) string {
	text = build.Scrub(text, []string{cloneUser}, r.secrets...)
	return jwtRe.ReplaceAllString(text, "[secret]")
}

func (r *runner) storeLog(text string) {
	if err := r.s.st.SetBuildLog(r.b.ID, r.scrub(r.prefix+text)); err != nil {
		r.s.log.Warn("build queue: could not store a build's log", "build", r.b.ID, "err", err.Error())
	}
}

// status sets the commit status of this build in Gitea (and, for a
// component, the summary of every component of the commit). A failure to
// set it goes into the log only.
func (r *runner) status(ctx context.Context, state, desc string) {
	tok, err := r.s.secret(ctx, "gitea", "ci-token")
	if err == nil {
		name := statusContext
		if r.b.Component != "" {
			name += "-" + r.b.Component
		}
		err = r.s.gitea.postStatus(ctx, tok, r.b.Repo, r.b.Commit, state, name, desc)
		if err == nil && r.b.Component != "" {
			err = r.summary(ctx, tok)
		}
	}
	if err != nil {
		r.s.log.WarnContext(ctx, "build queue: could not set the commit status", "build", r.b.ID, "err", err.Error())
	}
}

// summary sets hatchyard/build for a commit with several components: red
// when one failed, pending while one is open, green when all succeeded.
func (r *runner) summary(ctx context.Context, tok string) error {
	all, err := r.s.st.BuildsForCommit(r.b.Repo, r.b.Commit)
	if err != nil {
		return err
	}
	latest := map[string]model.Build{}
	for _, b := range all { // oldest first: the last one of a component wins
		if b.ID == r.b.ID {
			b.State = r.b.State // this build's end is not stored yet
		}
		if b.Component != "" {
			latest[b.Component] = b
		}
	}
	var bad []string
	open, ok := 0, 0
	for c, b := range latest {
		switch b.State {
		case model.BuildFailed, model.BuildCancelled:
			bad = append(bad, c)
		case model.BuildSucceeded:
			ok++
		default:
			open++
		}
	}
	state, desc := "success", fmt.Sprintf("all %d components built", len(latest))
	switch {
	case len(bad) > 0:
		state, desc = "failure", strings.Join(bad, ", ")+" did not build"
	case open > 0:
		state, desc = "pending", fmt.Sprintf("%d of %d components built", ok, len(latest))
	}
	return r.s.gitea.postStatus(ctx, tok, r.b.Repo, r.b.Commit, state, statusContext, desc)
}

// plan reads .hatchyard/pipeline.yaml of the commit and fills in what
// this build makes; a commit with several components gets one build each.
func (r *runner) plan(ctx context.Context) error {
	r.phase = model.PhasePlan
	r.note("reading " + PipelineFile)
	if err := r.s.st.SetBuildPhase(r.b.ID, model.PhasePlan, "", false); err != nil {
		return err
	}
	tok, err := r.s.secret(ctx, "gitea", "argocd-token")
	if err != nil {
		return failed("%s", err.Error())
	}
	text, _, err := r.s.gitea.rawFile(ctx, tok, r.b.Repo, PipelineFile, r.b.Commit)
	if err != nil {
		return &stop{state: model.BuildFailed, message: "could not read " + PipelineFile + " from Gitea: " + err.Error()}
	}
	var targets []Target
	if r.b.Trigger == model.TriggerPush {
		targets, err = PlanPush(string(text))
	} else {
		targets, err = PlanManual(string(text), r.b.Component, r.b.Dockerfile, r.b.Context)
	}
	if err != nil {
		// The file cannot be used: the commit says why, nothing builds.
		r.planned = true
		return failed("%s", err.Error())
	}
	if len(targets) == 0 {
		return &stop{state: model.BuildSucceeded, message: "nothing to build: " + PipelineFile + " says on_push: audit-only"}
	}
	org, repo, _ := strings.Cut(r.b.Repo, "/")
	type planned struct {
		t          Target
		image, app string
	}
	var rows []planned
	for _, t := range targets {
		img, err := templates.PipelineImage(org, repo, t.Component)
		if err != nil {
			return failed("%s", err.Error())
		}
		app, err := templates.PipelineApp(org, repo, t.Component)
		if err != nil {
			return failed("%s", err.Error())
		}
		if t.Component != "" && isPlatform(app) {
			return failed("component %q would deploy to %q, a name the stack keeps for itself", t.Component, app)
		}
		img += ":" + r.b.Commit
		if err := build.CheckImage(img); err != nil {
			return failed("%s", err.Error())
		}
		rows = append(rows, planned{t, img, app})
	}
	first := rows[0]
	if err := r.s.st.PlanBuild(r.b.ID, first.t.Component, first.t.Dockerfile, first.t.Context, first.image, first.app); err != nil {
		if errors.Is(err, store.ErrBuildOpen) {
			return &stop{state: model.BuildCancelled, message: "this commit is already queued or building"}
		}
		return err
	}
	r.b.Component, r.b.Dockerfile, r.b.Context, r.b.Image, r.b.App, r.b.Planned = first.t.Component, first.t.Dockerfile, first.t.Context, first.image, first.app, true
	for _, p := range rows[1:] {
		nb := model.Build{Repo: r.b.Repo, Commit: r.b.Commit, Ref: r.b.Ref, Component: p.t.Component, Dockerfile: p.t.Dockerfile,
			Context: p.t.Context, Planned: true, Image: p.image, App: p.app, Trigger: r.b.Trigger, RequestedBy: r.b.RequestedBy,
			RequestID: r.b.RequestID}
		id, err := r.s.st.InsertBuild(nb)
		if err != nil && !errors.Is(err, store.ErrBuildOpen) {
			return err
		}
		other := &runner{s: r.s, b: nb}
		other.b.ID = id
		other.status(ctx, "pending", "Hatchyard is building this version")
	}
	if len(rows) > 1 {
		r.s.Wake()
	}
	r.status(ctx, "pending", "Hatchyard is building this version")
	return nil
}

// jobPhase starts (or picks up) the phase's Job and follows it to its end.
// makeJob gives the Job for a name, with the registry and git tokens its
// Secret holds.
func (r *runner) jobPhase(ctx context.Context, phase string, timeout time.Duration, containers []string,
	makeJob func(ctx context.Context, name string) (*batchv1.Job, string, string, error)) (*corev1.Pod, bool, string, error) {
	r.phase = phase
	name := ""
	if r.b.Phase == phase {
		name = r.b.Job
	}
	startedHere := false
	var deadline time.Time
	var lastLog time.Time
	for {
		if ctx.Err() != nil {
			return nil, false, "", errGone
		}
		state := build.JobMissing
		reason := ""
		if name != "" {
			var err error
			state, reason, err = build.JobStatus(ctx, r.s.kube, name)
			if err != nil {
				state = build.JobRunning // the API is busy; ask again
			}
		}
		if state == build.JobMissing {
			if startedHere {
				return nil, false, "", fmt.Errorf("the %s Job %s disappeared", phase, name)
			}
			b, err := r.s.st.GetBuild(r.b.ID)
			if err != nil {
				return nil, false, "", err
			}
			if b.Attempts >= maxAttempts {
				st := failed("the %s was started %d times (the gateway restarted while it ran); start the build again", phase, b.Attempts)
				st.platform = true
				return nil, false, "", st
			}
			name = fmt.Sprintf("qb-%d-%s-%d", r.b.ID, phase, b.Attempts+1)
			job, reg, git, err := makeJob(ctx, name)
			if err != nil {
				return nil, false, "", err
			}
			if err := r.s.st.SetBuildPhase(r.b.ID, phase, name, true); err != nil {
				return nil, false, "", err
			}
			r.b.Phase, r.b.Job, r.job = phase, name, name
			if err := build.StartJob(ctx, r.s.kube, job, reg, git); err != nil {
				return nil, false, "", fmt.Errorf("%s", r.scrub(err.Error()))
			}
			startedHere = true
			continue
		}
		r.job = name
		if deadline.IsZero() {
			deadline = time.Now().Add(timeout + jobGrace)
		}
		if state == build.JobSucceeded || state == build.JobFailed {
			pod, _ := build.JobPod(context.WithoutCancel(ctx), r.s.kube, name)
			text := ""
			if pod != nil {
				text = build.PodLogs(ctx, r.s.kube, pod, containers...)
			}
			r.storeLog(text)
			r.jobLog = r.scrub(text)
			r.prefix = r.scrub(r.prefix + text)
			r.deleteJob(context.WithoutCancel(ctx), name)
			r.job = ""
			return pod, state == build.JobFailed, reason, nil
		}
		if st := r.cancelled(); st != nil {
			return nil, false, "", st
		}
		if time.Now().After(deadline) {
			return nil, false, "", &stop{state: model.BuildFailed, message: fmt.Sprintf("the %s ran longer than %s", phase, timeout), status: "error"}
		}
		if time.Since(lastLog) >= r.s.cfg.LogEvery {
			lastLog = time.Now()
			if pod, err := build.JobPod(ctx, r.s.kube, name); err == nil {
				r.storeLog(build.PodLogs(ctx, r.s.kube, pod, containers...))
			}
		}
		select {
		case <-ctx.Done():
			return nil, false, "", errGone
		case <-time.After(r.s.cfg.Poll):
		}
	}
}

// buildPhase clones the commit from the stack's Gitea and builds and
// pushes it with kaniko, in one Job.
func (r *runner) buildPhase(ctx context.Context) error {
	if err := build.CheckPrepared(ctx, r.s.kube); err != nil {
		return &stop{state: model.BuildFailed, message: err.Error(), status: "error"}
	}
	if err := r.s.cfg.CheckRegistry(ctx); err != nil {
		return &stop{state: model.BuildFailed, message: err.Error(), status: "error"}
	}
	gitToken, err := r.s.secret(ctx, "gitea", "argocd-token")
	if err != nil {
		return &stop{state: model.BuildFailed, message: err.Error(), status: "error"}
	}
	r.secrets = append(r.secrets, gitToken)
	r.note("building the image")
	buildArgs, err := r.buildArgs(ctx, gitToken)
	if err != nil {
		return err
	}
	org, repo, _ := strings.Cut(r.b.Repo, "/")
	req, err := build.Validate(build.Request{
		BuildArgs:    buildArgs,
		Repo:         build.GiteaCloneBase + "/" + org + "/" + repo + ".git",
		Ref:          r.b.Commit,
		ContextDir:   r.b.Context,
		Dockerfile:   r.b.Dockerfile,
		Image:        r.b.Image,
		Timeout:      r.s.cfg.BuildTimeout,
		GitToken:     gitToken,
		GitTokenHost: giteaCloneHost(),
		GitUser:      cloneUser,
		Internal:     true,
	})
	if err != nil {
		return failed("%s", err.Error())
	}
	repository := imageRepository(r.b.Image)
	pod, jobFailed, reason, err := r.jobPhase(ctx, model.PhaseBuild, req.Timeout, []string{"clone", "kaniko"},
		func(ctx context.Context, name string) (*batchv1.Job, string, string, error) {
			push, err := r.s.gw.MintRegistryToken(ctx, repository, []string{"pull", "push"}, req.Timeout+jobGrace)
			if err != nil {
				return nil, "", "", fmt.Errorf("could not get a registry token for the build: %w", err)
			}
			r.secrets = append(r.secrets, push)
			return build.Job(req, name, true), push, gitToken, nil
		})
	if err != nil {
		return err
	}
	if jobFailed {
		if reason == "DeadlineExceeded" {
			return &stop{state: model.BuildFailed, message: fmt.Sprintf("the build ran longer than %s", req.Timeout), status: "error"}
		}
		if evicted(pod) {
			return &stop{state: model.BuildFailed, message: "the build's pod was evicted: the server ran short of memory or disk; start the build again", status: "error"}
		}
		return failed("the build failed (%s); read the log with builds.log", r.scrub(reason))
	}
	if pod == nil {
		return failed("the build finished, but its pod could not be read")
	}
	digest, err := build.PodDigest(pod)
	if err != nil {
		return failed("%s", err.Error())
	}
	r.b.Digest = digest
	return r.s.st.SetBuildDigest(r.b.ID, digest)
}

// SecretArgWords is the build log's line for a setting the Dockerfile
// declares with ARG that is a secret: the build never gets it.
func SecretArgWords(name string) string {
	return name + " is a secret, so the build doesn't get it; your app reads it when it runs."
}

// buildArgs are the app's settings the commit's Dockerfile declares with
// ARG, as NAME=value, the way docker build --build-arg gives them: plain
// ones only. Each declared secret gets a line in the build log, and the
// log names the ones given; no value is ever logged. A setting the
// Dockerfile does not declare is not given, nor said.
func (r *runner) buildArgs(ctx context.Context, gitToken string) ([]string, error) {
	settings, err := r.s.gw.BuildSettings(ctx, r.b.Repo, r.b.Component)
	if err != nil {
		st := failed("the app's settings could not be read for the build (%s); start the build again", err.Error())
		st.status, st.platform = "error", true
		return nil, st
	}
	if len(settings) == 0 {
		return nil, nil
	}
	df := r.b.Dockerfile
	if df == "" {
		df = path.Join(r.b.Context, "Dockerfile")
	}
	text, found, err := r.s.gitea.rawFile(ctx, gitToken, r.b.Repo, path.Clean(df), r.b.Commit)
	if err != nil {
		return nil, &stop{state: model.BuildFailed, message: "could not read " + df + " from Gitea: " + r.scrub(err.Error()), status: "error", platform: true}
	}
	if !found {
		// The clone says the Dockerfile is missing, in its own words.
		return nil, nil
	}
	byName := make(map[string]gateway.BuildSetting, len(settings))
	for _, s := range settings {
		byName[s.Name] = s
	}
	var args, given, lines []string
	for _, name := range build.DeclaredArgs(text) {
		s, ok := byName[name]
		switch {
		case !ok:
		case s.Secret:
			lines = append(lines, SecretArgWords(name))
		case s.HasValue:
			args = append(args, name+"="+s.Value)
			given = append(given, name)
		}
	}
	if len(given) > 0 {
		lines = append([]string{"The build gets these settings as build args: " + strings.Join(given, ", ") + "."}, lines...)
	}
	if len(lines) > 0 {
		r.prefix += "== settings ==\n" + strings.Join(lines, "\n") + "\n"
	}
	return args, nil
}

// scanPhase scans the pushed image by digest with trivy; the install's
// policy decides what blocks.
func (r *runner) scanPhase(ctx context.Context) error {
	if r.b.Digest == "" {
		b, err := r.s.st.GetBuild(r.b.ID)
		if err != nil || b.Digest == "" {
			return failed("the image's digest is not known; start the build again")
		}
		r.b.Digest = b.Digest
	}
	r.note("scanning the image")
	repository := imageRepository(r.b.Image)
	ref := cluster.RegistryHost + "/" + repository + "@" + r.b.Digest
	timeout := r.s.cfg.ScanTimeout
	pod, jobFailed, reason, err := r.jobPhase(ctx, model.PhaseScan, timeout, []string{"trivy"},
		func(ctx context.Context, name string) (*batchv1.Job, string, string, error) {
			pull, err := r.s.gw.MintRegistryToken(ctx, repository, []string{"pull"}, timeout+jobGrace)
			if err != nil {
				return nil, "", "", fmt.Errorf("could not get a registry token for the scan: %w", err)
			}
			r.secrets = append(r.secrets, pull)
			return build.ScanJob(name, ref, int64(timeout.Seconds())), pull, "", nil
		})
	if err != nil {
		return err
	}
	o := scanOutcome{failed: jobFailed, blockOn: r.s.cfg.BlockOn, cutShort: jobFailed && (reason == "DeadlineExceeded" || evicted(pod))}
	if !jobFailed {
		o.counts, o.read = build.PodScanSummary(pod)
		if vulns, found, cut := build.ParseScanVulns(r.jobLog); found {
			o.vulns, o.vulnsCut = vulns, cut
		} else if o.read {
			// A scan that counted sends a list, empty when the log lost
			// it: cut then, if the counts say there was something.
			o.vulns, o.vulnsCut = []build.ScanVuln{}, o.counts.Vulnerabilities() > 0
		}
	}
	r.recordScan(ctx, ref, o)
	if (jobFailed || !o.read) && (r.s.cfg.BlockOn == "none" || r.s.cfg.BlockOn == "") {
		// Never block: under none a scan that could not run or left no
		// counts is recorded as an error, and the image still deploys.
		why := "its counts could not be read"
		switch {
		case jobFailed && reason == "DeadlineExceeded":
			why = fmt.Sprintf("it ran longer than %s", timeout)
		case jobFailed && evicted(pod):
			why = "its pod was evicted: the server ran short of memory or disk"
		case jobFailed:
			why = fmt.Sprintf("it failed (%s)", reason)
		}
		r.note("the scan could not finish (" + why + "); deploying anyway, as nothing blocks (scans.block_on: none); read the log with builds.log")
		r.s.log.WarnContext(ctx, "build queue: the scan could not finish; deploying under block_on none", "build", r.b.ID, "repo", r.b.Repo, "commit", r.b.Commit, "why", why)
		return nil
	}
	if jobFailed {
		if reason == "DeadlineExceeded" {
			return &stop{state: model.BuildFailed, message: fmt.Sprintf("the scan ran longer than %s", timeout), status: "error"}
		}
		if evicted(pod) {
			return &stop{state: model.BuildFailed, message: "the scan's pod was evicted: the server ran short of memory or disk; start the build again", status: "error"}
		}
		return failed("the scan failed (%s); read the log with builds.log", reason)
	}
	if !o.read {
		// trivy ran, but what it found cannot be told: under a policy that
		// blocks, not deployed, as a scan that failed.
		return &stop{state: model.BuildFailed, message: "the scan ran but its counts could not be read; start the build again, and read the log with builds.log", status: "error"}
	}
	if o.counts.Blocks(r.s.cfg.BlockOn) {
		return failed("not deployed: the image scan found what the policy blocks (scans.block_on: %s), or the scan could not run; read the log with builds.log", r.s.cfg.BlockOn)
	}
	return nil
}

// giteaCloneHost is the host of build.GiteaCloneBase, the one host the
// clone token is sent to.
func giteaCloneHost() string {
	u, _ := url.Parse(build.GiteaCloneBase)
	return u.Hostname()
}

// imageRepository is the <team>/<app> part of a checked image name.
func imageRepository(image string) string {
	rest := strings.TrimPrefix(image, cluster.RegistryHost+"/")
	repo, _, _ := strings.Cut(rest, ":")
	return repo
}

// evicted reports whether the kubelet evicted the pod (the node ran short
// of memory or disk): the platform's failure, not the build's.
func evicted(pod *corev1.Pod) bool {
	return pod != nil && pod.Status.Reason == "Evicted"
}
