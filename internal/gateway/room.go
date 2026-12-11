package gateway

// Room on the server for new apps. A workspace holds as many apps as fit
// on its server: before an app is recorded, the gateway compares what the
// new apps will ask the scheduler for against what the server has left,
// and refuses calmly when they do not fit, instead of leaving a pod
// Pending until the install times out. A ceiling on the number of apps
// (DefaultMaxApps, or Options.MaxApps) stays, only against runaway loops.
//
// The room is read from the cluster: the schedulable nodes' allocatable
// CPU and memory, less the requests of every pod placed on them. What a
// new app asks for comes from its recipe the way the engine generates it
// (generate.Requests), with its dependencies, the shared database
// instance it would start, and the building block it would install first.
// When the cluster cannot be read, the install goes ahead and the gateway
// logs a warning: the scheduler still has the last word.

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/hatch-work/hatchyard/internal/engine/generate"
	"github.com/hatch-work/hatchyard/internal/recipes"
	"github.com/hatch-work/hatchyard/internal/shareddb"
)

const (
	// DefaultMaxApps is the most apps one workspace holds unless the
	// operator sets another ceiling (Options.MaxApps, HATCHYARD_MAX_APPS).
	// It is no plan limit: room on the server is. It only stops a runaway
	// loop of installs.
	DefaultMaxApps = 200
	// roomHeadroomPercent of the server's allocatable CPU and memory is
	// kept free, so a server never runs right up to its limit: room for the
	// system's own spikes, a blue/green upgrade and busy hours.
	roomHeadroomPercent = 15
	// roomTimeout bounds the cluster read.
	roomTimeout = 5 * time.Second
	// maxRoomApps is the most apps one room check may name.
	maxRoomApps = 50
	// maxRoomWhat bounds the name a room check is for.
	maxRoomWhat = 100
)

// The reasons a 409 answer carries in its "reason" field, so a caller
// tells these refusals apart without reading the sentence
// (client.Reason).
const (
	// ReasonNoRoom: the server has no room for the new apps.
	ReasonNoRoom = "no_room"
	// ReasonAppLimit: the new apps would take the workspace past its
	// ceiling on apps.
	ReasonAppLimit = "app_limit"
)

// A size above the server's biggest is refused with ReasonSizeNotAllowed
// (maxsize.go), a 409 like these.

// AppLimitRaise is the last sentence of the ceiling refusals, which a
// caller may replace with words of its own.
const AppLimitRaise = "An operator can raise it."

// The first words of the room and ceiling refusals.
const (
	noRoomStart     = "This server doesn't have room for "
	appLimitStart   = "This workspace has reached its limit of "
	stackLimitStart = "This workspace holds "
)

// ServerRoom is what the room check reads from the cluster.
type ServerRoom struct {
	// AllocCPUm and AllocMemB are the schedulable nodes' allocatable CPU
	// (millicores) and memory (bytes).
	AllocCPUm, AllocMemB int64
	// UsedCPUm and UsedMemB are the requests of every pod placed on them
	// that has not finished.
	UsedCPUm, UsedMemB int64
	// Placed holds each namespace with at least one placed pod.
	Placed map[string]bool
	// Shared holds each shared database instance (shareddb) with a placed
	// pod in shareddb.Namespace, by instance name.
	Shared map[string]bool
}

// RoomCluster reads the server's room. tools/kube implements it with
// reads the gateway's ClusterRole already has (nodes and pods: get, list).
type RoomCluster interface {
	Room(ctx context.Context) (ServerRoom, error)
}

type roomReader struct{ c RoomCluster }

// SetRoomCluster lets the gateway read the server's room before it
// records a new app. Without it (tests, a gateway outside a cluster) the
// room is not checked.
func (g *Gateway) SetRoomCluster(c RoomCluster) {
	if c == nil {
		g.room.Store(nil)
		return
	}
	g.room.Store(&roomReader{c: c})
}

// maxApps is the workspace's ceiling on apps.
func (g *Gateway) maxApps() int {
	if g.opts.MaxApps > 0 {
		return g.opts.MaxApps
	}
	return DefaultMaxApps
}

