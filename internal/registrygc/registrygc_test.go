package registrygc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/registryauth"
)

func dg(n int) string { return fmt.Sprintf("sha256:%064x", n) }

func TestParseImage(t *testing.T) {
	cases := map[string][4]string{
		Host + "/yard/site:abc":                 {"yard/site", "abc", "", "y"},
		Host + "/yard/site@" + dg(1):            {"yard/site", "", dg(1), "y"},
		Host + "/yard/site--c-web:abc@" + dg(2): {"yard/site--c-web", "abc", dg(2), "y"},
		Host + "/yard/site":                     {"yard/site", "latest", "", "y"},
		"docker.io/library/nginx:1@" + dg(3):    {"", "", "", ""},
		"example.test:5000/yard/site@" + dg(3):  {"", "", "", ""},
		Host + "/yard/site@sha256:not-a-digest": {"yard/site", "", "", "y"},
	}
	for ref, want := range cases {
		repo, tag, digest, ok := ParseImage(ref)
		if repo != want[0] || tag != want[1] || digest != want[2] || ok != (want[3] == "y") {
			t.Errorf("%s: %q %q %q %t", ref, repo, tag, digest, ok)
		}
	}
}

// The rules: kept by digest, tag, commit of a family, a whole repository,
// the grace period, and the newest of an unreleased repository; the rest
// goes. A purge ignores the grace period and the newest.
func TestPlan(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	old := now.Add(-30 * 24 * time.Hour)
	m := func(repo string, n int, seen time.Time, tags ...string) Manifest {
		return Manifest{Repository: repo, Digest: dg(n), Tags: tags, FirstSeen: seen}
	}
	all := []Manifest{
		m("yard/site", 1, old, "c1"),                               // in use, by digest
		m("yard/site", 2, old, "c2"),                               // a release by tag
		m("yard/site--c-api", 3, old, "c3"),                        // an open change's commit, in the family
		m("yard/site", 4, now.Add(-time.Hour), "c4"),               // in grace
		m("yard/site", 5, old, "c5"),                               // nothing keeps it
		m("yard/shop", 6, old, "c6"),                               // a build in flight: whole repository
		m("yard/shop", 7, old, "c7"),                               // the same
		m("yard/sitex", 8, old, "c3"),                              // not of the family: c3 does not keep it
		{Repository: "yard/site", Digest: "md5:x", FirstSeen: old}, // not a sha256 digest: never touched
	}
	keep := NewKeep()
	keep.AddImage(Host + "/yard/site@" + dg(1))
	keep.Tags["yard/site:c2"] = true
	keep.AddCommit("yard/site", "c3")
	keep.Repositories["yard/shop"] = true
	keep.Released["yard/site"] = true
	keep.Released["yard/site--c-api"] = true
	keep.Released["yard/sitex"] = true
	del := Plan(all, Rules{Keep: keep, Now: now, Grace: Grace})
	var got []string
	for _, d := range del {
		got = append(got, d.Key())
	}
	want := []string{"yard/site@" + dg(5), "yard/sitex@" + dg(8)}
	if !slices.Equal(got, want) {
		t.Fatalf("deleted %v, want %v", got, want)
	}

	// A purge: the grace period keeps nothing.
	del = Plan(all, Rules{Keep: keep, Now: now, Grace: Grace, Purge: true, PurgeAt: now})
	got = got[:0]
	for _, d := range del {
		got = append(got, d.Key())
	}
	want = []string{"yard/site@" + dg(4), "yard/site@" + dg(5), "yard/sitex@" + dg(8)}
	if !slices.Equal(got, want) {
		t.Fatalf("purge deleted %v, want %v", got, want)
	}
}

