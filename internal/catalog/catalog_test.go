package catalog_test

import (
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	shippedbundles "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/bundles"
	"github.com/hatch-work/hatchyard/internal/catalog"
	"github.com/hatch-work/hatchyard/internal/listing"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/templates"
	shippedrecipes "github.com/hatch-work/hatchyard/recipes"
)

func shipped(t *testing.T) map[string]catalog.Entry {
	t.Helper()
	all, err := catalog.LoadShipped(recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]catalog.Entry{}
	for _, e := range all {
		key := string(e.Kind) + "/" + e.Name
		if _, dup := out[key]; dup {
			t.Fatalf("%s is listed twice", key)
		}
		out[key] = e
	}
	return out
}

var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Every shipped entry has every field the contract says is always set,
// and every Verified one says what someone gets and when to pick it.
func TestShippedEntriesKeepTheContract(t *testing.T) {
	all, err := catalog.LoadShipped(recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) < 10 {
		t.Fatalf("only %d entries", len(all))
	}
	// Templates first, then apps, then tools, each by name.
	rank := map[catalog.Kind]int{catalog.KindTemplate: 0, catalog.KindApp: 1, catalog.KindTool: 2}
	if !slices.IsSortedFunc(all, func(a, b catalog.Entry) int {
		if rank[a.Kind] != rank[b.Kind] {
			return rank[a.Kind] - rank[b.Kind]
		}
		return strings.Compare(a.Name, b.Name)
	}) {
		t.Error("entries are not in marketplace order")
	}
	for _, e := range all {
		id := string(e.Kind) + "/" + e.Name
		if e.Name == "" || e.Title == "" || e.Summary == "" || e.Version == "" || e.Revision < 1 {
			t.Errorf("%s: name %q, title %q, summary %q, version %q, revision %d", id, e.Name, e.Title, e.Summary, e.Version, e.Revision)
		}
		if !hex64.MatchString(e.SHA256) {
			t.Errorf("%s: sha256 %q", id, e.SHA256)
		}
		if e.Origin != catalog.OriginShipped || (e.Trust != catalog.TrustVerified && e.Trust != catalog.TrustCommunity) {
			t.Errorf("%s: trust %s, origin %s", id, e.Trust, e.Origin)
		}
		if e.Images == nil || e.Credentials == nil || e.AITools.Groups == nil || len(e.Components) == 0 {
			t.Errorf("%s: images %v, credentials %v, groups %v, components %v", id, e.Images, e.Credentials, e.AITools.Groups, e.Components)
		}
		if e.AITools.Count != e.AITools.Read+e.AITools.Write {
			t.Errorf("%s: %d tools, %d read and %d write", id, e.AITools.Count, e.AITools.Read, e.AITools.Write)
		}
		if e.Listing == nil || e.Listing.Icon == "" || e.Listing.SourceURL == "" {
			t.Errorf("%s: a shipped entry needs a listing with an icon and source_url", id)
		}
		if e.UseWhen == "" || len(e.Tags) == 0 {
			t.Errorf("%s: use_when %q, tags %v", id, e.UseWhen, e.Tags)
		}
		switch e.Kind {
		case catalog.KindTool:
			if e.Category != listing.PlatformCategory {
				t.Errorf("%s: category %q", id, e.Category)
			}
		default:
			if !listing.IsCategory(e.Category) {
				t.Errorf("%s: category %q is not on the list", id, e.Category)
			}
			if e.Resources.Size == "" || e.Resources.CPU == "" || e.Resources.Memory == "" {
				t.Errorf("%s: resources %+v", id, e.Resources)
			}
		}
		if e.Kind != catalog.KindTemplate && e.License == "" {
			t.Errorf("%s: no licence", id)
		}
		if e.Trust == catalog.TrustVerified && (e.Headline == "" || e.UseWhen == "") {
			t.Errorf("%s: verified, but headline %q, use_when %q", id, e.Headline, e.UseWhen)
		}
		// CI fills these; nothing does yet.
		if e.Released != "" || e.Added != "" || e.SecurityFix || e.Upstream != nil || e.Smoke != nil || e.Revoked != nil {
			t.Errorf("%s: a CI field is set: %+v", id, e)
		}
	}
}

