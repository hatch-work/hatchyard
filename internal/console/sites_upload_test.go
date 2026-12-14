package console

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// siteGW records the site routes' calls on the fake gateway: each call
// that arrived whole, with its path, query and parts.
type siteGW struct {
	mu     sync.Mutex
	calls  []siteCall
	answer string
	status int
}

type siteCall struct {
	path  string
	query url.Values
	start gateway.TemplateInstallStart // the JSON route's body
	parts [][2]string                  // name (file:<filename>), body
}

func (sg *siteGW) hook(w http.ResponseWriter, r *http.Request) {
	c := siteCall{path: r.URL.Path, query: r.URL.Query()}
	if r.URL.Path == "/api/templates/install" {
		if json.NewDecoder(r.Body).Decode(&c.start) != nil {
			http.Error(w, "bad body", 400)
			return
		}
	} else {
		mr, err := r.MultipartReader()
		if err != nil {
			http.Error(w, "not multipart", 400)
			return
		}
		for {
			p, err := mr.NextPart()
			if err == io.EOF {
				break
			}
			if err != nil {
				http.Error(w, "cut short", 400)
				return
			}
			b, err := io.ReadAll(p)
			if err != nil {
				http.Error(w, "cut short", 400)
				return
			}
			name := p.FormName()
			if _, params, _ := mime.ParseMediaType(p.Header.Get("Content-Disposition")); params["filename"] != "" {
				name += ":" + params["filename"]
			}
			c.parts = append(c.parts, [2]string{name, string(b)})
		}
	}
	sg.mu.Lock()
	sg.calls = append(sg.calls, c)
	status, answer := sg.status, sg.answer
	sg.mu.Unlock()
	if status != 0 {
		w.WriteHeader(status)
	}
	io.WriteString(w, answer)
}

func (sg *siteGW) all() []siteCall {
	sg.mu.Lock()
	defer sg.mu.Unlock()
	return append([]siteCall(nil), sg.calls...)
}

func newSiteTeam(t *testing.T) (*appTeam, *siteGW) {
	t.Helper()
	f := newAppTeam(t)
	sg := &siteGW{}
	f.g.mu.Lock()
	f.g.siteHook = sg.hook
	f.g.mu.Unlock()
	return f, sg
}

// upFile is one file of a test upload.
type upFile struct {
	path string
	body []byte
}

// uploadBody is the multipart body console.js sends: csrf first, then the
// fields, then a path and a file part for each file.
func uploadBody(csrf string, fields [][2]string, files []upFile) (*bytes.Buffer, string) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	if csrf != "-" {
		mw.WriteField("csrf", csrf)
	}
	for _, f := range fields {
		mw.WriteField(f[0], f[1])
	}
	for _, f := range files {
		mw.WriteField("path", f.path)
		fw, _ := mw.CreateFormFile("file", f.path)
		fw.Write(f.body)
	}
	mw.Close()
	return &body, mw.FormDataContentType()
}

// postUpload posts an upload as console.js does.
func (b *browser) postUpload(path, contentType string, body io.Reader) *httptest.ResponseRecorder {
	b.e.t.Helper()
	req := httptest.NewRequest("POST", testPublicURL+path, body)
	req.RemoteAddr = b.ip + ":40000"
	req.Header.Set("Content-Type", contentType)
	req.Header.Set("Origin", testPublicURL)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	for _, c := range b.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rec := httptest.NewRecorder()
	b.e.h.ServeHTTP(rec, req)
	return rec
}

func websiteForm(id string) string { return "/installs/" + id + "/market/templates/website/install" }
func websiteUpload(id string) string {
	return "/installs/" + id + "/market/templates/website/upload"
}

const siteApp = "0123456789abcdef0123456789abcdef"

