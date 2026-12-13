package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
)

// multipartBody is an upload as the console sends it: text parts, then a
// path part and a file part per file (path, content pairs).
func multipartBody(t *testing.T, fields map[string]string, files ...string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i+1 < len(files); i += 2 {
		mw.WriteField(upload.PartPath, files[i])
		fw, _ := mw.CreateFormFile(upload.PartFile, "f")
		io.WriteString(fw, files[i+1])
	}
	mw.Close()
	return &buf, mw.FormDataContentType()
}

// post sends body to path as key and answers the status and the body.
func post(t *testing.T, h appsHarness, key, path, contentType string, body io.Reader) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, h.srv.URL+path, body)
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func installFilesPath(name string) string {
	return TemplatesInstallFilesPath + "?" + url.Values{QueryTemplate: {"website"}, QueryName: {name}}.Encode()
}

// The console installs the website template from uploaded files, and
// later replaces them, as an operator key, for a member named in the
// upload.
func TestAPITemplateInstallFilesAndUpload(t *testing.T) {
	h, f := templateHarness(t)
	ctx := context.Background()
	body, ct := multipartBody(t, map[string]string{upload.PartRequestedBy: "Ana Example\x07\n", upload.PartInputPrefix + "unknown": "x"}, "mysite/index.html", "<h1>x</h1>")
	if code, raw := post(t, h, h.operator, installFilesPath("acme"), ct, body); code != http.StatusBadRequest || !strings.Contains(raw, "no input") {
		t.Fatalf("an unknown input: %d %s", code, raw)
	}

	body, ct = multipartBody(t, map[string]string{upload.PartRequestedBy: "Ana Example\x07\n"}, "mysite/index.html", "<h1>x</h1>", "mysite/.env", "TOKEN=v")
	code, raw := post(t, h, h.operator, installFilesPath("acme"), ct, body)
	var st TemplateInstallStarted
	if code != http.StatusCreated || json.Unmarshal([]byte(raw), &st) != nil || !appIDRe.MatchString(st.InstallID) || st.App != "acme" ||
		st.Upload == nil || st.Upload.Files != 1 || st.Upload.Repo != "yard/site" || len(st.Upload.EnvKeys) != 1 {
		t.Fatalf("install-files: %d %s", code, raw)
	}
	a, err := h.g.GetApp(ctx, st.InstallID)
	if err != nil || a.CreatedBy != "console:Ana Example" {
		t.Fatalf("app: %+v %v", a, err)
	}
	f.mu.Lock()
	if msg := uploadMessage(str(f.changes[0], "message")); msg != uploadedFromConsoleBy+"Ana Example" {
		t.Fatalf("message %q", msg)
	}
	if f.files["yard/site"]["index.html"] == nil {
		t.Fatal("the top folder was not stripped")
	}
	f.mu.Unlock()
	h.g.TemplateTick(ctx)
	h.agentRuns(t, "add", "running", map[string]any{"placed": true, "hosts": []string{"www.d.example"}})
	h.ticksUntil(t, st.InstallID, runDone)

	body, ct = multipartBody(t, map[string]string{upload.PartRequestedBy: strings.Repeat("b", 300)}, "about.html", "about")
	code, raw = post(t, h, h.operator, SitesUploadFilesPath+"?"+QueryApp+"="+st.InstallID, ct, body)
	var res UploadResult
	if code != http.StatusOK || json.Unmarshal([]byte(raw), &res) != nil || res.Files != 1 || res.Skipped == nil || res.Repo != "yard/site" {
		t.Fatalf("upload-files: %d %s", code, raw)
	}
	f.mu.Lock()
	files := f.files["yard/site"]
	msg := uploadMessage(str(f.lastChange, "message"))
	f.mu.Unlock()
	if files["index.html"] != nil || files["about.html"] == nil || files[templates.DockerfileName] == nil {
		t.Fatalf("files: %v", keysOf(files))
	}
	if msg != uploadedFromConsoleBy+strings.Repeat("b", maxUploadMember) {
		t.Fatalf("message %q", msg)
	}
	if !strings.Contains(raw, `"skipped":[]`) {
		t.Fatalf("skipped is not an empty list: %s", raw)
	}
}

