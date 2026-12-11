package gateway

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"testing"

	bundlesfs "github.com/hatch-work/hatchyard/bundles"
	"github.com/hatch-work/hatchyard/internal/recipes"
)

// fakeRoom is a RoomCluster with a fixed answer.
type fakeRoom struct {
	room ServerRoom
	err  error
}

func (f *fakeRoom) Room(context.Context) (ServerRoom, error) { return f.room, f.err }

const mi = 1 << 20

func roomOf(allocCPU, allocMemMi, usedCPU, usedMemMi int64) *fakeRoom {
	return &fakeRoom{room: ServerRoom{AllocCPUm: allocCPU, AllocMemB: allocMemMi * mi, UsedCPUm: usedCPU, UsedMemB: usedMemMi * mi,
		Placed: map[string]bool{}, Shared: map[string]bool{}}}
}

func TestRoomFits(t *testing.T) {
	h := newAppsHarness(t)
	h.g.SetRoomCluster(roomOf(4000, 8192, 1000, 2048))
	h.createApp(t, "status", "uptime-kuma")
}

func TestRoomDoesNotFit(t *testing.T) {
	h := newAppsHarness(t)
	// 1 GiB allocatable, 800 MiB asked for already, 15% kept free: about
	// 70 MB left, and uptime-kuma small asks for its 160 MB reserve.
	h.g.SetRoomCluster(roomOf(4000, 1024, 100, 800))
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma", "size": "small"})
	want := "This server doesn't have room for status: it needs about 160 MB of memory reserved, and 70 MB is still unreserved on this server. Apps keep their reserved room even while they use less of it. Remove an app you no longer use, or move to a bigger server."
	if code != http.StatusConflict || !strings.Contains(raw, want) {
		t.Fatalf("no room: %d %s\nwant %s", code, raw, want)
	}
	if code, _, raw := h.do(t, h.operator, "GET", "/api/apps", nil); code != 200 || strings.Contains(raw, "status") {
		t.Fatalf("a refused app was recorded: %d %s", code, raw)
	}
	// Short of CPU instead.
	h.g.SetRoomCluster(roomOf(1000, 8192, 960, 0))
	code, _, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma", "size": "small"})
	if code != http.StatusConflict || !strings.Contains(raw, "it needs about 0.03 CPU reserved, and 0 CPU is still unreserved") {
		t.Fatalf("no CPU: %d %s", code, raw)
	}
}

func TestRoomUnreadableAllows(t *testing.T) {
	h := newAppsHarness(t)
	h.g.SetRoomCluster(&fakeRoom{err: errors.New("the Kubernetes API could not be reached")})
	h.createApp(t, "status", "uptime-kuma")
	// A cluster that reports no node is not read either.
	h.g.SetRoomCluster(&fakeRoom{room: ServerRoom{}})
	h.createApp(t, "status2", "uptime-kuma")
}

func TestRoomCountsPendingApps(t *testing.T) {
	h := newAppsHarness(t)
	// Room for two uptime-kuma apps (160 MiB each), not three: 1 GiB less
	// 15% less 550 MiB is about 320 MiB.
	f := roomOf(4000, 1024, 0, 550)
	h.g.SetRoomCluster(f)
	h.createApp(t, "one", "uptime-kuma")
	h.createApp(t, "two", "uptime-kuma")
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "three", "recipe": "uptime-kuma", "size": "small"})
	if code != http.StatusConflict || !strings.Contains(raw, noRoomStart+"three") {
		t.Fatalf("third: %d %s", code, raw)
	}
	// Once the first two are placed, their pods are in the room's numbers,
	// not counted again.
	f.room.Placed["app-one"], f.room.Placed["app-two"] = true, true
	f.room.UsedMemB += 320 * mi
	code, _, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "three", "recipe": "uptime-kuma", "size": "small"})
	if code != http.StatusConflict {
		t.Fatalf("third, placed: %d %s", code, raw)
	}
	f.room.UsedMemB -= 320 * mi
	h.createApp(t, "three", "uptime-kuma")
}

func TestRoomCountsSharedInstanceOnce(t *testing.T) {
	h := newAppsHarness(t)
	// listmonk small reserves 64 MiB, and the shared PostgreSQL (medium) it
	// would start asks 512 MiB more.
	f := roomOf(4000, 1024, 0, 400)
	h.g.SetRoomCluster(f)
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "news", "recipe": "listmonk", "size": "small"})
	if code != http.StatusConflict || !strings.Contains(raw, "it needs about 576 MB of memory reserved") {
		t.Fatalf("listmonk with a new shared instance: %d %s", code, raw)
	}
	f.room.Shared["postgres"] = true
	h.createApp(t, "news", "listmonk")
}

func TestRoomCheckForAStack(t *testing.T) {
	h := newAppsHarness(t)
	h.g.SetRoomCluster(roomOf(4000, 1024, 0, 500))
	stack := func(n int) (int, string) {
		apps := []map[string]any{}
		for range n {
			apps = append(apps, map[string]any{"recipe": "uptime-kuma", "size": "small"})
		}
		code, _, raw := h.do(t, h.operator, "POST", "/api/apps/room", map[string]any{"what": "Status kit", "apps": apps})
		return code, raw
	}
	if code, raw := stack(2); code != http.StatusOK {
		t.Fatalf("two fit: %d %s", code, raw)
	}
	code, raw := stack(4)
	if code != http.StatusConflict || !strings.Contains(raw, noRoomStart+"Status kit: it needs about 640 MB of memory reserved, and 370 MB is still unreserved") {
		t.Fatalf("four do not: %d %s", code, raw)
	}
	// The ceiling counts the stack's apps with the ones there.
	h.g.opts.MaxApps = 3
	h.createApp(t, "one", "uptime-kuma")
	code, raw = stack(3)
	if code != http.StatusConflict || !strings.Contains(raw, "This workspace holds 1 apps, and Status kit would add 3, past its limit of 3 apps, which guards against runaway installs. An operator can raise it.") {
		t.Fatalf("past the ceiling: %d %s", code, raw)
	}
	if code, raw := stack(0); code != http.StatusBadRequest {
		t.Fatalf("no apps: %d %s", code, raw)
	}
	if code, _, raw := h.do(t, h.operator, "POST", "/api/apps/room", map[string]any{"what": "x", "apps": []map[string]any{{"recipe": "nope"}}}); code != http.StatusBadRequest {
		t.Fatalf("unknown recipe: %d %s", code, raw)
	}
}

