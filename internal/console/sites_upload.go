package console

// A site from the team's own code: the website template's install form
// starts from the starter site, from the team's own public repository, or
// from the project's files uploaded in the browser; a site's page takes a
// new version as uploaded files. The workspace's gateway runs these
// installs (madeByWorkspace) and commits the files, so version control
// starts in Gitea at the upload.
//
// An upload is the browser's multipart form, built by console.js: the csrf
// field first (sessionAndCSRF checks it, reading only that part), then the
// form's other fields, then for each file a path part and its file part.
// It is streamed to the gateway part by part as it arrives: nothing is
// written to disk and no copy is kept. The caps are checked on the way,
// and the first file over is named; the gateway checks them again.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
)

const (
	// maxUploadBody caps an upload's whole request body.
	maxUploadBody = gateway.UploadMaxTotalBytes + gateway.UploadBodyMargin
	// uploadReadTimeout is how long an upload's body may take to arrive,
	// and uploadAnswerTimeout how long the gateway may then take to
	// answer. They replace the server's short deadlines for an upload.
	uploadReadTimeout   = 10 * time.Minute
	uploadAnswerTimeout = 10 * time.Minute
	// maxUploadResults caps the results kept for their pages; the oldest
	// goes first. maxResultPaths and maxResultEnvKeys cap one result's
	// lists.
	maxUploadResults = 200
	maxResultPaths   = 500
	maxResultEnvKeys = 200
	// maxLeftCount caps the count of left-out files console.js reports.
	maxLeftCount = 1 << 24
	// ignoredField is the form field in which console.js says how many
	// files it left out (upload.Ignored) and did not send.
	ignoredField = "ignored"
	// maxUploadPath caps one file's path.
	maxUploadPath = 1024
	// maxUploadFields caps the form fields before the first file.
	maxUploadFields = 64
	// maxCSRFPart caps the csrf part an upload starts with.
	maxCSRFPart = 256
	// uploadKeptFor is how long an upload's result page can be opened.
	uploadKeptFor = time.Hour
)

// Where a site starts from (the install form's start_from).
const (
	startStarter = "starter"
	startRepo    = "repo"
	startUpload  = "upload"
)

// startOption is one choice of Start from: its value, words, whether it
// is chosen, and which fields follow it (Repo: the repository's address
// and branch; Upload: the upload control). The page's CSS shows the
// chosen one's fields.
type startOption struct {
	Value, Label          string
	Checked, Repo, Upload bool
}

// startOptions are Start from's choices for t, with chosen checked: no
// starter for a template that builds the team's own Dockerfile, which has
// none.
func startOptions(t *templates.Template, chosen string) []startOption {
	var out []startOption
	if !t.OwnDockerfile() {
		out = append(out, startOption{Value: startStarter, Label: "Starter site: a simple page to change later"})
	}
	out = append(out,
		startOption{Value: startRepo, Label: "My repository: a public Git repository, such as one on GitHub", Repo: true},
		startOption{Value: startUpload, Label: "Upload my project: a folder or files from this computer", Upload: true},
	)
	for i := range out {
		out[i].Checked = out[i].Value == chosen
	}
	return out
}

// defaultStart is where t starts from when the form does not say: its
// starter, or for a template that has none, an upload.
func defaultStart(t *templates.Template) string {
	if t.OwnDockerfile() {
		return startUpload
	}
	return startStarter
}

// startFromOf is the form's start_from for t, defaultStart when it is not
// one t offers.
func startFromOf(t *templates.Template, form url.Values) string {
	switch v := form.Get("start_from"); v {
	case startRepo, startUpload:
		return v
	}
	return defaultStart(t)
}

// uploadNeedsJS is why an upload posted without console.js is refused.
const uploadNeedsJS = "Uploading your project needs JavaScript in this browser. Turn it on for this site, or start from your repository instead."

// uploadPathRe matches the two routes that take an upload.
var uploadPathRe = regexp.MustCompile(`^/installs/[^/]+/(market/templates/[^/]+|apps/[^/]+)/upload$`)

// isUploadPath says path takes an upload (sessionAndCSRF).
func isUploadPath(path string) bool { return uploadPathRe.MatchString(path) }

// mb is n bytes in whole MB, rounded up.
func mb(n int64) int64 { return (n + 1<<20 - 1) >> 20 }