// appLimitRefusal refuses one more app at the ceiling.
func (g *Gateway) appLimitRefusal() error {
	return refuseFor(ReasonAppLimit, http.StatusConflict, "%s%d apps, which guards against runaway installs. %s", appLimitStart, g.maxApps(), AppLimitRaise)
}

// readRoom reads the server's room, or nil when the gateway cannot: the
// check is then skipped, with a warning.
func (g *Gateway) readRoom(ctx context.Context) *ServerRoom {
	rr := g.room.Load()
	if rr == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, roomTimeout)
	defer cancel()
	room, err := rr.c.Room(ctx)
	if err == nil && (room.AllocCPUm <= 0 || room.AllocMemB <= 0) {
		err = fmt.Errorf("no schedulable node reports its allocatable CPU and memory")
	}
	if err != nil {
		slog.WarnContext(ctx, "the server's room could not be read; the new app is recorded without checking it fits", "error", err)
		return nil
	}
	return &room
}

// roomNeed is CPU (millicores) and memory (bytes) asked for.
type roomNeed struct{ cpuM, memB int64 }

func (n *roomNeed) add(o roomNeed) { n.cpuM += o.cpuM; n.memB += o.memB }

// roomPart is one app the check counts: its recipe, size and how each of
// its requirements is met.
type roomPart struct {
	recipe *recipes.Recipe
	size   string
	deps   []AppDependency
}

// roomTally adds up what new apps ask for: each app and its own
// dependencies, each shared instance not yet on the server once, and each
// building block not yet installed once.
type roomTally struct {
	g       *Gateway
	room    *ServerRoom
	blocks  map[string]bool // installed building blocks
	need    roomNeed
	started map[string]bool // shared instances and blocks counted
}

func (g *Gateway) newTally(room *ServerRoom) (*roomTally, error) {
	bs, err := g.store.ListBundles()
	if err != nil {
		return nil, fmt.Errorf("the building blocks could not be read: %w", err)
	}
	t := &roomTally{g: g, room: room, blocks: map[string]bool{}, started: map[string]bool{}}
	for _, b := range bs {
		t.blocks[b.Name] = true
	}
	return t, nil
}

// addPart counts one app.
func (t *roomTally) addPart(p roomPart) {
	t.need.add(recipeNeed(p.recipe, p.size))
	shared := map[string]AppDependency{}
	for _, d := range p.deps {
		shared[d.As] = d
	}
	for _, q := range p.recipe.Requires {
		if d, ok := shared[q.As]; ok && d.Shared {
			in, ok := shareddb.ByName(d.Instance)
			if !ok || t.room.Shared[in.Name] || t.started["shared:"+in.Name] {
				continue
			}
			t.started["shared:"+in.Name] = true
			if r := t.g.recipes[in.Recipe]; r != nil {
				t.need.add(recipeNeed(r, in.Size))
			}
			continue
		}
		t.addDependency(q, p.size, 0)
	}
	for _, b := range p.recipe.Blocks(t.g.recipes) {
		if t.blocks[b] || t.started["block:"+b] {
			continue
		}
		t.started["block:"+b] = true
		t.need.add(blockRequests[b])
	}
}

// addDependency counts an instance of q of the consumer's own, at the
// size the engine picks (engine.resolve), and its own requirements.
func (t *roomTally) addDependency(q recipes.Require, size string, depth int) {
	dep := t.g.recipes[q.Recipe]
	if dep == nil || depth > maxDependencyDepth {
		return
	}
	s := dependencySize(dep, q, size)
	t.need.add(recipeNeed(dep, s))
	for _, qq := range dep.Requires {
		t.addDependency(qq, s, depth+1)
	}
}

