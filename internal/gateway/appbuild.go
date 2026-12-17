package gateway

// The newest build of an app's repository, for apps.get and sites.upload.
// It is read with builds.list as the caller, so it covers the build
// queue's builds and, where Jenkins builds pushes, Jenkins' (internal/builds
// reads those from Jenkins). An AI that uploaded a site sees the build
// fail there, with the end of its log, even with a key that cannot call
// builds.list itself.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// latestBuild is the newest build of repo since an app made at since,
// nil when this server has no builds tools or the app has not been built.
// A build from before since (model.AppBuildClockSkew allowed) is of an
// earlier app that had the same name, and is not the app's. A failed build
// carries the end of its log, from builds.get.
func (g *Gateway) latestBuild(ctx context.Context, keyName, repo string, since time.Time) *model.AppBuild {
	if _, ok := g.Tool("builds.list"); !ok {
		return nil
	}
	out, err := g.runTool(ctx, keyName, "builds.list", map[string]any{"repo": repo, "limit": 1})
	if err != nil {
		return withWords(&model.AppBuild{State: model.BuildUnknown, Reason: "The builds could not be read: " + sentenceOf(err),
			Next: "Try apps.get again in a minute."})
	}
	var newest map[string]any
	var newestAt time.Time
	for _, field := range []struct{ list, at string }{{"builds", "created_at"}, {"jenkins_builds", "started_at"}} {
		list, _ := out[field.list].([]any)
		if len(list) == 0 {
			continue
		}
		m, _ := list[0].(map[string]any)
		at, _ := time.Parse(time.RFC3339Nano, strOf(m, field.at))
		if at.Before(since.Add(-model.AppBuildClockSkew)) {
			continue
		}
		if newest == nil || at.After(newestAt) {
			newest, newestAt = m, at
		}
	}
	if newest == nil {
		if e := strOf(out, "jenkins_error"); e != "" {
			return withWords(&model.AppBuild{State: model.BuildUnknown, Reason: scrubText(e, 500), Next: "Try apps.get again in a minute."})
		}
		return nil
	}
	b := &model.AppBuild{ID: numOf(newest["id"]), State: strOf(newest, "state"), Commit: strOf(newest, "commit"),
		Reason: scrubText(strOf(newest, "message"), 500)}
	if b.State == model.BuildFailed {
		if got, err := g.runTool(ctx, keyName, "builds.get", map[string]any{"id": b.ID}); err == nil {
			b.LogTail = scrubText(lastLogLines(strOf(got, "log_tail"), model.AppBuildLogLines), siteLogTail)
		}
	}
	b.Next = buildNext(b)
	withWords(b)
	if words := g.buildStatusWords(ctx, keyName, repo, b.Commit, strOf(newest, "component"), b.State); words != "" {
		b.Message = words
	}
	if b.State == model.BuildSucceeded && b.Commit != "" {
		if open, err := g.store.ListChanges(store.ChangeFilter{Repo: repo, Commit: b.Commit, Open: true}); err == nil && len(open) > 0 {
			heldBuild(b, open[0])
		}
	}
	return b
}

// heldBuild says, on built b, that change ch holds the new version back:
// it is built, not live, and what it waits for.
func heldBuild(b *model.AppBuild, ch model.Change) {
	if !model.ChangeHolds(ch) {
		return
	}
	b.Message = model.BuildWords(model.BuildSucceeded) + " " + model.ChangeHeldWords(ch)
	b.Next = "It was built and scanned, and isn't live yet. " + model.ChangeHeldNote(ch) + fmt.Sprintf(" changes.get (number %d) shows where it stands.", ch.Number)
}

