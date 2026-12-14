package templates

// What a website template (source.static_site) takes: a site, served as
// files, never a server app. A server's code served as files is public:
// anyone could download server.js, with any password written in it. So an
// upload or a copied repository that looks like a server app is refused,
// with the template that runs a server named instead.
//
// The table of markers is here and only here; the gateway asks
// Template.RefuseServerShape for templates.install (files, upload_id,
// source_repo) and for sites.upload.

import (
	"encoding/json"
	"fmt"
	"path"
)

// SiteBuildScript is the starter's script that makes the folder a website
// serves (templates/website/starter/site-build.sh), one of BuildFiles.
const SiteBuildScript = "site-build.sh"

// SiteOutputFolders are the folders an npm build writes a site to, in the
// order site-build.sh looks for them; the first it finds is served. The
// script holds the same list (OUTPUT_FOLDERS), and a test checks they
// match.
var SiteOutputFolders = []string{"dist", "build", "out", "public"}

// SiteIndex is the page a website serves first.
const SiteIndex = "index.html"

// PackageJSON is an npm project's manifest.
const PackageJSON = "package.json"

// ServerFrameworks are the npm packages that make a package.json's
// project a server, when they are among its dependencies.
var ServerFrameworks = []string{"express", "fastify", "koa", "hapi", "@hapi/hapi"}

// packageJSON is the part of a package.json the markers read.
type packageJSON struct {
	Scripts      map[string]any `json:"scripts"`
	Dependencies map[string]any `json:"dependencies"`
}

func (p *packageJSON) script(name string) bool {
	s, _ := p.Scripts[name].(string)
	return s != ""
}

// serverMarker is one sign of a server app at the top of a repository:
// the first of files that is there, when pkg (if set) says so too. pkg
// gets the package.json, nil when there is none or it is not valid JSON,
// and answers what to show after "it has ", or "" for no.
type serverMarker struct {
	files []string
	pkg   func(file string, p *packageJSON) string
}

// serverMarkers are the signs of a server app, in the order they are
// tried.
var serverMarkers = []serverMarker{
	{files: []string{PackageJSON}, pkg: func(file string, p *packageJSON) string {
		if p != nil && p.script("start") && !p.script("build") {
			return file + " with a start script and no build script"
		}
		return ""
	}},
	{files: []string{"server.js", "app.js", "main.js"}, pkg: func(file string, p *packageJSON) string {
		if p == nil {
			return ""
		}
		for _, fw := range ServerFrameworks {
			if _, ok := p.Dependencies[fw]; ok {
				return fmt.Sprintf("%s, and its %s needs %s", file, PackageJSON, fw)
			}
		}
		return ""
	}},
	{files: []string{"app.py", "main.py", "requirements.txt"}},
	{files: []string{"go.mod"}},
}

// ServerMarkerFiles are the files the markers look for, for the docs that
// list them.
func ServerMarkerFiles() []string {
	var out []string
	for _, m := range serverMarkers {
		out = append(out, m.files...)
	}
	return out
}

// RepoFiles is what the shape check reads of a repository: whether a file
// is there, and a file's content (asked only for a file that is there).
type RepoFiles interface {
	Has(path string) (bool, error)
	Read(path string) ([]byte, error)
}

// ServerShape answers what makes the repository look like a server app,
// "" when it does not. A repository with its own Dockerfile builds as it
// says, so it is never refused; one with index.html at the top, or in one
// of SiteOutputFolders, is a website. Otherwise the first marker found
// decides.
func ServerShape(r RepoFiles) (string, error) {
	site := append([]string{DockerfileName, SiteIndex}, joinAll(SiteOutputFolders, SiteIndex)...)
	for _, p := range site {
		ok, err := r.Has(p)
		if err != nil || ok {
			return "", err
		}
	}
	var pkg *packageJSON
	if ok, err := r.Has(PackageJSON); err != nil {
		return "", err
	} else if ok {
		data, err := r.Read(PackageJSON)
		if err != nil {
			return "", err
		}
		var p packageJSON
		if json.Unmarshal(data, &p) == nil {
			pkg = &p
		}
	}
	for _, m := range serverMarkers {
		for _, f := range m.files {
			ok, err := r.Has(f)
			if err != nil {
				return "", err
			}
			if !ok {
				continue
			}
			if m.pkg == nil {
				return f, nil
			}
			if shown := m.pkg(f, pkg); shown != "" {
				return shown, nil
			}
		}
	}
	return "", nil
}

func joinAll(dirs []string, name string) []string {
	out := make([]string, 0, len(dirs))
	for _, d := range dirs {
		out = append(out, path.Join(d, name))
	}
	return out
}

// RefuseServerShape is the refusal of code for a static-site template
// that looks like a server app, nil for any other code or template.
func (t *Template) RefuseServerShape(r RepoFiles) error {
	if t.Source == nil || t.Source.StaticSite == nil {
		return nil
	}
	found, err := ServerShape(r)
	if err != nil || found == "" {
		return err
	}
	return &ServerShapeError{Found: found, ServerTemplate: t.Source.StaticSite.ServerTemplate}
}

// ServerShapeError is RefuseServerShape's refusal.
type ServerShapeError struct {
	// Found is what makes the code look like a server app.
	Found          string
	ServerTemplate string
}

func (e *ServerShapeError) Error() string {
	return fmt.Sprintf("This looks like a server app, not a website: it has %s. Install it with the %s template (it runs your server) or upload only the built site.", e.Found, e.ServerTemplate)
}

// FileMap is RepoFiles over files in memory, by path.
type FileMap map[string][]byte

// Has reports whether p is in the map; the Dockerfile in any case
// (IsDockerfile), as everywhere else.
func (m FileMap) Has(p string) (bool, error) {
	if _, ok := m[p]; ok {
		return true, nil
	}
	if IsDockerfile(p) {
		for k := range m {
			if IsDockerfile(k) {
				return true, nil
			}
		}
	}
	return false, nil
}

// Read is p's content.
func (m FileMap) Read(p string) ([]byte, error) { return m[p], nil }
