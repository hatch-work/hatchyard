package gateway

// sites.upload, and the console's POST /api/sites/upload-files: a new
// upload replaces a site's files in one commit on its branch. Files the
// upload does not hold are deleted, except what Hatchyard owns (deploy/
// and .hatchyard/) and, when the upload has no Dockerfile of its own, the
// site's build files (templates.KeptOnUpload). A site with no Dockerfile
// left gets the template's again. The site's files are listed with
// Gitea's tree API (gitea.get_tree), as the caller, like sites.publish's
// calls. The push builds and deploys the commit as any push does.

import (
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

// SitesUploadTool replaces a site's files with an upload.
const SitesUploadTool = "sites.upload"

// uploadTools are the tools an upload that replaces a site's files calls.
var uploadTools = []string{"gitea.repo_get", "gitea.get_tree", "gitea.repo_get_branch", "gitea.repo_change_files"}

// The limits of reading a site's tree: Gitea's largest page, and the most
// pages read.
const (
	treePageSize = 1000
	treeMaxPages = 20
)

// uploadFilesHelp is how files are sent, for the tools' descriptions.
var uploadFilesHelp = fmt.Sprintf("files is a list of {path, content, encoding}: path is relative, with / between folders (no leading /, no .., at most %d bytes and %d levels deep); "+
	"content is the file's text with encoding %s (the default), or its bytes in base64 with encoding %s, for images and other binary files. "+
	"At most %d files, %d MB a file and %d MB in all; over MCP the whole call must also fit in one message of %d MB, so a larger site goes through the console's upload. "+
	"Archives (.zip, .tar.gz and the like) are never expanded: send the files inside them. .git, node_modules, __MACOSX and .DS_Store are dropped, and secret files "+
	"(.env, .pem, .key, id_rsa, .npmrc, .netrc and the like) are never committed: the answer lists what was skipped and the names, never the values, of a .env file's settings, to set as secrets.",
	upload.MaxPathBytes, upload.MaxDepth, upload.EncodingUTF8, upload.EncodingBase64,
	upload.MaxFiles, upload.MaxFileBytes>>20, upload.MaxTotalBytes>>20, MaxRequestBody>>20)

// uploadFilesSchema is the JSON schema of files.
var uploadFilesSchema = `{"type":"array","maxItems":` + strconv.Itoa(upload.MaxFiles) + `,"description":"The site's files","items":{"type":"object","properties":{` +
	`"path":{"type":"string","description":"The file's path, relative, such as index.html or img/logo.png"},` +
	`"content":{"type":"string","description":"The file's text, or its bytes in base64"},` +
	`"encoding":{"type":"string","enum":["` + upload.EncodingUTF8 + `","` + upload.EncodingBase64 + `"],"description":"` + upload.EncodingUTF8 + ` (the default) or ` + upload.EncodingBase64 + `"}` +
	`},"required":["path","content"],"additionalProperties":false}}`

func sitesUploadTool(g *Gateway) Tool {
	return Tool{
		Name: SitesUploadTool,
		Description: "Replace all the files of a website (an install of the website template, or another template built from one repository) with a new upload, in one commit on its main branch: " +
			"files the upload does not hold are deleted, except Hatchyard's own deploy/ and .hatchyard/ and, when the upload has no Dockerfile, the site's build files. " +
			"The push builds, scans and deploys it as any push does; follow it with builds.list and apps.get. To change a few files, use sites.publish. " +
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
			if !holdsGrants(key, siteGrants...) {
				return nil, refuse(http.StatusForbidden, "sites.upload changes code, so this key needs %s as well as sites:publish. A team admin gives them, or use a developer's key", strings.Join(siteGrants, " and "))
			}
			set, err := upload.FromFiles(in.Files)
			if err != nil {
				return nil, refuse(http.StatusBadRequest, "%s", err.Error())
			}
			by := uploadByKey(key.Name)
			if in.Message != "" {
				if by.message, err = siteMessage(in.Message, nil); err != nil {
					return nil, err
				}
			}
			a, err := g.siteApp(c, in.App)
			if err != nil {
				return nil, err
			}
			res, err := g.replaceSiteFiles(c, key.Name, a, set, by)
			if err != nil {
				return nil, err
			}
			return json.Marshal(res)
		},
	}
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
	tg := s.target
	tree, err := g.siteTree(ctx, keyName, tg, s.branch)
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
	var sha string
	if len(ops) == 0 {
		// The site holds these files already: nothing to commit.
		if sha, _, err = g.branchHead(ctx, keyName, &templates.RepoStep{Org: tg.org, Name: tg.repo}, s.branch); err != nil {
			return UploadResult{}, fmt.Errorf("the branch %s of %s could not be read: %s", s.branch, tg.full(), sentenceOf(err))
		}
	} else {
		out, err := g.runTool(ctx, keyName, "gitea.repo_change_files", map[string]any{"owner": tg.org, "repo": tg.repo,
			"body": map[string]any{"files": ops, "branch": s.branch, "message": by.message, "author": by.author, "committer": by.author}})
		if err != nil {
			return UploadResult{}, refuse(http.StatusBadGateway, "Gitea did not take the upload, so the site's files are as they were: %s", sentenceOf(err))
		}
		if sha = commitOf(out, "sha"); sha == "" {
			return UploadResult{}, errors.New("Gitea took the upload but did not say which commit it made; look at the repository's branch with gitea.repo_get_branch")
		}
	}
	g.audit(ctx, keyName, SitesUploadTool, fmt.Sprintf(`{"app":%q,"name":%q,"repo":%q,"commit":%q,"files":%d,"changes":%d}`, a.ID, a.Name, tg.full(), sha, len(set.Files), len(ops)), StatusOK, "")
	return set.Result(tg.full(), sha), nil
}

