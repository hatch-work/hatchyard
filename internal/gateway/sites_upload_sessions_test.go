package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/upload"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// sessionHarness is sitesHarness with a staging folder and a clock the
// test moves.
func sessionHarness(t *testing.T) (appsHarness, *fakeForge, *testClock) {
	t.Helper()
	h, f := sitesHarness(t)
	clock := &testClock{now: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	h.g.opts.Now = clock.Now
	h.g.opts.UploadStagingDir = filepath.Join(t.TempDir(), UploadStagingDirName)
	if err := h.g.clearUploadStaging(); err != nil {
		t.Fatal(err)
	}
	return h, f, clock
}

// call calls tool and decodes its answer into out, or answers the error
// text.
func call(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any, out any) (string, bool) {
	t.Helper()
	text, isErr := callText(t, cs, tool, args)
	if !isErr && out != nil {
		if err := json.Unmarshal([]byte(text), out); err != nil {
			t.Fatalf("%s: %v: %s", tool, err, text)
		}
	}
	return text, isErr
}

func begin(t *testing.T, cs *mcp.ClientSession, app string) UploadSessionBegun {
	t.Helper()
	args := map[string]any{}
	if app != "" {
		args["app"] = app
	}
	var b UploadSessionBegun
	if text, isErr := call(t, cs, SitesUploadBeginTool, args, &b); isErr {
		t.Fatalf("begin: %s", text)
	}
	return b
}

func stagedFiles(t *testing.T, h appsHarness) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(h.g.opts.UploadStagingDir, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			info, _ := d.Info()
			if info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/' {
				t.Errorf("%s is %v", p, info.Mode())
			}
			out = append(out, d.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// A site sent in parts is the same commit sites.upload makes with the same
// files; its staged files are named by hash and gone afterwards.
func TestUploadSessionFinishIsSitesUpload(t *testing.T) {
	h, f, _ := sessionHarness(t)
	installUpload(t, h, siteFiles(), runDone)
	pub := publisher(t, h)
	b := begin(t, pub, "acme")
	if len(b.UploadID) != 2*uploadIDBytes || b.MaxPartBytes != uploadPartBytes {
		t.Fatalf("begin: %+v", b)
	}
	var p UploadPartReceived
	if text, isErr := call(t, pub, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": []map[string]any{{"path": "index.html", "content": "<h1>Parts</h1>"}, {"path": ".env", "content": "K=1"}}}, &p); isErr || p.FilesReceived != 1 || p.BytesReceived != len("<h1>Parts</h1>") || len(p.Skipped) != 1 {
		t.Fatalf("part 1: %s", text)
	}
	if text, isErr := call(t, pub, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": []map[string]any{{"path": "about/index.html", "content": "about"}}}, &p); isErr || p.FilesReceived != 2 {
		t.Fatalf("part 2: %s", text)
	}
	staged := stagedFiles(t, h)
	if len(staged) != 2 || strings.Contains(strings.Join(staged, " "), "index") {
		t.Fatalf("staged %v", staged)
	}
	var r UploadResult
	if text, isErr := call(t, pub, SitesUploadFinishTool, map[string]any{"upload_id": b.UploadID, "message": "In parts"}, &r); isErr {
		t.Fatalf("finish: %s", text)
	}
	f.mu.Lock()
	files, head, msg := f.files["yard/site"], f.head["yard/site"][0], uploadMessage(str(f.lastChange, "message"))
	f.mu.Unlock()
	if r.Commit != head || r.Files != 2 || msg != "In parts" || string(files["about/index.html"]) != "about" || files["img/logo.png"] != nil {
		t.Fatalf("finish: %+v %q %v", r, msg, keysOf(files))
	}
	if len(stagedFiles(t, h)) != 0 {
		t.Fatal("staged files left")
	}
	// The same files through sites.upload: nothing left to change.
	var again UploadResult
	if text, isErr := call(t, pub, SitesUploadTool, map[string]any{"app": "acme", "files": []map[string]any{{"path": "index.html", "content": "<h1>Parts</h1>"}, {"path": "about/index.html", "content": "about"}}}, &again); isErr || again.Commit != head {
		t.Fatalf("sites.upload: %s", text)
	}
	// A finished upload is gone.
	if text, isErr := call(t, pub, SitesUploadFinishTool, map[string]any{"upload_id": b.UploadID}, nil); !isErr || !strings.Contains(text, "no upload") {
		t.Fatalf("finished twice: %s", text)
	}
}

// An upload belongs to the key that began it; each key and the server
// hold only so many.
func TestUploadSessionBoundToKey(t *testing.T) {
	h, _, _ := sessionHarness(t)
	installUpload(t, h, siteFiles(), runDone)
	pub := publisher(t, h)
	other := appsSession(t, h, "sites:publish", "gitea:write", "builds:build", "apps:read")
	b := begin(t, pub, "acme")
	one := []map[string]any{{"path": "index.html", "content": "x"}}
	for _, tool := range []string{SitesUploadPartTool, SitesUploadFinishTool} {
		args := map[string]any{"upload_id": b.UploadID}
		if tool == SitesUploadPartTool {
			args["files"] = one
		}
		if text, isErr := call(t, other, tool, args, nil); !isErr || !strings.Contains(text, "no upload") {
			t.Fatalf("%s by another key: %s", tool, text)
		}
	}
	begin(t, pub, "acme")
	if text, isErr := call(t, pub, SitesUploadBeginTool, map[string]any{"app": "acme"}, nil); !isErr || !strings.Contains(text, "open already") {
		t.Fatalf("a third: %s", text)
	}
	begin(t, other, "acme")
	begin(t, other, "acme")
	third := appsSession(t, h, "templates:deploy")
	if text, isErr := call(t, third, SitesUploadBeginTool, map[string]any{}, nil); !isErr || !strings.Contains(text, "server has 4 uploads") {
		t.Fatalf("a fifth: %s", text)
	}
	// Without the grants sites.upload needs, no upload for a site.
	if text, isErr := call(t, third, SitesUploadBeginTool, map[string]any{"app": "acme"}, nil); !isErr || !strings.Contains(text, "sites:publish") {
		t.Fatalf("templates:deploy for a site: %s", text)
	}
}

// The caps count across parts; a path sent twice is refused; a refused
// part adds nothing.
func TestUploadSessionCapsAcrossParts(t *testing.T) {
	h, _, _ := sessionHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	b := begin(t, ai, "")
	part := func(files []map[string]any) (UploadPartReceived, string, bool) {
		var p UploadPartReceived
		text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": files}, &p)
		return p, text, isErr
	}
	big := strings.Repeat("x", 600<<10)
	n := upload.MaxTotalBytes / len(big)
	for i := range n {
		if _, text, isErr := part([]map[string]any{{"path": "f" + string(rune('a'+i/26)) + string(rune('a'+i%26)), "content": big}}); isErr {
			t.Fatalf("part %d: %s", i, text)
		}
	}
	if _, text, isErr := part([]map[string]any{{"path": "last", "content": big}}); !isErr || !strings.Contains(text, "in all") {
		t.Fatalf("over the total: %s", text)
	}
	if _, text, isErr := part([]map[string]any{{"path": "new.html", "content": "x"}, {"path": "faa", "content": "y"}}); !isErr || !strings.Contains(text, "twice") {
		t.Fatalf("a path again: %s", text)
	}
	p, text, isErr := part([]map[string]any{{"path": "new.html", "content": "x"}})
	if isErr || p.FilesReceived != n+1 {
		t.Fatalf("after refusals: %s", text)
	}
	if got := len(stagedFiles(t, h)); got != n+1 {
		t.Fatalf("%d files staged, want %d", got, n+1)
	}
}

// An upload ends 30 minutes after its last part, and its files go.
func TestUploadSessionExpires(t *testing.T) {
	h, _, clock := sessionHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	b := begin(t, ai, "")
	one := []map[string]any{{"path": "index.html", "content": "x"}}
	clock.add(uploadSessionIdle - time.Minute)
	if text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": one}, nil); isErr {
		t.Fatalf("in time: %s", text)
	}
	clock.add(uploadSessionIdle - time.Minute) // still in time: counted from the last part
	h.g.SweepUploadSessions()
	if len(stagedFiles(t, h)) != 1 {
		t.Fatal("swept too early")
	}
	clock.add(2 * time.Minute)
	h.g.SweepUploadSessions()
	if len(stagedFiles(t, h)) != 0 {
		t.Fatal("expired files left")
	}
	if text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": one}, nil); !isErr || !strings.Contains(text, "no upload") {
		t.Fatalf("expired: %s", text)
	}
}

