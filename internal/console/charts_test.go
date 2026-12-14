package console

import (
	"math"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func numsOf(t *testing.T, s string) []float64 {
	t.Helper()
	var out []float64
	for _, f := range strings.Fields(s) {
		v, err := strconv.ParseFloat(f, 64)
		if err != nil {
			t.Fatalf("not a number %q in %q", f, s)
		}
		out = append(out, v)
	}
	return out
}

func noBadNumbers(t *testing.T, html string) {
	t.Helper()
	for _, bad := range []string{"NaN", "Inf", "%!"} {
		if strings.Contains(html, bad) {
			t.Errorf("the chart holds %q: %s", bad, html)
		}
	}
}

var arcRe = regexp.MustCompile(`<circle class="donut-arc (seg-[a-z]+)"[^>]*stroke-dasharray="([^"]+)" stroke-dashoffset="([^"]+)"[^>]*>\s*<title>([^<]+)</title>`)

// The donut draws each state's share of the circle, less a 2px gap, one
// after the other in the three state colours; the centre says how many
// apps; a legend and a
// hidden table give the same counts in words.
func TestDonutAppHealth(t *testing.T) {
	segs := appHealthShown(shownCounts(map[string]int{"running": 9, "installing": 2, "needs-setup": 1, "failed": 1}))
	html := string(donut(segs))
	noBadNumbers(t, html)
	arcs := arcRe.FindAllStringSubmatch(html, -1)
	// A failed app is ours to fix: it counts as setting up, and the ring
	// has no failing part.
	if len(arcs) != 3 {
		t.Fatalf("%d arcs, want 3: %s", len(arcs), html)
	}
	circ := 2 * math.Pi * donutR
	counts := []float64{9, 3, 1}
	classes := []string{"seg-run", "seg-setup", "seg-input"}
	start := 0.0
	for i, a := range arcs {
		if a[1] != classes[i] {
			t.Errorf("arc %d is %s, want %s", i, a[1], classes[i])
		}
		dash := numsOf(t, a[2])
		want := circ*counts[i]/13 - chartGap
		if len(dash) != 2 || math.Abs(dash[0]-want) > 0.01 || math.Abs(dash[0]+dash[1]-circ) > 0.02 {
			t.Errorf("arc %d dash %v, want %.2f of %.2f", i, dash, want, circ)
		}
		off := numsOf(t, a[3])[0]
		if math.Abs(-off-(start+chartGap/2)) > 0.01 {
			t.Errorf("arc %d starts at %v, want %.2f", i, -off, start+chartGap/2)
		}
		start += circ * counts[i] / 13
	}
	for _, want := range []string{
		`role="img"`,
		`aria-label="App health: 9 running, 3 setting up, 1 needs your input, of 13 apps."`,
		`>13</text>`, ">apps</text>",
		"<title>Running: 9 apps</title>", "<title>Needs your input: 1 app</title>",
		`<table class="sr-only">`, "<td>Running</td><td>9</td>", "<td>Setting up</td><td>3</td>",
		`<use href="#i-ok"/>`, `<use href="#i-wait"/>`, `<use href="#i-setup"/>`,
		"Running</span><b>9</b>", "Setting up</span><b>3</b>",
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the donut lacks %q", want)
		}
	}
	for _, bad := range []string{"Failing", "failing", `<use href="#i-fail"/>`, "seg-bad", "healthy"} {
		if strings.Contains(html, bad) {
			t.Errorf("the donut shows %q", bad)
		}
	}
	if strings.Contains(html, "style=") || strings.Contains(html, "<script") {
		t.Error("the donut uses a style attribute or a script")
	}
}

// One state only: a whole ring, no gap to cut.
func TestDonutOneState(t *testing.T) {
	html := string(donut(appHealthShown(map[string]int{shownRunning: 3})))
	noBadNumbers(t, html)
	arcs := arcRe.FindAllStringSubmatch(html, -1)
	circ := 2 * math.Pi * donutR
	if len(arcs) != 1 || math.Abs(numsOf(t, arcs[0][2])[0]-circ) > 0.01 || !strings.Contains(html, ">3</text>") {
		t.Fatalf("one state: %s", html)
	}
}