// The room and ceiling refusals carry a reason code beside the sentence,
// so a caller tells them apart without reading it; other refusals carry
// none.
func TestRoomRefusalsCarryAReason(t *testing.T) {
	h := newAppsHarness(t)
	h.g.SetRoomCluster(roomOf(4000, 1024, 0, 1000))
	code, m, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "status", "recipe": "uptime-kuma", "size": "small"})
	if code != http.StatusConflict || m["reason"] != ReasonNoRoom || !strings.HasPrefix(m["error"].(string), noRoomStart) {
		t.Fatalf("no room: %d %s", code, raw)
	}
	h.g.SetRoomCluster(nil)
	h.g.opts.MaxApps = 1
	h.createApp(t, "one", "uptime-kuma")
	code, m, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "two", "recipe": "uptime-kuma", "size": "small"})
	if code != http.StatusConflict || m["reason"] != ReasonAppLimit || !strings.HasSuffix(m["error"].(string), AppLimitRaise) {
		t.Fatalf("limit: %d %s", code, raw)
	}
	code, m, raw = h.do(t, h.operator, "POST", "/api/apps/room", map[string]any{"what": "Kit", "apps": []map[string]any{{"recipe": "uptime-kuma"}}})
	if code != http.StatusConflict || m["reason"] != ReasonAppLimit {
		t.Fatalf("stack limit: %d %s", code, raw)
	}
	h.g.opts.MaxApps = 0
	code, m, raw = h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "one", "recipe": "uptime-kuma", "size": "small"})
	if code != http.StatusConflict || m["reason"] != nil {
		t.Fatalf("a name in use: %d %s", code, raw)
	}
}

func TestRoomWords(t *testing.T) {
	for m, want := range map[int64]string{0: "0", 25: "0.03", 100: "0.1", 250: "0.3", 1000: "1", 1500: "1.5", -5: "0"} {
		if got := cpuWords(m); got != want {
			t.Errorf("cpuWords(%d) = %q, want %q", m, got, want)
		}
	}
	for b, want := range map[int64]string{128 * mi: "128 MB", 1 << 30: "1 GB", 3 << 29: "1.5 GB", -1: "0 MB"} {
		if got := memWords(b); got != want {
			t.Errorf("memWords(%d) = %q, want %q", b, got, want)
		}
	}
}

func TestRoomCountsTheBuildingBlockFirst(t *testing.T) {
	h := newAppsHarness(t)
	// umami upgrades blue/green, so Argo Rollouts comes first when the
	// server lacks it: 25m and 192 MiB for umami small, 10m and 64 MiB
	// for the controller. Its database is on the shared instance, there
	// already.
	f := roomOf(4000, 1024, 0, 900)
	f.room.Shared["postgres"] = true
	h.g.SetRoomCluster(f)
	code, _, raw := h.do(t, h.operator, "POST", "/api/apps", map[string]any{"name": "stats", "recipe": "umami", "size": "small"})
	if code != http.StatusConflict || !strings.Contains(raw, "it needs about 256 MB of memory reserved") {
		t.Fatalf("umami with Rollouts first: %d %s", code, raw)
	}
}

// TestBlockRequestsMatchTheBundles keeps blockRequests equal to what the
// building blocks' values ask for.
func TestBlockRequestsMatchTheBundles(t *testing.T) {
	data, err := fs.ReadFile(bundlesfs.FS, "rollouts/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	n := blockRequests[recipes.RolloutsBlock]
	want := fmt.Sprintf(`requests: { cpu: "%dm", memory: "%dMi" }`, n.cpuM, n.memB/mi)
	if !strings.Contains(string(data), want) || strings.Count(string(data), "requests:") != 1 {
		t.Fatalf("bundles/rollouts/values.yaml no longer asks for %s alone; update blockRequests", want)
	}
}

// Over MCP on a server whose sizes are hidden (a hosted standard plan),
// the AI reads the calm sentence, never the server's capacity; where the
// team runs the server it reads the figures.
func TestRoomRefusalOverMCP(t *testing.T) {
	h := newAppsHarness(t)
	h.g.SetRoomCluster(roomOf(4000, 1024, 100, 800))
	deploy := appsSession(t, h, "apps:deploy")
	text, isErr := callText(t, deploy, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "status"})
	if !isErr || !strings.Contains(text, "still unreserved on this server") {
		t.Fatalf("self-run server: %s", text)
	}
	h.g.opts.MaxSize = "small"
	text, isErr = callText(t, deploy, "apps.install", map[string]any{"recipe": "uptime-kuma", "name": "status"})
	if !isErr || text != hostedRoomText("status") {
		t.Fatalf("hosted server: %s", text)
	}
	for _, w := range []string{"MB", "CPU", "memory", "bigger server"} {
		if strings.Contains(text, w) {
			t.Fatalf("hosted refusal names %q: %s", w, text)
		}
	}
}
