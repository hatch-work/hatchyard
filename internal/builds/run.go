package builds

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/hatch-work/hatchyard/internal/cluster"
	"github.com/hatch-work/hatchyard/internal/engine/build"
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
	if ferr == nil && ended {
		s.log.InfoContext(ctx, "build queue: build ended", "build", b.ID, "repo", b.Repo, "state", end.state)
		if s.cfg.OnEnd != nil {
			last := r.b
			last.Message = end.message
			s.cfg.OnEnd(last, end.state == model.BuildFailed && (end.platform || end.status == "error"))
		}
	}
	// Two components may end at once, each seeing the other still open:
	// the summary is set again from what is stored now.
	if r.b.Component != "" && (b.Planned || r.planned) {
		if tok, err := s.secret(bg, "gitea", "ci-token"); err == nil {
			if err := r.summary(bg, tok); err != nil {
				s.log.WarnContext(ctx, "build queue: could not set the commit's summary status", "build", b.ID, "repo", b.Repo, "err", err.Error())
			}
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
	if st := r.cancelled(); st != nil {
		return st
	}
	return r.deployPhase(ctx)
}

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
	org, repo, _ := strings.Cut(r.b.Repo, "/")
	req, err := build.Validate(build.Request{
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

// deployPhase hands the image to the repository's ArgoCD application, as
// the Jenkins pipeline's deploy step does: only an application named for
// this repository, marked as its own, deploying into a namespace a build
// may write to; the kustomize image override for this image only, and the
// deployed commit; then a sync. A build started by a push does not deploy
// over an application that runs a newer commit.
func (r *runner) deployPhase(ctx context.Context) error {
	r.phase = model.PhaseDeploy
	if err := r.s.st.SetBuildPhase(r.b.ID, model.PhaseDeploy, "", false); err != nil {
		return err
	}
	r.note("handing the image to ArgoCD")
	argoTok, err := r.s.secret(ctx, "argocd", "ci-token")
	if err != nil {
		return failed("built and scanned, but not deployed: %s", err.Error())
	}
	name := r.b.App
	if isPlatform(name) {
		return failed("built and scanned, but not deployed: %q is a name the stack keeps for itself", name)
	}
	app, err := r.s.argo.get(ctx, argoTok, name)
	if err != nil {
		return failed("built and scanned, but not deployed: could not read application %s from ArgoCD (%s); create it for %s (annotation %s: %s) with that name",
			name, err.Error(), r.b.Repo, templates.SourceRepoAnnotation, r.b.Repo)
	}
	if app.Metadata.Name != name {
		return failed("built and scanned, but not deployed: ArgoCD answered for %q, not %q", app.Metadata.Name, name)
	}
	if said := app.Metadata.Annotations[templates.SourceRepoAnnotation]; !strings.EqualFold(said, r.b.Repo) {
		return failed("built and scanned, but not deployed: application %s is not this repository's to deploy to (%s is %q)", name, templates.SourceRepoAnnotation, said)
	}
	if ns := app.Spec.Destination.Namespace; !nsRe.MatchString(ns) || isPlatform(ns) {
		return failed("built and scanned, but not deployed: application %s deploys into %q, which a build may not write to", name, ns)
	}
	src := app.Spec.Source
	if src == nil || src.Chart != "" || (len(src.Helm) > 0 && string(src.Helm) != "null") {
		return failed("built and scanned, but not deployed: application %s cannot take an image override (a Helm source takes no kustomize image)", name)
	}
	deployed := app.Metadata.Annotations["hatchyard.dev/deployed-sha"]
	if r.b.Trigger == model.TriggerPush {
		if why := r.superseded(ctx, name, deployed); why != "" {
			r.done = "built and scanned; not deployed: " + why
			return nil
		}
	}
	image := strings.TrimSuffix(r.b.Image, ":"+r.b.Commit)
	ref := image + "@" + r.b.Digest
	var images []string
	if src.Kustomize != nil {
		for _, i := range src.Kustomize.Images {
			if n, _, _ := strings.Cut(i, "="); n != image {
				images = append(images, i)
			}
		}
	}
	images = append(images, image+"="+ref)
	// The commit deployed; a rollback's note of the commit to restore goes
	// (the argocd tools' hatchyard.dev/rolled-back-from), as this one is now
	// what the spec deploys.
	patch := map[string]any{
		"metadata": map[string]any{"annotations": map[string]any{"hatchyard.dev/deployed-sha": r.b.Commit, "hatchyard.dev/rolled-back-from": nil}},
		"spec":     map[string]any{"source": map[string]any{"kustomize": map[string]any{"images": images}}},
	}
	if err := r.handOver(ctx, argoTok, name, patch); err != nil {
		return err
	}
	if _, err := r.s.argo.sync(ctx, argoTok, name); err != nil {
		return failed("built and scanned, and the image is set, but ArgoCD did not start the sync of application %s: %s", name, err.Error())
	}
	r.done = "built, scanned and handed to ArgoCD: application " + name + " is being updated to " + ref
	return nil
}

// handOver patches the application. ArgoCD tests the application's
// repository from its repo server on every change and refuses the change
// while it cannot reach it; the build is ready in a minute, sooner than a
// new install's certificate or a CA ArgoCD was just given may be usable
// there. So a refusal for that reason is tried again, every
// HandoverWait/6 (at most 10 s), for HandoverWait; any other refusal ends
// the build at once.
func (r *runner) handOver(ctx context.Context, argoTok, name string, patch any) error {
	deadline := time.Now().Add(r.s.cfg.HandoverWait)
	every := min(r.s.cfg.HandoverWait/6, 10*time.Second)
	for {
		err := r.s.argo.patch(ctx, argoTok, name, patch)
		if err == nil {
			return nil
		}
		if !repoUnreachable(err) {
			return failed("built and scanned, but ArgoCD did not accept the image for application %s: %s", name, err.Error())
		}
		if time.Now().After(deadline) {
			st := failed("built and scanned, but not deployed: ArgoCD could not reach the repository of application %s for %s, and refuses changes to the application until it can. "+
				"Check that ArgoCD reaches Gitea at the application's repoURL (its name, certificate and the credential for it), then start the build again with builds.start. ArgoCD said: %s",
				name, r.s.cfg.HandoverWait, err.Error())
			st.platform = true
			return st
		}
		r.note("ArgoCD cannot reach the repository of application " + name + " yet; trying again")
		if st := r.cancelled(); st != nil {
			return st
		}
		select {
		case <-ctx.Done():
			return errGone
		case <-time.After(every):
		}
	}
}

// superseded says why a push build does not deploy, or "" when it does:
//   - the pushed branch has moved on, so its head's own build deploys. Two
//     builds that run side by side have neither deployed when both check,
//     so without this the older one could finish last and win;
//   - the application runs a commit that is a descendant of this one.
//
// Any doubt (no token, Gitea not answering) deploys.
func (r *runner) superseded(ctx context.Context, app, deployed string) string {
	tok, err := r.s.secret(ctx, "gitea", "ci-token")
	if err != nil {
		return ""
	}
	if branch, ok := strings.CutPrefix(r.b.Ref, "refs/heads/"); ok && branch != "" {
		if head, err := r.s.gitea.branchHead(ctx, tok, r.b.Repo, branch); err == nil && commitRe.MatchString(head) && head != r.b.Commit {
			return fmt.Sprintf("branch %s has moved on to %s, whose build deploys instead", branch, head[:8])
		}
	}
	if !commitRe.MatchString(deployed) || deployed == r.b.Commit {
		return ""
	}
	ahead, err := r.s.gitea.aheadBy(ctx, tok, r.b.Repo, r.b.Commit, deployed)
	if err != nil {
		return ""
	}
	mine, err := r.s.gitea.aheadBy(ctx, tok, r.b.Repo, deployed, r.b.Commit)
	if err != nil || ahead == 0 || mine != 0 {
		return ""
	}
	return fmt.Sprintf("application %s already runs a newer commit (%s)", app, deployed[:8])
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
