package client_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/client"
)

const logsAppID = "0123456789abcdef0123456789abcdef"

func TestClientStreamAppLogs(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/apps/"+logsAppID+"/logs/stream" || r.URL.Query().Get("since") != "2m0s" || r.Header.Get("Authorization") != "Bearer op" {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, ": ping\n\n")
		fmt.Fprint(w, "event: line\ndata: {\"t\":\"2026-12-09T10:00:01Z\",\"pod\":\"p\",\"text\":\"hi\",\"level\":\"info\"}\n\n")
		fmt.Fprint(w, "event: other\ndata: {}\n\n")
		fmt.Fprint(w, "event: gap\ndata: {\"t\":\"2026-12-09T10:00:02Z\",\"pod\":\"p\"}\n\n")
		fmt.Fprint(w, "event: end\ndata: {}\n\n")
		fmt.Fprint(w, "event: line\ndata: {\"text\":\"after the end\"}\n\n")
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	ch, stop, err := c.StreamAppLogs(context.Background(), logsAppID, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	var got []client.AppLogEvent
	for ev := range ch {
		got = append(got, ev)
	}
	stop() // a second stop is harmless
	if len(got) != 3 || got[0].Kind != client.LogEventLine || got[0].Line.Text != "hi" || got[0].Line.Level != "info" ||
		got[1].Kind != client.LogEventGap || got[1].Gap.Pod != "p" || got[2].Kind != client.LogEventEnd {
		t.Fatalf("events %+v", got)
	}
}

func TestClientStreamAppLogsRefused(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":"This app already has 3 live logs open, which is its limit. Close one of them, then try again."}`)
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	_, _, err := c.StreamAppLogs(context.Background(), logsAppID, 0)
	if client.StatusCode(err) != http.StatusTooManyRequests || err.Error() != "This app already has 3 live logs open, which is its limit. Close one of them, then try again." {
		t.Fatalf("refused: %v", err)
	}
}

func TestClientAppLogsAndTraffic(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/apps/" + logsAppID + "/logs":
			q := r.URL.Query()
			if q.Get("tail") != "50" || q.Get("since") != "2h0m0s" || q.Get("previous") != "true" || q.Get("q") != "a b" {
				http.Error(w, `{"error":"wrong query"}`, http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"lines":[{"t":"2026-12-09T10:00:01Z","pod":"p","text":"x","level":"","before_restart":true}],"truncated":true}`)
		case "/api/apps/" + logsAppID + "/traffic":
			if r.URL.Query().Get("window") != "24h" {
				http.Error(w, `{"error":"wrong window"}`, http.StatusBadRequest)
				return
			}
			fmt.Fprint(w, `{"since":"2026-12-09T09:00:00Z","rpm":1.5,"p50_ms":12.5,"errors_pct":2,"errors":3,"series":[{"t":"2026-12-09T09:00:00Z","rpm":1.5,"p50_ms":12.5,"errors_pct":2,"errors":3}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	logs, err := c.AppLogs(context.Background(), logsAppID, gateway.AppLogQuery{Tail: 50, Since: 2 * time.Hour, Previous: true, Q: "a b"})
	if err != nil || !logs.Truncated || len(logs.Lines) != 1 || !logs.Lines[0].BeforeRestart {
		t.Fatalf("logs %+v %v", logs, err)
	}
	tr, err := c.AppTraffic(context.Background(), logsAppID, "24h")
	if err != nil || tr.RPM != 1.5 || tr.P50ms != 12.5 || tr.Errors != 3 || len(tr.Series) != 1 || tr.Since.IsZero() {
		t.Fatalf("traffic %+v %v", tr, err)
	}
}

func TestClientAppLogsDownload(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/api/apps/"+logsAppID+"/logs" || r.Header.Get("Authorization") != "Bearer op" {
			http.Error(w, `{"error":"wrong request"}`, http.StatusBadRequest)
			return
		}
		if q.Get("tail") == "10001" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"error":"tail must be a number of lines from 1 to 10000"}`)
			return
		}
		if q.Get("download") != "1" || q.Get("tail") != "10000" || q.Get("since") != "24h0m0s" {
			http.Error(w, `{"error":"wrong query"}`, http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Log-Truncated", "true")
		fmt.Fprint(w, "2026-12-09T10:00:01Z p one\n2026-12-09T10:00:02Z p two\n")
	}))
	t.Cleanup(srv.Close)
	c := client.New(srv.URL, "op")
	body, truncated, err := c.AppLogsDownload(context.Background(), logsAppID, gateway.AppLogQuery{Tail: 10000, Since: 24 * time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	text, _ := io.ReadAll(body)
	if !truncated || string(text) != "2026-12-09T10:00:01Z p one\n2026-12-09T10:00:02Z p two\n" {
		t.Fatalf("download %v %q", truncated, text)
	}
	if _, _, err := c.AppLogsDownload(context.Background(), logsAppID, gateway.AppLogQuery{Tail: 10001}); client.StatusCode(err) != http.StatusBadRequest || err.Error() != "tail must be a number of lines from 1 to 10000" {
		t.Fatalf("refused: %v", err)
	}
}