// The form asks where to start from only for a template that may start
// from the team's own code, with the caps from the gateway's constants.
func TestStartFromOnlyForOwnSource(t *testing.T) {
	f, _ := newSiteTeam(t)
	body := f.admin.do("GET", websiteForm(f.adminIn), nil).Body.String()
	for _, want := range []string{"<legend>Start from</legend>", `value="starter" checked`, `name="source_repo"`, `name="source_ref"`,
		`data-action="` + websiteUpload(f.adminIn) + `"`, fmt.Sprintf(`data-max-files="%d"`, gateway.UploadMaxFiles),
		fmt.Sprintf(`data-max-file-bytes="%d"`, gateway.UploadMaxFileBytes), fmt.Sprintf(`data-max-total-bytes="%d"`, gateway.UploadMaxTotalBytes),
		"Up to 2000 files, 5 MB each, 25 MB in total.", "webkitdirectory", "<noscript>"} {
		if !strings.Contains(body, want) {
			t.Errorf("the website form lacks %s", want)
		}
	}
	if !allowedScriptTag(body) {
		t.Error("the form has a script other than the first-party ones")
	}
	other := f.admin.do("GET", "/installs/"+f.adminIn+"/market/templates/web-app-postgres/install", nil).Body.String()
	if strings.Contains(other, "Start from") || strings.Contains(other, "data-upload") {
		t.Error("a template without its own code offers Start from")
	}
	// A template that builds the team's own Dockerfile has no starter:
	// the upload is chosen and the port is asked for.
	app := f.admin.do("GET", "/installs/"+f.adminIn+"/market/templates/app/install", nil).Body.String()
	for _, want := range []string{"<legend>Start from</legend>", `value="upload" checked`, `value="repo"`, `name="input.port"`} {
		if !strings.Contains(app, want) {
			t.Errorf("the app form lacks %s", want)
		}
	}
	if strings.Contains(app, `value="starter"`) {
		t.Error("the app form offers a starter")
	}
}

// My repository goes to the gateway, which runs the install; a bad address
// is refused before any call.
func TestStartFromRepository(t *testing.T) {
	f, sg := newSiteTeam(t)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `"}`
	path := websiteForm(f.adminIn)
	for _, bad := range []string{"http://example.com/acme/site", "https://user:pw@example.com/acme/site", "https://example.com", "not an address"} {
		rec := f.admin.do("POST", path, url.Values{"csrf": {f.admin.csrf(path)}, "name": {"acme"}, "start_from": {"repo"}, "source_repo": {bad}})
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Nothing was installed.") {
			t.Errorf("%s: %d", bad, rec.Code)
		}
	}
	if n := len(sg.all()); n != 0 {
		t.Fatalf("%d gateway calls for bad addresses", n)
	}
	rec := f.admin.do("POST", path, url.Values{"csrf": {f.admin.csrf(path)}, "name": {"acme"}, "start_from": {"repo"},
		"source_repo": {"https://example.com/acme/site"}, "source_ref": {"dev"}})
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/installs/"+f.adminIn+"/templates/") {
		t.Fatalf("start: %d %s", rec.Code, rec.Body.String())
	}
	calls := sg.all()
	if len(calls) != 1 || calls[0].path != "/api/templates/install" {
		t.Fatalf("calls %+v", calls)
	}
	st := calls[0].start
	if st.Template != "website" || st.Name != "acme" || st.SourceRepo != "https://example.com/acme/site" || st.SourceRef != "dev" || st.RequestedBy != "boss@example.test" {
		t.Fatalf("started %+v", st)
	}
	if _, err := f.e.store.StackApp(teamOf(t, f.e, f.adminID), gwInstallID, siteApp); err != nil {
		t.Errorf("the started site is not recorded as the team's: %v", err)
	}
	page := f.admin.do("GET", rec.Header().Get("Location"), nil).Body.String()
	if !strings.Contains(page, "Your workspace runs this install itself") || strings.Contains(page, "Try again from the failed step") {
		t.Errorf("the install's page: %s", between(page, "<main", "</main>"))
	}
	// A refusal keeps the gateway's sentence.
	sg.status, sg.answer = http.StatusConflict, "an app named acme already exists; choose another name"
	rec = f.admin.do("POST", path, url.Values{"csrf": {f.admin.csrf(path)}, "name": {"acme"}, "start_from": {"repo"}, "source_repo": {"https://example.com/acme/site"}})
	if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), "An app named acme already exists; choose another name.") {
		t.Errorf("refusal: %d", rec.Code)
	}
}