func TestShippedEntries(t *testing.T) {
	all := shipped(t)
	pgDigest, err := recipes.Digest(shippedrecipes.FS, "postgres")
	if err != nil {
		t.Fatal(err)
	}
	pgImage := "docker.io/library/postgres:17.12"

	type want struct {
		trust       catalog.Trust
		title       string
		category    string
		headline    string
		searchTerms []string
		components  []string // name:role
		images      []string
		creds       []catalog.Credential
		resources   catalog.Resources
		facts       catalog.Facts
		groups      []string
		fromApp     bool
		platform    []string
	}
	cases := map[string]want{
		"app/postgres": {
			trust: catalog.TrustVerified, title: "PostgreSQL", category: "database", headline: "A private database for your apps",
			components: []string{"postgres:app"}, images: []string{pgImage}, creds: []catalog.Credential{},
			resources: catalog.Resources{Size: "small", CPU: "250m", Memory: "256Mi", Storage: "2Gi"},
			facts:     catalog.Facts{KeepsData: true}, groups: []string{},
		},
		// Shipped, but it runs as root: reviewed, without the badge.
		"app/uptime-kuma": {
			trust: catalog.TrustCommunity, title: "Uptime Kuma", category: "monitoring", headline: "Know when your websites go down", searchTerms: []string{"UptimeRobot"},
			components: []string{"uptime-kuma:app"}, images: []string{"docker.io/louislam/uptime-kuma:2.5.13"}, creds: []catalog.Credential{},
			resources: catalog.Resources{Size: "small", CPU: "250m", Memory: "256Mi", Storage: "1Gi"},
			facts:     catalog.Facts{RunsAsRoot: true, KeepsData: true, PublicWeb: true}, groups: []string{},
		},
		// Its own copy of postgres is counted in everything it runs.
		"app/open-webui": {
			trust: catalog.TrustCommunity, title: "Open WebUI", category: "ai", headline: "Your own AI chat, with the history kept private", searchTerms: []string{"ChatGPT"},
			components: []string{"open-webui:app", "postgres:database"}, images: []string{"ghcr.io/open-webui/open-webui:v0.13.5", pgImage},
			creds:     []catalog.Credential{{Type: "openai.api_key", Required: true}},
			resources: catalog.Resources{Size: "small", CPU: "750m", Memory: "1280Mi", Storage: "4Gi"},
			facts:     catalog.Facts{RunsAsRoot: true, KeepsData: true, PublicWeb: true}, groups: []string{},
		},
		"template/website": {
			trust: catalog.TrustVerified, title: "Website with a build", category: "website", headline: "Your own website, live on HTTPS",
			components: []string{"repository:repository", "web:app"}, images: []string{}, creds: []catalog.Credential{},
			resources: catalog.Resources{Size: "small", CPU: "250m", Memory: "256Mi"},
			facts:     catalog.Facts{BuildsFromSource: true, PublicWeb: true},
			groups:    []string{"gitea", "jenkins", "argocd", "apps"}, platform: []string{"gitea", "jenkins", "argocd", "rollouts"},
		},
		"template/web-app-postgres": {
			trust: catalog.TrustVerified, title: "Web app with a database", category: "web-app", headline: "Your own web app, with its own database",
			components: []string{"repository:repository", "db:database", "web:app"}, images: []string{pgImage}, creds: []catalog.Credential{},
			resources: catalog.Resources{Size: "small", CPU: "500m", Memory: "512Mi", Storage: "2Gi"},
			facts:     catalog.Facts{BuildsFromSource: true, KeepsData: true, PublicWeb: true},
			groups:    []string{"gitea", "jenkins", "argocd", "apps"}, platform: []string{"gitea", "jenkins", "argocd", "rollouts"},
		},
		"tool/gitea": {
			trust: catalog.TrustCommunity, title: "Gitea", category: "platform",
			components: []string{"gitea:platform tool"}, images: []string{}, creds: []catalog.Credential{},
			facts: catalog.Facts{KeepsData: true, PublicWeb: true}, groups: []string{"gitea"},
		},
		// Reached only inside the cluster.
		"tool/registry": {
			trust: catalog.TrustCommunity, title: "Registry", category: "platform",
			components: []string{"registry:platform tool"}, images: []string{}, creds: []catalog.Credential{},
			facts: catalog.Facts{KeepsData: true}, groups: []string{},
		},
		// A controller with no address and no data of its own.
		"tool/rollouts": {
			trust: catalog.TrustCommunity, title: "Argo Rollouts", category: "platform",
			components: []string{"rollouts:platform tool"}, images: []string{}, creds: []catalog.Credential{},
			groups: []string{},
		},
	}
	for id, w := range cases {
		t.Run(id, func(t *testing.T) {
			e, ok := all[id]
			if !ok {
				t.Fatalf("%s is not in the catalog", id)
			}
			if e.Trust != w.trust || e.Title != w.title || e.Category != w.category || e.Headline != w.headline || !slices.Equal(e.SearchTerms, w.searchTerms) {
				t.Errorf("trust %s, title %q, category %q, headline %q, search_terms %v", e.Trust, e.Title, e.Category, e.Headline, e.SearchTerms)
			}
			var comps []string
			for _, c := range e.Components {
				comps = append(comps, c.Name+":"+c.Role)
			}
			if !slices.Equal(comps, w.components) {
				t.Errorf("components %v, want %v", comps, w.components)
			}
			images := []string{}
			for _, im := range e.Images {
				if !strings.HasPrefix(im.Digest, "sha256:") {
					t.Errorf("image %s has digest %q", im.Ref, im.Digest)
				}
				images = append(images, im.Ref)
			}
			if !slices.Equal(images, w.images) {
				t.Errorf("images %v, want %v", images, w.images)
			}
			if !slices.Equal(e.Credentials, w.creds) {
				t.Errorf("credentials %v, want %v", e.Credentials, w.creds)
			}
			if e.Resources != w.resources {
				t.Errorf("resources %+v, want %+v", e.Resources, w.resources)
			}
			if e.Facts != w.facts {
				t.Errorf("facts %+v, want %+v", e.Facts, w.facts)
			}
			if !slices.Equal(e.AITools.Groups, w.groups) || e.AITools.FromAppAPI != w.fromApp {
				t.Errorf("ai tools %+v, want groups %v", e.AITools, w.groups)
			}
			if len(w.groups) > 0 && (e.AITools.Read == 0 || e.AITools.Write == 0) {
				t.Errorf("ai tools %+v: want read and write tools", e.AITools)
			}
			if !slices.Equal(e.NeedsPlatform, w.platform) {
				t.Errorf("needs_platform %v, want %v", e.NeedsPlatform, w.platform)
			}
		})
	}
	// An app's SHA-256 is the one the gateway records for it.
	if got := all["app/postgres"].SHA256; got != pgDigest {
		t.Errorf("postgres sha256 %s, want recipes.Digest %s", got, pgDigest)
	}
	// open-webui's covers the postgres it requires, so it differs from a
	// hash of its own file alone.
	if all["app/open-webui"].SHA256 == all["app/postgres"].SHA256 {
		t.Error("two apps share a sha256")
	}
}