// Only an operator key may use the routes; a body over the cap is refused
// whether it says its length or not; a body that is not an upload is
// refused in plain words.
func TestAPIUploadRoutesAuthAndCaps(t *testing.T) {
	h, _ := templateHarness(t)
	reader := h.reader
	body, ct := multipartBody(t, nil, "index.html", "x")
	for _, p := range []string{installFilesPath("acme"), SitesUploadFilesPath + "?app=" + strings.Repeat("a", 32)} {
		if code, _ := post(t, h, "", p, ct, bytes.NewReader(body.Bytes())); code != http.StatusUnauthorized {
			t.Errorf("%s without a key: %d", p, code)
		}
		if code, _ := post(t, h, reader, p, ct, bytes.NewReader(body.Bytes())); code != http.StatusForbidden {
			t.Errorf("%s as a reader: %d", p, code)
		}
	}
	if code, raw := post(t, h, h.operator, installFilesPath("acme"), "application/json", strings.NewReader("{}")); code != http.StatusBadRequest || !strings.Contains(raw, "multipart/form-data") {
		t.Errorf("as JSON: %d %s", code, raw)
	}
	// The site, the template and the name are checked before the body is
	// read or takes an upload slot.
	for p, want := range map[string]string{
		SitesUploadFilesPath + "?app=" + strings.Repeat("a", 32):                      "there is no app",
		TemplatesInstallFilesPath + "?" + QueryTemplate + "=nope&" + QueryName + "=x": "nope",
		installFilesPath("Not A Name"):                                                "the app name must be",
	} {
		if code, raw := post(t, h, h.operator, p, ct, bytes.NewReader(body.Bytes())); code < 400 || !strings.Contains(raw, want) {
			t.Errorf("%s: %d %s", p, code, raw)
		}
	}
	// A body that says it is over the cap is refused before it is read.
	big := bytes.NewReader(make([]byte, upload.MaxBody+1))
	if code, raw := post(t, h, h.operator, installFilesPath("acme"), ct, big); code != http.StatusRequestEntityTooLarge || !strings.Contains(raw, "remove .git and node_modules") {
		t.Fatalf("a long body: %d %s", code, raw)
	}
	// One that does not say is cut off at the cap.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	mw.WriteField(upload.PartPath, "node_modules/huge.bin")
	fw, _ := mw.CreateFormFile(upload.PartFile, "f")
	fw.Write(make([]byte, upload.MaxBody))
	mw.Close()
	code, raw := post(t, h, h.operator, installFilesPath("acme"), mw.FormDataContentType(), io.MultiReader(&buf))
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(raw, "larger than") || !strings.Contains(raw, "not sent by Hatchyard's tools") {
		t.Fatalf("a streamed body over the cap: %d %s", code, raw)
	}
	// Other routes keep their own cap.
	if code, _ := post(t, h, h.operator, "/api/apps", "application/json", bytes.NewReader(make([]byte, MaxRequestBody+1))); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("another route: %d", code)
	}
}

// POST /api/templates/install runs templates.install for the console;
// install-files refuses source_repo, and refusals keep their status.
func TestAPITemplateInstallJSON(t *testing.T) {
	h, f := ownRepoHarness(t)
	code, m, raw := h.do(t, h.operator, http.MethodPost, TemplatesInstallPath, TemplateInstallStart{Template: "website", Name: "acme", RequestedBy: "Ana"})
	if code != http.StatusCreated || !appIDRe.MatchString(str(m, "install_id")) || str(m, "app") != "acme" || m["upload"] != nil {
		t.Fatalf("install: %d %s", code, raw)
	}
	code, _, raw = h.do(t, h.operator, http.MethodPost, TemplatesInstallPath, TemplateInstallStart{Template: "website", Name: "acme", RequestedBy: "Ana"})
	if code != http.StatusConflict || !strings.Contains(raw, "already exists") {
		t.Fatalf("again: %d %s", code, raw)
	}
	code, _, raw = h.do(t, h.operator, http.MethodPost, TemplatesInstallPath, TemplateInstallStart{Template: "website", Name: "own", SourceRepo: "http://example.com/x/y"})
	if code != http.StatusBadRequest || !strings.Contains(raw, "source_repo") {
		t.Fatalf("a bad source_repo: %d %s", code, raw)
	}
	body, ct := multipartBody(t, map[string]string{upload.PartInputPrefix + templates.SourceRepoInput: ownSite}, "index.html", "x")
	if code, raw := post(t, h, h.operator, installFilesPath("both"), ct, body); code != http.StatusBadRequest || !strings.Contains(raw, "cannot be used together") {
		t.Fatalf("files and source_repo: %d %s", code, raw)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.migrated) != 0 {
		t.Fatalf("copied: %v", f.migrated)
	}
}
