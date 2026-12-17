package gateway

// The build args of one build of the jenkins building block's pipeline:
// the same ones, picked the same way, as a build of the built-in builder
// gets (internal/builds, buildargs.Pick).

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/hatch-work/hatchyard/internal/buildargs"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/gateway/store"
)

// BuildSettingsPath is where a pipeline that builds outside the gateway
// (the jenkins building block) gets the build args of one build, with the
// changes:report grant only, the grant it hands the build's image to its
// change with: POST {repo, commit, component, dockerfile}, the Dockerfile's
// text as the pipeline checked it out. The answer is {args: [{name,
// value}], log: [line]}: the plain settings the Dockerfile declares with
// ARG and the build log's lines about them. A secret's value is never in
// it. Only a commit whose change is building gets an answer, so the key
// reads nothing of an app that is not being built right now.
const BuildSettingsPath = "/api/changes/build-settings"

// ReasonNoChangeYet is the "reason" of a 409 to a pipeline asking for a
// build's settings before the commit's change opened: it may ask again
// shortly.
const ReasonNoChangeYet = "no_change_yet"

// maxBuildDockerfile is the longest Dockerfile a pipeline may send.
const maxBuildDockerfile = 256 << 10

// buildComponentRe is a component name as the pipeline takes one, or "".
var buildComponentRe = regexp.MustCompile(`^([a-z0-9]([-a-z0-9]{0,28}[a-z0-9])?)?$`)

// BuildArg is one build arg in BuildSettingsPath's answer.
type BuildArg struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// BuildSettingsAnswer is BuildSettingsPath's answer.
type BuildSettingsAnswer struct {
	Args []BuildArg `json:"args"`
	Log  []string   `json:"log"`
}

// apiBuildSettings is POST BuildSettingsPath.
func (g *Gateway) apiBuildSettings(w http.ResponseWriter, r *http.Request) {
	const tool = "changes.build_settings"
	key, _ := keyFrom(r.Context())
	if !g.hasGrant(key, model.ChangesReportGrant) {
		_ = g.Record(r.Context(), Call{KeyName: key.Name, Tool: tool, Status: StatusRefused, Error: "no changes:report grant"})
		writeError(w, http.StatusForbidden, "this key may not read build settings")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxRequestBody)
	var in struct {
		Repo       string `json:"repo"`
		Commit     string `json:"commit"`
		Component  string `json:"component"`
		Dockerfile string `json:"dockerfile"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	// Names only: never a value, nor the Dockerfile.
	row := Call{KeyName: key.Name, Tool: tool, ArgsSummary: nameSummary("repo", in.Repo, "commit", in.Commit, "component", in.Component)}
	ans, status, err := g.buildSettingsFor(r.Context(), in.Repo, in.Commit, in.Component, []byte(in.Dockerfile))
	if err != nil {
		row.Status, row.Error = StatusHandlerError, err.Error()
		_ = g.Record(r.Context(), row)
		if reason := RefusalReason(err); reason != "" {
			writeJSON(w, status, map[string]string{"error": sentenceOf(err), "reason": reason})
			return
		}
		writeError(w, status, sentenceOf(err))
		return
	}
	row.Status = StatusOK
	_ = g.Record(r.Context(), row)
	writeJSON(w, http.StatusOK, ans)
}

// buildSettingsFor is what a build of repo's component at commit gets from
// dockerfile, when the commit's change is building; else the HTTP status
// of the refusal and why.
func (g *Gateway) buildSettingsFor(ctx context.Context, repo, commit, component string, dockerfile []byte) (BuildSettingsAnswer, int, error) {
	ans := BuildSettingsAnswer{Args: []BuildArg{}, Log: []string{}}
	switch {
	case !repoPathRe.MatchString(repo) || !fullCommitRe.MatchString(commit):
		return ans, http.StatusBadRequest, errors.New("repo must be org/name and commit the full 40-character commit")
	case !buildComponentRe.MatchString(component):
		return ans, http.StatusBadRequest, errors.New("component must be a component name, or empty")
	case len(dockerfile) > maxBuildDockerfile:
		return ans, http.StatusBadRequest, fmt.Errorf("the Dockerfile is over %d KiB", maxBuildDockerfile>>10)
	}
	if status, err := g.changeBuilding(repo, commit); err != nil {
		return ans, status, err
	}
	settings, err := g.BuildSettings(ctx, repo, component)
	if err != nil {
		return ans, http.StatusInternalServerError, fmt.Errorf("the app's settings could not be read for the build (%s); start the build again", err.Error())
	}
	args, lines := buildargs.Pick(dockerfile, settings)
	if err := buildargs.Check(args); err != nil {
		return ans, http.StatusUnprocessableEntity, err
	}
	for _, a := range args {
		name, value, _ := strings.Cut(a, "=")
		ans.Args = append(ans.Args, BuildArg{Name: name, Value: value})
	}
	ans.Log = append(ans.Log, lines...)
	return ans, 0, nil
}

// changeBuilding is nil when a change of repo at commit is building; else
// a 409: with ReasonReplaced when a newer change replaced it, with
// ReasonNoChangeYet when none opened yet.
func (g *Gateway) changeBuilding(repo, commit string) (int, error) {
	all, err := g.store.ListChanges(store.ChangeFilter{Repo: repo, Commit: commit})
	if err != nil {
		return http.StatusInternalServerError, asServerError("the changes could not be read", err)
	}
	var past model.Change
	for _, ch := range all {
		if ch.Kind != model.ChangeKindCode && ch.Kind != model.ChangeKindInstall {
			continue
		}
		if ch.State == model.ChangeBuilding {
			return 0, nil
		}
		if ch.Number > past.Number {
			past = ch
		}
	}
	switch {
	case past.State == model.ChangeSuperseded:
		return http.StatusConflict, refuseFor(ReasonReplaced, http.StatusConflict, "change #%d of this commit was replaced by a newer change, so its build gets no settings", past.Number)
	case past.Number > 0:
		return http.StatusConflict, fmt.Errorf("change #%d of this commit is past building (%s), so its build gets no settings; push again to make a new change", past.Number, past.State.Words())
	}
	return http.StatusConflict, refuseFor(ReasonNoChangeYet, http.StatusConflict, "no change waits for this commit yet: the push's change opens when Gitea reports the push. Ask again shortly")
}