// The ring alone, for a page that lists the states itself: no legend and
// no table; one app reads in the singular.
func TestDonutRing(t *testing.T) {
	html := string(donutRing(appHealthShown(map[string]int{shownNeedsInput: 1})))
	for _, want := range []string{`<svg class="donut"`, `aria-label="App health: 0 running, 0 setting up, 1 needs your input, of 1 app."`, ">1</text>", ">app</text>", "seg-input"} {
		if !strings.Contains(html, want) {
			t.Errorf("the ring lacks %q: %s", want, html)
		}
	}
	if strings.Contains(html, "chart-legend") || strings.Contains(html, "<table") {
		t.Errorf("the ring draws its own legend: %s", html)
	}
	if html := string(donutRing(appHealthShown(nil))); !strings.Contains(html, "No apps yet.") {
		t.Errorf("no apps: %s", html)
	}
}

// No apps: a sentence, no drawing, and nothing divided by zero.
func TestDonutNoApps(t *testing.T) {
	for _, in := range []map[string]int{nil, {"running": 0}, {"removed": 0}} {
		html := string(donut(appHealthShown(shownCounts(in))))
		if strings.Contains(html, "<svg") || !strings.Contains(html, "No apps yet.") {
			t.Fatalf("no apps: %s", html)
		}
		noBadNumbers(t, html)
	}
}

var barRe = regexp.MustCompile(`<rect class="bar (seg-[a-z]+)" x="([^"]+)" y="([^"]+)" width="([^"]+)" height="([^"]+)" rx="[^"]+">\s*<title>([^<]+)</title>`)

func fourteen(f func(i int) (int, int)) []barDay {
	days := make([]barDay, 14)
	for i := range days {
		days[i].Label = "Nov " + strconv.Itoa(22+i)
		days[i].Passed, days[i].Failed = f(i)
	}
	days[13].Label = "Today"
	return days
}

// Fourteen days, oldest on the left; a quiet day has no bar; the busiest
// day fills the plot; every bar carries its figures.
func TestStackedBars(t *testing.T) {
	days := fourteen(func(i int) (int, int) {
		switch i {
		case 2:
			return 4, 1
		case 6:
			return 0, 0
		case 8:
			return 7, 3 // the busiest: 10
		}
		return i%5 + 1, 0
	})
	html := string(stackedBars(days))
	noBadNumbers(t, html)
	bars := barRe.FindAllStringSubmatch(html, -1)
	// 13 days with builds, two of them with a failed part too.
	if len(bars) != 15 {
		t.Fatalf("%d bars, want 15: %s", len(bars), html)
	}
	if n := strings.Count(html, "<rect "); n != len(bars) {
		t.Errorf("%d rects but %d with a title", n, len(bars))
	}
	lastX := -1.0
	top := barBase
	for _, b := range bars {
		x := numsOf(t, b[2])[0]
		if x < lastX {
			t.Errorf("bars out of order at x=%v", x)
		}
		lastX = x
		y := numsOf(t, b[3])[0]
		h := numsOf(t, b[5])[0]
		if h <= 0 || y+h > barBase+0.001 {
			t.Errorf("bar at x=%v: y %v height %v", x, y, h)
		}
		top = math.Min(top, y)
	}
	if math.Abs(top-(barBase-barPlot)) > 0.01 {
		t.Errorf("the busiest day reaches %v, want %v", top, barBase-barPlot)
	}
	// Day 6 had nothing: no bar at its place.
	x6 := strconv.FormatFloat(barX0+6*barStep, 'f', -1, 64)
	if strings.Contains(html, `x="`+x6+`"`) {
		t.Error("a day with no builds has a bar")
	}
	// The busiest day's two parts stand 2px apart.
	var p8, f8 []string
	for _, b := range bars {
		if strings.HasPrefix(b[6], "Nov 30:") {
			if b[1] == "seg-pass" {
				p8 = b
			} else {
				f8 = b
			}
		}
	}
	if p8 == nil || f8 == nil {
		t.Fatalf("Nov 30's bars: %v %v", p8, f8)
	}
	fy, fh := numsOf(t, f8[3])[0], numsOf(t, f8[5])[0]
	if py := numsOf(t, p8[3])[0]; math.Abs(py-(fy+fh)-chartGap) > 0.01 {
		t.Errorf("the gap between parts is %v", py-(fy+fh))
	}
	for _, want := range []string{
		`role="img"`, `aria-label="Builds over the last 14 days: `, `<table class="sr-only">`,
		"<title>Nov 30: 7 passed, 3 stopped by a check</title>", "<title>Today: 4 passed</title>",
		"<td>Nov 28</td><td>0</td><td>0</td>", `class="chart-grid"`, `class="chart-base"`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("the bars lack %q", want)
		}
	}
	if strings.Contains(html, "style=") || strings.Contains(html, "<script") {
		t.Error("the bars use a style attribute or a script")
	}
	// The hidden table lists the days oldest first.
	if strings.Index(html, "<td>Nov 22</td>") > strings.Index(html, "<td>Today</td>") {
		t.Error("the table is not oldest first")
	}
}

