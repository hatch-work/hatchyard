package gateway

// The console's template installs and uploads (operator keys, as every
// /api/ route):
//
//   - POST /api/templates/install: a JSON TemplateInstallStart; runs what
//     templates.install runs, in the gateway's runner.
//   - POST /api/templates/install-files?template=&name=: the same, with
//     the team's files as a multipart body (package upload): text parts
//     requested_by and input.<key>, then a path part and a file part per
//     file.
//   - POST /api/sites/upload-files?app=<id>: a multipart body with
//     requested_by, then the files, that replaces a site's files.
//
// The multipart routes take a body of up to upload.MaxBody (authenticate),
// read as a stream with the caps checked as it comes; nothing is written
// to disk. Refusals are plain sentences, never a file's content.

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/templates"
	"github.com/hatch-work/hatchyard/internal/upload"
)

// The console's template and upload routes.
const (
	TemplatesInstallPath      = "/api/templates/install"
	TemplatesInstallFilesPath = "/api/templates/install-files"
	SitesUploadFilesPath      = "/api/sites/upload-files"
)

// The query parameters of the upload routes.
const (
	QueryTemplate = "template"
	QueryName     = "name"
	QueryApp      = "app"
)

// uploadRoutes are the routes that take a body of up to upload.MaxBody.
var uploadRoutes = map[string]bool{
	http.MethodPost + " " + TemplatesInstallFilesPath: true,
	http.MethodPost + " " + SitesUploadFilesPath:      true,
}

// bodyCap is the most r's body may hold.
func bodyCap(r *http.Request) int64 {
	if uploadRoutes[r.Method+" "+r.URL.Path] {
		return upload.MaxBody
	}
	if envPatchRoute(r) {
		return max(MaxRequestBody, model.EnvMaxPatchBody)
	}
	return MaxRequestBody
}

// tooLargeHint ends the refusal of an upload's body that is over its cap
// with what to do; "" for other routes. Everything sent counts toward the
// cap, files dropped by name too, so they must not be sent at all.
func tooLargeHint(r *http.Request) string {
	if !uploadRoutes[r.Method+" "+r.URL.Path] {
		return ""
	}
	return fmt.Sprintf("; files ignored by name (%s) are not sent by Hatchyard's tools; remove %s before uploading", strings.Join(upload.IgnoredNames, ", "), strings.Join(upload.IgnoredNames[:2], " and "))
}

func (g *Gateway) registerTemplateRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST "+TemplatesInstallPath, g.withActing(g.apiTemplateInstall, nil))
	mux.HandleFunc("POST "+TemplatesInstallFilesPath, g.withActing(g.apiTemplateInstallFiles, nil))
	mux.HandleFunc("POST "+SitesUploadFilesPath, g.apiSiteUploadFiles)
}

// consoleAsk is an install the console asks for as the operator key, for
// the member requestedBy.
func consoleAsk(r *http.Request, template, name, requestedBy string, inputs map[string]string) installAsk {
	key, _ := keyFrom(r.Context())
	who := cleanRequestedBy(requestedBy)
	if who == "" {
		who = key.Name
	}
	return installAsk{keyName: key.Name, template: template, name: name, inputs: inputs, createdBy: RequestedByConsole + who, by: uploadByMember(who)}
}

// writeInstallStarted answers a started install.
func (g *Gateway) writeInstallStarted(w http.ResponseWriter, st installStarted, err error) {
	if err != nil {
		writeRefusal(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, TemplateInstallStarted{InstallID: st.app.ID, App: st.app.Name, Upload: st.upload})
}

// writeRefusal answers err: a refusal with its own status, any other
// error as a bad request, in its own plain words.
func writeRefusal(w http.ResponseWriter, err error) {
	var qe *queueError
	if errors.As(err, &qe) {
		writeQueueError(w, err)
		return
	}
	writeError(w, http.StatusBadRequest, sentenceOf(err))
}

func (g *Gateway) apiTemplateInstall(w http.ResponseWriter, r *http.Request) {
	var in TemplateInstallStart
	if !readJSON(w, r, &in) {
		return
	}
	inputs := map[string]string{}
	for k, v := range in.Inputs {
		inputs[k] = v
	}
	defer clear(inputs)
	if in.SourceRepo != "" {
		inputs[templates.SourceRepoInput] = in.SourceRepo
	}
	if in.SourceRef != "" {
		inputs[templates.SourceRefInput] = in.SourceRef
	}
	st, err := g.startTemplateInstall(r.Context(), consoleAsk(r, in.Template, in.Name, in.RequestedBy, inputs))
	g.writeInstallStarted(w, st, err)
}

// readUpload waits for an upload slot, then reads r's body as an upload
// whose text parts field takes. done gives the slot back. On a refusal it
// has answered, and ok is false.
func (g *Gateway) readUpload(w http.ResponseWriter, r *http.Request, field func(string) bool) (form *upload.Form, done func(), ok bool) {
	done, err := g.uploads.take(r.Context())
	if err != nil {
		writeRefusal(w, err)
		return nil, nil, false
	}
	form, err = upload.ReadMultipart(r.Body, r.Header.Get("Content-Type"), field)
	if err != nil {
		done()
		status, msg := http.StatusBadRequest, err.Error()
		if upload.TooLarge(err) {
			status, msg = http.StatusRequestEntityTooLarge, msg+tooLargeHint(r)
		}
		writeError(w, status, msg)
		return nil, nil, false
	}
	return form, done, true
}

// installField reports whether an install's upload takes a text part.
func installField(name string) bool {
	n, input := strings.CutPrefix(name, upload.PartInputPrefix)
	return name == upload.PartRequestedBy || input && n != ""
}

// siteField reports whether a site's upload takes a text part.
func siteField(name string) bool { return name == upload.PartRequestedBy }

func (g *Gateway) apiTemplateInstallFiles(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if err := g.checkUploadAsk(r.Context(), q.Get(QueryTemplate), q.Get(QueryName)); err != nil {
		writeRefusal(w, err)
		return
	}
	form, done, ok := g.readUpload(w, r, installField)
	if !ok {
		return
	}
	defer done()
	inputs := map[string]string{}
	defer clear(inputs)
	for k, v := range form.Fields {
		if n, ok := strings.CutPrefix(k, upload.PartInputPrefix); ok {
			inputs[n] = v
		}
	}
	ask := consoleAsk(r, q.Get(QueryTemplate), q.Get(QueryName), form.Fields[upload.PartRequestedBy], inputs)
	ask.upload = form.Set
	st, err := g.startTemplateInstall(r.Context(), ask)
	g.writeInstallStarted(w, st, err)
}

func (g *Gateway) apiSiteUploadFiles(w http.ResponseWriter, r *http.Request) {
	id := r.URL.Query().Get(QueryApp)
	if !appIDRe.MatchString(id) {
		writeError(w, http.StatusBadRequest, "app must be the site's id")
		return
	}
	// The site is found before the upload takes a slot or is read.
	a, err := g.siteApp(r.Context(), id)
	if err != nil {
		writeRefusal(w, err)
		return
	}
	form, done, ok := g.readUpload(w, r, siteField)
	if !ok {
		return
	}
	defer done()
	ask := consoleAsk(r, "", "", form.Fields[upload.PartRequestedBy], nil)
	res, err := g.replaceSiteFiles(r.Context(), ask.keyName, a, form.Set, ask.by)
	if err != nil {
		writeRefusal(w, err)
		return
	}
	writeJSON(w, http.StatusOK, res)
}
