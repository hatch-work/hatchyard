package console

import (
	"bytes"
	"fmt"
	"html/template"
	"math"
	"strconv"
	"strings"
)

// The overview's two charts, drawn on the server as inline SVG: the
// console runs no scripts and its CSP allows no style attributes, so the
// geometry is worked out here and goes in SVG attributes, and the colours
// come from classes in app.css. Every chart has a text summary for screen
// readers, a hidden table of the same numbers and a tooltip on each mark;
// with nothing to draw it is one plain sentence and no SVG.

const (
	// chartGap is the space between two parts of a chart, in px.
	chartGap = 2.0
	// donutR is the radius of the app health ring, in a 120 by 120 box.
	donutR = 48.0
	// Both line and bar charts share one plot height: zero at plotBase,
	// the axis top at plotTop.
	plotTop  = 20.0
	plotBase = 120.0
	// The build chart's plot: bars stand on barBase and the axis top is
	// barPlot above it; day i's bar starts at barX0 + i*barStep.
	barBase  = plotBase
	barPlot  = plotBase - plotTop
	barX0    = 36.0
	barStep  = 28.0
	barWidth = 16.0
)

// donutSlice is one state in the app health ring. Class picks its colour
// and Icon its symbol, so the colour never stands alone.
type donutSlice struct {
	Label, Class, Icon string
	Count              int
}

// appHealth counts apps into the ring's parts, always in the same order,
// as the customer sees them (shownState): running, setting up, and needing
// their input, then stopped only when an app is: a member stopped it, so it
// is neither a problem nor work in progress. There is no failing part: a
// failure is ours to fix and shows as setting up. Apps being removed or
// removed are left out.
func appHealth(byState map[string]int) []donutSlice {
	byShown := map[string]int{}
	for state, n := range byState {
		if !appGone(state) {
			byShown[shownState(state)] += n
		}
	}
	return appHealthShown(byShown)
}

// appHealthShown is appHealth from counts by shown state (shownStateOf),
// so an app whose address is not answering counts as needing input.
func appHealthShown(byShown map[string]int) []donutSlice {
	out := []donutSlice{
		{Label: "Running", Class: "seg-run", Icon: "ok"},
		{Label: "Setting up", Class: "seg-setup", Icon: "wait"},
		{Label: "Needs your input", Class: "seg-input", Icon: "setup"},
	}
	stopped := donutSlice{Label: "Stopped", Class: "seg-off", Icon: "stopped"}
	for shown, n := range byShown {
		switch shown {
		case shownRemoved:
			continue
		case shownRunning:
			out[0].Count += n
		case shownNeedsInput:
			out[2].Count += n
		case shownStopped:
			stopped.Count += n
		default:
			out[1].Count += n
		}
	}
	if stopped.Count > 0 {
		out = append(out, stopped)
	}
	return out
}

// stoppedSlice is appHealth's Stopped part, with no apps when it has none.
func stoppedSlice(segs []donutSlice) donutSlice {
	if len(segs) > 3 {
		return segs[3]
	}
	return donutSlice{Label: "Stopped", Class: "seg-off", Icon: "stopped"}
}

// barDay is one day of the build chart: how many builds passed and how
// many were stopped by a check (a failed build or a blocking scan).
type barDay struct {
	Label          string
	Passed, Failed int
}

// num writes a coordinate with at most two decimals, never NaN.
func num(f float64) string {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		f = 0
	}
	f = math.Round(f*100) / 100
	if f == 0 {
		f = 0 // no "-0"
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// byteUnits are plainBytes' units, a thousand apart.
var byteUnits = []string{"B", "KB", "MB", "GB", "TB"}

// plainBytes is a number of bytes in plain units, a thousand apart: whole
// bytes, else one decimal under 10 ("1.2 MB", "56 GB"). Below 0 is 0 B.
// Every size the console shows goes through it (traffic, backups).
func plainBytes(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(max(n, 0), 10) + " B"
	}
	v, u := float64(n), 0
	for u < len(byteUnits)-1 && math.Round(v) >= 1000 {
		v /= 1000
		u++
	}
	if math.Round(v*10)/10 < 10 {
		return strconv.FormatFloat(v, 'f', 1, 64) + " " + byteUnits[u]
	}
	return strconv.FormatFloat(math.Round(v), 'f', 0, 64) + " " + byteUnits[u]
}

