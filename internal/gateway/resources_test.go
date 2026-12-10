package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
)

// fakeUsage is an AppUsage with a fixed answer, keeping the namespace it
// was asked about.
type fakeUsage struct {
	cpu, mem int64
	err      error
	asked    string
}

func (f *fakeUsage) NamespaceUsage(_ context.Context, ns string) (int64, int64, error) {
	f.asked = ns
	return f.cpu, f.mem, f.err
}

func (h appsHarness) resources(t *testing.T, key, id string) (int, AppResources, string) {
	t.Helper()
	code, _, raw := h.do(t, key, "GET", "/api/apps/"+id+"/resources", nil)
	var out AppResources
	if code == http.StatusOK {
		if err := json.Unmarshal([]byte(raw), &out); err != nil {
			t.Fatal(err)
		}
	}
	return code, out, raw
}

// An app's size, limits and reserved CPU and memory come from its recipe
// as the engine generates them; used is null until the metrics can be read.
func TestAppResources(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	code, got, raw := h.resources(t, h.operator, id)
	// uptime-kuma small: 250m and 256Mi at most; a tenth of the CPU (at
	// least 25m) and its 160Mi reserve held.
	if code != 200 || got.App != id || got.Name != "status" || got.Size != "small" || got.Limit == nil || got.Reserved == nil ||
		*got.Limit != (Resources{250, 256 << 20}) || *got.Reserved != (Resources{25, 160 << 20}) || got.Used != nil {
		t.Fatalf("%d %s", code, raw)
	}
	var m map[string]any
	json.Unmarshal([]byte(raw), &m)
	if v, ok := m["used"]; !ok || v != nil {
		t.Fatalf("used is not null: %s", raw)
	}

	u := &fakeUsage{cpu: 7, mem: 90 << 20}
	h.g.SetAppUsage(u)
	if _, got, raw = h.resources(t, h.operator, id); got.Used == nil || *got.Used != (Resources{7, 90 << 20}) || u.asked != "app-status" {
		t.Fatalf("used: %s (asked %q)", raw, u.asked)
	}
	// Metrics that cannot be read leave used null, without an error.
	u.err = errors.New("the metrics API is not there")
	if code, got, raw = h.resources(t, h.operator, id); code != 200 || got.Used != nil || got.Limit == nil {
		t.Fatalf("no metrics: %d %s", code, raw)
	}
	h.g.SetAppUsage(nil)

	// An app with a database of its own counts it; a shared one is the
	// server's.
	code, mm, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "news", "recipe": "listmonk", "size": "small"})
	if code != http.StatusCreated {
		t.Fatalf("listmonk: %d %s", code, raw)
	}
	a, _ := h.g.GetApp(context.Background(), mm["id"].(string))
	r := h.g.recipes["listmonk"]
	own, _ := sizeResources(r, "small")
	_, got, raw = h.resources(t, h.operator, a.ID)
	shared := len(a.Dependencies) > 0 && a.Dependencies[0].Shared
	if shared && *got.Limit != own || !shared && got.Limit.MemoryBytes <= own.MemoryBytes {
		t.Fatalf("listmonk (shared %v): %s, own %+v", shared, raw, own)
	}
}

// A template install counts its components; its size is empty.
func TestAppResourcesTemplate(t *testing.T) {
	h := newAppsHarness(t)
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "guests", "template": "web-app-postgres"})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %s", code, raw)
	}
	code, got, raw := h.resources(t, h.operator, m["id"].(string))
	if code != 200 || got.Size != "" || got.Limit == nil || got.Limit.CPUMillicores == 0 || got.Reserved.MemoryBytes == 0 ||
		got.Reserved.CPUMillicores > got.Limit.CPUMillicores {
		t.Fatalf("%d %s", code, raw)
	}
}

// Operator keys only: an observer key, an AI key and the agent are
// refused; an unknown app is a 404.
func TestAppResourcesOperatorOnly(t *testing.T) {
	h := newAppsHarness(t)
	id := h.createApp(t, "status", "uptime-kuma")
	obs, _, err := h.g.CreateKey(context.Background(), "watcher", []string{"observer"})
	if err != nil {
		t.Fatal(err)
	}
	ai, _, err := h.g.CreateKey(context.Background(), "ai", []string{"apps:admin"})
	if err != nil {
		t.Fatal(err)
	}
	for name, key := range map[string]string{"observer": obs, "ai": ai, "agent": h.agent} {
		if code, _, raw := h.resources(t, key, id); code != http.StatusForbidden {
			t.Fatalf("%s: %d %s", name, code, raw)
		}
	}
	for _, bad := range []string{"0123456789abcdef0123456789abcdef", "nope", "..%2f..%2fkeys"} {
		if code, _, raw := h.resources(t, h.operator, bad); code != http.StatusNotFound {
			t.Fatalf("%s: %d %s", bad, code, raw)
		}
	}
}