// Only an accepted part keeps an upload open; refused ones do not, and no
// upload outlives uploadSessionMaxLife, parts or not.
func TestUploadSessionRefusedPartsAndMaxLife(t *testing.T) {
	h, _, clock := sessionHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	b := begin(t, ai, "")
	bad := []map[string]any{{"path": "../x", "content": "x"}}
	clock.add(uploadSessionIdle - time.Minute)
	if _, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": bad}, nil); !isErr {
		t.Fatal("a bad path was taken")
	}
	clock.add(2 * time.Minute)
	if text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": []map[string]any{{"path": "a.html", "content": "x"}}}, nil); !isErr || !strings.Contains(text, "no upload") {
		t.Fatalf("a refused part kept the upload open: %s", text)
	}

	b = begin(t, ai, "")
	var last UploadPartReceived
	for i := 0; ; i++ {
		clock.add(uploadSessionIdle - time.Minute)
		text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": []map[string]any{{"path": fmt.Sprintf("p%d.html", i), "content": "x"}}}, &last)
		if isErr {
			if !strings.Contains(text, "2 hours after it began") || clock.Now().Before(b.ExpiresAt.Add(uploadSessionMaxLife-uploadSessionIdle)) {
				t.Fatalf("part %d at %v: %s", i, clock.Now(), text)
			}
			break
		}
		if end := clock.Now().Add(uploadSessionMaxLife); last.ExpiresAt.After(end) {
			t.Fatalf("expires_at %v past the life's end", last.ExpiresAt)
		}
		if i > 10 {
			t.Fatal("the upload outlived its life")
		}
	}
}

