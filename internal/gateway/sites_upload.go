package gateway

// sites.upload, and the console's POST /api/sites/upload-files: a new
// upload replaces a site's files in one commit on its branch. Files the
// upload does not hold are deleted, except what Hatchyard owns (deploy/
// and .hatchyard/, templates.KeptOnUpload). An upload without a
// Dockerfile of its own (in any case) gets the template's build files
// (templates.BuildFiles), in place of any earlier ones. The site's files
// are listed with Gitea's tree API (gitea.get_tree), as the caller, like
// sites.publish's calls. The push builds and deploys the commit as any
// push does; sites.upload's answer carries the build (appbuild.go). Code
// the template does not take is refused first (refuseCodeUpload): a
// server app without a Dockerfile, a server app for a website, code
// without the Dockerfile a template builds.

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// SitesUploadTool replaces a site's files with an upload.
const SitesUploadTool = "sites.upload"

// uploadFilesHelp is how files are sent, for the tools' descriptions.
var uploadFilesHelp = fmt.Sprintf("files is a list of {path, content, encoding}: path is relative, with / between folders (no leading /, no .., at most %d bytes and %d levels deep); "+
	"content is the file's text with encoding %s (the default), or its bytes in base64 with encoding %s, for images and other binary files. "+
	"At most %d files, %d MB a file and %d MB in all; one call must also fit in one MCP message of %d MB: under about %d KB of files as sent (base64 counts as sent), send them in one call; above that, send them in parts with "+SitesUploadBeginTool+". "+
	"Archives (.zip, .tar.gz and the like) are never expanded: send the files inside them. %s are dropped, and secret files (%s, matched in any case; %s public keys are kept) "+
	"are never committed: the answer lists what was skipped and the names, never the values, of a .env file's settings, to set as secrets.",
	upload.MaxPathBytes, upload.MaxDepth, upload.EncodingUTF8, upload.EncodingBase64,
	upload.MaxFiles, upload.MaxFileBytes>>20, upload.MaxTotalBytes>>20, MaxRequestBody>>20, uploadPartBytes>>10,
	strings.Join(upload.IgnoredNames, ", "), strings.Join(upload.SecretPatterns(), ", "), upload.PublicKeySuffix)

// uploadFilesSchema is the JSON schema of files.
var uploadFilesSchema = `{"type":"array","maxItems":` + strconv.Itoa(upload.MaxFiles) + `,"description":"The site's files","items":{"type":"object","properties":{` +
	`"path":{"type":"string","description":"The file's path, relative, such as index.html or img/logo.png"},` +
	`"content":{"type":"string","description":"The file's text, or its bytes in base64"},` +
	`"encoding":{"type":"string","enum":["` + upload.EncodingUTF8 + `","` + upload.EncodingBase64 + `"],"description":"` + upload.EncodingUTF8 + ` (the default) or ` + upload.EncodingBase64 + `"}` +
	`},"required":["path","content"],"additionalProperties":false}}`

// uploadPartFilesSchema is uploadFilesSchema with a piece's offset and
// more, which only sites.upload_part takes.
var uploadPartFilesSchema = strings.Replace(uploadFilesSchema, `},"required":["path","content"]`,
	`,"offset":{"type":"integer","minimum":0,"description":"For a piece of a file: the bytes of the file sent before this piece; 0 for the first"},`+
		`"more":{"type":"boolean","description":"For a piece of a file: true on every piece but the last"}`+
		`},"required":["path","content"]`, 1)

