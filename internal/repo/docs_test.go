package repo

import (
	"bufio"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// installLine takes install.sh from the newest GitHub release, never from
// a console address; pinnedLine takes it from a release tag, for an exact
// version.
const (
	installLine = "curl -fsSL https://github.com/hatch-work/hatchyard/releases/latest/download/install.sh | sh -s -- --domain example.com --email you@example.com"
	pinnedLine  = "https://raw.githubusercontent.com/hatch-work/hatchyard/v0.1.0/deploy/install.sh"
)

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestDocsInstallLine(t *testing.T) {
	for _, f := range []string{"docs/install.md", "README.md", "site/index.html"} {
		if !strings.Contains(readRepoFile(t, f), installLine) {
			t.Errorf("%s does not contain the one-line install: %s", f, installLine)
		}
	}
	if !strings.Contains(readRepoFile(t, "docs/install.md"), pinnedLine) {
		t.Errorf("docs/install.md does not give the install script of an exact version: %s", pinnedLine)
	}
}

func TestDocsMentionSslip(t *testing.T) {
	if !strings.Contains(readRepoFile(t, "docs/install.md"), "sslip.io") {
		t.Error("docs/install.md does not mention sslip.io")
	}
}

func TestDocsCheckARelease(t *testing.T) {
	if !strings.Contains(readRepoFile(t, "docs/install.md"), "\n## Check a release\n") {
		t.Error("docs/install.md has no \"Check a release\" heading (install.sh points to it)")
	}
}

func TestDocsNoRequiredCloud(t *testing.T) {
	var files []string
	for _, dir := range []string{"docs", "site"} {
		filepath.Walk(filepath.Join("..", "..", dir), func(p string, info os.FileInfo, err error) error {
			// The plans under docs/superpowers are working notes, not guides.
			if err == nil && info.IsDir() && info.Name() == "superpowers" {
				return filepath.SkipDir
			}
			if err == nil && !info.IsDir() {
				files = append(files, p)
			}
			return nil
		})
	}
	files = append(files, filepath.Join("..", "..", "README.md"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(b), "\n") {
			l := strings.ToLower(line)
			if !strings.Contains(l, "digitalocean") {
				continue
			}
			for _, w := range []string{"required", "must", "only"} {
				if strings.Contains(l, w) {
					t.Errorf("%s:%d says DigitalOcean is required (found %q)", f, i+1, w)
				}
			}
		}
	}
}

// TestNoPrivatePatterns runs every pattern in ~/.hatch/private-patterns.txt
// over every tracked file. The patterns are private, so a failure names only
// the file and line. Skipped where the file does not exist (CI).
func TestNoPrivatePatterns(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	pf, err := os.Open(filepath.Join(home, ".hatch", "private-patterns.txt"))
	if err != nil {
		t.Skip("no private patterns file here")
	}
	defer pf.Close()
	var res []*regexp.Regexp
	sc := bufio.NewScanner(pf)
	n := 0
	for sc.Scan() {
		n++
		line := strings.TrimSpace(strings.TrimRight(sc.Text(), ""))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		re, err := regexp.Compile(line)
		if err != nil {
			t.Errorf("pattern on line %d of the patterns file does not compile", n)
			continue
		}
		res = append(res, re)
	}
	cmd := exec.Command("git", "ls-files", "-z")
	cmd.Dir = filepath.Join("..", "..")
	out, err := cmd.Output()
	if err != nil {
		t.Skip("not a git checkout")
	}
	for _, rel := range strings.Split(string(out), "\x00") {
		if rel == "" {
			continue
		}
		b, err := os.ReadFile(filepath.Join("..", "..", rel))
		if err != nil {
			continue
		}
		for i, line := range strings.Split(string(b), "\n") {
			for _, re := range res {
				if re.MatchString(line) {
					t.Errorf("%s:%d matches a private pattern", rel, i+1)
					break
				}
			}
		}
	}
}