// recipeNeed is what one app of r at size asks the scheduler for: its
// requests (generate.Requests) times its replicas.
func recipeNeed(r *recipes.Recipe, size string) roomNeed {
	sz, ok := r.Sizes[size]
	if !ok {
		return roomNeed{}
	}
	cpu, err1 := resource.ParseQuantity(sz.CPU)
	mem, err2 := resource.ParseQuantity(sz.Memory)
	if err1 != nil || err2 != nil {
		return roomNeed{}
	}
	c, m := generate.Requests(cpu, mem, sz.Reserve)
	n := int64(max(r.Run.Replicas, 1))
	return roomNeed{cpuM: c.MilliValue() * n, memB: m.Value() * n}
}

// blockRequests are what the building blocks an app may install first ask
// for (bundles/<name>/values.yaml).
var blockRequests = map[string]roomNeed{
	recipes.RolloutsBlock: {cpuM: 10, memB: 64 << 20},
}

// addPending counts the apps recorded but not placed yet: recorded or
// installing, with no pod on a node. They will ask for their room soon.
// A stopped app (appctl.go) counts too: its room is kept for its start,
// which must never fail for room; so does one starting, until its pods
// are placed.
func (t *roomTally) addPending(apps []App) {
	for _, a := range apps {
		if a.Template != "" || (a.State != "new" && a.State != "installing" && a.State != "stopped" && a.State != "starting") || t.room.Placed[a.Namespace] {
			continue
		}
		r, ok := t.g.recipes[a.Recipe]
		if !ok {
			continue
		}
		c := a
		t.g.fillDependencies(&c)
		t.addPart(roomPart{recipe: r, size: c.Size, deps: c.Dependencies})
	}
}

// checkRoom refuses, for what (an app's or a stack's name), when the new
// parts do not fit beside the pending apps in apps. A nil room is not
// checked.
func (g *Gateway) checkRoom(room *ServerRoom, what string, parts []roomPart, apps []App) error {
	if room == nil {
		return nil
	}
	t, err := g.newTally(room)
	if err != nil {
		return err
	}
	t.addPending(apps)
	pending := t.need
	for _, p := range parts {
		t.addPart(p)
	}
	need := roomNeed{cpuM: t.need.cpuM - pending.cpuM, memB: t.need.memB - pending.memB}
	freeCPU := room.AllocCPUm - room.UsedCPUm - room.AllocCPUm*roomHeadroomPercent/100 - pending.cpuM
	freeMem := room.AllocMemB - room.UsedMemB - room.AllocMemB*roomHeadroomPercent/100 - pending.memB
	shortCPU, shortMem := need.cpuM > freeCPU, need.memB > freeMem
	if !shortCPU && !shortMem {
		return nil
	}
	// The figures are reservations (requests), not use: an app reserves
	// a tenth of its CPU limit and its measured memory (generate.Requests),
	// and the server keeps that room for it even while it uses less. So
	// a server can have memory unused and still no room to reserve.
	var needs, left string
	switch {
	case shortCPU && shortMem:
		needs = fmt.Sprintf("%s CPU and %s of memory", cpuWords(need.cpuM), memWords(need.memB))
		left = fmt.Sprintf("%s CPU and %s are", cpuWords(freeCPU), memWords(freeMem))
	case shortCPU:
		needs, left = cpuWords(need.cpuM)+" CPU", cpuWords(freeCPU)+" CPU is"
	default:
		needs, left = memWords(need.memB)+" of memory", memWords(freeMem)+" is"
	}
	return refuseFor(ReasonNoRoom, http.StatusConflict, "%s%s: it needs about %s reserved, and %s still unreserved on this server. Apps keep their reserved room even while they use less of it. Remove an app you no longer use, or move to a bigger server.",
		noRoomStart, what, needs, left)
}