// siteTree is every file on branch of the site's repository, by path, with
// its blob's id, read with Gitea's tree API.
func (g *Gateway) siteTree(ctx context.Context, keyName string, tg siteTarget, branch string) (map[string]string, error) {
	files := map[string]string{}
	seen := 0
	for page := 1; page <= treeMaxPages; page++ {
		out, err := g.runTool(ctx, keyName, "gitea.get_tree", map[string]any{"owner": tg.org, "repo": tg.repo, "sha": branch, "recursive": true, "page": page, "per_page": treePageSize})
		if err != nil {
			return nil, fmt.Errorf("the files of %s could not be listed, so nothing was changed: %s", tg.full(), sentenceOf(err))
		}
		list, _ := out["tree"].([]any)
		for _, x := range list {
			e, _ := x.(map[string]any)
			if strOf(e, "type") == "blob" {
				files[strOf(e, "path")] = strOf(e, "sha")
			}
		}
		seen += len(list)
		if len(list) == 0 || seen >= int(numOf(out["total_count"])) {
			return files, nil
		}
	}
	return nil, refuse(http.StatusConflict, "%s holds more than %d files and folders, more than an upload can replace; change it with Git", tg.full(), treeMaxPages*treePageSize)
}

// gitBlobID is Git's id of a file holding data.
func gitBlobID(data []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(data))
	h.Write(data)
	return hex.EncodeToString(h.Sum(nil))
}

// replaceOps are the Gitea operations that make the site's files, now
// tree (path to blob id), the upload's: each uploaded file created, or
// updated when it differs; each file the upload lacks deleted unless
// templates.KeptOnUpload keeps it; and the template's build files
// (template's starter folder) added when no Dockerfile would be left.
func replaceOps(set *upload.Set, tree map[string]string, template, starter string) ([]map[string]any, error) {
	var ops []map[string]any
	for _, f := range set.Files {
		id, there := tree[f.Path]
		switch {
		case !there:
			ops = append(ops, map[string]any{"operation": "create", "path": f.Path, "content": base64.StdEncoding.EncodeToString(f.Data)})
		case id != gitBlobID(f.Data):
			ops = append(ops, map[string]any{"operation": "update", "path": f.Path, "sha": id, "content": base64.StdEncoding.EncodeToString(f.Data)})
		}
	}
	own := set.Has(templates.DockerfileName)
	for _, p := range sortedKeys(tree) {
		if !set.Has(p) && !templates.KeptOnUpload(p, own) {
			ops = append(ops, map[string]any{"operation": "delete", "path": p, "sha": tree[p]})
		}
	}
	if _, kept := tree[templates.DockerfileName]; !own && !kept && starter != "" {
		build, err := templates.StarterBuildFiles(templatesfs.FS, template, starter)
		if err != nil {
			return nil, err
		}
		for _, f := range build {
			if _, there := tree[f.Path]; !there && !set.Has(f.Path) {
				ops = append(ops, map[string]any{"operation": "create", "path": f.Path, "content": base64.StdEncoding.EncodeToString(f.Data)})
			}
		}
	}
	return ops, nil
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
		note += fmt.Sprintf(" %d folder(s) or file(s) such as .git and node_modules were left out.", n)
	}
	if note == "" {
		return ""
	}
	return note[1:]
}
