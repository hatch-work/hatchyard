package gateway

// A website install that brings the team's own public repository
// (templates.install's source_repo and source_ref): the repository step
// copies it into Gitea with gitea.repo_migrate, a plain copy and not a
// mirror, so pushes to it work, where the starter repository would have
// been made. It then adds, in one commit on the branch main, only the
// build and deploy files it lacks (templates.ImportFiles); nothing of the
// team's is overwritten. The repository's own Dockerfile, when it has
// one, is its code: it is built like any pushed commit.
//
// The copy is built and deployed from main, as a starter repository is,
// and main becomes its default branch in Gitea, so only main builds and
// the propose guard covers it. When the chosen branch is another one, main
// is made from it, unless the repository has a main of its own, which
// stops the install with what to do. Until main is the default branch the
// copy's description carries templates.CopyingMarker, so the build queue
// does not give it a first build of its old default branch; the install's
// own first build step starts the build of main when no push did.
//
// The copy can take minutes: it runs in the background, outside the
// runner's turn, for up to importCopyWait, and the step waits for it. The
// step's ref records how far it got: "copying", "imported", then
// "files:<commit copied>", then the commit main runs.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// importState is the copies running now, by install, and how a copied
// repository's settings are changed in Gitea.
type importState struct {
	mu   sync.Mutex
	jobs map[string]*importJob
	// edit changes a repository's settings (PATCH /repos/{owner}/{repo});
	// nil is the gateway's own call to Gitea. Tests set it.
	edit func(ctx context.Context, owner, repo string, body map[string]any) error
}

// importJob is one copy: running until done, then its error.
type importJob struct {
	done bool
	err  error
}

// importMessage begins the commit that adds an imported repository's
// build files.
func importMessage(template string) string { return importMessagePrefix + template + " template" }

// importDescription is the description in Gitea of a copy of addr;
// copying marks it as not ready to build yet.
func importDescription(addr, template, appID string, copying bool) string {
	return withCopying("Copied from "+addr+" for the "+template+" template ("+repoMarker(appID)+")", copying)
}

// uploadDescription is the description in Gitea of a repository made for
// an upload; copying marks it as not ready to build yet.
func uploadDescription(template, appID string, copying bool) string {
	return withCopying("Uploaded for the "+template+" template ("+repoMarker(appID)+")", copying)
}

// broughtDescription is the description of the repository rs brought:
// an upload's or a copy's.
func broughtDescription(rs *templates.RepoStep, template, appID string, copying bool) string {
	if rs.Upload != "" {
		return uploadDescription(template, appID, copying)
	}
	return importDescription(rs.Import, template, appID, copying)
}

// withCopying is d, with the copying mark when copying.
func withCopying(d string, copying bool) string {
	if copying {
		d += " " + templates.CopyingMarker
	}
	return d
}

// startCopy starts the copy of rs.Import in the background, once per
// install, as the run's key.
func (g *Gateway) startCopy(ctx context.Context, run *templateRun, rs *templates.RepoStep) {
	s := &g.tmplImports
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.jobs == nil {
		s.jobs = map[string]*importJob{}
	}
	if j, ok := s.jobs[run.App]; ok && !j.done {
		return
	}
	job := &importJob{}
	s.jobs[run.App] = job
	key, app, tmpl := run.Key, run.App, run.Plan.Template
	// The copy ends with the template runner's context: a copy cut short
	// by a restart is found again by the "copying" step (Gitea has the
	// repository, or the step starts over).
	g.goBackground(func() {
		ctx, cancel := context.WithTimeout(ctx, importCopyWait)
		defer cancel()
		_, err := g.runToolWait(ctx, key, "gitea.repo_migrate", map[string]any{"body": map[string]any{
			"clone_addr": rs.Import, "repo_owner": rs.Org, "repo_name": rs.Name, "service": "git",
			"mirror": false, "private": true, "lfs": false, "wiki": false, "issues": false, "pull_requests": false,
			"releases": false, "labels": false, "milestones": false,
			"description": importDescription(rs.Import, tmpl, app, true)}}, importCopyWait)
		s.mu.Lock()
		job.done, job.err = true, err
		s.mu.Unlock()
		g.kickTemplates()
	})
}

