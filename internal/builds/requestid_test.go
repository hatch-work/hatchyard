package builds

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
	"github.com/hatch-work/hatchyard/internal/obs"
)

// lockedBuffer is a bytes.Buffer the workers may write while a test reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// A build keeps the request ID of the builds.start call that queued it;
// its lines and its calls to Gitea carry it, and its failure is one Error
// line with what failed (here the scan) and why.
func TestBuildCarriesItsRequestIDAndLogsItsFailure(t *testing.T) {
	const rid = "0123456789abcdef"
	h := newHarness(t)
	var out lockedBuffer
	h.svc.log = slog.New(obs.NewRedactHandler(slog.NewJSONHandler(&out, nil)))
	h.svc.cfg.InstallID = "inst-0123"
	h.svc.cfg.BlockOn = "critical"
	h.kc.ends["image-scan"] = jobEnd{summary: criticalScan}
	ctx := obs.WithRequestID(gateway.WithKey(context.Background(), gateway.Key{Name: "claude"}), rid)
	res, err := h.svc.toolStart(ctx, json.RawMessage(`{"repo":"yard/site"}`))
	if err != nil {
		t.Fatal(err)
	}
	var started struct{ ID int64 }
	json.Unmarshal(res, &started)
	if b, err := h.st.GetBuild(started.ID); err != nil || b.RequestID != rid {
		t.Fatalf("stored build %+v %v", b, err)
	}
	h.start(h.svc)
	if h.waitFinal(started.ID) != model.BuildFailed {
		t.Fatal("the build did not fail")
	}

	var failure map[string]any
	for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatalf("not JSON: %q", l)
		}
		if m["request_id"] != rid {
			t.Fatalf("a line of the build without its request ID: %v", m)
		}
		if m["msg"] == "build queue: a build failed" {
			failure = m
		}
	}
	if failure == nil || failure["level"] != "ERROR" || failure["kind"] != "scan" || failure["repo"] != "yard/site" ||
		failure["build"] != float64(started.ID) || failure["install"] != "inst-0123" || !strings.Contains(failure["err"].(string), "policy blocks") {
		t.Fatalf("failure line %v in:\n%s", failure, out.String())
	}

	h.api.mu.Lock()
	defer h.api.mu.Unlock()
	// The build's own calls: its branch, pipeline file and statuses. The
	// webhook keeper's are not the request's.
	n := 0
	for i, got := range h.api.requestIDs {
		if !strings.Contains(h.api.auth[i], "/repos/yard/site/") || strings.Contains(h.api.auth[i], "/hooks") {
			continue
		}
		n++
		if got != rid {
			t.Fatalf("call %d (%s) sent X-Request-ID %q", i, h.api.auth[i], got)
		}
	}
	if n == 0 {
		t.Fatal("no calls of the build to Gitea")
	}
}
