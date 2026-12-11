package templates_test

import (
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