func sitesUploadTool(g *Gateway) Tool {
	return Tool{
		Name: SitesUploadTool,
		Description: "Replace all the files of a website (an install of the website template, or another template built from one repository) with a new upload, in one commit on its main branch: " +
			"files the upload does not hold are deleted, except Hatchyard's own " + strings.Join(templates.HatchyardFolders, " and ") + ". " +
			"An upload without a Dockerfile gets the template's build files (of " + strings.Join(templates.BuildFiles, ", ") + ", those it has), in place of any earlier ones. " +
			"The push builds and scans it as any push does, and it goes live through its change: the answer has change, state and goes_live_at. " + model.ChangeWaitsNote + " The answer's build is the build of the upload's commit (state waiting when it has not started within seconds); " +
			"follow it with apps.get, whose build shows its state and, when it failed, the end of its log (the site keeps the version before). " +
			"The website template serves files: an npm project with a build script is built first, and an upload that looks like a server app rather than a website is refused, with what to do instead. " +
			"An install of the app or app-postgres template builds the upload's own Dockerfile: an upload without one is refused, and its server keeps listening on the port in PORT, which an upload does not change. " +
			"It is refused while the site is still being set up. To change a few files, use sites.publish. " +
			"app is the install's name (from apps.list or hatchyard.where) or its id. " + uploadFilesHelp +
			" It needs gitea:write and builds:build as well.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{` +
			`"app":{"type":"string","description":"The install's name, from apps.list or hatchyard.where, such as acme, or its id"},` +
			`"files":` + uploadFilesSchema + `,` +
			`"message":{"type":"string","description":"The commit message; Uploaded by <you> when left out"}` +
			`},"required":["app","files"],"additionalProperties":false}`),
		Handler: func(ctx HandlerContext, args json.RawMessage) (json.RawMessage, error) {
			var in struct {
				App     string        `json:"app"`
				Files   []upload.File `json:"files"`
				Message string        `json:"message"`
			}
			if err := strictJSON(args, &in); err != nil {
				return nil, errors.New("the arguments must be app, files (a list of {path, content, encoding}) and message")
			}
			c := ctxOf(ctx)
			key, _ := keyFrom(c)
			if err := checkSiteGrants(key); err != nil {
				return nil, err
			}
			set, err := upload.FromFiles(in.Files)
			if err != nil {
				return nil, refuse(http.StatusBadRequest, "%s", err.Error())
			}
			res, err := g.uploadToSite(c, key, in.App, set, in.Message)
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		},
	}
}

// checkSiteGrants refuses a key without the grants an upload to a site
// needs besides its scope.
func checkSiteGrants(key Key) error {
	if !holdsGrants(key, siteGrants...) {
		return refuse(http.StatusForbidden, "%s changes code, so this key needs %s as well as sites:publish. A team admin gives them, or use a developer's key", SitesUploadTool, strings.Join(siteGrants, " and "))
	}
	return nil
}

// uploadToSite commits set as the files of the site app (its name or
// id) for key, with message or the plain one: what sites.upload and
// sites.upload_finish both do.
func (g *Gateway) uploadToSite(ctx context.Context, key Key, app string, set *upload.Set, message string) (UploadResult, error) {
	if err := checkSiteGrants(key); err != nil {
		return UploadResult{}, err
	}
	by := uploadByKey(key.Name)
	if message != "" {
		var err error
		if by.message, err = siteMessage(message, nil); err != nil {
			return UploadResult{}, err
		}
	}
	a, err := g.siteApp(ctx, app)
	if err != nil {
		return UploadResult{}, err
	}
	res, err := g.replaceSiteFiles(ctx, key.Name, a, set, by)
	if err != nil {
		return UploadResult{}, err
	}
	res.Build = g.uploadBuild(ctx, key.Name, res.Repo, res.Commit, a.Name)
	return res, nil
}

