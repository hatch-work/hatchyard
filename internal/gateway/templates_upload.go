package gateway

// A website install from the team's uploaded files (templates.install's
// files, or the console's POST /api/templates/install-files): the files
// are checked (package upload), then committed at once, while the install
// is asked for, as the first commit of a new repository yard/<name> on
// main, with the message "Uploaded by <who>". Nothing of the upload is
// kept anywhere else: the run records only that commit (RepoStep.Upload),
// so a restart carries on from it like any other step.
//
// The repository is marked as copying (templates.CopyingMarker) until its
// build files are in, so the build queue does not build the upload alone.
// The run's repository step then adds, in one commit on top, only the
// build and deploy files the upload lacks, exactly as for a copied
// repository (addImportFiles): the upload's own Dockerfile wins. Then the
// first build, the scans and the blue/green deploy at the usual address
// are the same as a starter's.

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"unicode"

	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
)

// uploadGate bounds the console's uploads read and committed at once
// (uploadSlots), so their memory is bounded. An AI's upload comes in an
// MCP message, already bounded by MaxRequestBody.
type uploadGate struct {
	once sync.Once
	ch   chan struct{}
}

// take waits for a slot until ctx ends; done gives it back.
func (u *uploadGate) take(ctx context.Context) (done func(), err error) {
	u.once.Do(func() { u.ch = make(chan struct{}, uploadSlots) })
	select {
	case u.ch <- struct{}{}:
		return func() { <-u.ch }, nil
	case <-ctx.Done():
		return nil, refuse(http.StatusServiceUnavailable, "other uploads are being saved just now; try again in a minute")
	}
}

// uploadCommit is who an upload's commit names: its message and its
// author.
type uploadCommit struct {
	message string
	author  map[string]any
}

// uploadByKey is the commit of an upload an AI sent with its key, named
// as audit records name the caller: the key's name, or the member a
// signed-in AI acts for.
func uploadByKey(keyName string) uploadCommit {
	return uploadCommit{message: uploadedBy + keyName, author: commitAuthor(keyName)}
}

// uploadByMember is the commit of an upload a console member sent.
func uploadByMember(member string) uploadCommit {
	return uploadCommit{message: uploadedFromConsoleBy + member, author: commitAuthor(member)}
}

// cleanRequestedBy is the console member's name as a commit names it:
// without control characters, trimmed, at most maxUploadMember characters.
// Empty when nothing is left.
func cleanRequestedBy(s string) string {
	s = strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == unicode.ReplacementChar {
			return -1
		}
		return r
	}, s))
	if r := []rune(s); len(r) > maxUploadMember {
		s = strings.TrimSpace(string(r[:maxUploadMember]))
	}
	return s
}

// checkUploadDeploy refuses an upload whose deploy/ files hold a kind the
// install's ArgoCD project would refuse, as sites.publish does.
func checkUploadDeploy(set *upload.Set) error {
	for _, f := range set.Files {
		if err := checkDeployFile(f.Path, f.Data); err != nil {
			return refuse(http.StatusBadRequest, "%s", err.Error())
		}
	}
	return nil
}

// createOps are the Gitea operations that create every file of the set.
func createOps(set *upload.Set) []map[string]any {
	ops := make([]map[string]any, 0, len(set.Files))
	for _, f := range set.Files {
		ops = append(ops, map[string]any{"operation": "create", "path": f.Path, "content": base64.StdEncoding.EncodeToString(f.Data)})
	}
	return ops
}

// commitInstallUpload makes the install's repository and commits the
// upload as its first commit on main, before its build files. A
// repository of that name this install made already (a call that failed
// after making it) is used if it is still empty. It answers the commit.
func (g *Gateway) commitInstallUpload(ctx context.Context, keyName string, rs *templates.RepoStep, template, appID string, set *upload.Set, by uploadCommit) (string, error) {
	full := rs.Org + "/" + rs.Name
	_, err := g.runTool(ctx, keyName, "gitea.create_org_repo", map[string]any{"org": rs.Org,
		"body": map[string]any{"name": rs.Name, "private": true, "auto_init": false, "default_branch": templates.SiteBranch,
			"description": importDescription("", template, appID, true)}})
	if err != nil {
		cur, gerr := g.runTool(ctx, keyName, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
		if gerr != nil || !strings.Contains(strOf(cur, "description"), repoMarker(appID)) || cur["empty"] != true {
			if gerr == nil {
				return "", refuse(http.StatusConflict, "Gitea already has a repository called %s, so the upload was not saved; choose another name", full)
			}
			return "", fmt.Errorf("Gitea did not create the repository %s, so the upload was not saved: %s", full, sentenceOf(err))
		}
	}
	out, err := g.runTool(ctx, keyName, "gitea.repo_change_files", map[string]any{"owner": rs.Org, "repo": rs.Name,
		"body": map[string]any{"files": createOps(set), "branch": templates.SiteBranch, "message": by.message, "author": by.author, "committer": by.author}})
	if err != nil {
		return "", fmt.Errorf("Gitea did not take the upload, so it was not saved: %s", sentenceOf(err))
	}
	sha := commitOf(out, "sha")
	if sha == "" {
		return "", errors.New("Gitea took the upload but did not say which commit it made")
	}
	return sha, nil
}

// stepUploadRepo adds the files the upload lacks on top of its commit,
// once, then makes main the default branch. The ref records how far it
// got: "files:<upload commit>", then the commit main runs.
func (g *Gateway) stepUploadRepo(ctx context.Context, run *templateRun, sp *templateStep, rs *templates.RepoStep) runResult {
	full := rs.Org + "/" + rs.Name
	switch {
	case sp.Ref == "":
		cur, err := g.runTool(ctx, run.Key, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
		if isNotThere(err) || err == nil && !strings.Contains(strOf(cur, "description"), repoMarker(run.App)) {
			return runResult{state: runFailed, detail: "The repository " + full + " with your upload is gone from Gitea, or is not this install's. Remove this install with apps.remove and install it again."}
		}
		if err != nil {
			return runResult{state: runRunning, detail: "Gitea could not be read just now; trying again."}
		}
		sp.Ref = "files:" + rs.Upload
		if err := g.saveRun(run); err != nil {
			return runResult{state: runRunning, ref: sp.Ref, detail: sp.Detail}
		}
		fallthrough
	case strings.HasPrefix(sp.Ref, "files:"):
		return g.addImportFiles(ctx, run, sp, rs, templates.SiteBranch, strings.TrimPrefix(sp.Ref, "files:"))
	}
	return runResult{state: runDone, ref: sp.Ref, detail: "Your files are in " + full + "."}
}
