package console

import (
	"bytes"
	"html"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// The gateway's words for no room, which a customer of a workspace we
// host never reads.
const gatewayNoRoom = "This server doesn't have room for promo (it needs about 0.2 CPU and 1.2 GB of memory; 300 MB of memory is free). Remove an app you no longer use, or move to a bigger server."

// The gateway's words for no room since it names reserved room
// (gateway/room.go), and the calm sentence it answers on a server whose
// sizes are hidden: both carry the reason no_room.
const (
	gatewayNoRoomReserved = "This server doesn't have room for promo: it needs about 1.3 GB of memory reserved, and 306 MB is still unreserved on this server. Apps keep their reserved room even while they use less of it. Remove an app you no longer use, or move to a bigger server."
	gatewayNoRoomHidden   = "There isn't room for promo on this workspace yet. The people who run it have been told and are making room; try again a little later."
)

const gatewayLimit = "This workspace has reached its limit of 200 apps, which guards against runaway installs. " + gateway.AppLimitRaise

var errorLine = regexp.MustCompile(`<p class="error" role="alert"[^>]*>([^<]*)</p>`)

// shownError is the page's error line, unescaped.
func shownError(t *testing.T, body string) string {
	t.Helper()
	m := errorLine.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("the page shows no error:\n%s", body)
	}
	return html.UnescapeString(m[1])
}

// noCapacityWords fails when a customer reads about the server's capacity.
func noCapacityWords(t *testing.T, what, shown string) {
	t.Helper()
	for _, bad := range []string{"CPU", "memory", "bigger", "operator", "limit", "HATCHYARD_MAX_APPS"} {
		if strings.Contains(shown, bad) {
			t.Errorf("%s: the customer reads %q: %s", what, bad, shown)
		}
	}
}

// logErrors points the console's log at a buffer and returns a function
// that reads the Error lines logged so far.
func logErrors(t *testing.T, e *testEnv) func() []map[string]any {
	var out bytes.Buffer
	e.srv.log = slog.New(slog.NewJSONHandler(&out, nil))
	return func() []map[string]any { return linesAt(logLines(t, &out), "ERROR") }
}

// hasErrorKind finds an Error line of kind for the install.
func hasErrorKind(lines []map[string]any, kind, installID string) bool {
	for _, l := range lines {
		if l["kind"] == kind && l["install_id"] == installID {
			return true
		}
	}
	return false
}

// On a workspace we host, a stack with no room on the server reads that
// we are making room, with no numbers; the problem is logged at Error; a
// site admin reads the gateway's own sentence.
func TestHostedStackNoRoomIsCalm(t *testing.T) {
	e, a, g, _, id := templateSetup(t)
	markHosted(t, e, acctOf(t, e, "alice@example.test"), id)
	errs := logErrors(t, e)
	g.roomRefuse = gatewayNoRoom
	form := url.Values{"name": {"promo"}, "secret.mail.admin_password": {"correct-horse-battery"}}
	res := installMarketingKit(t, a, id, form)
	shown := shownError(t, res.body)
	title := e.srv.tmpls["marketing-kit"].Title
	if res.code != 409 || shown != hostedNoRoom(title)+" Nothing was installed." {
		t.Fatalf("hosted stack: %d %q", res.code, shown)
	}
	noCapacityWords(t, "hosted stack", shown)
	if len(g.appInputs) != 0 {
		t.Fatalf("recorded %+v", g.appInputs)
	}
	lines := errs()
	if !hasErrorKind(lines, gateway.ReasonNoRoom, id) {
		t.Fatalf("no Error line of kind no_room: %v", lines)
	}
	if apps, _ := lines[0]["apps"].(string); !strings.Contains(apps, "promo-mail (listmonk)") {
		t.Errorf("the log does not name the apps asked for: %v", lines[0])
	}
	makeSiteAdmin(t, e, "alice@example.test")
	shown = shownError(t, installMarketingKit(t, a, id, form).body)
	if !strings.Contains(shown, "For site admins: "+gatewayNoRoom) {
		t.Errorf("a site admin does not read the gateway's sentence: %s", shown)
	}
}