type donutArc struct {
	Class, Dash, Offset, Title string
}

type donutView struct {
	Label, Total, Unit string
	Arcs               []donutArc
	Slices             []donutSlice
}

// donut is the app health ring, its legend and its table, or a sentence
// when there are no apps.
func donut(segs []donutSlice) template.HTML { return drawDonut(segs, "donut") }

// donutRing is the ring alone, or the same sentence: for a page that lists
// the states beside it itself (the workspace Overview).
func donutRing(segs []donutSlice) template.HTML { return drawDonut(segs, "ring") }

// drawDonut draws the ring with the number of apps in its middle, through
// chart template name.
func drawDonut(segs []donutSlice, name string) template.HTML {
	total, drawn := 0, 0
	for _, s := range segs {
		if s.Count > 0 {
			total += s.Count
			drawn++
		}
	}
	if total == 0 {
		return execChart("donut-empty", nil)
	}
	circ := 2 * math.Pi * donutR
	v := donutView{Slices: segs}
	var words []string
	start := 0.0
	for _, s := range segs {
		words = append(words, strconv.Itoa(s.Count)+" "+strings.ToLower(s.Label))
		if s.Count == 0 {
			continue
		}
		length := circ * float64(s.Count) / float64(total)
		a := donutArc{Class: s.Class, Title: s.Label + ": " + plural(s.Count, "app", "apps")}
		if drawn == 1 {
			a.Dash, a.Offset = num(circ)+" 0", "0"
		} else {
			// Each part gives up half the gap at either end, keeping at
			// least a sliver so a single app still shows.
			seen := math.Max(length-chartGap, 0.5)
			a.Dash = num(seen) + " " + num(circ-seen)
			a.Offset = num(-(start + chartGap/2))
		}
		v.Arcs = append(v.Arcs, a)
		start += length
	}
	v.Total, v.Unit = strconv.Itoa(total), "apps"
	if total == 1 {
		v.Unit = "app"
	}
	v.Label = "App health: " + strings.Join(words, ", ") + ", of " + plural(total, "app", "apps") + "."
	return execChart(name, v)
}

type barRect struct {
	Class, X, Y, Height, Title string
}

type barsView struct {
	Label        string
	Rects        []barRect
	Axis         yAxis
	Days         []barDay
	First, Mid   string
	FirstX, MidX string
	LastX, Last  string
}

// stackedBars is the build chart: one bar a day, passed below and stopped
// by a check on top, or a sentence when nothing was built.
func stackedBars(days []barDay) template.HTML {
	most, passed, failed, busiest := 0, 0, 0, ""
	for _, d := range days {
		if t := d.Passed + d.Failed; t > most {
			most, busiest = t, d.Label
		}
		passed += d.Passed
		failed += d.Failed
	}
	if most == 0 {
		return execChart("bars-empty", nil)
	}
	v := barsView{Days: days}
	v.Label = fmt.Sprintf("Builds over the last %d days: %d passed, %d stopped by a check. The busiest day, %s, had %s.",
		len(days), passed, failed, busiest, plural(most, "build", "builds"))
	top, step := niceTop(most)
	v.Axis = axisOf("Builds per day", 420, top, step)
	for i, d := range days {
		total := d.Passed + d.Failed
		if total == 0 {
			continue
		}
		x := num(barX0 + float64(i)*barStep)
		title := d.Label + ": " + strconv.Itoa(d.Passed) + " passed"
		if d.Failed > 0 {
			title += ", " + strconv.Itoa(d.Failed) + " stopped by a check"
		}
		full := barPlot * float64(total) / float64(top)
		hp, hf := full, 0.0
		switch {
		case d.Passed == 0:
			hp, hf = 0, full
		case d.Failed > 0:
			// Both parts share the bar's height, less the gap between them.
			avail := math.Max(full-chartGap, 2)
			hf = math.Max(avail*float64(d.Failed)/float64(total), 1)
			hp = math.Max(avail-hf, 1)
			hf = avail - hp
		}
		y := barBase
		if hp > 0 {
			hp = math.Max(hp, 1)
			y -= hp
			v.Rects = append(v.Rects, barRect{Class: "seg-pass", X: x, Y: num(y), Height: num(hp), Title: title})
			y -= chartGap
		}
		if hf > 0 {
			hf = math.Max(hf, 1)
			y -= hf
			v.Rects = append(v.Rects, barRect{Class: "seg-stop", X: x, Y: num(y), Height: num(hf), Title: title})
		}
	}
	mid := len(days) / 2
	v.First, v.FirstX = days[0].Label, num(barX0+barWidth/2)
	if len(days) > 2 {
		v.Mid, v.MidX = days[mid].Label, num(barX0+float64(mid)*barStep+barWidth/2)
	}
	v.Last, v.LastX = days[len(days)-1].Label, num(barX0+float64(len(days)-1)*barStep+barWidth/2)
	return execChart("bars", v)
}