// buildStatusWords is what an ended build posted on its commit for a
// person (its hatchyard/build-<component> status, else hatchyard/build),
// as one sentence; "" when it posted nothing, Gitea cannot be read, or
// the status says otherwise than how the build ended (a report that
// passed before the build broke).
func (g *Gateway) buildStatusWords(ctx context.Context, keyName, repo, commit, component, state string) string {
	const tool = "gitea.repo_get_combined_status_by_ref"
	if commit == "" || (state != model.BuildFailed && state != model.BuildSucceeded) {
		return ""
	}
	if _, ok := g.Tool(tool); !ok {
		return ""
	}
	owner, name, _ := strings.Cut(repo, "/")
	out, err := g.runTool(ctx, keyName, tool, map[string]any{"owner": owner, "repo": name, "ref": commit})
	if err != nil {
		return ""
	}
	var st, why string
	if component != "" {
		st, why = statusOf(out, "hatchyard/build-"+component)
	}
	if st == "" {
		st, why = statusOf(out, "hatchyard/build")
	}
	agrees := false
	switch state {
	case model.BuildFailed:
		agrees = st == "failure" || st == "error"
	case model.BuildSucceeded:
		agrees = st == "success" || st == "warning"
	}
	why = strings.TrimSpace(why)
	if !agrees || why == "" {
		return ""
	}
	return sentenceOf(errors.New(scrubText(why, 500)))
}

// withWords is b with its Message, for a person, set from its state.
func withWords(b *model.AppBuild) *model.AppBuild {
	b.Message = model.BuildWords(b.State)
	return b
}

// appBuild is the newest build of a template install's repository, nil
// for an app built from no repository of its own, a removed one, or one
// whose repository cannot be found.
func (g *Gateway) appBuild(ctx context.Context, keyName string, a App) *model.AppBuild {
	if a.Template == "" || a.State == "removed" || a.State == "removing" {
		return nil
	}
	t, err := g.template(a.Template)
	if err != nil {
		return nil
	}
	tg, err := g.siteTarget(ctx, keyName, a, t)
	if err != nil {
		return nil
	}
	b := g.latestBuild(ctx, keyName, tg.full(), a.CreatedAt)
	if b != nil && b.State == model.BuildSucceeded {
		// The install's own change holds its first version back.
		if run, err := g.loadRun(a.ID); err == nil && run != nil && run.State == runRunning && run.Action == runInstall && run.Change > 0 {
			if ch, err := g.store.Change(run.Change); err == nil {
				heldBuild(b, ch)
			}
		}
	}
	return b
}

// lastLogLines is the end of log, at most n lines.
func lastLogLines(log string, n int) string {
	lines := strings.Split(strings.TrimRight(log, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// buildNext says what to do about b.
func buildNext(b *model.AppBuild) string {
	switch b.State {
	case model.BuildQueued, model.BuildRunning:
		return fmt.Sprintf("It is still building: wait for it with builds.wait (id %d), or call apps.get again.", b.ID)
	case model.BuildFailed:
		return fmt.Sprintf("It failed, so this version is not live. The end of its log is in log_tail; builds.log (id %d) has all of it. Fix the files, then upload or publish again.", b.ID)
	case model.BuildCancelled:
		return "It was cancelled, so this version is not live. Upload or publish again to build it."
	case model.BuildSucceeded:
		return "It was built and scanned; apps.get shows whether the new version runs."
	}
	return "apps.get shows how it goes."
}

// uploadBuild is the build of an upload's commit sha in repo: it waits up
// to the sites' find time for the push's build to show. When none has,
// its state is waiting, and Next says where it will show.
func (g *Gateway) uploadBuild(ctx context.Context, keyName, repo, sha string, a App) *model.AppBuild {
	if _, ok := g.Tool("builds.list"); !ok {
		return nil
	}
	tm := g.siteTimes()
	deadline := time.Now().Add(tm.find)
	for {
		b := g.latestBuild(ctx, keyName, repo, a.CreatedAt)
		if b != nil && (b.Commit == sha || b.State == model.BuildUnknown) {
			return b
		}
		if time.Now().After(deadline) || !siteSleep(ctx, tm.poll) {
			return withWords(&model.AppBuild{State: model.BuildWaiting, Commit: sha,
				Next: fmt.Sprintf("The build of commit %s has not started yet; it starts within a minute of the push. apps.get (name %s) shows it, with the end of its log if it fails.", sha[:min(8, len(sha))], a.Name)})
		}
	}
}