// replaceSiteFiles commits set as the site's files, in one commit, as by.
func (g *Gateway) replaceSiteFiles(ctx context.Context, keyName string, a App, set *upload.Set, by uploadCommit) (UploadResult, error) {
	s, err := g.siteOf(ctx, keyName, a, uploadTools)
	if err != nil {
		return UploadResult{}, err
	}
	if err := checkUploadDeploy(set); err != nil {
		return UploadResult{}, err
	}
	if err := refuseCodeUpload(s.tmpl, set); err != nil {
		return UploadResult{}, err
	}
	tg := s.target
	unlock, err := g.repoLock(ctx, tg.org, tg.repo)
	if err != nil {
		return UploadResult{}, err
	}
	defer unlock()
	base, _, err := g.branchHead(ctx, keyName, &templates.RepoStep{Org: tg.org, Name: tg.repo}, s.branch)
	if err != nil || base == "" {
		return UploadResult{}, refuse(http.StatusBadGateway, "the branch %s of %s could not be read, so nothing was changed: %s", s.branch, tg.full(), sentenceOf(orNoHead(err)))
	}
	tree, err := g.repoTree(ctx, keyName, tg.org, tg.repo, base)
	if err != nil {
		return UploadResult{}, err
	}
	starter := ""
	if s.tmpl.Source != nil {
		starter = s.tmpl.Source.Starter
	}
	ops, err := replaceOps(set, tree, s.tmpl.Name, starter)
	if err != nil {
		return UploadResult{}, err
	}
	sha := base // the site holds these files already: nothing to commit
	if len(ops) > 0 {
		if sha, err = g.commitFiles(ctx, keyName, tg.org, tg.repo, s.branch, base, ops, by); err != nil {
			return UploadResult{}, uploadFailure(err, "Gitea did not take the upload, so the site's files are as they were")
		}
	}
	g.audit(ctx, keyName, SitesUploadTool, fmt.Sprintf(`{"app":%q,"name":%q,"repo":%q,"commit":%q,"files":%d,"changes":%d}`, a.ID, a.Name, tg.full(), sha, len(set.Files), len(ops)), StatusOK, "")
	res := set.Result(tg.full(), sha)
	res.Done = len(ops) == 0 // nothing changed: nothing to wait for
	if len(ops) > 0 {
		// The commit goes live through its change, opened as the caller.
		ch, err := g.OpenCodeChange(ctx, CodePush{Repo: tg.full(), Commit: sha, Ref: "refs/heads/" + s.branch})
		if err != nil {
			return UploadResult{}, fmt.Errorf("the files are committed (%s), but their change could not be opened: %w", shortCommit(sha), err)
		}
		ans := model.AnswerOf(ch)
		res.Change, res.State, res.StateWords, res.GoesLiveAt = ans.Change, ans.State, ans.Words, ans.GoesLiveAt
		res.Done = ch.State == model.ChangeLive
	}
	return res, nil
}

// orNoHead is err, or the error of a branch that has no commit.
func orNoHead(err error) error {
	if err == nil {
		return errors.New("it has no commit")
	}
	return err
}

// treePages calls each with every entry of the Gitea tree sha in
// org/repo (a commit, a branch or a folder's tree), page by page: all of
// its files and folders when recursive, else only its own entries. A tree
// over treeMaxPages pages is refused.
func (g *Gateway) treePages(ctx context.Context, keyName, org, repo, sha string, recursive bool, each func(e map[string]any)) error {
	seen := 0
	for page := 1; page <= treeMaxPages; page++ {
		out, err := g.runTool(ctx, keyName, "gitea.get_tree", map[string]any{"owner": org, "repo": repo, "sha": sha, "recursive": recursive, "page": page, "per_page": treePageSize})
		if err != nil {
			return refuse(http.StatusBadGateway, "the files of %s/%s could not be listed, so nothing was changed: %s", org, repo, sentenceOf(err))
		}
		list, _ := out["tree"].([]any)
		for _, x := range list {
			e, _ := x.(map[string]any)
			each(e)
		}
		seen += len(list)
		if len(list) == 0 || seen >= int(numOf(out["total_count"])) {
			return nil
		}
	}
	return refuse(http.StatusConflict, "%s/%s holds more than %d files and folders, more than an upload can replace; change it with Git", org, repo, treeMaxPages*treePageSize)
}

// repoTree is every file of org/repo at ref, by path, with its blob's id.
func (g *Gateway) repoTree(ctx context.Context, keyName, org, repo, ref string) (map[string]string, error) {
	files := map[string]string{}
	err := g.treePages(ctx, keyName, org, repo, ref, true, func(e map[string]any) {
		if strOf(e, "type") == treeBlob {
			files[strOf(e, "path")] = strOf(e, "sha")
		}
	})
	return files, err
}

// The kinds of a Gitea tree's entries.
const (
	treeBlob = "blob"
	treeDir  = "tree"
)

// treeFiles answers whether files are in a repository at a commit,
// reading only the folders on the way to them, one level at a time, with
// Gitea's tree API: never a file's content, nor the whole tree.
type treeFiles struct {
	g                   *Gateway
	ctx                 context.Context
	key, org, repo, ref string
	dirs                map[string]map[string]treeEntry
}