// uploadCaps is the caps in words, from the gateway's constants.
func uploadCaps() string {
	return fmt.Sprintf("Up to %d files, %d MB each, %d MB in total.", gateway.UploadMaxFiles, mb(gateway.UploadMaxFileBytes), mb(gateway.UploadMaxTotalBytes))
}

// uploadBox is the upload control: where it posts, its CSRF token, its
// button, and the caps the script checks before it sends, in words and as
// numbers (data attributes).
//
// Ignored is upload.IgnoredNames, space-separated, which the script leaves
// out before it checks or sends, and IgnoredField the field it counts
// them in. NeedsJS is the note shown without the script.
type uploadBox struct {
	Action, CSRF, Label, Caps             string
	MaxFiles, MaxFileBytes, MaxTotalBytes int64
	Ignored, IgnoredField, NeedsJS        string
}

func newUploadBox(action, csrf, label string) *uploadBox {
	return &uploadBox{Action: action, CSRF: csrf, Label: label, Caps: uploadCaps(),
		MaxFiles: gateway.UploadMaxFiles, MaxFileBytes: gateway.UploadMaxFileBytes, MaxTotalBytes: gateway.UploadMaxTotalBytes,
		Ignored: strings.Join(upload.IgnoredNames, " "), IgnoredField: ignoredField, NeedsJS: uploadNeedsJS}
}

// --- reading the browser's upload ---

// uploadError is an upload the console refuses, with the status and the
// sentence the person reads.
type uploadError struct {
	status int
	msg    string
}

func (e *uploadError) Error() string { return e.msg }

func refuseUpload(status int, format string, args ...any) error {
	return &uploadError{status: status, msg: fmt.Sprintf(format, args...)}
}

// tooBig is the refusal for a body over maxUploadBody.
func tooBig() error {
	return refuseUpload(http.StatusRequestEntityTooLarge, "The upload is larger than %d MB in total. Nothing was uploaded.", mb(gateway.UploadMaxTotalBytes))
}

// readErr is the refusal for a read of the body that failed.
func readErr(err error) error {
	var big *http.MaxBytesError
	if errors.As(err, &big) {
		return tooBig()
	}
	return refuseUpload(http.StatusBadRequest, "The upload did not arrive whole. Nothing was uploaded; try again.")
}

// openUpload checks an upload's request before its handler runs: a
// multipart form whose first part is the csrf field with the session's
// token. Only that part is read. The reader goes on from the next part.
func (s *Server) openUpload(r *http.Request, st *reqState) (*multipart.Reader, string) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return nil, "content-type"
	}
	mr, err := r.MultipartReader()
	if err != nil {
		return nil, "content-type"
	}
	p, err := mr.NextPart()
	if err != nil || p.FormName() != "csrf" {
		return nil, "csrf"
	}
	tok, err := io.ReadAll(io.LimitReader(p, maxCSRFPart))
	if err != nil || st.session == nil || !equalTokens(string(tok), st.session.CSRF) {
		return nil, "csrf"
	}
	return mr, ""
}

// uploadReader reads an upload's fields, then its files, checking each
// path and the caps as the bytes go by.
type uploadReader struct {
	mr      *multipart.Reader
	pending *multipart.Part // the first path part, read with the fields
	first   *client.UploadFile
	files   int
	total   int64
	// dropped counts the files left out (upload.Ignored) on the way.
	dropped int
}

// start reads the fields and the first file's path, so an upload with no
// files or a bad first path is refused before the gateway is called.
func (u *uploadReader) start() (url.Values, error) {
	form, err := u.fields()
	if err != nil {
		return nil, err
	}
	f, err := u.nextPart()
	if err != nil {
		return nil, err
	}
	u.first = &f
	return form, nil
}

// next is the client's next file, the one start read first.
func (u *uploadReader) next() (client.UploadFile, error) {
	if f := u.first; f != nil {
		u.first = nil
		return *f, nil
	}
	return u.nextPart()
}

// fields reads the text fields before the first file.
func (u *uploadReader) fields() (url.Values, error) {
	out := url.Values{}
	for n := 0; ; n++ {
		p, err := u.mr.NextPart()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, readErr(err)
		}
		if p.FormName() == "path" {
			u.pending = p
			return out, nil
		}
		if n == maxUploadFields || p.FileName() != "" {
			return nil, refuseUpload(http.StatusBadRequest, "The form was not sent the way this page sends it. Reload the page and try again.")
		}
		v, err := readText(p, maxInputValue)
		if err != nil {
			return nil, err
		}
		out.Add(p.FormName(), v)
	}
}

