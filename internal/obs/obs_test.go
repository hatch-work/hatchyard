package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
)

func TestJSONOutputCarriesFields(t *testing.T) {
	var buf bytes.Buffer
	logger, shutdown := Setup(Options{Component: "gateway", Version: "v1.2.3", Out: &buf})
	defer shutdown()

	ctx := WithTrace(context.Background(), "4bf92f3577b34da6a3ce929d0e0e4736")
	ctx = WithAttrs(ctx, slog.String("install_id", "inst-1"))
	logger.InfoContext(ctx, "install started", slog.String("api_key", "k"))

	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatalf("output is not one JSON object: %v: %s", err, buf.String())
	}
	want := map[string]string{
		"component":  "gateway",
		"version":    "v1.2.3",
		"trace_id":   "4bf92f3577b34da6a3ce929d0e0e4736",
		"install_id": "inst-1",
		"api_key":    hiddenText,
		"msg":        "install started",
	}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v, want %q", k, m[k], v)
		}
	}
}

func TestContextAttrsStayTopLevelInGroups(t *testing.T) {
	var buf bytes.Buffer
	logger, shutdown := Setup(Options{Component: "console", Version: "v1", Out: &buf})
	defer shutdown()

	ctx := WithTrace(context.Background(), "4bf92f3577b34da6a3ce929d0e0e4736")
	logger.WithGroup("req").InfoContext(ctx, "x", slog.String("path", "/a"), slog.String("token", "t"))

	var m map[string]any
	if err := json.Unmarshal(buf.Bytes(), &m); err != nil {
		t.Fatal(err)
	}
	if m["trace_id"] != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("trace_id not top level: %s", buf.String())
	}
	req, _ := m["req"].(map[string]any)
	if req["path"] != "/a" || req["token"] != hiddenText {
		t.Fatalf("group attrs wrong: %s", buf.String())
	}
}

func TestTextFormat(t *testing.T) {
	var buf bytes.Buffer
	logger, shutdown := Setup(Options{Component: "agent", Version: "v1", Format: "text", Out: &buf})
	defer shutdown()

	logger.Info("hello", slog.String("password", "pw"))
	out := buf.String()
	for _, s := range []string{"msg=hello", "component=agent", "version=v1", "password=" + hiddenText} {
		if !strings.Contains(out, s) {
			t.Errorf("text output %q is missing %q", out, s)
		}
	}
	if strings.Contains(out, "pw") {
		t.Errorf("text output leaked the password: %q", out)
	}
}

func TestSetupSetsDefault(t *testing.T) {
	var buf bytes.Buffer
	_, shutdown := Setup(Options{Component: "console", Version: "v1", Out: &buf})
	defer shutdown()
	slog.Info("via default")
	if !strings.Contains(buf.String(), `"component":"console"`) {
		t.Fatalf("slog default not set: %q", buf.String())
	}
}

func TestNoDSNNoTransport(t *testing.T) {
	tr := newFakeTransport()
	logger, shutdown := Setup(Options{Component: "console", Version: "v1", Out: &bytes.Buffer{}, Transport: tr})
	logger.Error("boom")
	Capture(context.Background(), "alert")
	shutdown()
	if n := tr.calls(); n != 0 {
		t.Fatalf("transport called %d times with no DSN", n)
	}
}

func TestOptionsFromEnv(t *testing.T) {
	t.Setenv("HATCHYARD_SENTRY_DSN", "https://public@sentry.example.com/1")
	t.Setenv("HATCHYARD_ENV", "staging")
	t.Setenv("HATCHYARD_LOG_FORMAT", "text")
	o := OptionsFromEnv("console", "v1", &bytes.Buffer{})
	if o.DSN != "https://public@sentry.example.com/1" || o.Env != "staging" || o.Format != "text" || o.Component != "console" || o.Version != "v1" {
		t.Fatalf("OptionsFromEnv = %+v", o)
	}

	t.Setenv("HATCHYARD_SENTRY_DSN", "")
	t.Setenv("HATCHYARD_ENV", "")
	t.Setenv("HATCHYARD_LOG_FORMAT", "")
	o = OptionsFromEnv("console", "v1", &bytes.Buffer{})
	if o.DSN != "" || o.Env != "production" || o.Format != "json" {
		t.Fatalf("defaults = %+v, want no DSN, production, json", o)
	}

	t.Setenv("HATCHYARD_ENV", "moon")
	t.Setenv("HATCHYARD_LOG_FORMAT", "xml")
	o = OptionsFromEnv("console", "v1", &bytes.Buffer{})
	if o.Env != "production" || o.Format != "json" {
		t.Fatalf("unknown values = %+v, want production, json", o)
	}
}
