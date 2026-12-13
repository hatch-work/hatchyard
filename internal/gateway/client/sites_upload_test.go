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
	"slices"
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
	_, err = c.StartTemplateInstallFiles(ctx, gateway.TemplateInstallStart{Template: "website", Name: "badpath"}, filesOf(client.UploadFile{Path: "../x", Body: strings.NewReader("x")}))
	if client.StatusCode(err) != http.StatusBadRequest || !strings.Contains(err.Error(), "../x: ") {
		t.Fatalf("a bad path: %v (%d)", err, client.StatusCode(err))
	}
	_, err = c.StartTemplateInstall(ctx, gateway.TemplateInstallStart{Template: "nope", Name: "acme"})
	if code := client.StatusCode(err); code < 400 || code > 499 {
		t.Fatalf("an unknown template: %v (%d)", err, code)
	}
}

// An install or an upload is bounded by its context's deadline when it has
// one, and by a long default when it has none: never by the client's own
// short timeout, which a big upload outlasts.
func TestUploadClientFollowsTheContextDeadline(t *testing.T) {
	const slow = 300 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		time.Sleep(slow)
		json.NewEncoder(w).Encode(gateway.TemplateInstallStarted{InstallID: strings.Repeat("a", 32), App: "acme",
			Upload: &gateway.UploadResult{Repo: "yard/site", Skipped: []gateway.UploadSkipped{}}})
	}))
	defer srv.Close()
	c := client.New(srv.URL, "key", client.WithHTTPClient(&http.Client{Timeout: slow / 6}))
	start := gateway.TemplateInstallStart{Template: "website", Name: "acme"}
	file := func() func() (client.UploadFile, error) {
		return filesOf(client.UploadFile{Path: "index.html", Body: strings.NewReader("x")})
	}
	calls := map[string]func(context.Context) error{
		"install": func(ctx context.Context) error {
			_, err := c.StartTemplateInstall(ctx, start)
			return err
		},
		"install files": func(ctx context.Context) error {
			_, err := c.StartTemplateInstallFiles(ctx, start, file())
			return err
		},
		"upload": func(ctx context.Context) error {
			_, err := c.UploadSiteFiles(ctx, "acme", "Ana", file())
			return err
		},
	}
	for name, call := range calls {
		long, cancel := context.WithTimeout(context.Background(), 20*slow)
		if err := call(long); err != nil {
			t.Errorf("%s with a long deadline: %v", name, err)
		}
		cancel()
		if err := call(context.Background()); err != nil {
			t.Errorf("%s without a deadline: %v", name, err)
		}
		short, cancel := context.WithTimeout(context.Background(), slow/3)
		if err := call(short); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("%s past its deadline: %v", name, err)
		}
		cancel()
	}
}

// Files dropped by name are never sent, so they take no room under the
// gateway's body cap; the answer lists them as the gateway would.
func TestUploadClientDoesNotSendIgnoredFiles(t *testing.T) {
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		form, err := upload.ReadMultipart(r.Body, r.Header.Get("Content-Type"), func(string) bool { return true })
		if err != nil {
			http.Error(w, `{"error":"`+err.Error()+`"}`, http.StatusBadRequest)
			return
		}
		for _, f := range form.Files {
			sent = append(sent, f.Path)
		}
		for _, s := range form.Skipped {
			sent = append(sent, "skipped:"+s.Path)
		}
		json.NewEncoder(w).Encode(gateway.UploadResult{Repo: "yard/site", Files: len(form.Files), Skipped: form.Skipped})
	}))
	defer srv.Close()
	read := 0
	huge := &countingBody{r: io.LimitReader(zeros{}, 8<<20), n: &read}
	res, err := client.New(srv.URL, "key").UploadSiteFiles(context.Background(), strings.Repeat("a", 32), "Ana", filesOf(
		client.UploadFile{Path: "index.html", Body: strings.NewReader("x")},
		client.UploadFile{Path: "node_modules/big/x.bin", Body: huge},
		client.UploadFile{Path: "node_modules/big/y.bin", Body: huge},
		client.UploadFile{Path: ".git/HEAD", Body: strings.NewReader("ref")},
		client.UploadFile{Path: "img/.DS_Store", Body: strings.NewReader("x")},
	))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sent, []string{"index.html"}) || read != 0 {
		t.Fatalf("sent %v, read %d bytes of an ignored file", sent, read)
	}
	want := []gateway.UploadSkipped{{Path: ".git/", Reason: gateway.UploadSkipIgnored}, {Path: "img/.DS_Store", Reason: gateway.UploadSkipIgnored},
		{Path: "node_modules/", Reason: gateway.UploadSkipIgnored}}
	if !slices.Equal(res.Skipped, want) {
		t.Fatalf("skipped %v", res.Skipped)
	}
}

// countingBody counts what is read from it.
type countingBody struct {
	r io.Reader
	n *int
}

func (c *countingBody) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	*c.n += n
	return n, err
}

// When ctx ends while next is blocked, the upload returns at once; the
// writer ends when next, honouring ctx, does.
func TestUploadClientReturnsWhenContextEnds(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
	}))
	defer srv.Close()
	before := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	released := make(chan struct{})
	first := true
	blocked := func() (client.UploadFile, error) {
		if first {
			first = false
			return client.UploadFile{Path: "index.html", Body: strings.NewReader("x")}, nil
		}
		cancel()
		<-released // a browser that stopped sending
		return client.UploadFile{}, ctx.Err()
	}
	done := make(chan error, 1)
	go func() {
		_, err := client.New(srv.URL, "key").UploadSiteFiles(ctx, strings.Repeat("a", 32), "Ana", blocked)
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the upload waited for a blocked next")
	}
	close(released)
	goroutinesSettle(t, before+2)
}