// The MCP tool calls line: the same plot as the build chart (plotTop,
// plotBase), its first day at lineX0 and its last lineRight from the edge.
// lineWide is its width alone, lineNarrow beside the build chart.
const (
	lineX0     = 36.0
	lineRight  = 16.0
	lineWide   = 720.0
	lineNarrow = 420.0
)

// niceTop is the top of a calls axis that holds most, at least 4, and its
// step: 1, 2 or 5 times a power of ten, at most five steps.
func niceTop(most int) (top, step int) {
	most = max(most, 4)
	for mag := 1; ; mag *= 10 {
		for _, f := range []int{1, 2, 5} {
			step = f * mag
			if n := (most + step - 1) / step; n <= 5 {
				return n * step, step
			}
		}
	}
}

// yAxis is a chart's y axis: its title, and a line and label at each
// tick, the zero one the base; the lines run to X2.
type yAxis struct {
	Title, X2 string
	Ticks     []lineTick
}

type lineTick struct {
	Y, Label string
	Base     bool
}

// axisOf is the y axis of a chart w wide, from 0 to top in steps of step.
func axisOf(title string, w float64, top, step int) yAxis {
	a := yAxis{Title: title, X2: num(w - 8)}
	for t := 0; t <= top; t += step {
		a.Ticks = append(a.Ticks, lineTick{Y: num(plotBase - (plotBase-plotTop)*float64(t)/float64(top)), Label: strconv.Itoa(t), Base: t == 0})
	}
	return a
}

type lineLabel struct{ X, Label string }

type lineHit struct{ X, Width, Title string }

type lineView struct {
	W, Label string
	Axis     yAxis
	XLabels  []lineLabel
	Hits     []lineHit
	Days     []lineDay
	// Empty is the sentence drawn instead of a line, at MidX.
	Empty, MidX  string
	Points, Area string
	// The peak's dot and number, and today's dot (when it is not the
	// peak).
	PeakX, PeakY, AnnX, AnnY, AnnAnchor, Peak string
	TodayX, TodayY                            string
}

// callsLine is the MCP tool calls chart at its full width.
func callsLine(u mcpUsage) template.HTML { return drawCallsLine(u, lineWide) }