// treeEntry is one entry of a folder: its kind and its id.
type treeEntry struct{ kind, sha string }

func (g *Gateway) treeFiles(ctx context.Context, key, org, repo, ref string) *treeFiles {
	return &treeFiles{g: g, ctx: ctx, key: key, org: org, repo: repo, ref: ref, dirs: map[string]map[string]treeEntry{}}
}

// dir is the entries of folder ("" for the top), by name; empty when there
// is no such folder.
func (t *treeFiles) dir(folder string) (map[string]treeEntry, error) {
	if d, ok := t.dirs[folder]; ok {
		return d, nil
	}
	sha := t.ref
	if folder != "" {
		parent, name := path.Split(folder)
		pd, err := t.dir(strings.TrimSuffix(parent, "/"))
		if err != nil {
			return nil, err
		}
		e, ok := pd[name]
		if !ok || e.kind != treeDir {
			t.dirs[folder] = map[string]treeEntry{}
			return t.dirs[folder], nil
		}
		sha = e.sha
	}
	d := map[string]treeEntry{}
	if err := t.g.treePages(t.ctx, t.key, t.org, t.repo, sha, false, func(e map[string]any) {
		d[strOf(e, "path")] = treeEntry{kind: strOf(e, "type"), sha: strOf(e, "sha")}
	}); err != nil {
		return nil, err
	}
	t.dirs[folder] = d
	return d, nil
}

// has reports whether a file is at p; the Dockerfile is matched in any
// case (templates.IsDockerfile), so a team's dockerfile gets no starter
// Dockerfile next to it (ImportFiles). RefuseCode, through giteaFiles,
// reads exact paths and refuses a misnamed one.
func (t *treeFiles) has(p string) (bool, error) {
	if ok, err := t.exact(p); ok || err != nil || !templates.IsDockerfile(p) {
		return ok, err
	}
	n, err := t.misnamed(p)
	return n != "", err
}

// exact reports whether a file is at exactly p.
func (t *treeFiles) exact(p string) (bool, error) {
	folder, name := path.Split(p)
	d, err := t.dir(strings.TrimSuffix(folder, "/"))
	if err != nil {
		return false, err
	}
	e, ok := d[name]
	return ok && e.kind == treeBlob, nil
}

