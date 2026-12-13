package cli

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/hatch-work/hatchyard/internal/gateway"
	"github.com/hatch-work/hatchyard/internal/gateway/model"
)

// fakeEnvBox is a gateway's saved versions of one part and the cluster's
// Secret of it, for the agent's environment worker.
type fakeEnvBox struct {
	key      []byte
	versions map[int]map[string]string
	saved    int
	written  int
	secret   map[string]string // nil: no Secret
	loads    bool
	down     bool // the gateway does not answer
	writeErr error
	loadErr  error
	reads    int
	writes   []int
	reports  []gateway.EnvReport
	logs     []string
}

func newFakeEnvBox() *fakeEnvBox {
	return &fakeEnvBox{key: []byte("0123456789abcdef0123456789abcdef"), loads: true, versions: map[int]map[string]string{
		1: {"SITE_TITLE": "One"},
		2: {"SITE_TITLE": "Two", "API_TOKEN": "tok-two"},
		3: {"SITE_TITLE": "Three", "API_TOKEN": "tok-three"},
	}}
}

func (f *fakeEnvBox) keeper() *envKeeper {
	errDown := errors.New("the gateway did not answer")
	env := &envAgentEnv{
		work: func(context.Context, time.Duration) (gateway.EnvWork, error) {
			if f.down {
				return gateway.EnvWork{}, errDown
			}
			return gateway.EnvWork{MACKey: hex.EncodeToString(f.key), Pending: f.saved != f.written, Items: []gateway.EnvWorkItem{{
				App: "app1", Namespace: "ns1", Component: "web", SavedVersion: f.saved, WrittenVersion: f.written,
				WrittenMAC: model.EnvMAC(f.key, f.versions[f.written])}}}, nil
		},
		values: func(_ context.Context, _, _ string, v int) (gateway.EnvValues, error) {
			if f.down {
				return gateway.EnvValues{}, errDown
			}
			return gateway.EnvValues{Version: v, Vars: maps.Clone(f.versions[v]), MAC: model.EnvMAC(f.key, f.versions[v])}, nil
		},
		report: func(_ context.Context, _ string, r gateway.EnvReport) error {
			if f.down {
				return errDown
			}
			f.reports = append(f.reports, r)
			if r.Problem == "" {
				f.written = r.WrittenVersion
			}
			return nil
		},
		read: func(context.Context, string, string) (map[string]string, bool, error) {
			f.reads++
			return maps.Clone(f.secret), f.secret != nil, nil
		},
		write: func(_ context.Context, _, _, _ string, vars map[string]string, version int, _ string) error {
			if f.writeErr != nil {
				return f.writeErr
			}
			f.secret = maps.Clone(vars)
			f.writes = append(f.writes, version)
			return nil
		},
		loaded: func(context.Context, string, string) (bool, error) { return f.loads, f.loadErr },
	}
	return &envKeeper{env: env, now: time.Now, logf: func(_ context.Context, _ slog.Level, format string, args ...any) {
		f.logs = append(f.logs, fmt.Sprintf(format, args...))
	}}
}

// A save waiting to be written is written from the saved version and
// reported with whether the app loads it.
func TestEnvKeeperWritesASave(t *testing.T) {
	f := newFakeEnvBox()
	f.saved, f.written, f.secret = 2, 1, maps.Clone(f.versions[1])
	k := f.keeper()
	if err := k.round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.writes) != "[2]" || f.secret["API_TOKEN"] != "tok-two" || len(f.reports) != 1 || !f.reports[0].ReadOK || f.reports[0].Rewrote || f.reports[0].WrittenVersion != 2 {
		t.Fatalf("writes %v reports %+v", f.writes, f.reports)
	}
	f.noValues(t)
}