// drawCallsLine draws u.Days as a line on real axes, w wide: "Calls per
// day" from 0 to a round top, every other day named up to "Today", the
// busiest day marked with its number. With no calls it is the axes and
// one sentence. A hidden table holds the same numbers.
func drawCallsLine(u mcpUsage, w float64) template.HTML {
	n := len(u.Days)
	if n == 0 {
		return ""
	}
	most, total, peak := 0, 0, -1
	for i, d := range u.Days {
		total += d.Calls
		if d.Calls > 0 && d.Calls >= most {
			most, peak = d.Calls, i
		}
	}
	top, step := niceTop(most)
	v := lineView{W: num(w), Days: u.Days, Axis: axisOf("Calls per day", w, top, step)}
	dx := 0.0
	if n > 1 {
		dx = (w - lineX0 - lineRight) / float64(n-1)
	}
	px := func(i int) float64 { return lineX0 + float64(i)*dx }
	py := func(c int) float64 { return plotBase - (plotBase-plotTop)*float64(c)/float64(top) }
	for i := n - 1; i >= 0; i -= 2 {
		v.XLabels = append([]lineLabel{{X: num(px(i)), Label: u.Days[i].Label}}, v.XLabels...)
	}
	hw := math.Max(dx, 12)
	for i, d := range u.Days {
		v.Hits = append(v.Hits, lineHit{X: num(px(i) - hw/2), Width: num(hw), Title: d.Label + ": " + plural(d.Calls, "MCP tool call", "MCP tool calls")})
	}
	days := plural(n, "day", "days")
	if n == 1 {
		days = "day"
	}
	if total == 0 {
		v.Empty, v.MidX = "No MCP tool calls in the last "+days+".", num((lineX0+w-lineRight)/2)
		v.Label = "MCP tool calls per day, last " + days + ": none."
		return execChart("calls-line", v)
	}
	pts := make([]string, n)
	for i, d := range u.Days {
		pts[i] = num(px(i)) + "," + num(py(d.Calls))
	}
	v.Points = strings.Join(pts, " ")
	v.Area = "M" + num(px(0)) + "," + num(plotBase) + " L" + strings.Join(pts, " L") + " L" + num(px(n-1)) + "," + num(plotBase) + " Z"
	v.PeakX, v.PeakY, v.Peak = num(px(peak)), num(py(most)), strconv.Itoa(most)
	v.AnnX, v.AnnY, v.AnnAnchor = v.PeakX, num(py(most)-8), "middle"
	if py(most)-8 < plotTop-4 {
		// No room above the top line: the number goes beside the dot.
		v.AnnY = num(py(most) + 4)
		if peak == n-1 {
			v.AnnX, v.AnnAnchor = num(px(peak)-7), "end"
		} else {
			v.AnnX, v.AnnAnchor = num(px(peak)+7), "start"
		}
	}
	if peak != n-1 {
		v.TodayX, v.TodayY = num(px(n-1)), num(py(u.Days[n-1].Calls))
	}
	peakDay := u.Days[peak].Label
	if peakDay == "Today" {
		peakDay = "today"
	} else {
		peakDay = "on " + peakDay
	}
	v.Label = fmt.Sprintf("MCP tool calls per day, last %s: %d in all, peak %d %s, %d today.", days, total, most, peakDay, u.Days[n-1].Calls)
	return execChart("calls-line", v)
}

// seriesPoint is one step of a traffic chart: its time ("15:04", UTC)
// and value.
type seriesPoint struct {
	Label string
	V     float64
}

// seriesSpec names a traffic chart: its axis title, its hidden table's
// caption and value column, the start of its summary ("Requests per
// minute over the last hour") and the unit after each value.
type seriesSpec struct {
	Axis, Caption, Col, Says, Unit string
}

type seriesRow struct{ Label, Value string }

type seriesView struct {
	W, Label, Caption, Col string
	Axis                   yAxis
	XLabels                []lineLabel
	Hits                   []lineHit
	Points, Area           string
	// The peak's dot and number, and the newest point's dot (when it is
	// not the peak).
	PeakX, PeakY, AnnX, AnnY, AnnAnchor, Peak string
	NowX, NowY                                string
	Rows                                      []seriesRow
}

