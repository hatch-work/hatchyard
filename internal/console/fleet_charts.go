package console

// One server's charts: CPU, memory, the root and data disks and the
// network, over the last 24 hours (raw readings averaged into 15-minute
// steps) and the last 7 days (hourly rows averaged into 2-hour steps).
// They are drawn like the app traffic charts (drawSeries): inline SVG,
// no script, a hidden table of the same numbers. A measure with no
// readings in the window is one sentence and no SVG.

import (
	"html/template"
	"time"
)

// fleetMeasure reads one measure out of a row: its sum and how many
// readings it is over (0: none).
type fleetMeasure struct {
	title, axis, unit string
	of                func(m metricRow) (sum float64, n float64)
}

var fleetMeasures = []fleetMeasure{
	{"CPU", "% busy", "%", func(m metricRow) (float64, float64) { return m.CPU, float64(m.CPUN) }},
	{"Memory", "% used", "%", func(m metricRow) (float64, float64) { return m.Mem, float64(m.N) }},
	{"Root disk", "% full", "%", func(m metricRow) (float64, float64) { return m.Root, float64(m.N) }},
	{"Data disk", "% full", "%", func(m metricRow) (float64, float64) { return m.Data, float64(m.DataN) }},
	{"Network in", "KB/s", " KB/s", func(m metricRow) (float64, float64) { return float64(m.Rx) / 1024, float64(m.Secs) }},
	{"Network out", "KB/s", " KB/s", func(m metricRow) (float64, float64) { return float64(m.Tx) / 1024, float64(m.Secs) }},
}

// fleetPoints averages rows into steps of step from from, leaving out the
// steps with no readings. label names a step.
func fleetPoints(rows []metricRow, from time.Time, step time.Duration, of func(metricRow) (float64, float64), label string) []seriesPoint {
	type acc struct{ sum, n float64 }
	var order []int64
	steps := map[int64]*acc{}
	for _, m := range rows {
		sum, n := of(m)
		if n <= 0 {
			continue
		}
		k := int64(m.At.Sub(from) / step)
		a := steps[k]
		if a == nil {
			a = &acc{}
			steps[k] = a
			order = append(order, k)
		}
		a.sum += sum
		a.n += n
	}
	out := make([]seriesPoint, 0, len(order))
	for _, k := range order {
		a := steps[k]
		out = append(out, seriesPoint{Label: from.Add(time.Duration(k) * step).UTC().Format(label), V: a.sum / a.n})
	}
	return out
}

// fleetCharts fills v's charts for the server with gateway install id
// installID.
func (s *Server) fleetCharts(v *fleetServerView, installID string, now time.Time) error {
	dayFrom := now.Add(-24 * time.Hour).Truncate(15 * time.Minute)
	weekFrom := now.Add(-7 * 24 * time.Hour).Truncate(2 * time.Hour)
	day, err := s.store.metricSeries(installID, metricsRaw, dayFrom)
	if err != nil {
		return err
	}
	week, err := s.store.metricSeries(installID, metricsHour, weekFrom)
	if err != nil {
		return err
	}
	for _, f := range fleetMeasures {
		c := fleetChart{Title: f.title}
		c.Day = fleetChartOf(f, "the last 24 hours", fleetPoints(day, dayFrom, 15*time.Minute, f.of, "15:04"))
		c.Week = fleetChartOf(f, "the last 7 days", fleetPoints(week, weekFrom, 2*time.Hour, f.of, "Mon 15:04"))
		v.Charts = append(v.Charts, c)
	}
	return nil
}

func fleetChartOf(f fleetMeasure, window string, pts []seriesPoint) template.HTML {
	if len(pts) == 0 {
		return template.HTML(`<p class="chart-empty">No readings in ` + template.HTMLEscapeString(window) + `.</p>`)
	}
	return drawSeries(seriesSpec{Axis: f.axis, Caption: f.title + " over " + window, Col: f.axis, Says: f.title + " over " + window, Unit: f.unit}, pts, lineWide)
}
