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
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/upload"
)

// uploadTimeout is the longest an install's or an upload's request may
// take when its context has no deadline: a body of up to upload.MaxBody,
// and the commit of it.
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
	_, err := c.doActing(ctx, c.uploadHTTP(ctx), http.MethodPost, gateway.TemplatesInstallPath, in, &out)
	return out, err
}

// uploadHTTP is the HTTP client for an install or an upload: ctx's
// deadline alone bounds it when it has one, else uploadTimeout does.
func (c *Client) uploadHTTP(ctx context.Context) *http.Client {
	h := *c.http
	h.Timeout = uploadTimeout
	if _, ok := ctx.Deadline(); ok {
		h.Timeout = 0
	}
	return &h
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
	var dest any = &out
	if a := actingIn(ctx); a != nil {
		var err error
		if ctx, err = withActingHeader(ctx, a); err != nil {
			return out, err
		}
		dest = &heldInto{out: &out, acting: a, path: gateway.TemplatesInstallFilesPath}
	}
	ignored, err := c.sendUpload(ctx, gateway.TemplatesInstallFilesPath+"?"+q.Encode(), fields, next, dest)
	if out.Upload != nil {
		out.Upload.Skipped = withIgnored(out.Upload.Skipped, ignored)
	}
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
	ignored, err := c.sendUpload(ctx, gateway.SitesUploadFilesPath+"?"+q.Encode(), fields, next, &out)
	if err == nil {
		out.Skipped = withIgnored(out.Skipped, ignored)
	}
	return out, err
}

// withIgnored is skipped with the ignored entries the client left out
// (upload.IgnoredEntry), each once, in path order, as the gateway lists
// them; never nil.
func withIgnored(skipped []gateway.UploadSkipped, ignored map[string]bool) []gateway.UploadSkipped {
	out := slices.Clone(skipped)
	for _, s := range skipped {
		if s.Reason == gateway.UploadSkipIgnored {
			delete(ignored, s.Path)
		}
	}
	for p := range ignored {
		if len(out) >= upload.MaxSkipped {
			break
		}
		out = append(out, gateway.UploadSkipped{Path: p, Reason: gateway.UploadSkipIgnored})
	}
	slices.SortFunc(out, func(a, b gateway.UploadSkipped) int { return strings.Compare(a.Path, b.Path) })
	if out == nil {
		out = []gateway.UploadSkipped{}
	}
	return out
}

// sendUpload posts a multipart upload to path, written through a pipe
// while it is sent, and answers the ignored entries it did not send.
// When next or the request fails, the pipe is closed with the error, and
// the writer has ended before this returns, unless ctx ended: then it
// returns at once, and the writer ends when next does, which must honour
// ctx.
func (c *Client) sendUpload(ctx context.Context, p string, fields [][2]string, next func() (UploadFile, error), out any) (map[string]bool, error) {
	pr, pw := io.Pipe()
	mw := multipart.NewWriter(pw)
	ignored := map[string]bool{}
	wrote := make(chan error, 1)
	go func() {
		err := writeUpload(ctx, mw, fields, next, ignored)
		if err == nil {
			err = mw.Close()
		}
		_ = pw.CloseWithError(err)
		wrote <- err
	}()
	// net/http waits for its body reader before a failed request returns:
	// when ctx ends, the pipe is closed so that reader ends at once, even
	// while next is blocked.
	stop := context.AfterFunc(ctx, func() { _ = pr.CloseWithError(ctx.Err()) })
	defer stop()
	_, err := c.send(ctx, c.uploadHTTP(ctx), http.MethodPost, p, pr, mw.FormDataContentType(), out)
	_ = pr.CloseWithError(errUploadEnded)
	select {
	case werr := <-wrote:
		if werr != nil && !errors.Is(werr, errUploadEnded) {
			return nil, werr
		}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err != nil && ctx.Err() != nil {
		// The request failed because ctx ended (the pipe closed under it):
		// say so, whatever words the transport used.
		return nil, ctx.Err()
	}
	return ignored, err
}

// writeUpload writes the text parts, then each file as a path part and a
// file part. A file upload.Ignored drops is not sent at all, only
// counted in ignored, so it never takes room under the gateway's body
// cap. It stops when ctx ends.
func writeUpload(ctx context.Context, mw *multipart.Writer, fields [][2]string, next func() (UploadFile, error), ignored map[string]bool) error {
	for _, f := range fields {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			return err
		}
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if entry, ok := upload.IgnoredEntry(f.Path); ok {
			if len(ignored) < upload.MaxSkipped {
				ignored[entry] = true
			}
			continue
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