// misnamed is the first top-level file, in order, whose name is name in
// another case; "" when there is none.
func (t *treeFiles) misnamed(name string) (string, error) {
	d, err := t.dir("")
	if err != nil {
		return "", err
	}
	var out []string
	for n, e := range d {
		if e.kind == treeBlob && n != name && strings.EqualFold(n, name) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	if len(out) == 0 {
		return "", nil
	}
	return out[0], nil
}

// giteaFiles is templates.RepoFiles over a repository in Gitea at a
// commit: what tree has, and a file's content read with
// gitea.repo_get_contents.
type giteaFiles struct {
	g    *Gateway
	tree *treeFiles
}

func (f *giteaFiles) Has(p string) (bool, error) { return f.tree.exact(p) }

func (f *giteaFiles) Misnamed(name string) (string, error) { return f.tree.misnamed(name) }

func (f *giteaFiles) Read(p string) ([]byte, error) {
	t := f.tree
	cur, err := t.g.runTool(t.ctx, t.key, "gitea.repo_get_contents", map[string]any{"owner": t.org, "repo": t.repo, "filepath": p, "ref": t.ref})
	if err != nil {
		return nil, err
	}
	content, _ := cur["content"].(string)
	return base64.StdEncoding.DecodeString(strings.ReplaceAll(content, "\n", ""))
}

// uploadFiles is an upload's files by path, for the shape check.
func uploadFiles(set *upload.Set) templates.FileMap {
	m := make(templates.FileMap, len(set.Files))
	for _, f := range set.Files {
		m[f.Path] = f.Data
	}
	return m
}

// refuseCodeUpload refuses an upload the template does not take
// (templates.Template.RefuseCode): a server app without a Dockerfile, a
// server app for a website, code without the Dockerfile a template builds.
func refuseCodeUpload(t *templates.Template, set *upload.Set) error {
	if err := t.RefuseCode(uploadFiles(set)); err != nil {
		return refuse(http.StatusBadRequest, "%s", err.Error())
	}
	return nil
}

// gitBlobID is Git's id of a file holding data.
func gitBlobID(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// replaceOps are the Gitea operations that make the site's files, now
// tree (path to blob id), the upload's: each file created, or updated when
// it differs; each file the upload lacks deleted unless
// templates.KeptOnUpload keeps it. An upload without a Dockerfile gets
// the template's build files (template's starter folder) it lacks, in
// place of the site's. A name that is a file on one side and a folder on
// the other is refused: Gitea cannot swap them in one commit.
func replaceOps(set *upload.Set, tree map[string]string, template, starter string) ([]map[string]any, error) {
	want := map[string][]byte{}
	for _, f := range set.Files {
		want[f.Path] = f.Data
	}
	if !slices.ContainsFunc(set.Files, func(e upload.Entry) bool { return templates.IsDockerfile(e.Path) }) {
		if starter == "" {
			return nil, refuse(http.StatusBadRequest, "the upload has no %s, and the %s template has none to add; add a %s to the upload", templates.DockerfileName, template, templates.DockerfileName)
		}
		build, err := templates.StarterBuildFiles(templatesfs.FS, template, starter)
		if err != nil {
			return nil, asServerError("the template's build files could not be read", err)
		}
		for _, f := range build {
			if _, ok := want[f.Path]; !ok {
				want[f.Path] = f.Data
			}
		}
	}
	if err := checkSwaps(want, tree); err != nil {
		return nil, err
	}
	var ops []map[string]any
	for _, p := range slices.Sorted(maps.Keys(want)) {
		id, there := tree[p]
		switch {
		case !there:
			ops = append(ops, map[string]any{"operation": "create", "path": p, "content": base64.StdEncoding.EncodeToString(want[p])})
		case id != gitBlobID(want[p]):
			ops = append(ops, map[string]any{"operation": "update", "path": p, "sha": id, "content": base64.StdEncoding.EncodeToString(want[p])})
		}
	}
	for _, p := range sortedKeys(tree) {
		if _, ok := want[p]; !ok && !templates.KeptOnUpload(p) {
			ops = append(ops, map[string]any{"operation": "delete", "path": p, "sha": tree[p]})
		}
	}
	return ops, nil
}

// checkSwaps refuses a path that is a file in want and a folder in tree,
// or a folder in want and a file in tree.
func checkSwaps(want map[string][]byte, tree map[string]string) error {
	treeDirs := map[string]bool{}
	for p := range tree {
		for d := range upload.Folders(p) {
			treeDirs[d] = true
		}
	}
	for _, p := range slices.Sorted(maps.Keys(want)) {
		clash := ""
		if treeDirs[p] {
			clash = p
		}
		for d := range upload.Folders(p) {
			if _, ok := tree[d]; ok && clash == "" {
				clash = d
			}
		}
		if clash != "" {
			return refuse(http.StatusConflict, "%s is a file on one side and a folder on the other (in the site and in the upload); Gitea cannot swap the two in one commit, so nothing was changed. Delete %s first with sites.publish, then upload again", upload.Show(clash), upload.Show(clash))
		}
	}
	return nil
}

// skippedNote is what an answer says of the files an upload skipped, or
// "".
func skippedNote(r *UploadResult) string {
	counts := map[string]int{}
	for _, s := range r.Skipped {
		counts[s.Reason]++
	}
	note := ""
	if n := counts[UploadSkipArchive]; n > 0 {
		note += fmt.Sprintf(" %d archive(s) were not expanded: upload the files inside them instead.", n)
	}
	if n := counts[UploadSkipSecret]; n > 0 {
		note += fmt.Sprintf(" %d secret file(s) were not committed", n)
		if len(r.EnvKeys) > 0 {
			note += "; set the settings named in env_keys as secrets instead"
		}
		note += "."
	}
	if n := counts[UploadSkipIgnored]; n > 0 {
		note += fmt.Sprintf(" %d folder(s) or file(s) were left out, as %s always are.", n, strings.Join(upload.IgnoredNames, ", "))
	}
	if note == "" {
		return ""
	}
	return note[1:]
}