// A deleted Secret is written again from the WRITTEN version, not the
// newest one saved; so is one changed by hand. The first round checks at
// once; the next waits for the interval.
func TestEnvKeeperRestoresTheWrittenVersion(t *testing.T) {
	f := newFakeEnvBox()
	f.saved, f.written, f.secret = 2, 2, nil
	f.versions[3] = map[string]string{"SITE_TITLE": "Three"} // newer, not saved here: never written by a check
	k := f.keeper()
	if err := k.round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.writes) != "[2]" || f.secret["SITE_TITLE"] != "Two" || !f.reports[0].Rewrote {
		t.Fatalf("deleted: writes %v reports %+v", f.writes, f.reports)
	}
	if !strings.Contains(strings.Join(f.logs, "\n"), "were missing on the server") {
		t.Fatalf("logs: %v", f.logs)
	}
	// Not due yet: nothing is read.
	reads := f.reads
	f.secret["SITE_TITLE"] = "edited by hand"
	if err := k.round(context.Background()); err != nil || f.reads != reads {
		t.Fatalf("checked before the interval: %v", err)
	}
	k.lastCheck = time.Now().Add(-model.EnvCheckInterval)
	if err := k.round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(f.writes) != "[2 2]" || f.secret["SITE_TITLE"] != "Two" {
		t.Fatalf("hand edit: writes %v secret %v", f.writes, f.secret["SITE_TITLE"])
	}
	// Unchanged: only a report of whether the app loads it.
	k.lastCheck = time.Now().Add(-model.EnvCheckInterval)
	f.loads = false
	n := len(f.reports)
	if err := k.round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.writes) != 2 || len(f.reports) != n+1 || f.reports[n].ReadOK || f.reports[n].Rewrote {
		t.Fatalf("unchanged: writes %v reports %+v", f.writes, f.reports[n:])
	}
	f.noValues(t)
}

// With the gateway out of reach, nothing on the box changes, also when
// the Secret is gone or edited.
func TestEnvKeeperChangesNothingWithoutTheGateway(t *testing.T) {
	for _, secret := range []map[string]string{nil, {"SITE_TITLE": "edited by hand"}} {
		f := newFakeEnvBox()
		f.saved, f.written, f.secret, f.down = 3, 2, secret, true
		k := f.keeper()
		if err := k.round(context.Background()); err == nil {
			t.Fatal("a round without the gateway passed")
		}
		if len(f.writes) != 0 || fmt.Sprint(f.secret) != fmt.Sprint(secret) {
			t.Fatalf("changed without the gateway: %v", f.writes)
		}
	}
}

// A write the cluster refuses is reported as the part's problem, in
// words, and the next round waits before it tries again.
func TestEnvKeeperReportsAFailedWrite(t *testing.T) {
	f := newFakeEnvBox()
	f.saved, f.written, f.secret = 3, 2, maps.Clone(f.versions[2])
	f.writeErr = errors.New("the namespace is not one of Hatchyard's")
	k := f.keeper()
	if err := k.round(context.Background()); !errors.Is(err, errEnvRetry) {
		t.Fatalf("round: %v", err)
	}
	if len(f.reports) != 1 || f.reports[0].Problem == "" || f.reports[0].WrittenVersion != 3 || f.written != 2 {
		t.Fatalf("reports %+v", f.reports)
	}
	f.noValues(t)
}

// When the cluster can't say whether the app loads the Secret, the write
// is reported with why, never as not read.
func TestEnvKeeperReportsAnUnknownRead(t *testing.T) {
	f := newFakeEnvBox()
	f.saved, f.written, f.secret = 2, 1, maps.Clone(f.versions[1])
	f.loadErr = errors.New("the Rollouts could not be listed")
	k := f.keeper()
	if err := k.round(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(f.reports) != 1 || f.reports[0].ReadProblem == "" || f.reports[0].ReadOK || f.reports[0].WrittenVersion != 2 {
		t.Fatalf("reports %+v", f.reports)
	}
	k.lastCheck = time.Now().Add(-model.EnvCheckInterval)
	if err := k.round(context.Background()); err != nil || len(f.reports) != 2 || f.reports[1].ReadProblem == "" {
		t.Fatalf("check: %v %+v", err, f.reports)
	}
}

// noValues fails when a log line or a report holds a value.
func (f *fakeEnvBox) noValues(t *testing.T) {
	t.Helper()
	all := strings.Join(f.logs, "\n") + fmt.Sprintf("%+v", f.reports)
	for _, set := range f.versions {
		for _, v := range set {
			if strings.Contains(all, v) {
				t.Fatalf("a value is in the logs or reports: %s", all)
			}
		}
	}
}
