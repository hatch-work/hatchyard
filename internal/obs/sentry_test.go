package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/getsentry/sentry-go"
)

const testDSN = "https://public@sentry.example.com/1"

// fakeTransport records events. When block is non-nil, SendEvent waits on it.
type fakeTransport struct {
	mu     sync.Mutex
	events []*sentry.Event
	n      int
	block  chan struct{}
	got    chan struct{}
}

func newFakeTransport() *fakeTransport { return &fakeTransport{got: make(chan struct{}, 100)} }

func (f *fakeTransport) Configure(sentry.ClientOptions)        {}
func (f *fakeTransport) Flush(time.Duration) bool              { return true }
func (f *fakeTransport) FlushWithContext(context.Context) bool { return true }
func (f *fakeTransport) Close()                                {}
func (f *fakeTransport) calls() int                            { f.mu.Lock(); defer f.mu.Unlock(); return f.n }
func (f *fakeTransport) snapshot() []*sentry.Event {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*sentry.Event(nil), f.events...)
}
func (f *fakeTransport) SendEvent(e *sentry.Event) {
	f.mu.Lock()
	f.n++
	f.mu.Unlock()
	if f.block != nil {
		<-f.block
	}
	f.mu.Lock()
	f.events = append(f.events, e)
	f.mu.Unlock()
	select {
	case f.got <- struct{}{}:
	default:
	}
}

func (f *fakeTransport) waitEvents(t *testing.T, n int) []*sentry.Event {
	t.Helper()
	for range n {
		select {
		case <-f.got:
		case <-time.After(3 * time.Second):
			t.Fatalf("timed out waiting for %d events", n)
		}
	}
	return f.snapshot()
}

func setupSentry(t *testing.T, tr sentry.Transport) (*slog.Logger, func()) {
	t.Helper()
	logger, shutdown := Setup(Options{
		Component: "console", Version: "v9.9.9", Env: "staging",
		DSN: testDSN, Out: &bytes.Buffer{}, Transport: tr,
	})
	t.Cleanup(shutdown)
	return logger, shutdown
}