// cpuWords is millicores as cores in plain words: 0.05, 0.3, 1.5.
func cpuWords(m int64) string {
	if m < 0 {
		m = 0
	}
	if m > 0 && m < 100 {
		return fmt.Sprintf("%.2f", math.Round(float64(m)/10)/100)
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", math.Round(float64(m)/100)/10), ".0")
}

// memWords is bytes in MB below a GB, else in GB to one decimal.
func memWords(b int64) string {
	if b < 0 {
		b = 0
	}
	if b < 1<<30 {
		return fmt.Sprintf("%d MB", int64(math.Round(float64(b)/(1<<20))))
	}
	return strings.TrimSuffix(fmt.Sprintf("%.1f", float64(b)/(1<<30)), ".0") + " GB"
}

// RoomInput asks whether new apps fit: the apps of an app stack, checked
// together before any is recorded (POST /api/apps/room).
type RoomInput struct {
	// What names them in the answer: the stack's name.
	What string `json:"what"`
	// Apps are the new apps, each by recipe and size.
	Apps []RoomApp `json:"apps"`
}

// RoomApp is one new app of a room check.
type RoomApp struct {
	Recipe string `json:"recipe"`
	Size   string `json:"size"`
}

// CheckRoom refuses when the apps of in would take the workspace past its
// ceiling, or do not fit on the server together. It records nothing; each
// app is checked again when it is recorded.
func (g *Gateway) CheckRoom(ctx context.Context, in RoomInput) error {
	what := strings.TrimSpace(scrubText(in.What, maxRoomWhat))
	if what == "" || strings.ContainsAny(what, "\r\n") {
		return refuse(http.StatusBadRequest, "a room check names what it is for")
	}
	if len(in.Apps) == 0 || len(in.Apps) > maxRoomApps {
		return refuse(http.StatusBadRequest, "a room check names 1 to %d apps", maxRoomApps)
	}
	var parts []roomPart
	for _, a := range in.Apps {
		r, err := g.recipe(a.Recipe)
		if err != nil {
			return err
		}
		size := a.Size
		if size == "" {
			size = "small"
		}
		if _, ok := r.Sizes[size]; !ok {
			return refuse(http.StatusBadRequest, "%s has no size %q", r.Name, size)
		}
		deps := g.decideDependencies(r)
		if err := g.checkAppSize(r, size, deps); err != nil {
			return err
		}
		parts = append(parts, roomPart{recipe: r, size: size, deps: deps})
	}
	room := g.readRoom(ctx)
	g.appsMu.Lock()
	defer g.appsMu.Unlock()
	existing, err := g.store.ListApps()
	if err != nil {
		return fmt.Errorf("the apps could not be counted: %w", err)
	}
	if len(existing)+len(parts) > g.maxApps() {
		return refuseFor(ReasonAppLimit, http.StatusConflict, "%s%d apps, and %s would add %d, past its limit of %d apps, which guards against runaway installs. %s",
			stackLimitStart, len(existing), what, len(parts), g.maxApps(), AppLimitRaise)
	}
	return g.checkRoom(room, what, parts, existing)
}

func (g *Gateway) apiCheckRoom(w http.ResponseWriter, r *http.Request) {
	var in RoomInput
	if !readJSON(w, r, &in) {
		return
	}
	if err := g.CheckRoom(r.Context(), in); err != nil {
		writeQueueError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"fits": true})
}

// hostedRoomText is what an AI reads of a capacity refusal on a server
// whose sizes are hidden (a hosted standard plan, sizesHidden): capacity
// there is the operator's to handle, and the customer never reads about
// CPU, memory or a bigger server, as in the console (console/capacity.go).
func hostedRoomText(what string) string {
	return "There isn't room for " + what + " on this workspace yet. The people who run it have been told and are making room; try again a little later."
}

// toolCapacity words a capacity refusal for an AI's tool call: on a server
// whose sizes are hidden the calm sentence, with the operator's own
// sentence logged at Error so it reaches the alerts; elsewhere, where the
// team runs the server, the refusal as it is. Any other error is returned
// unchanged.
func (g *Gateway) toolCapacity(ctx context.Context, keyName, what string, err error) error {
	reason := RefusalReason(err)
	if (reason != ReasonNoRoom && reason != ReasonAppLimit) || !g.sizesHidden() {
		return err
	}
	slog.ErrorContext(ctx, "a hosted workspace has no room for an app an AI asked for", "kind", reason, "install", g.installID,
		"what", what, "caller", keyName, "gateway_says", err.Error())
	return refuseFor(reason, http.StatusConflict, "%s", hostedRoomText(what))
}