// sites.upload_cancel ends an upload at once and deletes its files; only
// the key that began it can.
func TestUploadSessionCancel(t *testing.T) {
	h, _, _ := sessionHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	other := appsSession(t, h, "templates:deploy", "apps:read")
	b := begin(t, ai, "")
	if text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": siteFiles()}, nil); isErr {
		t.Fatal(text)
	}
	if text, isErr := call(t, other, SitesUploadCancelTool, map[string]any{"upload_id": b.UploadID}, nil); !isErr || !strings.Contains(text, "no upload") {
		t.Fatalf("another key cancelled it: %s", text)
	}
	var c UploadCancelled
	if text, isErr := call(t, ai, SitesUploadCancelTool, map[string]any{"upload_id": b.UploadID}, &c); isErr || !c.Cancelled || c.UploadID != b.UploadID {
		t.Fatalf("cancel: %s", text)
	}
	if n := len(stagedFiles(t, h)); n != 0 {
		t.Fatalf("%d files left", n)
	}
	if text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": siteFiles()}, nil); !isErr || !strings.Contains(text, "no upload") {
		t.Fatalf("after cancel: %s", text)
	}
}

// templates.install takes an upload_id instead of files, by the same
// install path; never with files or source_repo, nor another key's.
func TestTemplatesInstallByUploadID(t *testing.T) {
	h, f, _ := sessionHarness(t)
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	b := begin(t, ai, "")
	if text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": siteFiles()}, nil); isErr {
		t.Fatal(text)
	}
	for _, c := range []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"files": []map[string]any{{"path": "a", "content": "x"}}}, "not both"},
		{map[string]any{"inputs": map[string]any{"source_repo": "https://github.com/example/site"}}, "cannot be used together"},
	} {
		args := map[string]any{"template": "website", "name": "acme", "upload_id": b.UploadID}
		for k, v := range c.args {
			args[k] = v
		}
		if text, isErr := callText(t, ai, TemplatesInstallTool, args); !isErr || !strings.Contains(text, c.want) {
			t.Fatalf("%s: %s", c.want, text)
		}
	}
	other := appsSession(t, h, "templates:deploy")
	if text, isErr := callText(t, other, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "upload_id": b.UploadID}); !isErr || !strings.Contains(text, "no upload") {
		t.Fatalf("another key: %s", text)
	}
	text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "upload_id": b.UploadID})
	if isErr || !strings.Contains(text, `"env_keys":["API_KEY"]`) {
		t.Fatalf("install: %s", text)
	}
	f.mu.Lock()
	first := f.changes[0]
	f.mu.Unlock()
	if uploadMessage(str(first, "message")) != uploadedBy+"ai-templates-deploy-apps-read" || len(first["files"].([]any)) != 2 {
		t.Fatalf("first commit: %v", first)
	}
	if len(stagedFiles(t, h)) != 0 {
		t.Fatal("staged files left")
	}
	a, err := h.g.AppByName(context.Background(), "acme")
	if err != nil {
		t.Fatal(err)
	}
	h.g.TemplateTick(context.Background())
	h.agentRuns(t, "add", "running", map[string]any{"placed": true, "hosts": []string{"www.d.example"}})
	h.ticksUntil(t, a.ID, runDone)
}

