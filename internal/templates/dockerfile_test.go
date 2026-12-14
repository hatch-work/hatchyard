package templates_test

import (
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/templates"
	templatesfs "github.com/hatch-work/hatchyard/templates"
)

const websiteStarter = "website/starter/"

func starterFile(t *testing.T, name string) string {
	t.Helper()
	data, err := fs.ReadFile(templatesfs.FS, websiteStarter+name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// scriptList is the words of the shell variable name="..." in
// site-build.sh.
func scriptList(t *testing.T, script, name string) []string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^` + name + `="([^"]*)"$`).FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("site-build.sh has no %s=\"...\" line", name)
	}
	return strings.Fields(m[1])
}

// The website's Dockerfile keeps its shape: a node stage, pinned by
// digest, runs site-build.sh over the repository; the image is
// Chainguard's nginx, as user 65532, with only the folder the script made.
func TestWebsiteDockerfileShape(t *testing.T) {
	df := starterFile(t, "Dockerfile")
	var lines []string
	for _, l := range strings.Split(df, "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			lines = append(lines, l)
		}
	}
	want := []*regexp.Regexp{
		regexp.MustCompile(`^FROM node:22[0-9.]*-alpine@sha256:[0-9a-f]{64} AS site$`),
		regexp.MustCompile(`^COPY \. /src/$`),
		regexp.MustCompile(`^RUN sh /src/` + regexp.QuoteMeta(templates.SiteBuildScript) + ` /src /site$`),
		regexp.MustCompile(`^FROM cgr\.dev/chainguard/nginx@sha256:[0-9a-f]{64}$`),
		regexp.MustCompile(`^COPY --from=site /site/ /usr/share/nginx/html/$`),
		regexp.MustCompile(`^EXPOSE 8080$`),
		regexp.MustCompile(`^USER 65532$`),
	}
	if len(lines) != len(want) {
		t.Fatalf("the Dockerfile has %d instructions, want %d:\n%s", len(lines), len(want), strings.Join(lines, "\n"))
	}
	for i, re := range want {
		if !re.MatchString(lines[i]) {
			t.Errorf("instruction %d is %q, want %s", i+1, lines[i], re)
		}
	}
	if probs := templates.CheckDockerfile([]byte(df)); len(probs) > 0 {
		t.Fatalf("the Dockerfile's images are not pinned: %v", probs)
	}
}

// .dockerignore keeps out of the build exactly what site-build.sh says
// never goes into it: the top names as they are, the others at any depth.
func TestWebsiteDockerignoreMatchesScript(t *testing.T) {
	script := starterFile(t, templates.SiteBuildScript)
	var want []string
	want = append(want, scriptList(t, script, "NOT_IN_BUILD_TOP")...)
	for _, n := range scriptList(t, script, "NOT_IN_BUILD_ANY") {
		want = append(want, "**/"+n)
	}
	var got []string
	for _, l := range strings.Split(starterFile(t, ".dockerignore"), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			got = append(got, l)
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf(".dockerignore lists\n%v\nbut site-build.sh keeps out of the build\n%v", got, want)
	}
	// What the build needs is never kept out of it.
	for _, n := range append([]string{templates.SiteBuildScript, templates.PackageJSON}, scriptList(t, script, "NOT_SERVED_ANY")...) {
		if slices.Contains(want, n) || slices.Contains(want, "**/"+n) {
			t.Errorf(".dockerignore keeps %s out of the build, which needs it", n)
		}
	}
	// The script is a build file: an upload without a Dockerfile gets it.
	if !slices.Contains(templates.BuildFiles, templates.SiteBuildScript) {
		t.Errorf("BuildFiles %v lacks %s", templates.BuildFiles, templates.SiteBuildScript)
	}
}

// The script looks for the output folders the shape check knows, in the
// same order.
func TestWebsiteOutputFoldersMatchScript(t *testing.T) {
	got := scriptList(t, starterFile(t, templates.SiteBuildScript), "OUTPUT_FOLDERS")
	if !slices.Equal(got, templates.SiteOutputFolders) {
		t.Fatalf("site-build.sh looks for %v, SiteOutputFolders is %v", got, templates.SiteOutputFolders)
	}
}

// siteBuild runs site-build.sh with sh over a repository made of files,
// with a fake npm first on PATH that logs its calls and, for run build,
// makes the folders in build (each with an index.html). It answers the
// site's files, npm's calls, the output and whether it failed.
type siteBuildRun struct {
	site   []string
	npm    []string
	output string
	failed bool
}