// drawSeries draws one measure of an app's traffic as a line on real axes,
// w wide, like drawCallsLine: from 0 to a round top, about five times
// named, the peak marked with its number, and a hidden table of the same
// numbers. The caller draws a sentence instead when there is nothing.
func drawSeries(spec seriesSpec, pts []seriesPoint, w float64) template.HTML {
	n := len(pts)
	if n == 0 {
		return ""
	}
	most, peak := 0.0, 0
	for i, p := range pts {
		if p.V >= most {
			most, peak = p.V, i
		}
	}
	top, step := niceTop(int(math.Ceil(most)))
	v := seriesView{W: num(w), Caption: spec.Caption, Col: spec.Col, Axis: axisOf(spec.Axis, w, top, step)}
	dx := 0.0
	if n > 1 {
		dx = (w - lineX0 - lineRight) / float64(n-1)
	}
	px := func(i int) float64 { return lineX0 + float64(i)*dx }
	py := func(f float64) float64 { return plotBase - (plotBase-plotTop)*f/float64(top) }
	every := max(1, (n-1)/4)
	for i := n - 1; i >= 0; i -= every {
		v.XLabels = append([]lineLabel{{X: num(px(i)), Label: pts[i].Label}}, v.XLabels...)
	}
	hw := math.Max(dx, 4)
	pl := make([]string, n)
	for i, p := range pts {
		pl[i] = num(px(i)) + "," + num(py(p.V))
		v.Hits = append(v.Hits, lineHit{X: num(px(i) - hw/2), Width: num(hw), Title: p.Label + " UTC: " + rateWord(p.V) + spec.Unit})
		v.Rows = append(v.Rows, seriesRow{Label: p.Label, Value: rateWord(p.V)})
	}
	v.Points = strings.Join(pl, " ")
	v.Area = "M" + num(px(0)) + "," + num(plotBase) + " L" + strings.Join(pl, " L") + " L" + num(px(n-1)) + "," + num(plotBase) + " Z"
	v.PeakX, v.PeakY, v.Peak = num(px(peak)), num(py(most)), rateWord(most)
	v.AnnX, v.AnnY, v.AnnAnchor = v.PeakX, num(py(most)-8), "middle"
	if py(most)-8 < plotTop-4 {
		v.AnnY = num(py(most) + 4)
		if peak == n-1 {
			v.AnnX, v.AnnAnchor = num(px(peak)-7), "end"
		} else {
			v.AnnX, v.AnnAnchor = num(px(peak)+7), "start"
		}
	}
	if peak != n-1 {
		v.NowX, v.NowY = num(px(n-1)), num(py(pts[n-1].V))
	}
	v.Label = spec.Says + ": now " + rateWord(pts[n-1].V) + spec.Unit + ", peak " + rateWord(most) + spec.Unit + "."
	return execChart("series-line", v)
}

func execChart(name string, v any) template.HTML {
	var buf bytes.Buffer
	if err := chartTmpl.ExecuteTemplate(&buf, name, v); err != nil {
		panic(err) // the templates below are fixed; this is a bug
	}
	return template.HTML(buf.String())
}