// An upload is streamed to the gateway as path and file pairs, with the
// member's name as requested_by, and its result page groups what was left
// out, escaped.
func TestUploadInstallStreams(t *testing.T) {
	f, sg := newSiteTeam(t)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `","upload":{"repo":"yard/acme","commit":"abc","files":2,` +
		`"skipped":[{"path":"node_modules/x.js","reason":"ignored"},{"path":"<b>key</b>.pem","reason":"secret"},{"path":"old.zip","reason":"archive"}],"env_keys":["API_KEY"]}}`
	big := bytes.Repeat([]byte("abcdefghij"), 400000) // 4 MB
	files := []upFile{{"site/index.html", []byte("<h1>hi</h1>")}, {"site/assets/big.bin", big}}
	tok := f.admin.csrf(websiteForm(f.adminIn))
	body, ct := uploadBody(tok, [][2]string{{"name", "acme"}, {"start_from", "upload"}, {"requested_by", "someone else"}}, files)
	rec := f.admin.postUpload(websiteUpload(f.adminIn), ct, body)
	if rec.Code != http.StatusOK || rec.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	var ans struct{ Next string }
	json.Unmarshal(rec.Body.Bytes(), &ans)
	calls := sg.all()
	if len(calls) != 1 || calls[0].path != "/api/templates/install-files" || calls[0].query.Encode() != "name=acme&template=website" {
		t.Fatalf("calls %+v", calls)
	}
	want := [][2]string{{"requested_by", "boss@example.test"}, {"path", "site/index.html"}, {"file:index.html", "<h1>hi</h1>"},
		{"path", "site/assets/big.bin"}, {"file:big.bin", string(big)}}
	if got := calls[0].parts; len(got) != len(want) {
		t.Fatalf("%d parts", len(got))
	} else {
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("part %d: %q, want %q", i, got[i][0], want[i][0])
			}
		}
	}
	if !strings.HasPrefix(ans.Next, "/installs/"+f.adminIn+"/uploads/") {
		t.Fatalf("next %q", ans.Next)
	}
	page := f.admin.do("GET", ans.Next, nil).Body.String()
	for _, w := range []string{"Uploaded 2 files.", skipGroupWords[gateway.UploadSkipIgnored].Heading, skipGroupWords[gateway.UploadSkipSecret].Heading,
		skipGroupWords[gateway.UploadSkipArchive].Heading, "Upload the files inside it instead.", "&lt;b&gt;key&lt;/b&gt;.pem", "<code>API_KEY</code>",
		"Settings your code reads", envKeysWords, "Follow the install",
		`href="/installs/` + f.adminIn + `/apps/` + siteApp + `/env?names=API_KEY"`, "Add them under Environment"} {
		if !strings.Contains(page, w) {
			t.Errorf("the result lacks %s", w)
		}
	}
	if strings.Contains(page, "<b>key</b>") {
		t.Error("a file name is not escaped")
	}
	// Another team's member does not see it.
	other := f.e.browser("192.0.2.150")
	f.e.addAccount("other@example.test", "a long test password", false)
	other.mustSignIn("other@example.test", "a long test password")
	if rec := other.do("GET", ans.Next, nil); rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), "Uploaded 2 files") {
		t.Error("another account sees the upload")
	}
}

// The caps are checked as the bytes go by, naming the file; a bad path or
// an empty upload is refused before the gateway is called.
func TestUploadCapsAndPaths(t *testing.T) {
	f, sg := newSiteTeam(t)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `"}`
	tok := f.admin.csrf(websiteForm(f.adminIn))
	fields := [][2]string{{"name", "acme"}}
	post := func(files []upFile) *httptest.ResponseRecorder {
		body, ct := uploadBody(tok, fields, files)
		return f.admin.postUpload(websiteUpload(f.adminIn), ct, body)
	}
	for _, bad := range []string{"", "/etc/passwd", "../up.txt", "a/../../b", `a\b.txt`, "a\x00b", "a//b", "a\r\nb", "a\tb", "a\x7fb"} {
		rec := post([]upFile{{bad, []byte("x")}})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%q: %d %s", bad, rec.Code, rec.Body.String())
		}
	}
	if rec := post(nil); rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Choose a folder or files") {
		t.Errorf("no files: %d %s", rec.Code, rec.Body.String())
	}
	if n := len(sg.all()); n != 0 {
		t.Fatalf("%d gateway calls before the files were checked", n)
	}
	five := bytes.Repeat([]byte("x"), gateway.UploadMaxFileBytes)
	rec := post([]upFile{{"ok.txt", []byte("x")}, {"assets/video.mp4", append(five, 'y')}})
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "assets/video.mp4 is larger than 5 MB; a file may be at most 5 MB.") {
		t.Errorf("one file over: %d %s", rec.Code, rec.Body.String())
	}
	var many []upFile
	for i := 0; i < 5; i++ {
		many = append(many, upFile{fmt.Sprintf("part%d.bin", i), five})
	}
	many = append(many, upFile{"last.bin", []byte("over")})
	rec = post(many)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "larger than 25 MB in total (at last.bin)") {
		t.Errorf("total over: %d %s", rec.Code, rec.Body.String())
	}
	var lots []upFile
	for i := 0; i <= gateway.UploadMaxFiles; i++ {
		lots = append(lots, upFile{fmt.Sprintf("f%d.txt", i), []byte("x")})
	}
	rec = post(lots)
	if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), "more than 2000 files") {
		t.Errorf("too many files: %d %s", rec.Code, rec.Body.String())
	}
	// A body announced over the cap is refused before anything is read.
	body, ct := uploadBody(tok, fields, []upFile{{"a.txt", []byte("a")}})
	req := httptest.NewRequest("POST", testPublicURL+websiteUpload(f.adminIn), body)
	req.ContentLength = maxUploadBody + 1
	req.RemoteAddr = f.admin.ip + ":40000"
	req.Header.Set("Content-Type", ct)
	for _, c := range f.admin.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rr := httptest.NewRecorder()
	f.e.h.ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("announced over the cap: %d", rr.Code)
	}
	if n := len(sg.all()); n != 0 {
		t.Errorf("%d refused uploads arrived whole at the gateway", n)
	}
}