// A tool's AI tools are counted the way the console documents them:
// each tool once, under the least right that opens it.
func TestBundleToolCount(t *testing.T) {
	c, err := bundles.NewShippedCatalog(shippedbundles.FS)
	if err != nil {
		t.Fatal(err)
	}
	m, _, err := c.Get("gitea")
	if err != nil {
		t.Fatal(err)
	}
	distinct := map[string]bool{}
	for _, tools := range m.Scopes {
		for _, tool := range tools {
			distinct[tool] = true
		}
	}
	e, err := catalog.FromBundle(c, "gitea")
	if err != nil {
		t.Fatal(err)
	}
	if e.AITools.Count != len(distinct) || e.AITools.Read != len(m.Scopes["read"]) {
		t.Errorf("gitea: %+v; want %d tools, %d read", e.AITools, len(distinct), len(m.Scopes["read"]))
	}
	if _, err := catalog.FromBundle(c, "nope"); err == nil {
		t.Error("an unknown tool has an entry")
	}
}

// Trust is computed, never taken from the manifest's own say-so (2.3).
func TestTrustIsComputed(t *testing.T) {
	// The same verified recipe, loaded from a folder rather than the
	// binary, is a team's private entry.
	recs, err := recipes.LoadAll(shippedrecipes.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	e, err := catalog.FromRecipe(recs["postgres"], recs, shippedrecipes.FS)
	if err != nil {
		t.Fatal(err)
	}
	if e.Trust != catalog.TrustPrivate || e.Origin != catalog.OriginTeam {
		t.Errorf("postgres from a folder: %s, %s", e.Trust, e.Origin)
	}
	// So is a bundle catalog that is not the binary's.
	c, err := bundles.NewCatalog(shippedbundles.FS)
	if err != nil {
		t.Fatal(err)
	}
	if e, err := catalog.FromBundle(c, "gitea"); err != nil || e.Trust != catalog.TrustPrivate || e.Origin != catalog.OriginTeam {
		t.Errorf("gitea from a folder: %+v, %v", e, err)
	}
	if _, err := catalog.FromRecipe(recs["postgres"], recs, nil); err == nil {
		t.Error("an entry without a file system to hash")
	}
}

// statusTemplate runs one recipe: verified only when that recipe is.
const statusTemplate = `template: 1
name: status
version: "1.0.0"
revision: 1
title: Status page
summary: A status page.
headline: Your own status page
category: monitoring
use_when: You want a status page.
components:
  - name: kuma
    recipe: %s
`

func TestShippedTemplateIsVerifiedOnlyWhenItsRecipesAre(t *testing.T) {
	recs, err := recipes.LoadShipped(shippedrecipes.FS, recipes.BuiltinTypes)
	if err != nil {
		t.Fatal(err)
	}
	for recipe, want := range map[string]catalog.Trust{"uptime-kuma": catalog.TrustCommunity, "postgres": catalog.TrustVerified} {
		fsys := fstest.MapFS{"status/template.yaml": {Data: []byte(strings.Replace(statusTemplate, "%s", recipe, 1))}}
		tpls, err := templates.LoadShipped(fsys, recs, recipes.BuiltinTypes)
		if err != nil {
			t.Fatal(err)
		}
		e, err := catalog.FromTemplate(tpls["status"], recs, fsys, nil)
		if err != nil {
			t.Fatal(err)
		}
		if e.Trust != want || e.Origin != catalog.OriginShipped {
			t.Errorf("template running %s: %s, %s; want %s", recipe, e.Trust, e.Origin, want)
		}
		if e.Kind != catalog.KindTemplate || e.Version != "1.0.0" || e.Revision != 1 || !hex64.MatchString(e.SHA256) {
			t.Errorf("template running %s: %+v", recipe, e)
		}
	}
}

// The contract's field names are the JSON names.
func TestJSONNames(t *testing.T) {
	e := shipped(t)["template/website"]
	data, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"kind", "name", "title", "summary", "headline", "use_when", "category", "tags", "listing", "trust", "origin",
		"version", "revision", "sha256", "images", "security_fix", "components", "needs_platform", "credentials", "ai_tools", "resources", "facts"} {
		if _, ok := m[k]; !ok {
			t.Errorf("no %q in %s", k, data)
		}
	}
	var ai map[string]json.RawMessage
	if err := json.Unmarshal(m["ai_tools"], &ai); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"groups", "count", "read", "write", "from_app_api"} {
		if _, ok := ai[k]; !ok {
			t.Errorf("no ai_tools.%s", k)
		}
	}
}