// readText reads a text part of at most max bytes.
func readText(p *multipart.Part, max int) (string, error) {
	b, err := io.ReadAll(io.LimitReader(p, int64(max)+1))
	if err != nil {
		return "", readErr(err)
	}
	if len(b) > max || !utf8.Valid(b) {
		return "", refuseUpload(http.StatusBadRequest, "A field of the form is too long or not text. Nothing was uploaded.")
	}
	return string(b), nil
}

// nextPart reads the next file: a path part, then its file part. A file
// upload.Ignored leaves out is read past, not sent and not counted
// against the caps (dropped), as the gateway does.
func (u *uploadReader) nextPart() (client.UploadFile, error) {
	for {
		p := u.pending
		u.pending = nil
		if p == nil {
			var err error
			if p, err = u.mr.NextPart(); errors.Is(err, io.EOF) {
				if u.files == 0 {
					return client.UploadFile{}, refuseUpload(http.StatusBadRequest, "Choose a folder or files to upload first. Folders such as node_modules and .git are left out.")
				}
				return client.UploadFile{}, io.EOF
			} else if err != nil {
				return client.UploadFile{}, readErr(err)
			}
		}
		if p.FormName() != "path" {
			return client.UploadFile{}, refuseUpload(http.StatusBadRequest, "The files were not sent the way this page sends them. Reload the page and try again.")
		}
		path, err := readText(p, maxUploadPath)
		if err != nil {
			return client.UploadFile{}, err
		}
		if bad := badUploadPath(path); bad != "" {
			return client.UploadFile{}, refuseUpload(http.StatusBadRequest, "%s Nothing was uploaded.", bad)
		}
		f, err := u.mr.NextPart()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = refuseUpload(http.StatusBadRequest, "The upload ended before %s. Nothing was uploaded; try again.", path)
			}
			return client.UploadFile{}, readErrOr(err)
		}
		if f.FormName() != "file" {
			return client.UploadFile{}, refuseUpload(http.StatusBadRequest, "The files were not sent the way this page sends them. Reload the page and try again.")
		}
		if upload.Ignored(path) {
			if _, err := io.Copy(io.Discard, f); err != nil {
				return client.UploadFile{}, readErr(err)
			}
			u.dropped++
			continue
		}
		if u.files++; u.files > gateway.UploadMaxFiles {
			return client.UploadFile{}, refuseUpload(http.StatusRequestEntityTooLarge, "The upload has more than %d files; an upload may have at most %d. Nothing was uploaded.", gateway.UploadMaxFiles, gateway.UploadMaxFiles)
		}
		return client.UploadFile{Path: path, Body: &capReader{u: u, path: path, r: f}}, nil
	}
}

// readErrOr keeps an uploadError, and makes any other error readErr.
func readErrOr(err error) error {
	var ue *uploadError
	if errors.As(err, &ue) {
		return err
	}
	return readErr(err)
}

// badUploadPath says what is wrong with a file's path, or "".
func badUploadPath(p string) string {
	switch {
	case p == "":
		return "A file has no name."
	case strings.HasPrefix(p, "/") || strings.ContainsAny(p, "\\") || strings.ContainsFunc(p, isControl) || !utf8.ValidString(p):
		return fmt.Sprintf("%q is not a path inside your project.", p)
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Sprintf("%q is not a path inside your project.", p)
		}
	}
	return ""
}

// isControl is a C0 control character or DEL: never in a path.
func isControl(r rune) bool { return r < 0x20 || r == 0x7f }

// capReader is one file's bytes, counted against the caps.
type capReader struct {
	u    *uploadReader
	path string
	r    io.Reader
	n    int64
}

func (c *capReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	c.u.total += int64(n)
	switch {
	case c.n > gateway.UploadMaxFileBytes:
		return n, refuseUpload(http.StatusRequestEntityTooLarge, "%s is larger than %d MB; a file may be at most %d MB. Nothing was uploaded.", c.path, mb(gateway.UploadMaxFileBytes), mb(gateway.UploadMaxFileBytes))
	case c.u.total > gateway.UploadMaxTotalBytes:
		return n, refuseUpload(http.StatusRequestEntityTooLarge, "The upload is larger than %d MB in total (at %s). Nothing was uploaded.", mb(gateway.UploadMaxTotalBytes), c.path)
	case err != nil && !errors.Is(err, io.EOF):
		return n, readErr(err)
	}
	return n, err
}