var chartTmpl = template.Must(template.New("charts").Parse(`
{{define "donut-empty"}}<p class="chart-empty">No apps yet. <a href="/marketplace">Install one from the marketplace</a>.</p>{{end}}
{{define "ring"}}<svg class="donut" viewBox="0 0 120 120" width="150" height="150" role="img" aria-label="{{.Label}}" focusable="false" xmlns="http://www.w3.org/2000/svg">
<circle class="donut-bg" cx="60" cy="60" r="48"/>
<g transform="rotate(-90 60 60)">{{range .Arcs}}
<circle class="donut-arc {{.Class}}" cx="60" cy="60" r="48" stroke-dasharray="{{.Dash}}" stroke-dashoffset="{{.Offset}}"><title>{{.Title}}</title></circle>{{end}}
</g>
<text class="donut-value" x="60" y="64" text-anchor="middle">{{.Total}}</text>
<text class="donut-note" x="60" y="82" text-anchor="middle">{{.Unit}}</text>
</svg>{{end}}
{{define "donut"}}<div class="donut-wrap">
{{template "ring" .}}
<ul class="chart-legend" aria-hidden="true">{{range .Slices}}
<li><span class="chart-key {{.Class}}"></span><svg class="icon {{.Class}}" aria-hidden="true" focusable="false"><use href="#i-{{.Icon}}"/></svg><span>{{.Label}}</span><b>{{.Count}}</b></li>{{end}}
</ul>
<table class="sr-only"><caption>Apps by state</caption><tr><th>State</th><th>Apps</th></tr>{{range .Slices}}<tr><td>{{.Label}}</td><td>{{.Count}}</td></tr>{{end}}</table>
</div>{{end}}
{{define "y-axis"}}<text class="chart-tick" x="0" y="9">{{.Title}}</text>
{{range .Ticks}}<line class="{{if .Base}}chart-base{{else}}chart-grid{{end}}" x1="28" x2="{{$.X2}}" y1="{{.Y}}" y2="{{.Y}}"/><text class="chart-tick" x="22" y="{{.Y}}" dy="3" text-anchor="end">{{.Label}}</text>
{{end}}{{end}}
{{define "bars-empty"}}<p class="chart-empty">No builds in the last 14 days. A push to a repository builds and scans it.</p>{{end}}
{{define "bars"}}<svg class="bars" viewBox="0 0 420 145" width="420" height="145" role="img" aria-label="{{.Label}}" focusable="false" xmlns="http://www.w3.org/2000/svg">
{{template "y-axis" .Axis}}
<g>{{range .Rects}}
<rect class="bar {{.Class}}" x="{{.X}}" y="{{.Y}}" width="16" height="{{.Height}}" rx="3"><title>{{.Title}}</title></rect>{{end}}
</g>
<text class="chart-tick" x="{{.FirstX}}" y="138" text-anchor="middle">{{.First}}</text>{{if .Mid}}<text class="chart-tick" x="{{.MidX}}" y="138" text-anchor="middle">{{.Mid}}</text>{{end}}<text class="chart-tick" x="{{.LastX}}" y="138" text-anchor="middle">{{.Last}}</text>
</svg>
<table class="sr-only"><caption>Builds per day</caption><tr><th>Day</th><th>Passed</th><th>Stopped by a check</th></tr>{{range .Days}}<tr><td>{{.Label}}</td><td>{{.Passed}}</td><td>{{.Failed}}</td></tr>{{end}}</table>{{end}}
{{define "calls-line"}}<svg class="chart calls-line" viewBox="0 0 {{.W}} 145" width="{{.W}}" height="145" role="img" aria-label="{{.Label}}" focusable="false" xmlns="http://www.w3.org/2000/svg">
{{template "y-axis" .Axis}}{{range .XLabels}}<text class="chart-tick chart-x" x="{{.X}}" y="138" text-anchor="middle">{{.Label}}</text>{{end}}
{{if .Empty}}<text class="chart-note" x="{{.MidX}}" y="74" text-anchor="middle">{{.Empty}}</text>{{else}}<path class="chart-area" d="{{.Area}}"/>
<polyline class="chart-line" points="{{.Points}}"/>
<circle class="chart-pt" cx="{{.PeakX}}" cy="{{.PeakY}}" r="3"/><text class="chart-ann" x="{{.AnnX}}" y="{{.AnnY}}" text-anchor="{{.AnnAnchor}}">{{.Peak}}</text>{{if .TodayX}}<circle class="chart-pt" cx="{{.TodayX}}" cy="{{.TodayY}}" r="3"/>{{end}}{{end}}
<g>{{range .Hits}}<rect class="chart-hit" x="{{.X}}" y="20" width="{{.Width}}" height="100"><title>{{.Title}}</title></rect>{{end}}</g>
</svg>
<table class="sr-only"><caption>MCP tool calls per day</caption><tr><th>Day</th><th>MCP tool calls</th></tr>{{range .Days}}<tr><td>{{.Label}}</td><td>{{.Calls}}</td></tr>{{end}}</table>{{end}}
{{define "series-line"}}<svg class="chart series-line" viewBox="0 0 {{.W}} 145" width="{{.W}}" height="145" role="img" aria-label="{{.Label}}" focusable="false" xmlns="http://www.w3.org/2000/svg">
{{template "y-axis" .Axis}}{{range .XLabels}}<text class="chart-tick chart-x" x="{{.X}}" y="138" text-anchor="middle">{{.Label}}</text>{{end}}
<path class="chart-area" d="{{.Area}}"/>
<polyline class="chart-line" points="{{.Points}}"/>
<circle class="chart-pt" cx="{{.PeakX}}" cy="{{.PeakY}}" r="3"/><text class="chart-ann" x="{{.AnnX}}" y="{{.AnnY}}" text-anchor="{{.AnnAnchor}}">{{.Peak}}</text>{{if .NowX}}<circle class="chart-pt" cx="{{.NowX}}" cy="{{.NowY}}" r="3"/>{{end}}
<g>{{range .Hits}}<rect class="chart-hit" x="{{.X}}" y="20" width="{{.Width}}" height="100"><title>{{.Title}}</title></rect>{{end}}</g>
</svg>
<table class="sr-only"><caption>{{.Caption}}</caption><tr><th>Time</th><th>{{.Col}}</th></tr>{{range .Rows}}<tr><td>{{.Label}}</td><td>{{.Value}}</td></tr>{{end}}</table>{{end}}
`))
