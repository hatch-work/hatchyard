package templates_test

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/hatch-work/hatchyard/internal/templates"
)

// The first commit is the starter folder plus the files Hatchyard writes,
// which win over a starter file of the same path, in path order.
func TestStarterFiles(t *testing.T) {
	fsys := fstest.MapFS{
		"site/starter/index.html":      {Data: []byte("<h1>Hi</h1>")},
		"site/starter/deploy/old.yaml": {Data: []byte("old")},
		"site/starter/sub/a.txt":       {Data: []byte("a")},
		"other/starter/not-ours.txt":   {Data: []byte("x")},
		"site/template.yaml":           {Data: []byte("not starter")},
	}
	rs := &templates.RepoStep{Starter: "starter", Files: map[string]string{"deploy/old.yaml": "new", ".hatchyard/pipeline.yaml": "p"}}
	files, err := templates.StarterFiles(fsys, "site", rs)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range files {
		got = append(got, f.Path+"="+string(f.Data))
	}
	want := []string{".hatchyard/pipeline.yaml=p", "deploy/old.yaml=new", "index.html=<h1>Hi</h1>", "sub/a.txt=a"}
	if len(got) != len(want) {
		t.Fatalf("files %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("files %v, want %v", got, want)
		}
	}
	if _, err := templates.StarterFiles(fsys, "site", &templates.RepoStep{Git: "https://example.com/x.git"}); err == nil {
		t.Fatal("a starter from another repository was taken")
	}
	big := fstest.MapFS{"site/starter/big.bin": {Data: make([]byte, templates.MaxStarterBytes+1)}}
	if _, err := templates.StarterFiles(big, "site", &templates.RepoStep{Starter: "starter"}); err == nil {
		t.Fatal("a starter over the cap was taken")
	}
}

// remoteTag is a <script> or <link> tag whose src or href holds "://" or
// starts with "//": what semgrep's html.security.audit.missing-integrity
// reports when the tag has no integrity attribute. It reads the address
// loosely, as the rule does, so a data: URI with an SVG namespace in it
// counts too.
var remoteTag = regexp.MustCompile(`(?is)<(?:script|link)\b[^>]*\b(?:src|href)\s*=\s*["']?(?:[^"'>]*://|//)[^>]*>`)

// Every build scans the code with semgrep; a starter that ships a finding
// turns every new project's first commit into a warning. No shipped
// starter page may load anything by a full address without integrity.
func TestShippedStartersHaveNoMissingIntegrityFinding(t *testing.T) {
	starters, err := filepath.Glob("../../templates/*/starter")
	if err != nil || len(starters) == 0 {
		t.Fatalf("no starters found: %v", err)
	}
	pages := 0
	for _, dir := range starters {
		err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(p), ".html") {
				return err
			}
			pages++
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, tag := range remoteTag.FindAllString(string(data), -1) {
				if !strings.Contains(strings.ToLower(tag), "integrity=") {
					t.Errorf("%s: %.80s... loads by a full address without integrity; semgrep reports it (ship the file in the starter and link it by a relative path)", p, tag)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if pages == 0 {
		t.Fatal("no starter page was checked")
	}
}
