package console

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// marketDocsDir is docs/marketplace, from this package's folder.
var marketDocsDir = filepath.Join("..", "..", "docs", "marketplace")

// Every catalog item has a doc in docs/marketplace, made from the same view
// its page draws, and the committed files are what the code makes now. When
// they differ, write them again with
//
//	HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate
func TestMarketplaceDocsUpToDate(t *testing.T) {
	e := newEnv(t, "")
	update := os.Getenv("HATCHYARD_UPDATE_MARKETDOCS") == "1"
	want := map[string]bool{}
	for _, it := range e.srv.allItems() {
		rel := marketDocPath(it)
		want[rel] = true
		path := filepath.Join(marketDocsDir, filepath.FromSlash(rel))
		doc := e.srv.marketDoc(it)
		if update {
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(doc), 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		got, err := os.ReadFile(path)
		if err != nil {
			t.Errorf("%s is missing; write it with HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate", path)
			continue
		}
		if strings.ReplaceAll(string(got), "\r\n", "\n") != doc {
			t.Errorf("%s is out of date; write it again with HATCHYARD_UPDATE_MARKETDOCS=1 go test ./internal/console -run TestMarketplaceDocsUpToDate", path)
		}
	}
	// A doc for an item that is no longer in the catalog is a mistake.
	err := filepath.WalkDir(marketDocsDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(marketDocsDir, p)
		if rel = filepath.ToSlash(rel); !want[rel] {
			if update {
				return os.Remove(p)
			}
			t.Errorf("docs/marketplace/%s is for nothing in the catalog; remove it, or run with HATCHYARD_UPDATE_MARKETDOCS=1", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(want) < 10 {
		t.Errorf("only %d docs", len(want))
	}
}

// A platform tool's doc has every tool with its inputs table and an
// example call; the page has neither.
func TestMarketplaceDocHasToolInputsAndExamples(t *testing.T) {
	e := newEnv(t, "")
	it, ok := e.srv.marketItemAny(kindTool, "argocd")
	if !ok {
		t.Fatal("no argocd")
	}
	doc := e.srv.marketDoc(it)
	for _, want := range []string{"## Tools your AI gets", "11 tools: 3 read, 8 write.", "### ArgoCD deploy (write)", "Needs the right `argocd:deploy`.",
		"#### `argocd.deploy_and_wait`", "| Input | Type | Required | Description |", "| `timeout_seconds` |",
		"```json\n{\n  \"method\": \"tools/call\",", "\"name\": \"argocd.deploy_and_wait\"",
		"internet-facing over HTTPS at `argocd.<your domain>`", "the `argo-cd` Helm chart", "## What it can access", "## Security"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the argocd doc lacks %q", want)
		}
	}
	// Every shipped tool, with every input of its schema.
	for _, n := range e.srv.catalog.Names() {
		it, _ := e.srv.marketItemAny(kindTool, n)
		doc := e.srv.marketDoc(it)
		defs, scopes, err := e.srv.bundleToolDefs(n)
		if err != nil {
			t.Fatal(err)
		}
		byName := map[string]docTool{}
		for _, d := range defs {
			byName[d.Name] = d
		}
		for _, tools := range scopes {
			for _, tn := range tools {
				full := n + "." + tn
				i := strings.Index(doc, "#### `"+full+"`\n")
				if i < 0 {
					t.Errorf("%s is not in the %s doc", full, n)
					continue
				}
				sec := doc[i+1:]
				if j := strings.Index(sec, "\n#### "); j >= 0 {
					sec = sec[:j]
				}
				if !strings.Contains(sec, `"method": "tools/call"`) {
					t.Errorf("%s: no example call", full)
				}
				for prop := range parseSchema(byName[tn].InputSchema).Properties {
					if !strings.Contains(sec, "| `"+prop+"` |") {
						t.Errorf("%s: input %s is not in its table", full, prop)
					}
				}
			}
		}
	}
	// A template's doc has the least-privilege note and says which groups
	// its own key holds.
	ti, _ := e.srv.marketItemAny(kindTemplate, "website")
	doc = e.srv.marketDoc(ti)
	for _, want := range []string{"Least privilege: the key Hatchyard makes to set Website with a build up may only", "The template's own key holds this right.",
		"The template's own key does not hold this right.", "Parts of this template:", "- [Gitea](../tools/gitea.md): Git hosting"} {
		if !strings.Contains(doc, want) {
			t.Errorf("the website doc lacks %q", want)
		}
	}
}

// What left the app page is in its doc: what it can reach, its image and
// how it runs, its links.
func TestAppDocSaysWhatItCanAccess(t *testing.T) {
	e := newEnv(t, "")
	it, _ := e.srv.marketItemAny(kindApp, "open-webui")
	doc := e.srv.marketDoc(it)
	for _, want := range []string{
		"## What it can access", "OpenAI API key `openai.api_key`", "`/app/backend/data`", "2 GB on small",
		"not scanned yet", "pinned by digest `sha256:e0dc5a8bf5c7", "runs as uid 1000", "Not verified",
		"Open WebUI License (BSD-3-Clause with a branding clause)", "[https://github.com/open-webui/open-webui](https://github.com/open-webui/open-webui)",
		"**Enable signup**: Let people create their own accounts.", "None.",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("the open-webui doc lacks %q", want)
		}
	}
	it, _ = e.srv.marketItemAny(kindApp, "postgres")
	doc = e.srv.marketDoc(it)
	for _, want := range []string{"Verified: yes", "no, only reachable inside the workspace", "read-only filesystem", "runs as uid 999",
		"**Your credentials**: none."} {
		if !strings.Contains(doc, want) {
			t.Errorf("the postgres doc lacks %q", want)
		}
	}
	it, _ = e.srv.marketItemAny(kindApp, "uptime-kuma")
	if doc := e.srv.marketDoc(it); !strings.Contains(doc, "`status.<your domain>`") {
		t.Error("uptime-kuma's public host is not in its doc")
	}
	// The icon credit moved from the page to the doc.
	it, _ = e.srv.marketItemAny(kindTool, "jenkins")
	if doc := e.srv.marketDoc(it); !strings.Contains(doc, "## Icon") || !strings.Contains(doc, "Logo: the Jenkins project, CC BY-SA 3.0") {
		t.Error("the jenkins doc lacks its icon credit")
	}
	// Both running parts of a template get their own security line.
	doc = e.srv.marketDoc(stubTemplate(e.srv))
	if n := strings.Count(doc, "pinned by digest"); n != 2 {
		t.Errorf("%d image lines, want 2", n)
	}
}

// Manifest text cannot put markup or links into a doc.
func TestMarketplaceDocEscapesManifestText(t *testing.T) {
	e := newEnv(t, "")
	doc := e.srv.marketDoc(evilTemplate{testTemplate{e.srv}})
	if strings.Contains(doc, "<b>") || strings.Contains(doc, "<i>") || strings.Contains(doc, "javascript:") || !strings.Contains(doc, "&lt;b&gt;bold&lt;/b&gt;") {
		t.Errorf("manifest text is not escaped: %s", doc[:300])
	}
}

// Doc copy: use_when reads on from "Use this when", notes are not doubled
// up with full stops, and a template asks for its name.
func TestMarketplaceDocCopy(t *testing.T) {
	e := newEnv(t, "")
	it, _ := e.srv.marketItemAny(kindTemplate, "website")
	doc := e.srv.marketDoc(it)
	if !strings.Contains(doc, "**Use this when** "+lowerFirst(e.srv.tmpls["website"].UseWhen)) || lowerFirst("Your site") != "your site" || lowerFirst("AI chat") != "AI chat" {
		t.Error("use_when does not start lower-case after Use this when")
	}
	if strings.Contains(doc, ".;") || strings.Contains(strings.ReplaceAll(doc, "../", ""), "..") {
		t.Error("a note keeps its full stop before the next one")
	}
	if !strings.Contains(between(doc, "Asked at install:", "\n\n#"), "- **Name**: lower-case letters") {
		t.Error("the template doc does not say it asks for a name")
	}
}