// An upload needs the session's token as its first part, a multipart body,
// and a member who may change apps.
func TestUploadRefusals(t *testing.T) {
	f, sg := newSiteTeam(t)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `"}`
	tok := f.admin.csrf(websiteForm(f.adminIn))
	files := []upFile{{"index.html", []byte("hi")}}
	fields := [][2]string{{"name", "acme"}}
	for name, c := range map[string]struct {
		b      *browser
		tok    string
		ct     string
		status int
	}{
		"no csrf":          {f.admin, "-", "", http.StatusForbidden},
		"wrong csrf":       {f.admin, "nope", "", http.StatusForbidden},
		"not multipart":    {f.admin, tok, "application/octet-stream", http.StatusForbidden},
		"no boundary":      {f.admin, tok, "multipart/form-data", http.StatusBadRequest},
		"contributor":      {f.con, f.con.csrf("/installs/" + f.conIn), "", http.StatusForbidden},
		"another's token":  {f.dev, tok, "", http.StatusForbidden},
		"signed out":       {f.e.browser("192.0.2.160"), tok, "", http.StatusForbidden},
		"not this install": {f.admin, tok, "", http.StatusNotFound},
	} {
		body, ct := uploadBody(c.tok, fields, files)
		if c.ct != "" {
			ct = c.ct
		}
		path := websiteUpload(f.adminIn)
		if name == "not this install" {
			path = "/installs/" + hex32("9") + "/market/templates/website/upload"
		}
		if rec := c.b.postUpload(path, ct, body); rec.Code != c.status {
			t.Errorf("%s: %d, want %d: %s", name, rec.Code, c.status, rec.Body.String())
		}
	}
	// From another site.
	body, ct := uploadBody(tok, fields, files)
	req := httptest.NewRequest("POST", testPublicURL+websiteUpload(f.adminIn), body)
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Origin", "https://evil.example.com")
	for _, c := range f.admin.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	rr := httptest.NewRecorder()
	f.e.h.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Errorf("cross-site: %d", rr.Code)
	}
	// A template that does not take the team's own code.
	body, ct = uploadBody(tok, fields, files)
	if rec := f.admin.postUpload("/installs/"+f.adminIn+"/market/templates/web-app-postgres/upload", ct, body); rec.Code != http.StatusNotFound {
		t.Errorf("web-app-postgres: %d", rec.Code)
	}
	if n := len(sg.all()); n != 0 {
		t.Errorf("%d gateway calls", n)
	}
	// The gateway's refusal is shown in its own words.
	sg.status, sg.answer = http.StatusBadRequest, "the upload has no index.html or Dockerfile"
	body, ct = uploadBody(tok, fields, files)
	rec := f.admin.postUpload(websiteUpload(f.adminIn), ct, body)
	if rec.Code != http.StatusBadRequest || rec.Body.String() != "The upload has no index.html or Dockerfile. Nothing was uploaded." {
		t.Errorf("refusal: %d %q", rec.Code, rec.Body.String())
	}
	// A plain form posted to the upload says the upload needs the script.
	if rec := f.admin.do("POST", websiteUpload(f.adminIn), url.Values{"csrf": {tok}, "name": {"acme"}}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "needs JavaScript") {
		t.Errorf("a plain form: %d", rec.Code)
	}
	// Posted to the install form without the script, it says why.
	path := websiteForm(f.adminIn)
	if rec := f.admin.do("POST", path, url.Values{"csrf": {tok}, "name": {"acme"}, "start_from": {"upload"}}); rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "needs JavaScript") {
		t.Errorf("no script: %d", rec.Code)
	}
}