// No builds in fourteen days, or no days at all: a sentence, no drawing.
func TestStackedBarsNoBuilds(t *testing.T) {
	for _, days := range [][]barDay{nil, fourteen(func(int) (int, int) { return 0, 0 })} {
		html := string(stackedBars(days))
		if strings.Contains(html, "<svg") || !strings.Contains(html, "No builds in the last 14 days.") {
			t.Fatalf("no builds: %s", html)
		}
		noBadNumbers(t, html)
	}
}

// A day with many builds still gives every part some height, and nothing
// pokes out of the plot.
func TestStackedBarsLopsided(t *testing.T) {
	html := string(stackedBars(fourteen(func(i int) (int, int) {
		if i == 0 {
			return 5000, 1
		}
		return 0, 0
	})))
	noBadNumbers(t, html)
	for _, b := range barRe.FindAllStringSubmatch(html, -1) {
		y, h := numsOf(t, b[3])[0], numsOf(t, b[5])[0]
		if h <= 0 || y < barBase-barPlot-0.001 {
			t.Errorf("bar %s: y %v height %v", b[1], y, h)
		}
	}
}

// The bar chart shares the calls chart's y axis: 0 and even ticks up to a
// round top (at least 4), each at its own height, the same markup.
func TestStackedBarsEvenTicks(t *testing.T) {
	for most, want := range map[int]string{1: "0,1,2,3,4", 9: "0,2,4,6,8,10", 10: "0,2,4,6,8,10", 31: "0,10,20,30,40"} {
		html := string(stackedBars(fourteen(func(i int) (int, int) {
			if i == 3 {
				return most, 0
			}
			return 0, 0
		})))
		var got []string
		for _, m := range tickRe.FindAllStringSubmatch(html, -1) {
			got = append(got, m[1])
		}
		if strings.Join(got, ",") != want {
			t.Errorf("busiest %d: ticks %v, want %s", most, got, want)
		}
		if !strings.Contains(html, "Builds per day") || strings.Count(html, `class="chart-base"`) != 1 {
			t.Errorf("busiest %d: the axis: %s", most, html)
		}
	}
	// The calls chart draws the same axis markup for the same top.
	bars := string(stackedBars(fourteen(func(i int) (int, int) { return 31 * min(i, 1), 0 })))
	line := string(drawCallsLine(mcpUsage{Days: daysWith(map[int]int{1: 31})}, 420))
	axis := func(s string) string { return strings.Join(gridRe.FindAllString(s, -1), "") }
	if axis(bars) == "" || axis(bars) != axis(line) {
		t.Errorf("the two charts' axes differ: %s / %s", axis(bars), axis(line))
	}
}

var (
	tickRe = regexp.MustCompile(`<text class="chart-tick" x="22" y="[^"]+" dy="3" text-anchor="end">([^<]+)</text>`)
	gridRe = regexp.MustCompile(`<line class="chart-(?:grid|base)"[^>]*/><text class="chart-tick" x="22"[^>]*>[^<]+</text>`)
)

// Apps on their way out, removing or removed, are not part of the ring.
func TestDonutLeavesOutRemovingApps(t *testing.T) {
	segs := appHealthShown(shownCounts(map[string]int{"running": 2, "removing": 3, "removed": 4}))
	total := 0
	for _, s := range segs {
		total += s.Count
	}
	if total != 2 || segs[0].Count != 2 || segs[1].Count != 0 {
		t.Errorf("appHealthShown = %+v, want only the 2 running apps", segs)
	}
	if segs := appHealthShown(map[string]int{shownRunning: 2, shownRemoved: 4}); segs[0].Count != 2 || len(segs) != 3 {
		t.Errorf("a removed count is drawn: %+v", segs)
	}
}

// shownCounts counts gateway states as the pages do before the ring: the
// apps gone are left out (shownApps), the rest by shownState.
func shownCounts(byState map[string]int) map[string]int {
	out := map[string]int{}
	for state, n := range byState {
		if !appGone(state) {
			out[shownState(state)] += n
		}
	}
	return out
}