// A repository no release names keeps its KeepReleases newest images, but
// not under a purge.
func TestPlanUnreleasedKeepsNewest(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	var all []Manifest
	for i := range 8 {
		all = append(all, Manifest{Repository: "yard/tool", Digest: dg(i + 1), Tags: []string{fmt.Sprint(i)}, FirstSeen: now.Add(-time.Duration(60-i) * 24 * time.Hour), Created: now.Add(-time.Duration(70-i) * 24 * time.Hour)})
	}
	del := Plan(all, Rules{Keep: NewKeep(), Now: now, Grace: Grace})
	if len(del) != 8-KeepReleases {
		t.Fatalf("deleted %d", len(del))
	}
	for _, d := range del {
		if d.Digest != dg(1) && d.Digest != dg(2) && d.Digest != dg(3) {
			t.Fatalf("deleted a newer image %s", d.Digest)
		}
	}
	if del := Plan(all, Rules{Keep: NewKeep(), Now: now, Purge: true, PurgeAt: now}); len(del) != 8 {
		t.Fatalf("a purge deleted %d", len(del))
	}
	// A manifest never seen (zero time) is never deleted outside a purge.
	if del := Plan([]Manifest{{Repository: "yard/x", Digest: dg(9)}}, Rules{Keep: &Keep{Released: map[string]bool{"yard/x": true}}, Now: now, Grace: Grace}); len(del) != 0 {
		t.Fatal("an image with no first-seen time was deleted")
	}
}

// fakeRegistry is distribution's API, enough for the client: token auth
// checked against the seed, pages, tags, HEAD by tag and DELETE by digest.
type fakeRegistry struct {
	t        *testing.T
	seed     string
	mu       sync.Mutex
	repos    map[string]map[string]string // repo -> tag -> digest
	deleteOn bool
	deletes  []string
	// docs are manifests and blobs by digest.
	docs map[string]string
}