// copyJob is the install's copy, if one ran since the gateway started.
func (g *Gateway) copyJob(app string) (importJob, bool) {
	s := &g.tmplImports
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[app]
	if !ok {
		return importJob{}, false
	}
	return *j, true
}

func (g *Gateway) forgetCopy(app string) {
	s := &g.tmplImports
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.jobs, app)
}

// stepImportRepo copies the team's repository once, then adds the files
// it lacks once, then makes main its default branch.
func (g *Gateway) stepImportRepo(ctx context.Context, run *templateRun, sp *templateStep, rs *templates.RepoStep) runResult {
	full := rs.Org + "/" + rs.Name
	retry := func(ref string) runResult {
		return runResult{state: runRunning, ref: ref, detail: "Gitea could not be read just now; trying again."}
	}
	switch {
	case sp.Ref == "":
		// The same checks as any gitea.repo_migrate call: https to public
		// addresses only, no user name or password.
		if err := templates.CheckSourceRepo(rs.Import); err != nil {
			return runResult{state: runFailed, detail: "The repository was not copied: " + sentenceOf(err)}
		}
		if err := g.checkPublicHTTPS(ctx, templates.SourceRepoInput, rs.Import); err != nil {
			var le *lookupError
			if errors.As(err, &le) {
				return runResult{state: runRunning, detail: "The name in " + rs.Import + " could not be looked up just now; trying again."}
			}
			return runResult{state: runFailed, detail: "The repository was not copied: " + sentenceOf(err)}
		}
		g.forgetCopy(run.App)
		g.startCopy(ctx, run, rs)
		return runResult{state: runRunning, ref: "copying", detail: "Copying " + rs.Import + " into " + full + "."}

	case sp.Ref == "copying":
		job, ok := g.copyJob(run.App)
		if ok && !job.done {
			return runResult{state: runRunning, ref: sp.Ref, detail: "Copying " + rs.Import + " into " + full + "."}
		}
		cur, gerr := g.runTool(ctx, run.Key, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
		ours := gerr == nil && strings.Contains(strOf(cur, "description"), repoMarker(run.App))
		switch {
		case gerr != nil && !isNotThere(gerr):
			return retry(sp.Ref)
		case ok && job.err != nil && !ours:
			g.forgetCopy(run.App)
			if gerr == nil {
				return runResult{state: runFailed, detail: "Gitea already has a repository called " + full + " that this install did not make, so it was left alone. Remove the install and choose another name."}
			}
			return importFailed(rs.Import, job.err)
		case !ours:
			// The gateway restarted during the copy, and Gitea has no copy
			// now: copy again.
			return runResult{state: runRunning, detail: "Copying " + rs.Import + " again."}
		case cur["empty"] == true:
			// A copy Gitea is still making.
			return runResult{state: runRunning, ref: sp.Ref, detail: "Gitea is still copying " + rs.Import + "."}
		}
		g.forgetCopy(run.App)
		sp.Ref, sp.Detail = "imported", "Copied "+rs.Import+" into "+full+"."
		if err := g.saveRun(run); err != nil {
			return runResult{state: runRunning, ref: sp.Ref, detail: sp.Detail}
		}
		fallthrough

	case sp.Ref == "imported":
		cur, err := g.runTool(ctx, run.Key, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
		if isNotThere(err) {
			return runResult{state: runRunning, detail: "The copy is gone from Gitea; copying " + rs.Import + " again."}
		}
		if err != nil {
			return retry(sp.Ref)
		}
		if cur["empty"] == true {
			return runResult{state: runRunning, ref: sp.Ref, detail: "Gitea is still copying " + rs.Import + "."}
		}
		def := strOf(cur, "default_branch")
		src := rs.ImportRef
		if src == "" {
			src = def
		}
		if src == "" {
			return runResult{state: runRunning, ref: sp.Ref, detail: "Gitea is still copying " + rs.Import + "."}
		}
		srcSHA, _, err := g.branchHead(ctx, run.Key, rs, src)
		if isNotThere(err) {
			// A branch the repository does not have, or a copy not finished.
			if rs.ImportRef == "" || def == "" || def == src {
				return runResult{state: runRunning, ref: sp.Ref, detail: "Gitea is still copying " + rs.Import + "."}
			}
			if defSHA, _, derr := g.branchHead(ctx, run.Key, rs, def); derr != nil || defSHA == "" {
				return runResult{state: runRunning, ref: sp.Ref, detail: "Gitea is still copying " + rs.Import + "."}
			}
			return runResult{state: runFailed, ref: sp.Ref, detail: "The repository " + rs.Import + " has no branch " + src + ". Remove this install with apps.remove, then install it again with source_ref set to one of its branches, or without source_ref to use its default branch."}
		}
		if err != nil || srcSHA == "" {
			return retry(sp.Ref)
		}
		if src != templates.SiteBranch {
			_, _, merr := g.branchHead(ctx, run.Key, rs, templates.SiteBranch)
			switch {
			case merr == nil:
				return runResult{state: runFailed, ref: sp.Ref, detail: "The repository " + rs.Import + " has a branch main as well as " + src + ". Hatchyard builds and deploys the branch main, so it would not run " + src +
					". Merge " + src + " into main, or use main, then remove this install with apps.remove and install it again."}
			case !isNotThere(merr):
				return retry(sp.Ref)
			}
		}
		sp.Ref = refFiles + srcSHA
		if err := g.saveRun(run); err != nil {
			return runResult{state: runRunning, ref: sp.Ref, detail: sp.Detail}
		}
		return g.addImportFiles(ctx, run, sp, rs, src, srcSHA)

	case strings.HasPrefix(sp.Ref, refFiles):
		base := strings.TrimPrefix(sp.Ref, refFiles)
		cur, err := g.runTool(ctx, run.Key, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
		if isNotThere(err) {
			return runResult{state: runRunning, detail: "The copy is gone from Gitea; copying " + rs.Import + " again."}
		}
		if err != nil {
			return retry(sp.Ref)
		}
		src := rs.ImportRef
		if src == "" {
			src = strOf(cur, "default_branch")
		}
		return g.addImportFiles(ctx, run, sp, rs, src, base)
	}
	// A commit: done.
	return runResult{state: runDone, ref: sp.Ref, detail: "Your code is in " + full + "."}
}

// branchHead is a branch's head commit and message in the copy.
func (g *Gateway) branchHead(ctx context.Context, key string, rs *templates.RepoStep, name string) (string, string, error) {
	b, err := g.runTool(ctx, key, "gitea.repo_get_branch", map[string]any{"owner": rs.Org, "repo": rs.Name, "branch": name})
	if err != nil {
		return "", "", err
	}
	c, _ := b["commit"].(map[string]any)
	msg, _ := c["message"].(string)
	return commitOf(b, "id"), msg, nil
}

// addImportFiles adds the files the copy lacks on main, made from src at
// base, then makes main the default branch. Run again, it finds its own
// commit: main's head carries its message and its parent is base.
func (g *Gateway) addImportFiles(ctx context.Context, run *templateRun, sp *templateStep, rs *templates.RepoStep, src, base string) runResult {
	full := rs.Org + "/" + rs.Name
	retry := runResult{state: runRunning, ref: sp.Ref, detail: "Gitea could not be read just now; trying again."}
	message := importMessage(run.Plan.Template)
	mainSHA, mainMsg, merr := g.branchHead(ctx, run.Key, rs, templates.SiteBranch)
	if merr != nil && !isNotThere(merr) {
		return retry
	}
	hasMain := merr == nil && mainSHA != ""
	if hasMain && mainSHA != base {
		if !strings.HasPrefix(strings.TrimSpace(mainMsg), message) || !g.parentIs(ctx, run.Key, rs, mainSHA, base) {
			return runResult{state: runFailed, ref: sp.Ref, detail: "The branch main of " + full + " changed while the install was adding its build files, so nothing was added. Remove this install with apps.remove and install it again."}
		}
		// Added by an earlier turn that did not record it.
		return g.finishImport(ctx, run, sp, rs, mainSHA, "Your code is in "+full+", with its build files.")
	}

	readFailed := false
	tree := g.treeFiles(ctx, run.Key, rs.Org, rs.Name, base)
	has := func(p string) (bool, error) {
		ok, err := tree.has(p)
		if err != nil {
			readFailed = true
		}
		return ok, err
	}
	// A copied repository is checked here, once it is in Gitea; an upload
	// was checked before it was committed (checkUploadInstall).
	if rs.Import != "" {
		t, err := g.template(run.Plan.Template)
		if err != nil {
			return runResult{state: runFailed, ref: sp.Ref, detail: sentenceOf(err)}
		}
		err = t.RefuseServerShape(&giteaFiles{g: g, tree: tree})
		var se *templates.ServerShapeError
		if errors.As(err, &se) {
			return runResult{state: runFailed, ref: sp.Ref, detail: se.Error() + " Remove this install with apps.remove first."}
		}
		if err != nil {
			return retry
		}
	}
	files, err := templates.ImportFiles(templatesfs.FS, run.Plan.Template, rs, has)
	if readFailed {
		return retry
	}
	if err != nil {
		return runResult{state: runFailed, ref: sp.Ref, detail: sentenceOf(err)}
	}
	if len(files) == 0 {
		if !hasMain {
			if _, err := g.runTool(ctx, run.Key, "gitea.repo_create_branch", map[string]any{"owner": rs.Org, "repo": rs.Name,
				"body": map[string]any{"new_branch_name": templates.SiteBranch, "old_ref_name": src}}); err != nil {
				return runResult{state: runFailed, ref: sp.Ref, detail: "Gitea did not make the branch main from " + src + ": " + sentenceOf(err)}
			}
		}
		return g.finishImport(ctx, run, sp, rs, base, "Your code is in "+full+". It has its own Dockerfile and every build file, so nothing was added.")
	}
	var changes []map[string]any
	var added []string
	for _, f := range files {
		changes = append(changes, map[string]any{"operation": "create", "path": f.Path, "content": base64.StdEncoding.EncodeToString(f.Data)})
		added = append(added, f.Path)
	}
	body := map[string]any{"files": changes, "branch": templates.SiteBranch, "message": message + ": " + capText(strings.Join(added, ", "), 400)}
	if !hasMain {
		body["branch"], body["new_branch"] = src, templates.SiteBranch
	}
	out, err := g.runTool(ctx, run.Key, "gitea.repo_change_files", map[string]any{"owner": rs.Org, "repo": rs.Name, "body": body})
	if err != nil {
		return runResult{state: runFailed, ref: sp.Ref, detail: "Gitea did not take the build files: " + sentenceOf(err)}
	}
	sha := commitOf(out, "sha")
	if sha == "" {
		return runResult{state: runFailed, ref: sp.Ref, detail: "Gitea took the build files but did not say which commit it made."}
	}
	return g.finishImport(ctx, run, sp, rs, sha, "Your code is in "+full+"; added "+capText(strings.Join(added, ", "), 300)+". Its first build starts next.")
}

// parentIs reports whether commit sha's first parent is base.
func (g *Gateway) parentIs(ctx context.Context, key string, rs *templates.RepoStep, sha, base string) bool {
	c, err := g.runTool(ctx, key, "gitea.repo_get_single_commit", map[string]any{"owner": rs.Org, "repo": rs.Name, "sha": sha})
	if err != nil {
		return false
	}
	parents, _ := c["parents"].([]any)
	if len(parents) == 0 {
		return false
	}
	p, _ := parents[0].(map[string]any)
	return strOf(p, "sha") == base
}

// finishImport makes main the copy's default branch and takes the copying
// mark off its description; then the step is done at commit sha.
func (g *Gateway) finishImport(ctx context.Context, run *templateRun, sp *templateStep, rs *templates.RepoStep, sha, detail string) runResult {
	body := map[string]any{"default_branch": templates.SiteBranch, "description": broughtDescription(rs, run.Plan.Template, run.App, false)}
	if err := g.editGiteaRepo(ctx, rs.Org, rs.Name, body); err != nil {
		g.audit(ctx, run.Key, "gitea.repo_edit", fmt.Sprintf(`{"repo":%q,"default_branch":%q}`, rs.Org+"/"+rs.Name, templates.SiteBranch), StatusHandlerError, scrubError(err.Error()))
		return runResult{state: runRunning, ref: sp.Ref, detail: "Gitea did not make main the default branch of " + rs.Org + "/" + rs.Name + " just now; trying again."}
	}
	g.audit(ctx, run.Key, "gitea.repo_edit", fmt.Sprintf(`{"repo":%q,"default_branch":%q}`, rs.Org+"/"+rs.Name, templates.SiteBranch), StatusOK, "")
	return runResult{state: runDone, ref: sha, detail: detail}
}

// editGiteaRepo changes a repository's settings with the gateway's own
// Gitea token: no tool offers it, so no key can.
func (g *Gateway) editGiteaRepo(ctx context.Context, owner, repo string, body map[string]any) error {
	// It calls Gitea with the admin's token, not through a tool: only an
	// install's own repository, in the organisation, is edited.
	if err := templates.CheckBuildRepo(owner + "/" + repo); err != nil {
		return err
	}
	if f := g.tmplImports.edit; f != nil {
		return f(ctx, owner, repo, body)
	}
	if g.opts.Domain == "" {
		return errors.New("the gateway does not know its domain")
	}
	tok, err := g.BundleSecret(ctx, "gitea", "api-token")
	if err != nil || len(tok) == 0 {
		return errors.New("the gitea building block's api-token is not stored in the gateway")
	}
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	u := "https://gitea." + g.opts.Domain + "/api/v1/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPatch, u, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "token "+string(tok))
	resp, err := noRedirects.Do(req)
	if err != nil {
		return errors.New("Gitea could not be reached")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("Gitea answered %d", resp.StatusCode)
	}
	return nil
}

// startImportBuild starts the first build of an imported repository's
// commit sha on main when no push started one within importBuildWait, and
// reports whether it did. The build queue gives a copy no first build of
// its own while it is marked as copying, and the build-files commit can
// land before the copy's webhook exists. Only the build queue is started
// this way (Jenkins builds pushes itself), and only when it has no build of
// the commit.
func (g *Gateway) startImportBuild(ctx context.Context, run *templateRun, sp *templateStep, repo, sha string) bool {
	st := planStep(run.Plan, templates.StepRepo, 0)
	if !strings.HasPrefix(sp.Ref, "sha:") || st == nil || !st.Repo.Brought() {
		return false
	}
	if sp.Started.IsZero() || g.now().Sub(sp.Started) < importBuildWait || g.HasBundle("jenkins") {
		return false
	}
	if _, ok := g.Tool("builds.start"); !ok {
		return false
	}
	out, err := g.runTool(ctx, run.Key, "builds.list", map[string]any{"repo": repo, "limit": 20})
	if err != nil || len(buildsOfCommit(out, sha)) > 0 {
		return false
	}
	_, err = g.runTool(ctx, run.Key, "builds.start", map[string]any{"repo": repo, "commit": sha, "ref": "refs/heads/" + templates.SiteBranch})
	return err == nil
}

// isImport reports whether the run's plan brings the team's own code: a
// copy of its repository or an upload of its files.
func isImport(p *templates.Plan) bool {
	st := planStep(p, templates.StepRepo, 0)
	return st != nil && st.Repo.Brought()
}

// importFailed is a copy Gitea refused. Gitea answers 422 when it cannot
// clone the address: the repository is private, not there, or the server
// cannot reach it. Only public repositories are copied for now.
func importFailed(addr string, err error) runResult {
	switch toolStatus(err) {
	case http.StatusUnprocessableEntity, http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
		return runResult{state: runFailed, detail: "The repository " + addr + " could not be copied: it is private, it is not there, or this server cannot reach that address. " +
			"Hatchyard copies public repositories only for now. If the address is right, make the repository public and call templates.install again with the same name; " +
			"if it is wrong, remove this install with apps.remove and install it again with the right address."}
	}
	return toolProblem("Gitea could not copy "+addr, err)
}