// "Upload a new version" is on a site's page only, and sends the files to
// the site's app.
func TestUploadNewVersion(t *testing.T) {
	f, sg := newSiteTeam(t)
	f.g.mu.Lock()
	f.g.apps = []gateway.App{
		{ID: siteApp, Name: "acme", Template: "website", State: "running", Hosts: []string{"acme.example.com"}},
		{ID: hex32("2"), Name: "crm", Recipe: "twenty", State: "running", Hosts: []string{"crm.example.com"}},
		{ID: hex32("3"), Name: "theirs", Template: "website", State: "running"},
	}
	f.g.mu.Unlock()
	ownApp(t, f, f.g.URL(), siteApp, "acme", "")
	ownApp(t, f, f.g.URL(), hex32("2"), "crm", "twenty")
	base := "/installs/" + f.adminIn + "/apps/"
	page := f.admin.do("GET", base+siteApp, nil).Body.String()
	if !strings.Contains(page, "Upload a new version") || !strings.Contains(page, `data-action="`+base+siteApp+`/upload"`) {
		t.Fatal("the site's page has no upload")
	}
	if strings.Contains(f.admin.do("GET", base+hex32("2"), nil).Body.String(), "Upload a new version") {
		t.Error("an app that is not a site offers an upload")
	}
	if strings.Contains(f.admin.do("GET", base+hex32("3"), nil).Body.String(), "Upload a new version") {
		t.Error("a site the team did not install offers an upload")
	}
	if strings.Contains(f.con.do("GET", base+siteApp, nil).Body.String(), "Upload a new version") {
		t.Error("a contributor is offered an upload")
	}
	tok := f.admin.csrf(base + siteApp)
	body, ct := uploadBody(tok, nil, []upFile{{"index.html", []byte("v2")}})
	if rec := f.admin.postUpload(base+hex32("2")+"/upload", ct, body); rec.Code != http.StatusNotFound {
		t.Errorf("an app that is not a site: %d", rec.Code)
	}
	body, ct = uploadBody(tok, nil, []upFile{{"index.html", []byte("v2")}})
	if rec := f.admin.postUpload(base+hex32("3")+"/upload", ct, body); rec.Code != http.StatusForbidden {
		t.Errorf("a site the team did not install: %d", rec.Code)
	}
	sg.answer = `{"repo":"yard/acme","commit":"def","files":1,"skipped":[]}`
	body, ct = uploadBody(tok, nil, []upFile{{"index.html", []byte("v2")}})
	rec := f.admin.postUpload(base+siteApp+"/upload", ct, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	calls := sg.all()
	if len(calls) != 1 || calls[0].path != "/api/sites/upload-files" || calls[0].query.Encode() != "app="+siteApp ||
		len(calls[0].parts) != 3 || calls[0].parts[0] != [2]string{"requested_by", "boss@example.test"} || calls[0].parts[2] != [2]string{"file:index.html", "v2"} {
		t.Fatalf("calls %+v", calls)
	}
	var ans struct{ Next string }
	json.Unmarshal(rec.Body.Bytes(), &ans)
	res := f.admin.do("GET", ans.Next, nil).Body.String()
	if !strings.Contains(res, "Uploaded 1 files as a new version. It is building now.") || strings.Contains(res, "Left out") || !strings.Contains(res, base+siteApp) {
		t.Errorf("result: %s", between(res, "<main", "</main>"))
	}
}

func TestSkipGroups(t *testing.T) {
	var skipped []gateway.UploadSkipped
	for i := 0; i <= skipCollapseAt; i++ {
		skipped = append(skipped, gateway.UploadSkipped{Path: fmt.Sprintf("node_modules/%d.js", i), Reason: gateway.UploadSkipIgnored})
	}
	skipped = append(skipped, gateway.UploadSkipped{Path: "x.tar", Reason: gateway.UploadSkipArchive}, gateway.UploadSkipped{Path: ".env", Reason: gateway.UploadSkipSecret},
		gateway.UploadSkipped{Path: "odd", Reason: "something new"})
	g := skipGroups(skipped, 3)
	if !strings.HasPrefix(g[0].Note, "3 files in .git, node_modules") {
		t.Errorf("note %q", g[0].Note)
	}
	if len(skipGroups(nil, 2)) != 1 || len(skipGroups(nil, 0)) != 0 {
		t.Error("dropped files alone make the left-out group")
	}
	if len(g) != 4 || g[0].Heading != skipGroupWords[gateway.UploadSkipIgnored].Heading || !g[0].Folded || g[1].Paths[0] != ".env" ||
		g[2].Hint != "Upload the files inside it instead." || g[3].Heading != "Left out" || g[3].Folded {
		t.Fatalf("%+v", g)
	}
	if uploadCaps() != "Up to 2000 files, 5 MB each, 25 MB in total." {
		t.Error(uploadCaps())
	}
}

// Files upload.Ignored leaves out are dropped on the way, not sent and
// not counted against the caps; the result counts them with those
// console.js did not send.
func TestUploadDropsIgnored(t *testing.T) {
	f, sg := newSiteTeam(t)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `","upload":{"repo":"yard/acme","commit":"abc","files":1,"skipped":[]}}`
	tok := f.admin.csrf(websiteForm(f.adminIn))
	huge := bytes.Repeat([]byte("n"), gateway.UploadMaxFileBytes+1)
	body, ct := uploadBody(tok, [][2]string{{"name", "acme"}, {ignoredField, "5"}},
		[]upFile{{"node_modules/big.bin", huge}, {"index.html", []byte("hi")}, {"site/.git/config", []byte("x")}})
	rec := f.admin.postUpload(websiteUpload(f.adminIn), ct, body)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	calls := sg.all()
	if len(calls) != 1 || len(calls[0].parts) != 3 || calls[0].parts[1] != [2]string{"path", "index.html"} {
		t.Fatalf("calls %+v", calls)
	}
	var ans struct{ Next string }
	json.Unmarshal(rec.Body.Bytes(), &ans)
	page := f.admin.do("GET", ans.Next, nil).Body.String()
	if !strings.Contains(page, skipGroupWords[gateway.UploadSkipIgnored].Heading) || !strings.Contains(page, "7 files in .git, node_modules") {
		t.Errorf("the result does not count the left-out files: %s", between(page, "<main", "</main>"))
	}
	// Only left-out files is no upload.
	body, ct = uploadBody(tok, [][2]string{{"name", "acme"}}, []upFile{{".git/HEAD", []byte("x")}})
	if rec := f.admin.postUpload(websiteUpload(f.adminIn), ct, body); rec.Code != http.StatusBadRequest {
		t.Errorf("only left-out files: %d", rec.Code)
	}
	// The page gives the script the names from the one list.
	form := f.admin.do("GET", websiteForm(f.adminIn), nil).Body.String()
	if !strings.Contains(form, `data-ignored=".git node_modules __MACOSX .DS_Store"`) || !strings.Contains(form, `data-ignored-field="`+ignoredField+`"`) {
		t.Error("the form lacks the left-out names")
	}
}

// Parts out of order are refused.
func TestUploadSmuggledParts(t *testing.T) {
	f, sg := newSiteTeam(t)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `"}`
	tok := f.admin.csrf(websiteForm(f.adminIn))
	build := func(write func(mw *multipart.Writer)) (*bytes.Buffer, string) {
		var b bytes.Buffer
		mw := multipart.NewWriter(&b)
		mw.WriteField("csrf", tok)
		mw.WriteField("name", "acme")
		write(mw)
		mw.Close()
		return &b, mw.FormDataContentType()
	}
	file := func(mw *multipart.Writer, name string) {
		fw, _ := mw.CreateFormFile("file", name)
		fw.Write([]byte("x"))
	}
	for name, write := range map[string]func(*multipart.Writer){
		"a text part after the files": func(mw *multipart.Writer) {
			mw.WriteField("path", "a.txt")
			file(mw, "a.txt")
			mw.WriteField("name", "other")
		},
		"a file before the first path": func(mw *multipart.Writer) { file(mw, "a.txt") },
		"a part between path and file": func(mw *multipart.Writer) {
			mw.WriteField("path", "a.txt")
			mw.WriteField("name", "x")
			file(mw, "a.txt")
		},
		"a path with no file": func(mw *multipart.Writer) { mw.WriteField("path", "a.txt") },
	} {
		body, ct := build(write)
		if rec := f.admin.postUpload(websiteUpload(f.adminIn), ct, body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
	// A second csrf part does not stand in for a wrong first one.
	var b bytes.Buffer
	mw := multipart.NewWriter(&b)
	mw.WriteField("csrf", "wrong")
	mw.WriteField("csrf", tok)
	mw.Close()
	if rec := f.admin.postUpload(websiteUpload(f.adminIn), mw.FormDataContentType(), &b); rec.Code != http.StatusForbidden {
		t.Errorf("second csrf: %d", rec.Code)
	}
	if n := len(sg.all()); n != 0 {
		t.Errorf("%d uploads arrived whole", n)
	}
}

// deadlineWriter records the deadlines an upload's handler sets.
type deadlineWriter struct {
	*httptest.ResponseRecorder
	read, write time.Time
}

func (d *deadlineWriter) SetReadDeadline(t time.Time) error  { d.read = t; return nil }
func (d *deadlineWriter) SetWriteDeadline(t time.Time) error { d.write = t; return nil }

// An upload moves the server's short deadlines out for its body and the
// gateway's answer.
func TestUploadDeadlines(t *testing.T) {
	f, sg := newSiteTeam(t)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `"}`
	tok := f.admin.csrf(websiteForm(f.adminIn))
	body, ct := uploadBody(tok, [][2]string{{"name", "acme"}}, []upFile{{"index.html", []byte("hi")}})
	req := httptest.NewRequest("POST", testPublicURL+websiteUpload(f.adminIn), body)
	req.RemoteAddr = f.admin.ip + ":40000"
	req.Header.Set("Content-Type", ct)
	req.Header.Set("Origin", testPublicURL)
	for _, c := range f.admin.cookies {
		req.AddCookie(&http.Cookie{Name: c.Name, Value: c.Value})
	}
	dw := &deadlineWriter{ResponseRecorder: httptest.NewRecorder()}
	start := time.Now()
	f.e.h.ServeHTTP(dw, req)
	if dw.Code != http.StatusOK {
		t.Fatalf("upload: %d %s", dw.Code, dw.Body.String())
	}
	if d := dw.read.Sub(start); d < uploadReadTimeout-time.Minute || d > uploadReadTimeout+time.Minute {
		t.Errorf("read deadline in %v", d)
	}
	if d := dw.write.Sub(start); d < uploadReadTimeout+uploadAnswerTimeout-time.Minute || d > uploadReadTimeout+uploadAnswerTimeout+time.Minute {
		t.Errorf("write deadline in %v", d)
	}
}

// A result is shown only on the workspace it was uploaded to, and a
// finished site install the console ran offers a new version.
func TestUploadResultScopeAndRunPage(t *testing.T) {
	f, sg := newSiteTeam(t)
	sg.answer = `{"install_id":"run1","app":"` + siteApp + `"}`
	tok := f.admin.csrf(websiteForm(f.adminIn))
	body, ct := uploadBody(tok, [][2]string{{"name", "shop"}}, []upFile{{"index.html", []byte("hi")}})
	rec := f.admin.postUpload(websiteUpload(f.adminIn), ct, body)
	var ans struct{ Next string }
	json.Unmarshal(rec.Body.Bytes(), &ans)
	if rec.Code != http.StatusOK || f.admin.do("GET", ans.Next, nil).Code != http.StatusOK {
		t.Fatalf("upload: %d %s", rec.Code, rec.Body.String())
	}
	g2 := newFakeGateway(t, gwKeyB, strings.Repeat("e", 32))
	second := f.admin.mustAddInstall("Plain box", g2.URL(), gwKeyB)
	other := strings.Replace(ans.Next, "/installs/"+f.adminIn+"/", "/installs/"+second+"/", 1)
	if rec := f.admin.do("GET", other, nil); rec.Code != http.StatusNotFound {
		t.Errorf("the result on another workspace: %d", rec.Code)
	}
	tinst := addTemplateInstallRow(t, f.e, f.adminID, f.adminIn, hex32("4"))
	page := f.admin.do("GET", "/installs/"+f.adminIn+"/templates/"+tinst, nil).Body.String()
	if !strings.Contains(page, `data-action="/installs/`+f.adminIn+`/apps/`+hex32("4")+`/upload"`) {
		t.Error("a finished site install's page offers no new version")
	}
}