func TestSentryErrorBecomesEvent(t *testing.T) {
	tr := newFakeTransport()
	logger, _ := setupSentry(t, tr)

	ctx := WithTrace(context.Background(), "4bf92f3577b34da6a3ce929d0e0e4736")
	ctx = WithAttrs(ctx, slog.String("install_id", "inst-1"))
	logger.InfoContext(ctx, "not sent")
	logger.ErrorContext(ctx, "install failed", slog.String("password", "hunter2"), slog.Any("err", errors.New("disk full")))

	evs := tr.waitEvents(t, 1)
	if len(evs) != 1 {
		t.Fatalf("got %d events, want 1", len(evs))
	}
	e := evs[0]
	if e.Release != "v9.9.9" || e.ServerName != "console" || e.Environment != "staging" {
		t.Fatalf("release %q server_name %q env %q", e.Release, e.ServerName, e.Environment)
	}
	if e.Level != sentry.LevelError || e.Message != "install failed" {
		t.Fatalf("level %q message %q", e.Level, e.Message)
	}
	if e.Tags["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" || e.Tags["install_id"] != "inst-1" || e.Tags["component"] != "console" {
		t.Fatalf("tags = %v", e.Tags)
	}
	if a := e.Contexts[attrsContext]; a["password"] != hiddenText || a["err"] != "disk full" {
		t.Fatalf("attrs = %v", a)
	}
	b, _ := json.Marshal(e)
	if strings.Contains(string(b), "hunter2") {
		t.Fatal("the event carries the secret")
	}
	if host, _ := os.Hostname(); host != "" && strings.Contains(string(b), host) {
		t.Fatal("the event carries the machine's hostname")
	}
	time.Sleep(50 * time.Millisecond)
	if n := tr.calls(); n != 1 {
		t.Fatalf("transport called %d times, want 1 (Info is not sent)", n)
	}
}

func TestSentryScrubsEmailsAndIPs(t *testing.T) {
	tr := newFakeTransport()
	logger, _ := setupSentry(t, tr)

	logger.Error("login failed for admin@example.com from 192.0.2.10",
		slog.Any("err", errors.New("dial tcp [2001:db8::5]:443: refused by 192.0.2.10")),
		slog.String("who", "admin@example.com"))

	evs := tr.waitEvents(t, 1)
	b, _ := json.Marshal(evs[0])
	for _, bad := range []string{"admin@example.com", "192.0.2.10", "2001:db8::5"} {
		if strings.Contains(string(b), bad) {
			t.Fatalf("event carries %q: %s", bad, b)
		}
	}
	if !evs[0].User.IsEmpty() {
		t.Fatalf("user = %+v, want empty", evs[0].User)
	}
}

func TestBeforeSendStripsRequestAndUser(t *testing.T) {
	e := &sentry.Event{
		Message: "mail admin@example.com",
		Request: &sentry.Request{
			URL:         "https://console.example.com/orders?token=abc",
			Method:      "POST",
			Data:        `{"password":"x"}`,
			QueryString: "token=abc",
			Cookies:     "session=abc",
			Headers:     map[string]string{"Authorization": "Bearer abc"},
			Env:         map[string]string{"REMOTE_ADDR": "192.0.2.7"},
		},
		User:        sentry.User{ID: "acct-1", Email: "admin@example.com", IPAddress: "192.0.2.7", Username: "admin", Name: "Ada"},
		Exception:   []sentry.Exception{{Type: "x", Value: "from 192.0.2.7"}},
		Breadcrumbs: []*sentry.Breadcrumb{{Message: "to admin@example.com", Data: map[string]any{"ip": "192.0.2.7"}}},
		Tags:        map[string]string{"peer": "192.0.2.7"},
		Contexts:    map[string]sentry.Context{"attrs": {"mail": "admin@example.com", "n": 3}},
	}
	got := beforeSend(e, nil)
	r := got.Request
	if r.Data != "" || r.Cookies != "" || r.Headers != nil || r.QueryString != "" || r.Env != nil {
		t.Fatalf("request not stripped: %+v", r)
	}
	if r.URL != "https://console.example.com/orders" || r.Method != "POST" {
		t.Fatalf("url %q method %q", r.URL, r.Method)
	}
	if !reflect.DeepEqual(got.User, sentry.User{ID: "acct-1"}) {
		t.Fatalf("user = %+v, want only the id", got.User)
	}
	b, _ := json.Marshal(got)
	for _, bad := range []string{"admin@example.com", "192.0.2.7", "abc"} {
		if strings.Contains(string(b), bad) {
			t.Fatalf("event carries %q: %s", bad, b)
		}
	}
	if got.Contexts["attrs"]["n"] != 3 {
		t.Fatalf("non-string attr changed: %v", got.Contexts["attrs"]["n"])
	}
}

func TestSentryCaptureMessage(t *testing.T) {
	tr := newFakeTransport()
	setupSentry(t, tr)

	ctx := WithTrace(context.Background(), "4bf92f3577b34da6a3ce929d0e0e4736")
	Capture(ctx, "order stuck in booting", slog.String("order_id", "o-7"), slog.String("api_token", "t"))

	evs := tr.waitEvents(t, 1)
	e := evs[0]
	if e.Message != "order stuck in booting" || e.Tags["order_id"] != "o-7" || e.Tags["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("event = message %q tags %v", e.Message, e.Tags)
	}
	if a := e.Contexts[attrsContext]; a["api_token"] != hiddenText {
		t.Fatalf("attrs = %v", a)
	}
}

// A grouping key gives one Sentry issue per key; without one, the text
// alone groups the messages.
func TestSentryCaptureKeyFingerprint(t *testing.T) {
	tr := newFakeTransport()
	setupSentry(t, tr)

	CaptureKey(context.Background(), "order stuck", "o-1", slog.String("order_id", "o-1"))
	CaptureKey(context.Background(), "order stuck", "o-2", slog.String("order_id", "o-2"))
	Capture(context.Background(), "order stuck")
	evs := tr.waitEvents(t, 3)
	fps := map[string]bool{}
	for _, e := range evs {
		switch e.Tags["order_id"] {
		case "o-1", "o-2":
			want := []string{"order stuck", e.Tags["order_id"]}
			if !slices.Equal(e.Fingerprint, want) {
				t.Fatalf("fingerprint = %v, want %v", e.Fingerprint, want)
			}
			fps[strings.Join(e.Fingerprint, "|")] = true
		default:
			if e.Fingerprint != nil {
				t.Fatalf("no key: fingerprint = %v, want none", e.Fingerprint)
			}
		}
	}
	if len(fps) != 2 {
		t.Fatalf("fingerprints %v, want two different ones", fps)
	}
}

// CaptureTags sets the tags as given (an app id of 32 hex digits stays
// whole), drops empty ones, and groups by the key.
func TestSentryCaptureTags(t *testing.T) {
	tr := newFakeTransport()
	setupSentry(t, tr)

	app := "0123456789abcdef0123456789abcdef"
	CaptureTags(context.Background(), "gateway: an app stays failed", "3f2a1b", map[string]string{
		"install_id": "inst-1", "app_id": app, "recipe": "open-webui", "kind": "app_failed", "empty": "",
	})
	e := tr.waitEvents(t, 1)[0]
	if e.Message != "gateway: an app stays failed" || e.Tags["app_id"] != app || e.Tags["install_id"] != "inst-1" ||
		e.Tags["recipe"] != "open-webui" || e.Tags["kind"] != "app_failed" || e.Level != sentry.LevelWarning {
		t.Fatalf("event = %q %v %s", e.Message, e.Tags, e.Level)
	}
	if _, ok := e.Tags["empty"]; ok {
		t.Fatalf("an empty tag was sent: %v", e.Tags)
	}
	if !slices.Equal(e.Fingerprint, []string{"gateway: an app stays failed", "3f2a1b"}) {
		t.Fatalf("fingerprint = %v", e.Fingerprint)
	}
}

func TestBlockingTransportDoesNotBlockLogging(t *testing.T) {
	tr := newFakeTransport()
	tr.block = make(chan struct{})
	defer close(tr.block)
	logger, shutdown := Setup(Options{Component: "console", Version: "v1", DSN: testDSN, Out: &bytes.Buffer{}, Transport: tr})

	start := time.Now()
	for range 500 {
		logger.Error("boom")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("500 Error logs took %v with a blocked transport", d)
	}

	start = time.Now()
	shutdown()
	if d := time.Since(start); d > 2500*time.Millisecond {
		t.Fatalf("shutdown took %v, want about 2s at most", d)
	}
}

func TestShutdownIsQuickWhenIdle(t *testing.T) {
	tr := newFakeTransport()
	logger, shutdown := Setup(Options{Component: "console", Version: "v1", DSN: testDSN, Out: &bytes.Buffer{}, Transport: tr})
	logger.Error("one")
	start := time.Now()
	shutdown()
	if d := time.Since(start); d > time.Second {
		t.Fatalf("shutdown took %v", d)
	}
	if tr.calls() != 1 {
		t.Fatalf("queued event not flushed: %d calls", tr.calls())
	}
	shutdown() // a second call is harmless
	logger.Error("after shutdown")
}

func TestSentryServerNameDefault(t *testing.T) {
	tr := newFakeTransport()
	logger, shutdown := Setup(Options{Version: "v1", DSN: testDSN, Out: &bytes.Buffer{}, Transport: tr})
	t.Cleanup(shutdown)
	logger.Error("boom")
	e := tr.waitEvents(t, 1)[0]
	if e.ServerName != "hatchyard" {
		t.Fatalf("server_name = %q, want hatchyard when the component is empty", e.ServerName)
	}
}

func TestBeforeSendScrubsURLAndKeepsTraceContext(t *testing.T) {
	trace := "4bf92f3577b34da6a3ce929d0e0e4736"
	e := &sentry.Event{
		Request: &sentry.Request{URL: "https://u:pw@console.example.com/x?y=1"},
		Contexts: map[string]sentry.Context{
			"trace": {"trace_id": trace, "span_id": "00f067aa0ba902b7"},
			"attrs": {"blob": trace},
		},
	}
	got := beforeSend(e, nil)
	if got.Request.URL != "https://"+hiddenText+"@console.example.com/x" {
		t.Fatalf("url = %q", got.Request.URL)
	}
	if got.Contexts["trace"]["trace_id"] != trace {
		t.Fatalf("trace context trace_id = %v, want kept", got.Contexts["trace"]["trace_id"])
	}
	if got.Contexts["attrs"]["blob"] != hiddenText {
		t.Fatalf("a hex run under another key = %v, want hidden", got.Contexts["attrs"]["blob"])
	}
}