func runSiteBuild(t *testing.T, files map[string]string, build ...string) siteBuildRun {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh here")
	}
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("no node here: site-build.sh reads package.json with it")
	}
	dir := t.TempDir()
	src, site, bin := filepath.Join(dir, "src"), filepath.Join(dir, "site"), filepath.Join(dir, "bin")
	for p, c := range files {
		f := filepath.Join(src, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(f), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	makes := ""
	for _, d := range build {
		makes += "mkdir -p '" + d + "' && echo built > '" + d + "/index.html' && echo map > '" + d + "/app.js.map'\n"
	}
	npm := "#!/bin/sh\necho \"$*\" >> \"$NPM_LOG\"\nif [ \"$1 $2\" = 'run build' ]; then\n" + makes + "true\nfi\n"
	if err := os.WriteFile(filepath.Join(bin, "npm"), []byte(npm), 0o755); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "site-build.sh")
	if err := os.WriteFile(script, []byte(starterFile(t, templates.SiteBuildScript)), 0o644); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(dir, "npm.log")
	sep := string(os.PathListSeparator)
	pathVar := bin + sep + os.Getenv("PATH")
	if runtime.GOOS == "windows" {
		// Git's sh takes a POSIX PATH; the fake npm's folder goes first.
		pathVar = toMsys(bin) + ":" + os.Getenv("PATH")
	}
	cmd := exec.Command(sh, toSlash(script), toSlash(src), toSlash(site))
	cmd.Env = append(os.Environ(), "PATH="+pathVar, "NPM_LOG="+toSlash(log))
	out, err := cmd.CombinedOutput()
	r := siteBuildRun{output: string(out), failed: err != nil}
	if data, err := os.ReadFile(log); err == nil {
		r.npm = strings.Split(strings.TrimSpace(string(data)), "\n")
	}
	_ = filepath.WalkDir(site, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(site, p)
			r.site = append(r.site, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(r.site)
	return r
}

func toSlash(p string) string { return filepath.ToSlash(p) }

// toMsys is a Windows path as Git's sh writes it: C:\x is /c/x.
func toMsys(p string) string {
	p = filepath.ToSlash(p)
	if len(p) > 1 && p[1] == ':' {
		p = "/" + strings.ToLower(p[:1]) + p[2:]
	}
	return p
}

func TestSiteBuildPlainSite(t *testing.T) {
	r := runSiteBuild(t, map[string]string{
		"index.html": "hi", "css/site.css": "x", "img/logo.png": "x",
		// None of these is served.
		"Dockerfile": "x", ".dockerignore": "x", "site-build.sh": "x", "README.md": "x",
		"deploy/rollout.yaml": "x", ".hatchyard/pipeline.yaml": "x", ".git/config": "x",
		"node_modules/a/index.js": "x", ".env": "x", ".env.local": "x", "sub/.ENV.prod": "x",
		"js/app.js.map": "x", "server.js": "x", "api/handler.py": "x", "go.mod": "x", "main.go": "x",
		"requirements.txt": "x", "yarn.lock": "x", "pnpm-lock.yaml": "x",
		// A folder called deploy below the top is the site's own.
		"docs/deploy/index.html": "x",
	})
	if r.failed {
		t.Fatalf("the build failed:\n%s", r.output)
	}
	want := []string{"css/site.css", "docs/deploy/index.html", "img/logo.png", "index.html"}
	if !slices.Equal(r.site, want) {
		t.Fatalf("the site holds %v, want %v\n%s", r.site, want, r.output)
	}
	if len(r.npm) > 0 {
		t.Fatalf("npm ran for a plain site: %v", r.npm)
	}
}

// A package.json without a build script is served as files, without npm's
// own files.
func TestSiteBuildPackageWithoutBuild(t *testing.T) {
	r := runSiteBuild(t, map[string]string{
		"index.html": "hi", "package.json": `{"name":"x","scripts":{"test":"true"}}`, "package-lock.json": "{}",
	})
	if r.failed || !slices.Equal(r.site, []string{"index.html"}) || len(r.npm) > 0 {
		t.Fatalf("failed %v, site %v, npm %v\n%s", r.failed, r.site, r.npm, r.output)
	}
}

// With a build script and a lockfile: npm ci, npm run build, and only the
// first output folder is served, without its source maps.
func TestSiteBuildViteProject(t *testing.T) {
	r := runSiteBuild(t, map[string]string{
		"index.html": "<script type=module src=/src/main.js>", "src/main.js": "x", "public/favicon.svg": "x",
		"package.json": `{"scripts":{"dev":"vite","build":"vite build"}}`, "package-lock.json": "{}",
	}, "dist")
	if r.failed {
		t.Fatalf("the build failed:\n%s", r.output)
	}
	if !slices.Equal(r.npm, []string{"ci", "run build"}) {
		t.Fatalf("npm ran %v, want ci, then run build", r.npm)
	}
	if !slices.Equal(r.site, []string{"index.html"}) {
		t.Fatalf("the site holds %v, want only dist's index.html\n%s", r.site, r.output)
	}
}

// Without a lockfile npm install runs; the output folders are looked for
// in their order.
func TestSiteBuildInstallAndOrder(t *testing.T) {
	r := runSiteBuild(t, map[string]string{"package.json": `{"scripts":{"build":"react-scripts build"}}`}, "out", "build")
	if r.failed || !slices.Equal(r.npm, []string{"install", "run build"}) || !slices.Equal(r.site, []string{"index.html"}) {
		t.Fatalf("failed %v, npm %v, site %v\n%s", r.failed, r.npm, r.site, r.output)
	}
	if !strings.Contains(r.output, "serving build/") {
		t.Fatalf("build/ comes before out/:\n%s", r.output)
	}
}

// A build that makes no output folder fails, and says which it looked for.
func TestSiteBuildNoOutputFails(t *testing.T) {
	r := runSiteBuild(t, map[string]string{"package.json": `{"scripts":{"build":"tsc"}}`})
	if !r.failed || !strings.Contains(r.output, "made none of these folders: "+strings.Join(templates.SiteOutputFolders, " ")) {
		t.Fatalf("failed %v:\n%s", r.failed, r.output)
	}
}

// A package.json that is not JSON fails the build with a plain reason.
func TestSiteBuildBadPackageFails(t *testing.T) {
	r := runSiteBuild(t, map[string]string{"index.html": "x", "package.json": `{"scripts":`})
	if !r.failed || !strings.Contains(r.output, "package.json is not valid JSON") {
		t.Fatalf("failed %v:\n%s", r.failed, r.output)
	}
}