// An app stack's entry lists each app and its own copies of what it
// requires, sums their resources, and is never verified yet.
func TestAppStackEntry(t *testing.T) {
	e, ok := shipped(t)["template/automation-hub"]
	if !ok {
		t.Fatal("automation-hub is not in the catalog")
	}
	if e.Trust != catalog.TrustCommunity || e.Origin != catalog.OriginShipped || len(e.NeedsPlatform) != 0 {
		t.Errorf("trust %s origin %s platform %v", e.Trust, e.Origin, e.NeedsPlatform)
	}
	var names []string
	for _, c := range e.Components {
		names = append(names, c.Name+":"+c.Role)
	}
	if want := []string{"automate:app", "automate-db:database", "automate-queue:database"}; !slices.Equal(names, want) {
		t.Errorf("components %v, want %v", names, want)
	}
	if e.Resources.CPU == "" || e.Resources.Memory == "" || e.Resources.Size != "small" || len(e.Images) != 3 {
		t.Errorf("resources %+v images %d", e.Resources, len(e.Images))
	}
	if !slices.Equal(e.AITools.Groups, []string{"apps"}) || e.AITools.Count == 0 || !e.Facts.KeepsData || !e.Facts.PublicWeb {
		t.Errorf("ai %+v facts %+v", e.AITools, e.Facts)
	}
	mk := shipped(t)["template/marketing-kit"]
	if len(mk.Components) != 6 || len(mk.Credentials) != 1 || mk.Credentials[0].Type != "smtp" || mk.Credentials[0].Required {
		t.Errorf("marketing kit: %d components, credentials %+v", len(mk.Components), mk.Credentials)
	}
	// Ad studio: the scheduler with its database, queue and workflow
	// engine, the stats app and the mailing list with a database each
	// (the entry lists what each app requires directly). Every credential is optional: the
	// AI model key and one app key per social network.
	as, ok := shipped(t)["template/ad-studio"]
	if !ok {
		t.Fatal("ad-studio is not in the catalog")
	}
	if as.Trust != catalog.TrustCommunity || as.Category != "automation" || len(as.NeedsPlatform) != 0 || len(as.Components) != 8 {
		t.Errorf("ad studio: trust %s category %s platform %v, %d components", as.Trust, as.Category, as.NeedsPlatform, len(as.Components))
	}
	var social []string
	for _, c := range as.Credentials {
		if c.Required {
			t.Errorf("ad studio: credential %s is required", c.Type)
		}
		if strings.HasPrefix(c.Type, "social.") {
			social = append(social, c.Type)
		}
	}
	if len(social) != 10 || !slices.Contains(social, "social.linkedin") || !slices.Contains(social, "social.mastodon") {
		t.Errorf("ad studio: social credentials %v", social)
	}
	if !slices.Equal(as.AITools.Groups, []string{"apps"}) || !as.Facts.PublicWeb {
		t.Errorf("ad studio: ai %+v facts %+v", as.AITools, as.Facts)
	}
}