// A gateway that starts again keeps no upload: the staging folder is
// emptied.
func TestUploadStagingClearedOnStart(t *testing.T) {
	h, _, _ := sessionHarness(t)
	ai := appsSession(t, h, "templates:deploy")
	b := begin(t, ai, "")
	if text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": []map[string]any{{"path": "index.html", "content": "x"}}}, nil); isErr {
		t.Fatal(text)
	}
	if len(stagedFiles(t, h)) != 1 {
		t.Fatal("nothing staged")
	}
	g2, err := New(h.g.store, h.g.opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(stagedFiles(t, appsHarness{apiHarness: apiHarness{g: g2}})) != 0 {
		t.Fatal("a new gateway kept the staged files")
	}
	if info, err := os.Stat(h.g.opts.UploadStagingDir); err != nil || !info.IsDir() {
		t.Fatalf("staging folder: %v", err)
	}
}

// A 3 MB file goes in 5 pieces, beside another file open at the same
// time; a piece at the wrong offset is refused and changes nothing;
// finish and templates.install refuse while a file is open, naming it;
// the caps count the whole file.
func TestUploadSessionPieces(t *testing.T) {
	h, f, _ := sessionHarness(t)
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	b := begin(t, ai, "")
	const pieces, size = 5, 600 << 10
	chunk := func(i int) string { return strings.Repeat(string(rune('a'+i)), size) }
	part := func(files ...map[string]any) (UploadPartReceived, string, bool) {
		var r UploadPartReceived
		text, isErr := call(t, ai, SitesUploadPartTool, map[string]any{"upload_id": b.UploadID, "files": files}, &r)
		return r, text, isErr
	}
	piece := func(p string, off int, content string, more bool) map[string]any {
		return map[string]any{"path": p, "content": content, "offset": off, "more": more}
	}
	if _, text, isErr := part(piece("big.js", 0, chunk(0), true), piece("index.html", 0, "<h1>", true)); isErr {
		t.Fatal(text)
	}
	for i := 1; i < pieces; i++ {
		// A wrong offset first: refused, nothing changes.
		if _, text, isErr := part(piece("big.js", i*size+1, chunk(i), true)); !isErr || !strings.Contains(text, fmt.Sprintf("offset %d", i*size)) {
			t.Fatalf("piece %d at a wrong offset: %s", i, text)
		}
		r, text, isErr := part(piece("big.js", i*size, chunk(i), i < pieces-1))
		if isErr || r.BytesReceived != (i+1)*size+4 {
			t.Fatalf("piece %d: %s", i, text)
		}
		if i == 2 {
			if text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "upload_id": b.UploadID}); !isErr || !strings.Contains(text, "index.html") || !strings.Contains(text, "last piece") {
				t.Fatalf("install with open files: %s", text)
			}
		}
	}
	r, text, isErr := part(piece("index.html", 4, "Ours</h1>", false))
	if isErr || r.FilesReceived != 2 || len(r.OpenFiles) != 0 {
		t.Fatalf("last piece: %s", text)
	}
	// The caps count a whole file: pieces over MaxFileBytes are refused.
	over := strings.Repeat("z", 900<<10)
	for i := 0; ; i++ {
		_, text, isErr := part(piece("huge.bin", i*len(over), over, true))
		if isErr {
			if !strings.Contains(text, "MB") || (i+1)*len(over) <= upload.MaxFileBytes {
				t.Fatalf("huge piece %d: %s", i, text)
			}
			break
		}
	}
	var cancelled UploadCancelled
	if text, isErr := call(t, ai, SitesUploadCancelTool, map[string]any{"upload_id": b.UploadID}, &cancelled); isErr {
		t.Fatal(text)
	}
	// Again, finished this time: the install commits the whole file.
	b = begin(t, ai, "")
	for i := range pieces {
		if _, text, isErr := part(piece("big.js", i*size, chunk(i), i < pieces-1)); isErr {
			t.Fatalf("piece %d: %s", i, text)
		}
	}
	if _, text, isErr := part(map[string]any{"path": "index.html", "content": "<h1>Ours</h1>"}); isErr {
		t.Fatal(text)
	}
	if text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme", "upload_id": b.UploadID}); isErr {
		t.Fatalf("install: %s", text)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	got := f.files["yard/site"]["big.js"]
	want := ""
	for i := range pieces {
		want += chunk(i)
	}
	if string(got) != want {
		t.Fatalf("big.js is %d bytes, want %d", len(got), len(want))
	}
}

// sites.upload and templates.install with files take whole files only.
func TestDirectUploadRefusesPieces(t *testing.T) {
	h, _, _ := sessionHarness(t)
	ai := appsSession(t, h, "templates:deploy", "apps:read")
	text, isErr := callText(t, ai, TemplatesInstallTool, map[string]any{"template": "website", "name": "acme",
		"files": []map[string]any{{"path": "a.html", "content": "x", "more": true}}})
	if !isErr || !strings.Contains(text, SitesUploadPartTool) {
		t.Fatalf("install with a piece: %s", text)
	}
}
