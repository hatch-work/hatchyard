package client

// Template installs and uploads of a website's files, for the console:
// POST /api/templates/install (JSON), and POST
// /api/templates/install-files and /api/sites/upload-files (multipart).
// The multipart body is written through a pipe as the request is sent,
// so no upload is held whole in memory here: the text parts first, then a
// path part and a file part per file, as package upload reads them.

import (
	"context"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"sort"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/upload"
)

// uploadTimeout is the longest an upload's request may take: a body of up
// to upload.MaxBody, and the commit of it.
const uploadTimeout = 10 * time.Minute

// UploadFile is one file of an upload. Next returns io.EOF after the last.
type UploadFile struct {
	Path string
	Body io.Reader
}

// errUploadEnded closes the pipe when the request has ended, so the
// writer stops.
var errUploadEnded = errors.New("the upload's request has ended")

// StartTemplateInstall starts a template install as templates.install
// does, in the gateway's runner.
func (c *Client) StartTemplateInstall(ctx context.Context, in gateway.TemplateInstallStart) (gateway.TemplateInstallStarted, error) {
	var out gateway.TemplateInstallStarted
	err := c.do(ctx, http.MethodPost, gateway.TemplatesInstallPath, in, &out)
	return out, err
}

// StartTemplateInstallFiles starts a template install whose code is the
// files next gives. in.SourceRepo and in.SourceRef must be empty.
func (c *Client) StartTemplateInstallFiles(ctx context.Context, in gateway.TemplateInstallStart, next func() (UploadFile, error)) (gateway.TemplateInstallStarted, error) {
	var out gateway.TemplateInstallStarted
	if in.SourceRepo != "" || in.SourceRef != "" {
		return out, errors.New("an install from uploaded files takes no source repository")
	}
	fields := [][2]string{}
	if in.RequestedBy != "" {
		fields = append(fields, [2]string{upload.PartRequestedBy, in.RequestedBy})
	}
	keys := make([]string, 0, len(in.Inputs))
	for k := range in.Inputs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		fields = append(fields, [2]string{upload.PartInputPrefix + k, in.Inputs[k]})
	}
	q := url.Values{gateway.QueryTemplate: {in.Template}, gateway.QueryName: {in.Name}}
	err := c.sendUpload(ctx, gateway.TemplatesInstallFilesPath+"?"+q.Encode(), fields, next, &out)
	return out, err
}

// UploadSiteFiles replaces the files of the site app (its id) with the
// files next gives, for the member requestedBy.
func (c *Client) UploadSiteFiles(ctx context.Context, app, requestedBy string, next func() (UploadFile, error)) (gateway.UploadResult, error) {
	var out gateway.UploadResult
	fields := [][2]string{}
	if requestedBy != "" {
		fields = append(fields, [2]string{upload.PartRequestedBy, requestedBy})
	}
	q := url.Values{gateway.QueryApp: {app}}
	err := c.sendUpload(ctx, gateway.SitesUploadFilesPath+"?"+q.Encode(), fields, next, &out)
	return out, err
}

// sendUpload posts a multipart upload to path, written through a pipe
// while it is sent. When next or the request fails, the pipe is closed
// with the error, and the writer has ended before this returns.
func (c *Client) sendUpload(ctx context.Context, p string, fields [][2]string, next func() (UploadFile, error), out any) error {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	wrote := make(chan error, 1)
	go func() {
		err := writeUpload(mw, fields, next)
		if err == nil {
			err = mw.Close()
		}
		_ = pw.CloseWithError(err)
		wrote <- err
	}()
	h := *c.http
	h.Timeout = uploadTimeout
	_, err := c.send(ctx, &h, http.MethodPost, p, pr, mw.FormDataContentType(), out)
	_ = pr.CloseWithError(errUploadEnded)
	if werr := <-wrote; werr != nil && !errors.Is(werr, errUploadEnded) {
		return werr
	}
	return err
}

// writeUpload writes the text parts, then each file as a path part and a
// file part.
func writeUpload(mw *multipart.Writer, fields [][2]string, next func() (UploadFile, error)) error {
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return err
		}
	}
	for {
		f, err := next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := mw.WriteField(upload.PartPath, f.Path); err != nil {
			return err
		}
		fw, err := mw.CreateFormFile(upload.PartFile, path.Base(f.Path))
		if err != nil {
			return err
		}
		if f.Body != nil {
			if _, err := io.Copy(fw, f.Body); err != nil {
				return err
			}
		}
	}
}