// --- answers to the browser ---

// writeUploadText answers an upload with a sentence: console.js shows it.
func writeUploadText(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	io.WriteString(w, msg)
}

// uploadFailed answers an upload that did not go through: the console's
// own refusal, or the gateway's.
func (s *Server) uploadFailed(w http.ResponseWriter, r *http.Request, in *Install, err error) {
	var ue *uploadError
	if errors.As(err, &ue) {
		writeUploadText(w, ue.status, ue.msg)
		return
	}
	status, msg := s.workspaceRefusal(r, in, err)
	writeUploadText(w, status, msg+" Nothing was uploaded.")
}

// workspaceRefusal is the sentence for a gateway that refused or did not
// take a start or an upload: its own sentence when it refused (400, 409),
// appGatewayProblem's otherwise.
func (s *Server) workspaceRefusal(r *http.Request, in *Install, err error) (int, string) {
	if st := client.StatusCode(err); st == http.StatusBadRequest || st == http.StatusConflict {
		if client.Reason(err) == "" {
			return st, sentence(client.RefusalText(err))
		}
	}
	return s.appGatewayProblem(r, in, err)
}

// uploadDone sends the browser to the upload's result.
func uploadDone(w http.ResponseWriter, next string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]string{"next": next})
}

// requestedBy names the signed-in member for the gateway: their name, or
// their email when they gave none.
func requestedBy(r *http.Request) string {
	a := stateOf(r).account
	if a == nil {
		return ""
	}
	if n := strings.TrimSpace(a.Name); n != "" {
		return n
	}
	return normalizeEmail(a.Email)
}

// --- the handlers ---

