package builds

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/obs"
)

// maxAnswer caps what the queue reads of one answer from Gitea or ArgoCD.
const maxAnswer = 4 << 20

// maxErrorText caps the text of an error answer kept in a build's message.
const maxErrorText = 1000

// noRedirects never follows a redirect, so a token is sent to the host it
// was meant for only.
var noRedirects = &http.Client{
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// apiError is an answer outside 2xx.
type apiError struct {
	what   string
	status int
	body   string
}

func (e *apiError) Error() string {
	msg := fmt.Sprintf("%s answered %d", e.what, e.status)
	if e.body != "" {
		msg += ": " + e.body
	}
	return msg
}

func statusOf(err error) int {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae.status
	}
	return 0
}

// call sends one JSON request with an Authorization header and decodes a
// 2xx answer into out (when not nil). The token never goes into an error.
func call(ctx context.Context, h *http.Client, what, method, u, auth string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	obs.SetRequestHeader(req)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	if h == nil {
		h = noRedirects
	}
	resp, err := h.Do(req)
	if err != nil {
		return fmt.Errorf("%s could not be reached", what)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &apiError{what: what, status: resp.StatusCode, body: clip(answerText(data), maxErrorText)}
	}
	if out == nil {
		return nil
	}
	if s, ok := out.(*[]byte); ok {
		*s = data
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("%s gave an answer that could not be read", what)
	}
	return nil
}

// gitea is the stack's Gitea API.
type gitea struct {
	base string // https://gitea.<domain>
	http *http.Client
}

