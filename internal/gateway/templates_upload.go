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
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"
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
	// wait is how long take waits for a slot: uploadSlotWait when zero.
	// Tests set it.
	wait time.Duration
}

// take waits for a slot, up to its wait or until ctx ends; done gives it
// back.
func (u *uploadGate) take(ctx context.Context) (done func(), err error) {
	u.once.Do(func() { u.ch = make(chan struct{}, uploadSlots) })
	wait := time.NewTimer(cmp.Or(u.wait, uploadSlotWait))
	defer wait.Stop()
	select {
	case u.ch <- struct{}{}:
		return func() { <-u.ch }, nil
	case <-wait.C:
	case <-ctx.Done():
	}
	return nil, refuse(http.StatusServiceUnavailable, "the server is taking %d other uploads; try again in a minute", uploadSlots)
}

// asServerError is err when it is a refusal already, else a refusal with
// status 500 that says, in plain words, what failed on the server: a
// store's error is not the caller's to fix, and its text is not shown.
func asServerError(what string, err error) error {
	var qe *queueError
	if errors.As(err, &qe) {
		return err
	}
	return refuse(http.StatusInternalServerError, "%s just now; try again in a minute", what)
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
// upload as its first commit on main, before its build files. It answers
// the commit. When the commit fails, the repository this call made is
// deleted again, so a new try with the same name works.
func (g *Gateway) commitInstallUpload(ctx context.Context, keyName string, rs *templates.RepoStep, template, appID string, set *upload.Set, by uploadCommit) (string, error) {
	full := rs.Org + "/" + rs.Name
	unlock, err := g.repoLock(ctx, rs.Org, rs.Name)
	if err != nil {
		return "", err
	}
	defer unlock()
	_, err = g.runTool(ctx, keyName, "gitea.create_org_repo", map[string]any{"org": rs.Org,
		"body": map[string]any{"name": rs.Name, "private": true, "auto_init": false, "default_branch": templates.SiteBranch,
			"description": uploadDescription(template, appID, true)}})
	if err != nil {
		cur, gerr := g.runTool(ctx, keyName, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
		switch {
		case gerr == nil && madeForUpload(cur, appID) && cur["empty"] == true:
			// Gitea made it but its answer was lost: the install appID is
			// this call's, so the repository is too.
		case gerr == nil:
			return "", refuse(http.StatusConflict, "Gitea already has a repository called %s, so the upload was not saved; choose another name", full)
		default:
			return "", refuse(http.StatusBadGateway, "Gitea did not create the repository %s, so the upload was not saved: %s", full, sentenceOf(err))
		}
	}
	sha, err := g.commitFiles(ctx, keyName, rs.Org, rs.Name, templates.SiteBranch, "", createOps(set), by)
	if err != nil {
		g.removeUploadRepo(ctx, keyName, rs, appID)
		// The repository goes with the commit, landed or not.
		return "", refuse(http.StatusBadGateway, "Gitea did not take the upload, so it was not saved: %s", sentenceOf(err))
	}
	return sha, nil
}

// madeForUpload reports whether the repository cur (as gitea.repo_get
// answers it) is one commitInstallUpload made for the install appID and
// has not finished: its description carries both marks.
func madeForUpload(cur map[string]any, appID string) bool {
	desc := strOf(cur, "description")
	return strings.Contains(desc, repoMarker(appID)) && strings.Contains(desc, templates.CopyingMarker)
}

// removeUploadRepo deletes the repository commitInstallUpload made for
// the install appID when its upload could not be committed: only when it
// is madeForUpload, so it is the one this call made and nothing else.
func (g *Gateway) removeUploadRepo(ctx context.Context, keyName string, rs *templates.RepoStep, appID string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uploadCheckWait)
	defer cancel()
	cur, err := g.runTool(ctx, keyName, "gitea.repo_get", map[string]any{"owner": rs.Org, "repo": rs.Name})
	if err != nil || !madeForUpload(cur, appID) {
		return
	}
	if _, err := g.runTool(ctx, keyName, "gitea.repo_delete", map[string]any{"owner": rs.Org, "repo": rs.Name}); err != nil {
		g.templateLog().WarnContext(ctx, "uploads: the repository of a failed upload could not be deleted", "repo", rs.Org+"/"+rs.Name, "err", err.Error())
	}
}

// repoLocks serialise the commits the gateway makes to one repository for
// a caller (an upload, an upload session's finish, sites.publish, an
// install's first commit), so each reads the branch, commits, and reads it
// back without another of them in between.
type repoLocks struct {
	mu sync.Mutex
	m  map[string]*repoLockEntry
}

// repoLockEntry is one repository's lock, and how many hold or wait for
// it, so an unused one is dropped.
type repoLockEntry struct {
	ch    chan struct{}
	users int
}

// repoLock waits, until ctx ends, for org/repo's lock (any case); unlock
// gives it back.
func (g *Gateway) repoLock(ctx context.Context, org, repo string) (unlock func(), err error) {
	l := &g.repoLocks
	key := strings.ToLower(org + "/" + repo)
	l.mu.Lock()
	if l.m == nil {
		l.m = map[string]*repoLockEntry{}
	}
	e := l.m[key]
	if e == nil {
		e = &repoLockEntry{ch: make(chan struct{}, 1)}
		l.m[key] = e
	}
	e.users++
	l.mu.Unlock()
	drop := func() {
		l.mu.Lock()
		if e.users--; e.users == 0 {
			delete(l.m, key)
		}
		l.mu.Unlock()
	}
	select {
	case e.ch <- struct{}{}:
		return func() { <-e.ch; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, refuse(http.StatusServiceUnavailable, "another change to %s/%s is being saved; try again in a minute", org, repo)
	}
}

// unconfirmedError is a commit Gitea's answer to was lost, and that the
// branch does not show: it may still land.
type unconfirmedError struct{ err error }

func (e *unconfirmedError) Error() string { return e.err.Error() }
func (e *unconfirmedError) Unwrap() error { return e.err }

// uploadFailure is the refusal of a failed commit: refused says what a
// commit Gitea refused left, and a commit it did not confirm says to look
// before trying again.
func uploadFailure(err error, refused string) error {
	var ue *unconfirmedError
	if errors.As(err, &ue) {
		return refuse(http.StatusGatewayTimeout, "Gitea did not confirm the upload (%s); check the site's latest commit with builds.list or apps.get before uploading again", strings.TrimSuffix(sentenceOf(ue.err), "."))
	}
	return refuse(http.StatusBadGateway, "%s: %s", refused, sentenceOf(err))
}

// refusedByGitea reports whether err is Gitea's own refusal of a call (a
// 4xx answer), so nothing was saved. A 5xx answer may come from a proxy
// in front of a Gitea that went on and saved it.
func refusedByGitea(err error) bool {
	var te *toolStatusError
	if errors.As(err, &te) {
		return te.status >= 400 && te.status < 500
	}
	var nt *notThereError
	return errors.As(err, &nt)
}

// commitFiles commits ops on branch of org/repo as by, on top of base
// (the branch's head when the ops were made; "" for an empty repository's
// first commit), and answers the commit. Callers hold the repository's
// lock (repoLock). The message ends with a trailer (uploadIDTrailer)
// carrying a random id of this call. Gitea's answer may be lost while the
// commit is saved: it lists every file, which can be over the gateway's
// answer cap (MaxUpstreamBody), or it comes after the wait. So unless
// Gitea refused the commit, the branch is read back (committedOnto): a
// head with this call's message, trailer and all, on top of base is this
// commit. Else the error is an unconfirmedError.
func (g *Gateway) commitFiles(ctx context.Context, keyName, org, repo, branch, base string, ops []map[string]any, by uploadCommit) (string, error) {
	id := make([]byte, uploadMarkerBytes)
	if _, err := rand.Read(id); err != nil {
		return "", err
	}
	message := by.message + "\n\n" + uploadIDTrailer + ": " + hex.EncodeToString(id)
	out, err := g.runToolWait(ctx, keyName, "gitea.repo_change_files", map[string]any{"owner": org, "repo": repo,
		"body": map[string]any{"files": ops, "branch": branch, "message": message, "author": by.author, "committer": by.author}}, uploadCommitWait)
	if err == nil {
		if sha := commitOf(out, "sha"); sha != "" {
			return sha, nil
		}
		err = errors.New("Gitea did not say which commit it made")
	}
	if refusedByGitea(err) {
		return "", err
	}
	if sha, ok := g.committedOnto(ctx, keyName, org, repo, branch, base, message); ok {
		return sha, nil
	}
	return "", &unconfirmedError{err: err}
}

// committedOnto answers branch's head when it is a commit with exactly
// message whose only parent is base (or with no parent, when base is
// ""): the commit commitFiles asked for.
func (g *Gateway) committedOnto(ctx context.Context, keyName, org, repo, branch, base, message string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), uploadCheckWait)
	defer cancel()
	head, msg, err := g.branchHead(ctx, keyName, &templates.RepoStep{Org: org, Name: repo}, branch)
	if err != nil || head == "" || head == base || strings.TrimSpace(msg) != strings.TrimSpace(message) {
		return "", false
	}
	c, err := g.runTool(ctx, keyName, "gitea.repo_get_single_commit", map[string]any{"owner": org, "repo": repo, "sha": head})
	if err != nil {
		return "", false
	}
	parents, _ := c["parents"].([]any)
	if base == "" {
		return head, len(parents) == 0
	}
	if len(parents) != 1 {
		return "", false
	}
	p, _ := parents[0].(map[string]any)
	return head, strOf(p, "sha") == base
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
			return runResult{state: runFailed, detail: "The repository " + full + " with your upload is gone from Gitea, or is not this install's.",
				next: "Remove this install with apps.remove and install it again."}
		}
		if err != nil {
			return runResult{state: runRunning, detail: "Gitea could not be read just now; trying again."}
		}
		sp.Ref = refFiles + rs.Upload
		if err := g.saveRun(run); err != nil {
			return runResult{state: runRunning, ref: sp.Ref, detail: sp.Detail}
		}
		fallthrough
	case strings.HasPrefix(sp.Ref, refFiles):
		return g.addImportFiles(ctx, run, sp, rs, templates.SiteBranch, strings.TrimPrefix(sp.Ref, refFiles))
	}
	return runResult{state: runDone, ref: sp.Ref, detail: "Your files are in " + full + "."}
}
