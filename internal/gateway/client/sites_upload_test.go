package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
	"github.com/hatch-work/hatchyard/internal/upload"
)

// filesOf gives files one by one, as the console's form does.
func filesOf(files ...client.UploadFile) func() (client.UploadFile, error) {
	return func() (client.UploadFile, error) {
		if len(files) == 0 {
			return client.UploadFile{}, io.EOF
		}
		f := files[0]
		files = files[1:]
		return f, nil
	}
}

// The client writes what the gateway reads: the text parts, then a path
// and a file part per file, through to the route and the query.
func TestUploadClientWritesTheGatewaysShape(t *testing.T) {
	var got *upload.Form
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.RequestURI()
		form, err := upload.ReadMultipart(r.Body, r.Header.Get("Content-Type"), func(string) bool { return true })
		if err != nil {
			http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusBadRequest)
			return
		}
		got = form
		json.NewEncoder(w).Encode(gateway.TemplateInstallStarted{InstallID: strings.Repeat("a", 32), App: "acme",
			Upload: &gateway.UploadResult{Repo: "yard/site", Files: len(form.Files), Skipped: form.Skipped}})
	}))
	defer srv.Close()
	c := client.New(srv.URL, "key")
	st, err := c.StartTemplateInstallFiles(context.Background(),
		gateway.TemplateInstallStart{Template: "website", Name: "acme", RequestedBy: "Ana", Inputs: map[string]string{"title": "Shop"}},
		filesOf(client.UploadFile{Path: "site/index.html", Body: strings.NewReader("<h1>x</h1>")}, client.UploadFile{Path: "site/img/a.png", Body: bytes.NewReader([]byte{1, 2})}))
	if err != nil || st.App != "acme" || st.Upload.Files != 2 {
		t.Fatalf("%+v %v", st, err)
	}
	if path != gateway.TemplatesInstallFilesPath+"?name=acme&template=website" {
		t.Fatalf("path %s", path)
	}
	if got.Fields[upload.PartRequestedBy] != "Ana" || got.Fields[upload.PartInputPrefix+"title"] != "Shop" ||
		got.Files[0].Path != "img/a.png" || string(got.Files[1].Data) != "<h1>x</h1>" {
		t.Fatalf("read: %+v %+v", got.Fields, got.Files)
	}
	if _, err := c.StartTemplateInstallFiles(context.Background(), gateway.TemplateInstallStart{Template: "website", Name: "x", SourceRepo: "https://example.com/a/b"}, filesOf()); err == nil {
		t.Fatal("source_repo was taken with files")
	}
}

// goroutinesSettle waits briefly for the count of goroutines to settle at or
// under want.
func goroutinesSettle(t *testing.T, want int) {
	t.Helper()
	for range 100 {
		if runtime.NumGoroutine() <= want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d goroutines, want at most %d", runtime.NumGoroutine(), want)
}

// When next fails, the upload ends with its error; when the gateway
// refuses before reading the body, the upload ends with the refusal. In
// both, the writer is gone.
func TestUploadClientEndsOnErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer good" {
			w.Header().Set("Connection", "close")
			http.Error(w, `{"error":"a valid key is required"}`, http.StatusUnauthorized)
			return
		}
		io.Copy(io.Discard, r.Body)
		json.NewEncoder(w).Encode(gateway.UploadResult{})
	}))
	defer srv.Close()
	before := runtime.NumGoroutine()
	ctx := context.Background()

	boom := errors.New("the browser went away")
	n := 0
	failing := func() (client.UploadFile, error) {
		if n++; n > 3 {
			return client.UploadFile{}, boom
		}
		return client.UploadFile{Path: "f.txt", Body: strings.NewReader("x")}, nil
	}
	if _, err := client.New(srv.URL, "good").UploadSiteFiles(ctx, strings.Repeat("a", 32), "Ana", failing); !errors.Is(err, boom) {
		t.Fatalf("next failed: %v", err)
	}

	endless := func() (client.UploadFile, error) {
		return client.UploadFile{Path: "big.bin", Body: io.LimitReader(zeros{}, 1<<20)}, nil
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.New(srv.URL, "bad").UploadSiteFiles(ctx, strings.Repeat("a", 32), "Ana", endless)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a refused upload succeeded")
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the upload did not end when the gateway refused it")
	}
	srv.CloseClientConnections()
	goroutinesSettle(t, before+2)
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// Against the gateway: a refusal keeps its status and its plain words.
func TestUploadClientRefusals(t *testing.T) {
	c, _ := harness(t)
	ctx := context.Background()
	_, err := c.UploadSiteFiles(ctx, strings.Repeat("a", 32), "Ana", filesOf(client.UploadFile{Path: "index.html", Body: strings.NewReader("x")}))
	if client.StatusCode(err) != http.StatusNotFound || !strings.Contains(err.Error(), "no app with the id") {
		t.Fatalf("an unknown site: %v (%d)", err, client.StatusCode(err))
	}
	_, err = c.UploadSiteFiles(ctx, strings.Repeat("a", 32), "Ana", filesOf(client.UploadFile{Path: "../x", Body: strings.NewReader("x")}))
	if client.StatusCode(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "../x: ") {
		t.Fatalf("a bad path: %v (%d)", err, client.StatusCode(err))
	}
	_, err = c.StartTemplateInstall(ctx, gateway.TemplateInstallStart{Template: "nope", Name: "acme"})
	if code := client.StatusCode(err); code < 400 || code > 499 {
		t.Fatalf("an unknown template: %v (%d)", err, code)
	}
}