func (g gitea) url(p string, q url.Values) string {
	u := strings.TrimRight(g.base, "/") + "/api/v1" + p
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func repoPath(repo string) string {
	org, name, _ := strings.Cut(repo, "/")
	return "/repos/" + url.PathEscape(org) + "/" + url.PathEscape(name)
}

// rawFile reads one file of a commit; found is false for a 404.
func (g gitea) rawFile(ctx context.Context, token, repo, file, ref string) (data []byte, found bool, err error) {
	err = call(ctx, g.http, "Gitea", "GET", g.url(repoPath(repo)+"/raw/"+url.PathEscape(file), url.Values{"ref": {ref}}), "token "+token, nil, &data)
	if statusOf(err) == http.StatusNotFound {
		return nil, false, nil
	}
	return data, err == nil, err
}

// postStatus sets a commit status; description is cut to Gitea's limit.
func (g gitea) postStatus(ctx context.Context, token, repo, sha, state, contextName, description string) error {
	description = clip(description, 250)
	body := map[string]string{"state": state, "context": contextName, "description": description}
	return call(ctx, g.http, "Gitea", "POST", g.url(repoPath(repo)+"/statuses/"+url.PathEscape(sha), nil), "token "+token, body, nil)
}

// giteaRepo is what the queue reads of a repository.
type giteaRepo struct {
	FullName      string `json:"full_name"`
	DefaultBranch string `json:"default_branch"`
	Description   string `json:"description"`
	Empty         bool   `json:"empty"`
	Archived      bool   `json:"archived"`
}

func (g gitea) repo(ctx context.Context, token, repo string) (giteaRepo, error) {
	var out giteaRepo
	err := call(ctx, g.http, "Gitea", "GET", g.url(repoPath(repo), nil), "token "+token, nil, &out)
	return out, err
}

// branchHead is the commit a branch points at.
func (g gitea) branchHead(ctx context.Context, token, repo, branch string) (string, error) {
	var out struct {
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if err := call(ctx, g.http, "Gitea", "GET", g.url(repoPath(repo)+"/branches/"+url.PathEscape(branch), nil), "token "+token, nil, &out); err != nil {
		return "", err
	}
	return out.Commit.ID, nil
}

// orgRepos lists an organisation's repositories, at most 1000.
func (g gitea) orgRepos(ctx context.Context, token, org string) ([]giteaRepo, error) {
	var all []giteaRepo
	for page := 1; page <= 20; page++ {
		var batch []giteaRepo
		q := url.Values{"limit": {"50"}, "page": {strconv.Itoa(page)}}
		if err := call(ctx, g.http, "Gitea", "GET", g.url("/orgs/"+url.PathEscape(org)+"/repos", q), "token "+token, nil, &batch); err != nil {
			return nil, err
		}
		all = append(all, batch...)
		if len(batch) < 50 {
			break
		}
	}
	return all, nil
}

type giteaHook struct {
	ID     int64             `json:"id"`
	Config map[string]string `json:"config"`
}

func (g gitea) hooks(ctx context.Context, token, repo string) ([]giteaHook, error) {
	var out []giteaHook
	err := call(ctx, g.http, "Gitea", "GET", g.url(repoPath(repo)+"/hooks", url.Values{"limit": {"50"}}), "token "+token, nil, &out)
	return out, err
}

// createHook adds a push webhook that signs each delivery with secret.
func (g gitea) createHook(ctx context.Context, token, repo, target, secret string) error {
	body := map[string]any{
		"type": "gitea", "active": true, "events": []string{"push"},
		"config": map[string]string{"url": target, "content_type": "json", "http_method": "post", "secret": secret},
	}
	return call(ctx, g.http, "Gitea", "POST", g.url(repoPath(repo)+"/hooks", nil), "token "+token, body, nil)
}

// argo is the stack's ArgoCD API.
type argo struct {
	base string // https://argocd.<domain>
	http *http.Client
}

func (a argo) appURL(name, suffix string) string {
	return strings.TrimRight(a.base, "/") + "/api/v1/applications/" + url.PathEscape(name) + suffix
}

// application is what the queue reads of an ArgoCD application.
type application struct {
	Metadata struct {
		Name        string            `json:"name"`
		Annotations map[string]string `json:"annotations"`
	} `json:"metadata"`
	Spec struct {
		Destination struct {
			Namespace string `json:"namespace"`
		} `json:"destination"`
		Source *struct {
			RepoURL        string          `json:"repoURL"`
			TargetRevision string          `json:"targetRevision"`
			Chart          string          `json:"chart"`
			Helm           json.RawMessage `json:"helm"`
			Kustomize      *struct {
				Images []string `json:"images"`
			} `json:"kustomize"`
		} `json:"source"`
		Sources []json.RawMessage `json:"sources"`
	} `json:"spec"`
	Status struct {
		Sync struct {
			Status   string `json:"status"`
			Revision string `json:"revision"`
		} `json:"sync"`
		History        []deployRecord `json:"history"`
		OperationState *struct {
			// Phase is Running while a sync is under way.
			Phase      string        `json:"phase"`
			SyncResult *deployRecord `json:"syncResult"`
		} `json:"operationState"`
	} `json:"status"`
}

// deployRecord is what one deploy of an application applied: the commit
// and the source as it was (status.history[], operationState.syncResult).
type deployRecord struct {
	Revision string `json:"revision"`
	Source   *struct {
		Kustomize *struct {
			Images []string `json:"images"`
		} `json:"kustomize"`
	} `json:"source"`
}

// deployed is the commit application a last deployed and the kustomize
// images it ran: its newest history entry, else its last sync's result;
// "" when it never deployed. status.sync.revision is where its spec points
// now, not what runs.
func (a application) deployed() (string, []string) {
	var r *deployRecord
	if h := a.Status.History; len(h) > 0 {
		r = &h[len(h)-1]
	} else if op := a.Status.OperationState; op != nil && op.SyncResult != nil {
		r = op.SyncResult
	}
	if r == nil {
		return "", nil
	}
	var images []string
	if r.Source != nil && r.Source.Kustomize != nil {
		images = append(images, r.Source.Kustomize.Images...)
	}
	return r.Revision, images
}

// list reads every application the token may see.
func (a argo) list(ctx context.Context, token string) ([]application, error) {
	var out struct {
		Items []application `json:"items"`
	}
	err := call(ctx, a.http, "ArgoCD", "GET", strings.TrimRight(a.base, "/")+"/api/v1/applications", "Bearer "+token, nil, &out)
	return out.Items, err
}

func (a argo) get(ctx context.Context, token, name string) (application, error) {
	var out application
	err := call(ctx, a.http, "ArgoCD", "GET", a.appURL(name, ""), "Bearer "+token, nil, &out)
	return out, err
}

func (a argo) patch(ctx context.Context, token, name string, patch any) error {
	p, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return call(ctx, a.http, "ArgoCD", "PATCH", a.appURL(name, ""), "Bearer "+token, map[string]string{"patch": string(p), "patchType": "merge"}, nil)
}

// sync starts a sync. ArgoCD answers 400 "another operation is already in
// progress" when the patch itself started one, which is the outcome
// wanted.
func (a argo) sync(ctx context.Context, token, name string) (already bool, err error) {
	err = call(ctx, a.http, "ArgoCD", "POST", a.appURL(name, "/sync"), "Bearer "+token, map[string]bool{"prune": false}, nil)
	var ae *apiError
	if errors.As(err, &ae) && ae.status == http.StatusBadRequest && strings.Contains(ae.body, "already in progress") {
		return true, nil
	}
	return false, err
}

// repoUnreachable: ArgoCD refused a change of the application because its
// repo server could not reach the application's repository just then
// (ArgoCD tests the repository on every change of an application). The
// repository's name, certificate or credential is not usable from inside
// ArgoCD yet: a certificate still being issued, a trusted CA not yet
// mounted, Gitea restarting.
func repoUnreachable(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.status == http.StatusBadRequest && strings.Contains(ae.body, "repository not accessible")
}

// answerText is the readable part of an error answer: the "message" (or
// "error") of a JSON answer, as Gitea and ArgoCD send it, so the stored
// text has no JSON escapes; else the answer as it came.
func answerText(data []byte) string {
	var j struct {
		Message string `json:"message"`
		Error   string `json:"error"`
	}
	if json.Unmarshal(data, &j) == nil {
		if m := strings.TrimSpace(j.Message); m != "" {
			return m
		}
		if m := strings.TrimSpace(j.Error); m != "" {
			return m
		}
	}
	return strings.TrimSpace(strings.ToValidUTF8(string(data), ""))
}

// clipMark stands where clip took text out.
const clipMark = " [...] "

// clip shortens text to at most max characters. It keeps the start (what
// was being done) and the end (where an upstream error names its cause)
// and takes out the middle, at spaces where it can, marked with clipMark.
func clip(text string, max int) string {
	r := []rune(text)
	if len(r) <= max {
		return text
	}
	keep := max - len([]rune(clipMark))
	if keep < 2 {
		return string(r[:max])
	}
	head, tail := r[:keep/2], r[len(r)-(keep-keep/2):]
	// Cut at a space when one is near, so no word is cut in two.
	if i := lastIndex(head, ' '); i >= len(head)*4/5 {
		head = head[:i]
	}
	if i := index(tail, ' '); i >= 0 && i <= len(tail)/5 {
		tail = tail[i+1:]
	}
	return strings.TrimRight(string(head), " ") + clipMark + strings.TrimLeft(string(tail), " ")
}

func index(r []rune, c rune) int {
	for i, x := range r {
		if x == c {
			return i
		}
	}
	return -1
}

func lastIndex(r []rune, c rune) int {
	for i := len(r) - 1; i >= 0; i-- {
		if r[i] == c {
			return i
		}
	}
	return -1
}