// templateUpload starts a site install from uploaded files.
func (s *Server) templateUpload(w http.ResponseWriter, r *http.Request, in *Install) {
	t, ok := s.shippedTemplate(r.PathValue("template"))
	if !ok || !t.TakesOwnRepo() {
		writeUploadText(w, http.StatusNotFound, "There is no template by that name that takes your own files. Nothing was uploaded.")
		return
	}
	if !s.canDeploy(r) {
		writeUploadText(w, http.StatusForbidden, deployRefusedWords)
		return
	}
	if stateOf(r).upload == nil {
		writeUploadText(w, http.StatusBadRequest, uploadNeedsJS)
		return
	}
	ctx, cancel := s.uploadTime(w, r)
	defer cancel()
	u := &uploadReader{mr: stateOf(r).upload}
	form, err := u.start()
	if err != nil {
		s.uploadFailed(w, r, in, err)
		return
	}
	name := strings.TrimSpace(form.Get("name"))
	if err := templates.CheckInstallName(name); err != nil {
		writeUploadText(w, http.StatusBadRequest, sentence(err.Error())+" Nothing was uploaded.")
		return
	}
	inputs, bad := readTemplateInputs(t, form)
	if bad != "" {
		writeUploadText(w, http.StatusBadRequest, bad+" Nothing was uploaded.")
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		writeUploadText(w, http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	started, err := c.StartTemplateInstallFiles(ctx, gateway.TemplateInstallStart{Template: t.Name, Name: name, Inputs: inputs, RequestedBy: requestedBy(r)}, u.next)
	clear(inputs)
	if err != nil {
		s.uploadFailed(w, r, in, err)
		return
	}
	follow := s.recordWorkspaceInstall(r, in, t, name, started.App)
	s.audit(member(r).AccountID, "template_install_uploaded", "stack "+in.InstallID+" template "+t.Name+" app "+shorten(started.App))
	uploadDone(w, s.keepUpload(r, in, uploadRecord{Title: name, Upload: started.Upload, Install: true, NextHref: follow, AppID: started.App, Dropped: u.left(form)}))
}

// appUpload uploads files as a new version of a site app.
func (s *Server) appUpload(w http.ResponseWriter, r *http.Request, in *Install) {
	if !s.canDeploy(r) {
		writeUploadText(w, http.StatusForbidden, deployRefusedWords)
		return
	}
	appID := r.PathValue("app")
	c, ok := s.installClient(in)
	if !isInstallID(appID) || !ok {
		writeUploadText(w, http.StatusNotFound, "There is no app at this address in this workspace. Nothing was uploaded.")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), gatewayTimeout)
	a, err := c.App(ctx, appID)
	cancel()
	if err != nil || a.ID != appID || !s.isSiteApp(a) {
		writeUploadText(w, http.StatusNotFound, "There is no site at this address in this workspace. Nothing was uploaded.")
		return
	}
	if sa, err := s.store.StackApp(member(r).TeamID, in.InstallID, a.ID); err != nil || !s.sameConnection(in, sa) {
		writeUploadText(w, http.StatusForbidden, "Your team did not install this site through this connection, so it cannot change it. Nothing was uploaded.")
		return
	}
	if stateOf(r).upload == nil {
		writeUploadText(w, http.StatusBadRequest, uploadNeedsJS)
		return
	}
	ctx, cancel = s.uploadTime(w, r)
	defer cancel()
	u := &uploadReader{mr: stateOf(r).upload}
	form, err := u.start()
	if err != nil {
		s.uploadFailed(w, r, in, err)
		return
	}
	res, err := c.UploadSiteFiles(ctx, a.ID, requestedBy(r), u.next)
	if err != nil {
		s.uploadFailed(w, r, in, err)
		return
	}
	s.audit(member(r).AccountID, "site_uploaded", "stack "+in.InstallID+" app "+a.ID)
	uploadDone(w, s.keepUpload(r, in, uploadRecord{Title: a.Name, Upload: &res, NextHref: "/installs/" + in.ID + "/apps/" + a.ID, AppID: a.ID, Dropped: u.left(form)}))
}

// uploadTime gives an upload its own time: the server's read and write
// deadlines, which are for small forms, are moved out to
// uploadReadTimeout for the body and uploadAnswerTimeout more for the
// gateway's answer, and the gateway call gets the same time.
func (s *Server) uploadTime(w http.ResponseWriter, r *http.Request) (context.Context, context.CancelFunc) {
	rc := http.NewResponseController(w)
	now := time.Now()
	if err := rc.SetReadDeadline(now.Add(uploadReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.log.WarnContext(r.Context(), "an upload's read deadline could not be moved", "err", err)
	}
	if err := rc.SetWriteDeadline(now.Add(uploadReadTimeout + uploadAnswerTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.log.WarnContext(r.Context(), "an upload's write deadline could not be moved", "err", err)
	}
	return context.WithTimeout(r.Context(), uploadReadTimeout+uploadAnswerTimeout)
}

// left is how many files were left out and not sent: those console.js
// counted in ignoredField and those dropped on the way.
func (u *uploadReader) left(form url.Values) int {
	n, err := strconv.Atoi(form.Get(ignoredField))
	if err != nil || n < 0 || n > maxLeftCount {
		n = 0
	}
	return n + u.dropped
}

// isSiteApp says a is an install of a template that may start from the
// team's own code, so it takes a new version as uploaded files.
func (s *Server) isSiteApp(a gateway.App) bool {
	t, ok := s.shippedTemplate(a.Template)
	return ok && t.TakesOwnRepo()
}

// templateFromRepo starts a site install from the team's own public
// repository: the workspace copies it into Gitea and runs the install.
func (s *Server) templateFromRepo(w http.ResponseWriter, r *http.Request, in *Install, t *templates.Template, name string, again func(int, string)) {
	repo := strings.TrimSpace(r.PostForm.Get("source_repo"))
	ref := strings.TrimSpace(r.PostForm.Get("source_ref"))
	if err := templates.CheckSourceRepo(repo); err != nil {
		again(http.StatusBadRequest, sourceWords(err)+" Nothing was installed.")
		return
	}
	if ref != "" {
		if err := templates.CheckSourceRef(ref); err != nil {
			again(http.StatusBadRequest, sourceWords(err)+" Nothing was installed.")
			return
		}
	}
	inputs, bad := readTemplateInputs(t, r.PostForm)
	if bad != "" {
		again(http.StatusBadRequest, bad+" Nothing was installed.")
		return
	}
	c, ok := s.installClient(in)
	if !ok {
		again(http.StatusInternalServerError, s.keyUnreadableText(r, in))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 4*gatewayTimeout)
	defer cancel()
	started, err := c.StartTemplateInstall(ctx, gateway.TemplateInstallStart{Template: t.Name, Name: name, Inputs: inputs,
		SourceRepo: repo, SourceRef: ref, RequestedBy: requestedBy(r)})
	clear(inputs)
	if err != nil {
		status, msg := s.workspaceRefusal(r, in, err)
		again(status, msg+" Nothing was installed.")
		return
	}
	follow := s.recordWorkspaceInstall(r, in, t, name, started.App)
	s.audit(member(r).AccountID, "template_install_from_repo", "stack "+in.InstallID+" template "+t.Name+" app "+shorten(started.App))
	http.Redirect(w, r, follow, http.StatusSeeOther)
}

// sourceWords is a repository check's error in the form's words.
func sourceWords(err error) string {
	return sentence(strings.NewReplacer("source_repo", "The repository address", "source_ref", "The branch").Replace(err.Error()))
}

// recordWorkspaceInstall records an install the workspace runs as the
// team's app, as the console's own installs are, and among the team's
// installs from the start, and returns the page that follows it. The sync
// (templates_sync.go) may have recorded the install first; then that row
// is the one.
func (s *Server) recordWorkspaceInstall(r *http.Request, in *Install, t *templates.Template, name, appID string) string {
	if !isInstallID(appID) {
		return "/installs/" + in.ID + "/apps"
	}
	m := member(r)
	now := s.now()
	if fp, ok := s.keyFingerprint(in); ok {
		if err := s.store.InsertStackApp(stackApp{TeamID: m.TeamID, StackID: in.InstallID, AppID: appID, URL: in.URL, KeySHA256: fp,
			AppName: name, CreatedBy: m.AccountID, CreatedAt: now}); err != nil && !errors.Is(err, errAppTaken) {
			s.log.WarnContext(r.Context(), "templates: an install the workspace runs could not be recorded as the team's", "install_id", in.ID, "err", err)
		}
	}
	ti := templateInstall{ID: newTemplateID(), TeamID: m.TeamID, StackID: in.InstallID, StackURL: in.URL, StackPin: in.PinIP, InstallRow: in.ID, AccountID: m.AccountID,
		Template: t.Name, Name: name, AppID: appID, PlanJSON: `{}`, State: "running", CreatedAt: now, UpdatedAt: now, MadeBy: madeByWorkspace}
	if err := s.store.InsertTemplateInstall(ti, nil); err != nil {
		got, gerr := s.store.TemplateInstallByApp(m.TeamID, in.InstallID, appID)
		if gerr != nil {
			s.log.WarnContext(r.Context(), "templates: an install the workspace runs could not be recorded", "install_id", in.ID, "err", err)
			return "/installs/" + in.ID + "/apps/" + appID
		}
		ti = got
	}
	return "/installs/" + in.ID + "/templates/" + ti.ID
}

// --- the result ---

// uploadRecord is an upload's result, kept for its page for uploadKeptFor.
type uploadRecord struct {
	TeamID     int64
	InstallRow string
	At         time.Time
	// Title is the site's name; Install says the upload started its
	// install. NextHref follows the install, or opens the site's page.
	Title    string
	Install  bool
	NextHref string
	// AppID is the site's app, whose Environment the .env names link to.
	AppID  string
	Upload *gateway.UploadResult
	// Dropped is how many files upload.Ignored left out before they
	// reached the gateway.
	Dropped int
}

// keepUpload keeps rec for its result page and returns the page.
func (s *Server) keepUpload(r *http.Request, in *Install, rec uploadRecord) string {
	rec.TeamID, rec.InstallRow, rec.At = member(r).TeamID, in.ID, s.now()
	if u := rec.Upload; u != nil {
		// Only what the page shows is kept.
		c := *u
		c.Skipped = c.Skipped[:min(len(c.Skipped), maxResultPaths):min(len(c.Skipped), maxResultPaths)]
		c.EnvKeys = c.EnvKeys[:min(len(c.EnvKeys), maxResultEnvKeys):min(len(c.EnvKeys), maxResultEnvKeys)]
		rec.Upload = &c
	}
	id := newTemplateID()
	s.uploadsMu.Lock()
	defer s.uploadsMu.Unlock()
	if s.uploads == nil {
		s.uploads = map[string]uploadRecord{}
	}
	oldest := ""
	for k, v := range s.uploads {
		if s.now().Sub(v.At) > uploadKeptFor {
			delete(s.uploads, k)
		} else if oldest == "" || v.At.Before(s.uploads[oldest].At) {
			oldest = k
		}
	}
	if len(s.uploads) >= maxUploadResults {
		delete(s.uploads, oldest)
	}
	s.uploads[id] = rec
	return "/installs/" + in.ID + "/uploads/" + id
}

// skipGroupWords are the result page's words for each reason a file was
// left out: the group's heading and a hint.
var skipGroupWords = map[string]struct{ Heading, Hint string }{
	gateway.UploadSkipIgnored: {"Left out (not needed to run the site)", ""},
	gateway.UploadSkipSecret:  {"Kept out of the code because they look like secrets", "Their contents were not uploaded or kept anywhere."},
	gateway.UploadSkipArchive: {"Left out because they are archives", "Upload the files inside it instead."},
}

// skipGroupOrder is the order the groups are shown in.
var skipGroupOrder = []string{gateway.UploadSkipIgnored, gateway.UploadSkipSecret, gateway.UploadSkipArchive}

// skipCollapseAt is how many files a group shows before it folds them away.
const skipCollapseAt = 10

// skipGroup is one group of left-out files. Note counts the ignored files
// that were not sent at all.
type skipGroup struct {
	Heading, Hint, Note string
	Paths               []string
	Folded              bool
}

// skipGroups groups the left-out files by reason, in skipGroupOrder; a
// reason the console does not know joins a plain "Left out" group. The
// dropped files, left out before they were sent, are ignored files too.
func skipGroups(skipped []gateway.UploadSkipped, dropped int) []skipGroup {
	by := map[string][]string{}
	for _, sk := range skipped {
		reason := sk.Reason
		if _, ok := skipGroupWords[reason]; !ok {
			reason = ""
		}
		by[reason] = append(by[reason], sk.Path)
	}
	var out []skipGroup
	for _, reason := range append(slices.Clone(skipGroupOrder), "") {
		paths := by[reason]
		note := ""
		if reason == gateway.UploadSkipIgnored && dropped > 0 {
			note = fmt.Sprintf("%d files in %s were not sent.", dropped, strings.Join(upload.IgnoredNames, ", "))
		}
		if len(paths) == 0 && note == "" {
			continue
		}
		words, ok := skipGroupWords[reason]
		if !ok {
			words.Heading = "Left out"
		}
		out = append(out, skipGroup{Heading: words.Heading, Hint: words.Hint, Note: note, Paths: paths, Folded: len(paths) > skipCollapseAt})
	}
	return out
}

// envKeysWords is the note beside the names of the secrets a skipped .env
// file named. The console has no place yet for a site's own secrets.
const envKeysWords = "Your code reads these settings, and their values were not uploaded. Add the values under Environment; the names are filled in for you."

// uploadView is the result page.
type uploadView struct {
	Title, NextHref, NextLabel, Line string
	Groups                           []skipGroup
	EnvKeys                          []string
	EnvNote                          string
	// EnvHref is the site's Environment with the names filled in.
	EnvHref string
}

func (s *Server) uploadResultPage(w http.ResponseWriter, r *http.Request, in *Install) {
	s.uploadsMu.Lock()
	rec, ok := s.uploads[r.PathValue("upload")]
	s.uploadsMu.Unlock()
	if !ok || rec.TeamID != member(r).TeamID || rec.InstallRow != in.ID || s.now().Sub(rec.At) > uploadKeptFor {
		s.message(w, http.StatusNotFound, "Upload not found", "This upload's result is no longer kept. Your site's page shows its state.")
		return
	}
	v := uploadView{Title: rec.Title, NextHref: rec.NextHref, NextLabel: "Open the site's page"}
	if rec.Install {
		v.NextLabel = "Follow the install"
	}
	if u := rec.Upload; u != nil {
		v.Line = fmt.Sprintf("Uploaded %d files as a new version. It is building now.", u.Files)
		if rec.Install {
			v.Line = fmt.Sprintf("Uploaded %d files. The install has started, and builds them.", u.Files)
		}
		v.Groups, v.EnvKeys = skipGroups(u.Skipped, rec.Dropped), u.EnvKeys
		if len(v.EnvKeys) > 0 {
			v.EnvNote = envKeysWords
			if isInstallID(rec.AppID) {
				v.EnvHref = "/installs/" + in.ID + "/apps/" + rec.AppID + "/env?" + url.Values{"names": {strings.Join(v.EnvKeys, ",")}}.Encode()
			}
		}
	} else {
		v.Line = "The install has started."
	}
	st := stateOf(r)
	row := rowOf(*in)
	s.render(w, http.StatusOK, "upload_result", page{Title: "Uploaded: " + rec.Title, Account: st.account, CSRF: st.session.CSRF, Install: &row, Upload: &v})
}