func (f *fakeRegistry) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	v, err := registryauth.Verify(f.seed, tok, time.Now())
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	allowed := func(typ, name, action string) bool {
		for _, a := range v.Access {
			if a.Type == typ && a.Name == name && slices.Contains(a.Actions, action) {
				return true
			}
		}
		return false
	}
	p := r.URL.Path
	if p == "/v2/_catalog" {
		if !allowed("registry", "catalog", "*") {
			http.Error(w, "denied", http.StatusUnauthorized)
			return
		}
		var names []string
		for n := range f.repos {
			names = append(names, n)
		}
		slices.Sort(names)
		// One name a page, to follow the Link header.
		last := r.URL.Query().Get("last")
		i := 0
		for i < len(names) && last != "" && names[i] <= last {
			i++
		}
		page := names[i:min(i+1, len(names))]
		if i+1 < len(names) {
			w.Header().Set("Link", fmt.Sprintf(`</v2/_catalog?last=%s&n=1>; rel="next"`, page[0]))
		}
		json.NewEncoder(w).Encode(map[string]any{"repositories": page})
		return
	}
	rest := strings.TrimPrefix(p, "/v2/")
	var repo, kind, ref string
	if i := strings.Index(rest, "/tags/list"); i >= 0 {
		repo, kind = rest[:i], "tags"
	} else if i := strings.Index(rest, "/manifests/"); i >= 0 {
		repo, kind, ref = rest[:i], "manifest", rest[i+len("/manifests/"):]
	} else if i := strings.Index(rest, "/blobs/"); i >= 0 {
		repo, kind, ref = rest[:i], "blob", rest[i+len("/blobs/"):]
	}
	need := "pull"
	if r.Method == http.MethodDelete {
		need = "delete"
	}
	if !allowed("repository", repo, need) {
		http.Error(w, "denied", http.StatusUnauthorized)
		return
	}
	tags, ok := f.repos[repo]
	if !ok {
		http.Error(w, `{"errors":[{"code":"NAME_UNKNOWN"}]}`, http.StatusNotFound)
		return
	}
	switch {
	case kind == "tags":
		var list []string
		for t := range tags {
			list = append(list, t)
		}
		slices.Sort(list)
		json.NewEncoder(w).Encode(map[string]any{"name": repo, "tags": list})
	case kind == "blob" && r.Method == http.MethodGet:
		doc, ok := f.docs[ref]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(doc))
	case kind == "manifest" && r.Method == http.MethodGet:
		doc, ok := f.docs[ref]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(doc))
	case kind == "manifest" && r.Method == http.MethodHead:
		if !strings.Contains(r.Header.Get("Accept"), "application/vnd.oci.image.manifest.v1+json") {
			f.t.Error("the HEAD does not accept OCI manifests")
		}
		d, ok := tags[ref]
		for _, v := range tags {
			if v == ref {
				d, ok = v, true
			}
		}
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Docker-Content-Digest", d)
	case kind == "manifest" && r.Method == http.MethodDelete:
		if !f.deleteOn {
			http.Error(w, `{"errors":[{"code":"UNSUPPORTED"}]}`, http.StatusMethodNotAllowed)
			return
		}
		found := false
		for t, d := range tags {
			if d == ref {
				delete(tags, t)
				found = true
			}
		}
		if !found {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		f.deletes = append(f.deletes, repo+"@"+ref)
		w.WriteHeader(http.StatusAccepted)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

const testSeed = "Seed0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWX"

func newFake(t *testing.T) (*fakeRegistry, *Client) {
	f := &fakeRegistry{t: t, seed: testSeed, deleteOn: true, repos: map[string]map[string]string{
		"yard/site":        {"c1": dg(1), "c2": dg(2), "latest": dg(2)},
		"yard/site--c-api": {"c1": dg(3)},
		"yard/shop":        {"c9": dg(9)},
	}}
	srv := httptest.NewServer(f) // 127.0.0.1 only
	t.Cleanup(srv.Close)
	c := NewClient(func(context.Context) (string, error) { return testSeed, nil })
	c.Base = srv.URL
	return f, c
}

// The client lists every page of the catalog, groups tags by digest and
// deletes by digest, with tokens that grant exactly what each call needs.
func TestClientInventoryAndDelete(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	repos, err := c.Repositories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(repos, []string{"yard/shop", "yard/site", "yard/site--c-api"}) {
		t.Fatalf("catalog %v", repos)
	}
	all, err := Inventory(ctx, c, append(repos, "Not/A/Repo"))
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 4 {
		t.Fatalf("inventory %+v", all)
	}
	for _, m := range all {
		if m.Digest == dg(2) && !slices.Equal(m.Tags, []string{"c2", "latest"}) {
			t.Fatalf("tags of the shared digest: %v", m.Tags)
		}
	}
	if err := c.Delete(ctx, "yard/site", dg(2)); err != nil {
		t.Fatal(err)
	}
	if len(f.repos["yard/site"]) != 1 || !slices.Equal(f.deletes, []string{"yard/site@" + dg(2)}) {
		t.Fatalf("after delete: %v %v", f.repos["yard/site"], f.deletes)
	}
	// Gone already: no error.
	if err := c.Delete(ctx, "yard/site", dg(2)); err != nil {
		t.Fatal(err)
	}
	// Refused names never reach the registry.
	if err := c.Delete(ctx, "../etc", dg(2)); err == nil {
		t.Fatal("a bad repository was sent")
	}
	if err := c.Delete(ctx, "yard/site", "latest"); err == nil {
		t.Fatal("a delete by tag was sent")
	}
	// A registry with deletes off says so.
	f.deleteOn = false
	if err := c.Delete(ctx, "yard/site", dg(1)); !errors.Is(err, ErrDeleteOff) {
		t.Fatalf("deletes off: %v", err)
	}
}

// Cleanup tokens grant pull and delete on one repository and the catalog,
// never push; build tokens still never grant delete.
func TestCleanupTokens(t *testing.T) {
	now := time.Now()
	tok, err := registryauth.IssueCleanup(testSeed, true, "yard/site", now)
	if err != nil {
		t.Fatal(err)
	}
	v, err := registryauth.Verify(testSeed, tok, now)
	if err != nil {
		t.Fatal(err)
	}
	if v.Subject != registryauth.CleanupSubject || len(v.Access) != 2 || v.Expires.Sub(now) > registryauth.CleanupTTL+time.Second {
		t.Fatalf("token %+v", v)
	}
	for _, a := range v.Access {
		if slices.Contains(a.Actions, "push") {
			t.Fatal("a cleanup token grants push")
		}
	}
	if _, err := registryauth.IssueCleanup(testSeed, false, "", now); err == nil {
		t.Fatal("an empty cleanup token was signed")
	}
	if _, err := registryauth.IssueCleanup(testSeed, false, "a/b/c", now); err == nil {
		t.Fatal("a cleanup token for a bad name was signed")
	}
	if _, err := registryauth.Issue(testSeed, "build", []registryauth.Access{{Type: "repository", Name: "yard/site", Actions: []string{"delete"}}}, time.Minute, now); err == nil {
		t.Fatal("a build token grants delete")
	}
}

// Created reads an image's config, through an index to its first image;
// Exists asks by digest.
func TestClientCreatedAndExists(t *testing.T) {
	f, c := newFake(t)
	ctx := context.Background()
	when := time.Date(2026, 11, 3, 4, 5, 6, 0, time.UTC)
	f.docs = map[string]string{
		dg(1):   fmt.Sprintf(`{"mediaType":"application/vnd.oci.image.index.v1+json","manifests":[{"digest":%q}]}`, dg(100)),
		dg(100): fmt.Sprintf(`{"config":{"digest":%q}}`, dg(200)),
		dg(200): `{"created":"` + when.Format(time.RFC3339) + `"}`,
		dg(2):   fmt.Sprintf(`{"config":{"digest":%q}}`, dg(201)),
		dg(201): `{"architecture":"amd64"}`,
	}
	got, err := c.Created(ctx, "yard/site", dg(1))
	if err != nil || !got.Equal(when) {
		t.Fatalf("created %v %v", got, err)
	}
	if _, err := c.Created(ctx, "yard/site", dg(2)); err == nil {
		t.Fatal("a config without created gave a time")
	}
	if ok, err := c.Exists(ctx, "yard/site", dg(2)); !ok || err != nil {
		t.Fatalf("exists %t %v", ok, err)
	}
	if ok, err := c.Exists(ctx, "yard/site", dg(77)); ok || err != nil {
		t.Fatalf("a missing image: %t %v", ok, err)
	}
}

// The newest images of a repository go by their own creation time, not by
// when the gateway saw them (all at once, on its first look); when any
// creation time is unknown the whole repository stays.
func TestPlanNewestByCreated(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	seen := now.Add(-30 * 24 * time.Hour)
	var all []Manifest
	for i := range 7 {
		// Digest order is the reverse of creation order.
		all = append(all, Manifest{Repository: "yard/tool", Digest: dg(100 - i), Tags: []string{fmt.Sprint(i)}, FirstSeen: seen, Created: seen.Add(time.Duration(i) * time.Hour)})
	}
	del := Plan(all, Rules{Keep: NewKeep(), Now: now, Grace: Grace})
	if len(del) != 2 {
		t.Fatalf("deleted %d", len(del))
	}
	for _, d := range del {
		if d.Digest != dg(100) && d.Digest != dg(99) {
			t.Fatalf("deleted a newer image %s", d.Digest)
		}
	}
	all[3].Created = time.Time{}
	if del := Plan(all, Rules{Keep: NewKeep(), Now: now, Grace: Grace}); len(del) != 0 {
		t.Fatalf("deleted %d with a creation time unknown", len(del))
	}
	// An open change's app keeps the newest image of each of its
	// repositories, released or not.
	keep := NewKeep()
	keep.Released["yard/tool"] = true
	keep.Newest["yard/tool"] = true
	all[3].Created = seen.Add(3 * time.Hour)
	if del := Plan(all, Rules{Keep: keep, Now: now, Grace: Grace}); len(del) != 6 {
		t.Fatalf("deleted %d", len(del))
	}
}

// A purge deletes what was there before the app was removed, and keeps
// the grace period for what came at or after it.
func TestPlanPurgeGraceAfterRemoval(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour)
	all := []Manifest{
		{Repository: "yard/gone", Digest: dg(1), FirstSeen: now.Add(-2 * time.Hour)},
		{Repository: "yard/gone", Digest: dg(2), FirstSeen: at},
		{Repository: "yard/gone", Digest: dg(3), FirstSeen: now},
	}
	del := Plan(all, Rules{Keep: NewKeep(), Now: now, Grace: Grace, Purge: true, PurgeAt: at})
	if len(del) != 1 || del[0].Digest != dg(1) {
		t.Fatalf("deleted %+v", del)
	}
}

// Images made and first seen at the same time (a build tool may write its
// base image's time) are never told apart by digest: a tie at the keep
// boundary keeps every tied image.
func TestPlanNewestTiesKept(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	seen := now.Add(-30 * 24 * time.Hour)
	var all []Manifest
	for i := range 7 {
		all = append(all, Manifest{Repository: "yard/tool", Digest: dg(200 + i), FirstSeen: seen, Created: seen})
	}
	if del := Plan(all, Rules{Keep: NewKeep(), Now: now, Grace: Grace}); len(del) != 0 {
		t.Fatalf("deleted %d tied images", len(del))
	}
	// Older ones past the tie still go.
	all = append(all, Manifest{Repository: "yard/tool", Digest: dg(300), FirstSeen: seen, Created: seen.Add(-time.Hour)})
	if del := Plan(all, Rules{Keep: NewKeep(), Now: now, Grace: Grace}); len(del) != 1 || del[0].Digest != dg(300) {
		t.Fatalf("deleted %v", del)
	}
}
