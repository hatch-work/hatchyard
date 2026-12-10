package console

import (
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/hatch-work/hatchyard/internal/gateway"
)

// customerV4Banned are the words and shapes no customer page shows in v4:
// infrastructure words, the old "Live" badge, failure words and any dotted
// or dashed IPv4 address.
var customerV4Banned = regexp.MustCompile(`(?i)\b(servers?|stacks?|droplets?|clusters?|namespaces?|failed|sleeping)\b|\bLive\b|\b\d{1,3}(?:[.-]\d{1,3}){3}\b`)

// customerPageProblems lists what is wrong with a customer page: each must
// string its visible text lacks, each banned word it shows, and any IP-based
// address.
func customerPageProblems(body string, must ...string) []string {
	text := visibleText(body)
	var out []string
	for _, m := range must {
		if !strings.Contains(text, m) {
			out = append(out, fmt.Sprintf("lacks %q", m))
		}
	}
	for _, ok := range customerWordsExempt {
		text = strings.ReplaceAll(text, ok, "")
	}
	for _, m := range customerV4Banned.FindAllStringIndex(text, -1) {
		from, to := max(0, m[0]-60), min(len(text), m[1]+60)
		out = append(out, fmt.Sprintf("says %q: ...%s...", text[m[0]:m[1]], strings.Join(strings.Fields(text[from:to]), " ")))
	}
	if showsIPAddress(body) {
		out = append(out, "shows an IP-based address")
	}
	return out
}

// assertCustomerPage fails the test for each problem customerPageProblems
// finds, naming the page.
func assertCustomerPage(t *testing.T, path, body string, must ...string) {
	t.Helper()
	for _, p := range customerPageProblems(body, must...) {
		t.Errorf("%s: %s", path, p)
	}
}

// customerSizeBanned are the size words and numbers a team not on
// Enterprise never reads (plan.go): the size names, the word size, and CPU,
// memory or disk amounts.
var customerSizeBanned = regexp.MustCompile(`(?i)\b(small|medium|large|sizes?|cpus?|memory|disk)\b|\b\d+(\.\d+)?\s?(KB|MB|GB|TB|KiB|MiB|GiB|Ki|Mi|Gi)\b`)

// standardPageProblems is customerPageProblems for a page a team not on
// Enterprise sees, plus each size word or number it shows.
func standardPageProblems(body string, must ...string) []string {
	out := customerPageProblems(body, must...)
	text := visibleText(body)
	for _, m := range customerSizeBanned.FindAllStringIndex(text, -1) {
		from, to := max(0, m[0]-60), min(len(text), m[1]+60)
		out = append(out, fmt.Sprintf("shows a size: %q: ...%s...", text[m[0]:m[1]], strings.Join(strings.Fields(text[from:to]), " ")))
	}
	return out
}

// assertStandardPage fails the test for each problem standardPageProblems
// finds, naming the page.
func assertStandardPage(t *testing.T, path, body string, must ...string) {
	t.Helper()
	for _, p := range standardPageProblems(body, must...) {
		t.Errorf("%s: %s", path, p)
	}
}

// assertOrder checks that words appear in s in the order given.
func assertOrder(t *testing.T, s string, words ...string) {
	t.Helper()
	at := 0
	for _, w := range words {
		i := strings.Index(s[at:], w)
		if i < 0 {
			t.Errorf("%q is missing or out of order", w)
			return
		}
		at += i + len(w)
	}
}

// hex32 is a 32-character id made of one character.
func hex32(c string) string { return strings.Repeat(c, 32) }

func TestCSSHasV4Rules(t *testing.T) {
	b, _ := templateFS.ReadFile("templates/app.css")
	css := string(b)
	for _, rule := range []string{
		"height: 2.25rem",
		".btn-sm",
		"--st-run:", "--st-setup:", "--st-input:", "--st-input-tint:",
		".st-setup .dot::after",
		"@keyframes st-grow",
		".btn-arrow:hover::after",
		"translateY(-1px)",
		".fresh {", ".flash {", "@keyframes flash",
		"::selection", "scrollbar-color", "font-variant-numeric: tabular-nums",
		"@media (min-width: 1200px)",
		".v4cols {",
	} {
		if !strings.Contains(css, rule) {
			t.Errorf("app.css lacks %q", rule)
		}
	}
	// The old two-column rule stays as it was for the pages that use it, and
	// the lift is limited to page actions.
	if !strings.Contains(css, ".cols { display: grid; gap: 1.25rem; grid-template-columns: minmax(0, 2fr) minmax(0, 1fr); align-items: start; }") {
		t.Error(".cols changed: it must keep its old layout until its pages are rewritten")
	}
	if strings.Contains(css, "button:hover, button:focus-visible { transform") {
		t.Error("the lift applies to every button")
	}
	if !strings.Contains(css, ".btn:not(.btn-sm):not(.btn-ghost):not(.btn-danger-ghost):hover") {
		t.Error("the lift is not limited to page-action buttons")
	}
	// Reduced motion, over every such block: the ring is dashed and nothing
	// lifts or animates.
	rm := strings.Join(strings.Split(css, "@media (prefers-reduced-motion: reduce)")[1:], "\n")
	for _, want := range []string{"border-style: dashed", "transform: none", "animation: none"} {
		if !strings.Contains(rm, want) {
			t.Errorf("the reduced-motion blocks lack %q", want)
		}
	}
}

func TestCustomerPageProblems(t *testing.T) {
	for body, bad := range map[string]bool{
		"<p>Updated 3s ago</p>":             false,
		"<p>Updated 3s ago</p><p>Live</p>":  true,
		"<p>Updated</p><p>at 192.0.2.7</p>": true,
		"<p>Updated</p><p>It failed</p>":    true,
		"<p>Updated</p><p>your server</p>":  true,
		"<p>nothing</p>":                    true,
	} {
		if got := customerPageProblems(body, "Updated"); bad != (len(got) > 0) {
			t.Errorf("%q: problems %v", body, got)
		}
	}
}

func TestProfessionalWords(t *testing.T) {
	f := newAppTeam(t)
	f.g.apps = append(f.g.apps, gateway.App{ID: strings.Repeat("1", 32), Name: "status", Recipe: "uptime-kuma", RecipeVersion: "1.23", State: "running", Hosts: []string{"status.example.org"}})
	app := "/installs/" + f.devIn + "/apps/" + f.g.apps[0].ID
	stale := regexp.MustCompile(`\bAI keys?\b|Sign in to |\byour AI makes\b|made a key for an AI|key for your AI|What your AI did|(?i:people and your AI)|Your AI gets|Your AI address|Make the key|operator key|gateway`)
	for _, p := range []string{"/workspaces", "/connect", "/activity", "/installs/" + f.devIn, "/installs/" + f.devIn + "/calls", "/installs/" + f.devIn + "/keys", app} {
		body := f.dev.do("GET", p, nil).Body.String()
		if m := stale.FindString(visibleText(body)); m != "" {
			t.Errorf("%s still says %q", p, m)
		}
	}
	for _, st := range []string{"upstream_error", "handler_error", "failed", "tool_failed"} {
		if callWords(st) != "Not completed" {
			t.Errorf("callWords(%q) = %q", st, callWords(st))
		}
	}
	body := f.dev.do("GET", app, nil).Body.String()
	assertCustomerPage(t, app, body, "Open ")
}