// The single-app path: on a workspace we host, no room and the app limit
// both read that we are making room, and are logged at Error by kind.
func TestHostedAppNoRoomIsCalm(t *testing.T) {
	for _, c := range []struct{ reason, text string }{{gateway.ReasonNoRoom, gatewayNoRoom}, {gateway.ReasonNoRoom, gatewayNoRoomReserved}, {gateway.ReasonNoRoom, gatewayNoRoomHidden}, {gateway.ReasonAppLimit, gatewayLimit}} {
		f := newAppTeam(t)
		markHosted(t, f.e, f.adminID, f.adminIn)
		errs := logErrors(t, f.e)
		f.g.mu.Lock()
		f.g.appRefuseReason, f.g.appRefuseText = c.reason, c.text
		f.g.mu.Unlock()
		code, body := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
		shown := shownError(t, body)
		if code != 409 || shown != hostedNoRoom("status")+" Nothing was installed." {
			t.Fatalf("%s: %d %q", c.reason, code, shown)
		}
		noCapacityWords(t, c.reason, shown)
		if !hasErrorKind(errs(), c.reason, f.adminIn) {
			t.Errorf("%s: no Error line of that kind: %v", c.reason, errs())
		}
	}
}

// The console's own plan check of the app limit, before it asks the
// gateway: calm on a workspace we host, the setting on one the team runs.
func TestStackPlanAppLimitWording(t *testing.T) {
	for _, hosted := range []bool{false, true} {
		e, a, g, _, id := templateSetup(t)
		if hosted {
			markHosted(t, e, acctOf(t, e, "alice@example.test"), id)
		}
		errs := logErrors(t, e)
		g.mu.Lock()
		for i := range gateway.DefaultMaxApps - 1 {
			g.apps = append(g.apps, gateway.App{ID: strings.Repeat("0", 29) + strconv.Itoa(100+i), Name: "a" + strconv.Itoa(i), State: "running"})
		}
		g.mu.Unlock()
		title := e.srv.tmpls["marketing-kit"].Title
		if hosted {
			// The form's preview is a view: the same calm words, and no
			// Error, however often it is looked at.
			for range 2 {
				form := a.do("GET", "/installs/"+id+"/market/templates/marketing-kit/install", nil).Body.String()
				if !strings.Contains(form, html.EscapeString(hostedNoRoom(title))) {
					t.Fatalf("hosted preview lacks the calm words:\n%s", form)
				}
			}
			if lines := errs(); len(lines) != 0 {
				t.Fatalf("hosted preview logged at Error: %v", lines)
			}
		}
		res := installMarketingKit(t, a, id, url.Values{"name": {"promo"}, "secret.mail.admin_password": {"correct-horse-battery"}})
		shown := shownError(t, res.body)
		if hosted {
			if shown != hostedNoRoom(title)+" Nothing was installed." {
				t.Errorf("hosted: %q", shown)
			}
			noCapacityWords(t, "hosted plan", shown)
			// The install was attempted: one Error, though the form it
			// shows again previews the plan once more.
			if lines := errs(); len(lines) != 1 || !hasErrorKind(lines, gateway.ReasonAppLimit, id) {
				t.Errorf("hosted install: want one Error line of kind app_limit, got %v", lines)
			}
		} else if !strings.Contains(shown, "past its limit of 200 apps") || !strings.Contains(shown, selfHostedLimitRaise) || strings.Contains(shown, "operator") {
			t.Errorf("self-hosted: %q", shown)
		}
		if len(g.appInputs) != 0 || len(g.rooms) != 0 {
			t.Errorf("hosted=%v: asked the gateway anyway: %+v %+v", hosted, g.appInputs, g.rooms)
		}
	}
}

// On a workspace the team runs, the gateway's sentence stays for room;
// for the app limit it names the setting they can raise.
func TestSelfHostedRoomWording(t *testing.T) {
	f := newAppTeam(t)
	errs := logErrors(t, f.e)
	f.g.mu.Lock()
	f.g.appRefuseReason, f.g.appRefuseText = gateway.ReasonNoRoom, gatewayNoRoom
	f.g.mu.Unlock()
	code, body := installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	if shown := shownError(t, body); code != 409 || shown != gatewayNoRoom+" Nothing was installed." {
		t.Fatalf("no room: %d %q", code, shown)
	}
	f.g.mu.Lock()
	f.g.appRefuseReason, f.g.appRefuseText = gateway.ReasonAppLimit, gatewayLimit
	f.g.mu.Unlock()
	code, body = installApp(f.admin, f.adminIn, url.Values{"recipe": {"uptime-kuma"}, "name": {"status"}, "size": {"small"}})
	want := "This workspace has reached its limit of 200 apps, which guards against runaway installs. Your gateway's app limit (HATCHYARD_MAX_APPS) can be raised. Nothing was installed."
	if shown := shownError(t, body); code != 409 || shown != want {
		t.Fatalf("limit: %d %q", code, shown)
	}
	if lines := errs(); len(lines) != 0 {
		t.Errorf("a workspace the team runs logged its refusal at Error: %v", lines)
	}
}
