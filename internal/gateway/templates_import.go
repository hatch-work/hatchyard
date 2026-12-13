package gateway

// A website install that brings the team's own public repository
// (templates.install's source_repo and source_ref): the repository step
// copies it into Gitea with gitea.repo_migrate, a plain copy and not a
// mirror, so pushes to it work, where the starter repository would have
// been made. It then adds, in one commit on the branch main, only the
// build and deploy files the repository lacks (templates.ImportFiles);
// nothing of the team's is overwritten. The repository's own Dockerfile,
// when it has one, is its code: it is built like any pushed commit.
//
// The copy is built and deployed from main, as a starter repository is:
// pushes to main build, and ArgoCD follows main. When the chosen branch is
// another one, main is made from it, unless the repository has a main of
// its own, which stops the install with what to do.

import (
	"context"
	"encoding/base64"
	"net/http"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// importMessage begins the commit that adds an imported repository's
// build files.
func importMessage(template string) string { return "Build files from the " + template + " template" }

// stepImportRepo copies the team's repository once, then adds the files it
// lacks once. The ref records how far it got: "imported", then the commit
// main runs.
func (g *Gateway) stepImportRepo(ctx context.Context, run *templateRun, sp *templateStep, rs *templates.RepoStep) runResult {
	full := rs.Org + "/" + rs.Name
	if sp.Ref == "" {
		// The same checks as any gitea.repo_migrate call: https to public
		// addresses only, no user name or password.
		if err := templates.CheckSourceRepo(rs.Import); err != nil {
			return runResult{state: runFailed, detail: "The repository was not copied: " + sentenceOf(err)}
		}
		if err := g.checkPublicHTTPS(ctx, "source_repo", rs.Import); err != nil {
			return runResult{state: runFailed, detail: "The repository was not copied: " + sentenceOf(err)}
		}
		_, err := g.runTool(ctx, run.Key, "gitea.repo_migrate", map[string]any{"body": map[string]any{
			"clone_addr": rs.Import, "repo_owner": rs.Org, "repo_name": rs.Name, "service": "git",
			"mirror": false, "private": true, "lfs": false, "wiki": false, "issues": false, "pull_requests": false,
			"releases": false, "labels": false, "milestones": false,
			"description": "Copied from " + rs.Import + " for the " + run.Plan.Template + " template (" + repoMarker(run.App) + ")"}})
		if err != nil {
			// Copied by an earlier turn that did not record it?
			cur, gerr := g.runTool(ctx, run.Key, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
			if desc, _ := cur["description"].(string); gerr != nil || !strings.Contains(desc, repoMarker(run.App)) {
				if gerr == nil {
					return runResult{state: runFailed, detail: "Gitea already has a repository called " + full + " that this install did not make, so it was left alone. Remove the install and choose another name."}
				}
				return importFailed(rs.Import, err)
			}
		}
		sp.Ref = "imported"
		sp.Detail = "Copied " + rs.Import + " into " + full + "."
		if err := g.saveRun(run); err != nil {
			return runResult{state: runRunning, ref: sp.Ref, detail: sp.Detail}
		}
	}
	if sp.Ref != "imported" {
		return runResult{state: runDone, ref: sp.Ref, detail: "Your code is in " + full + "."}
	}
	retry := func() runResult {
		return runResult{state: runRunning, ref: sp.Ref, detail: "Gitea could not be read just now; trying again."}
	}
	repo, err := g.runTool(ctx, run.Key, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
	if err != nil {
		return retry()
	}
	src := rs.ImportRef
	if src == "" {
		src, _ = repo["default_branch"].(string)
	}
	if src == "" {
		src = templates.ImportBranch
	}
	message := importMessage(run.Plan.Template)
	branch := func(name string) (string, string, error) {
		b, err := g.runTool(ctx, run.Key, "gitea.repo_get_branch", map[string]any{"owner": rs.Org, "repo": rs.Name, "branch": name})
		if err != nil {
			return "", "", err
		}
		c, _ := b["commit"].(map[string]any)
		msg, _ := c["message"].(string)
		return commitOf(b, "id"), msg, nil
	}
	mainSHA, mainMsg, mainErr := branch(templates.ImportBranch)
	if mainErr != nil && !isNotThere(mainErr) {
		return retry()
	}
	// Added by an earlier turn that did not record it.
	if mainErr == nil && mainSHA != "" && strings.HasPrefix(strings.TrimSpace(mainMsg), message) {
		return runResult{state: runDone, ref: mainSHA, detail: "Your code is in " + full + ", with its build files."}
	}
	srcSHA, _, err := branch(src)
	if isNotThere(err) {
		return runResult{state: runFailed, ref: sp.Ref, detail: "The repository " + rs.Import + " has no branch " + src + ". Remove this install with apps.remove, then install it again with source_ref set to one of its branches, or without source_ref to use its default branch."}
	}
	if err != nil || srcSHA == "" {
		return retry()
	}
	if src != templates.ImportBranch && mainErr == nil {
		if mainSHA == srcSHA {
			// main was made from the branch by an earlier turn.
			return runResult{state: runDone, ref: mainSHA, detail: "Your code is in " + full + ", on the branch main."}
		}
		return runResult{state: runFailed, ref: sp.Ref, detail: "The repository " + rs.Import + " has a branch main as well as " + src + ". Hatchyard builds and deploys the branch main, so it would not run " + src +
			". Merge " + src + " into main, or use main, then remove this install with apps.remove and install it again."}
	}

	readFailed := false
	has := func(p string) (bool, error) {
		_, err := g.runTool(ctx, run.Key, "gitea.repo_get_contents", map[string]any{"owner": rs.Org, "repo": rs.Name, "filepath": p, "ref": src})
		switch {
		case err == nil:
			return true, nil
		case isNotThere(err):
			return false, nil
		}
		readFailed = true
		return false, err
	}
	files, err := templates.ImportFiles(templatesfs.FS, run.Plan.Template, rs, has)
	if readFailed {
		return retry()
	}
	if err != nil {
		return runResult{state: runFailed, ref: sp.Ref, detail: sentenceOf(err)}
	}
	if len(files) == 0 {
		if src != templates.ImportBranch {
			if _, err := g.runTool(ctx, run.Key, "gitea.repo_create_branch", map[string]any{"owner": rs.Org, "repo": rs.Name,
				"body": map[string]any{"new_branch_name": templates.ImportBranch, "old_ref_name": src}}); err != nil {
				return runResult{state: runFailed, ref: sp.Ref, detail: "Gitea did not make the branch main from " + src + ": " + sentenceOf(err)}
			}
		}
		return runResult{state: runDone, ref: srcSHA, detail: "Your code is in " + full + ". It has its own Dockerfile and every build file, so nothing was added."}
	}
	var changes []map[string]any
	var added []string
	for _, f := range files {
		changes = append(changes, map[string]any{"operation": "create", "path": f.Path, "content": base64.StdEncoding.EncodeToString(f.Data)})
		added = append(added, f.Path)
	}
	body := map[string]any{"files": changes, "branch": src, "message": message + ": " + capText(strings.Join(added, ", "), 400)}
	if src != templates.ImportBranch {
		body["new_branch"] = templates.ImportBranch
	}
	out, err := g.runTool(ctx, run.Key, "gitea.repo_change_files", map[string]any{"owner": rs.Org, "repo": rs.Name, "body": body})
	if err != nil {
		return runResult{state: runFailed, ref: sp.Ref, detail: "Gitea did not take the build files: " + sentenceOf(err)}
	}
	sha := commitOf(out, "sha")
	if sha == "" {
		return runResult{state: runFailed, ref: sp.Ref, detail: "Gitea took the build files but did not say which commit it made."}
	}
	return runResult{state: runDone, ref: sha, detail: "Your code is in " + full + "; added " + capText(strings.Join(added, ", "), 300) + ". Its push started the build."}
}

// importBuildWait is how long the first build of an imported repository
// is waited for before one is started.
const importBuildWait = 2 * time.Minute

// startImportBuild starts the first build of an imported repository's
// commit sha when no push started one within importBuildWait, and reports
// whether it did. A copied repository whose default branch is not main
// gets no first build from the build queue's new-repository check, and its
// build-files commit can land before the queue's webhook exists. Only the
// build queue is started this way (Jenkins builds pushes itself), and only
// when it has no build of the commit.
func (g *Gateway) startImportBuild(ctx context.Context, run *templateRun, sp *templateStep, repo, sha string) bool {
	st := planStep(run.Plan, templates.StepRepo, 0)
	if !strings.HasPrefix(sp.Ref, "sha:") || st == nil || st.Repo == nil || st.Repo.Import == "" {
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
	_, err = g.runTool(ctx, run.Key, "builds.start", map[string]any{"repo": repo, "commit": sha, "ref": "refs/heads/" + templates.ImportBranch})
	return err == nil
}

// importFailed is a copy Gitea refused. Gitea answers 422 when it cannot
// clone the address, which for a public host means the repository is
// private or not there: only public repositories are copied for now.
func importFailed(addr string, err error) runResult {
	switch toolStatus(err) {
	case http.StatusUnprocessableEntity, http.StatusNotFound, http.StatusUnauthorized, http.StatusForbidden:
		return runResult{state: runFailed, detail: "The repository " + addr + " could not be copied: it is private, or there is no repository at that address. " +
			"Hatchyard copies public repositories only for now. If the address is right, make the repository public and call templates.install again with the same name; " +
			"if it is wrong, remove this install with apps.remove and install it again with the right address."}
	}
	return toolProblem("Gitea could not copy "+addr, err)
}
