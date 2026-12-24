package report

import (
	"embed"
	"fmt"
	"html/template"
	"math"
	"strings"
	"time"

	"github.com/your-moon/silo/internal/alerts"
	"github.com/your-moon/silo/internal/forecast"
	"github.com/your-moon/silo/internal/insight"
	"github.com/your-moon/silo/internal/units"
)

// The report of one host is a Go template with its stylesheet inlined. It carries no script and loads nothing: saved
// to a file, or opened on a host with no internet, it looks the same. The pool's pages are the app in web/, which
// shares the stylesheet and gets the same views as JSON.
//
//go:embed ui
var uiFS embed.FS

var ui = parseUI()

func parseUI() *template.Template {
	css, err := uiFS.ReadFile("ui/style.css")
	if err != nil {
		panic(err)
	}
	t := template.New("ui").Funcs(template.FuncMap{"pct": func(f float64) string { return fmt.Sprintf("%.2f", f) }})
	template.Must(t.New("style.css").Parse(string(css)))
	return template.Must(t.ParseFS(uiFS, "ui/*.html"))
}

// NavHost is one host in the sidebar: its name and how it is doing.
type NavHost struct {
	Name string
	Tone string // danger (critical alert), warning or ok
}

// NavHosts lists the hosts for the sidebar in the order of the fleet page, riskiest first.
func NavHosts(hosts []*insight.Host) []NavHost {
	rows := make([]FleetRow, 0, len(hosts))
	for _, h := range hosts {
		rows = append(rows, Row(h, FleetOpts{}))
	}
	SortRows(rows)
	out := make([]NavHost, 0, len(rows))
	for _, r := range rows {
		n := NavHost{Name: r.Host, Tone: "ok"}
		switch {
		case r.Crit > 0:
			n.Tone = "danger"
		case r.Warn > 0:
			n.Tone = "warning"
		}
		out = append(out, n)
	}
	return out
}

// alertView is one alert as the pages list it. Host is set on the fleet page only.
type alertView struct{ Host, Level, Tone, Message string }

func newAlert(host string, a alerts.Alert) alertView {
	v := alertView{Host: host, Level: a.Level, Tone: "warning", Message: a.Message}
	if a.Level == alerts.Crit {
		v.Tone = "danger"
	}
	return v
}

// meter is a disk drawn as a bar: what is used from the left, and from the right the reserve the disk must keep
// free. Used space reaching into the reserve is the condition cleanup acts on.
type meter struct {
	Used, Keep float64 // percent of the disk
	Below      bool    // free space is under the reserve
	Label      string  // the same in words
}

func newMeter(used, free, keep int64, hasKeep bool) meter {
	total := used + free
	if total <= 0 {
		return meter{Label: "size unknown"}
	}
	m := meter{Used: clampPct(100 * float64(used) / float64(total)), Label: fmt.Sprintf("%.0f%% used", 100*float64(used)/float64(total))}
	if hasKeep && keep > 0 {
		m.Keep = clampPct(100 * float64(keep) / float64(total))
		m.Below = free < keep
		m.Label += ", " + units.Human(keep) + " kept in reserve"
	}
	return m
}

func clampPct(f float64) float64 { return math.Max(0, math.Min(100, f)) }

// chart is a disk's used space over time as SVG path data, in a box of chartW by chartH.
type chart struct {
	Line, Area string
	LimitY     float64 // where the reserve starts, from the top; meaningful with HasLimit
	HasLimit   bool
	EndPct     float64 // the newest point, percent from the top
	Below      bool
	Top, Base  string // the axis ends: the disk's size and the lowest value drawn
	From, Mid  string // the time axis; it ends now
	Label      string
}

const (
	chartW, chartH = 600.0, 120.0
	chartBuckets   = 120
	minChartSpan   = time.Hour // less history than this says nothing as a line
)

// newChart draws pts (used bytes, oldest first) under the disk's capacity. It returns nil with too little history.
// The axis starts below the lowest point, not at zero, and is labelled: a week of cache churn on a large disk is a
// flat line on a zero-based axis.
func newChart(pts []forecast.Point, used, free, keep int64, hasKeep bool) *chart {
	total := float64(used + free)
	if len(pts) < 3 || total <= 0 {
		return nil
	}
	t0, t1 := pts[0].T, pts[len(pts)-1].T
	span := t1.Sub(t0)
	if span < minChartSpan {
		return nil
	}
	pts = thin(pts, t0, span)
	lo := total
	for _, p := range pts {
		lo = math.Min(lo, float64(p.V))
	}
	if hasKeep {
		lo = math.Min(lo, total-float64(keep))
	}
	lo = math.Max(0, math.Floor((lo/total-0.05)*10)/10*total)
	x := func(t time.Time) float64 { return chartW * float64(t.Sub(t0)) / float64(span) }
	y := func(v float64) float64 {
		return chartH * (1 - math.Max(0, math.Min(1, (v-lo)/(total-lo))))
	}
	var b strings.Builder
	for i, p := range pts {
		op := "L"
		if i == 0 {
			op = "M"
		}
		fmt.Fprintf(&b, "%s%.1f %.1f", op, x(p.T), y(float64(p.V)))
	}
	c := &chart{Line: b.String(), Top: units.Human(int64(total)), Base: units.Human(int64(lo)),
		From: t0.Local().Format("Jan 2 15:04"), Mid: t0.Add(span / 2).Local().Format("Jan 2 15:04"),
		Label: fmt.Sprintf("Used space from %s to now: %s then, %s now", t0.Local().Format("Jan 2 15:04"), units.Human(pts[0].V), units.Human(pts[len(pts)-1].V))}
	c.EndPct = 100 * y(float64(pts[len(pts)-1].V)) / chartH
	c.Area = c.Line + fmt.Sprintf("L%.1f %.1fL0 %.1fZ", chartW, chartH, chartH)
	if hasKeep && keep > 0 {
		c.HasLimit, c.LimitY, c.Below = true, y(total-float64(keep)), free < keep
	}
	return c
}

// thin keeps the lowest and highest point of each of chartBuckets slices of time, so a short spike or an eviction
// still shows after ten days of quarter-hour scans are drawn in a few hundred pixels.
func thin(pts []forecast.Point, t0 time.Time, span time.Duration) []forecast.Point {
	if len(pts) <= 2*chartBuckets {
		return pts
	}
	out := []forecast.Point{pts[0]}
	for i := 0; i < len(pts); {
		b := bucketOf(pts[i].T, t0, span)
		lo, hi := i, i
		j := i
		for ; j < len(pts) && bucketOf(pts[j].T, t0, span) == b; j++ {
			if pts[j].V < pts[lo].V {
				lo = j
			}
			if pts[j].V > pts[hi].V {
				hi = j
			}
		}
		a, z := min(lo, hi), max(lo, hi)
		out = append(out, pts[a])
		if z != a {
			out = append(out, pts[z])
		}
		i = j
	}
	return append(out, pts[len(pts)-1])
}

func bucketOf(t, t0 time.Time, span time.Duration) int {
	return min(chartBuckets-1, int(chartBuckets*float64(t.Sub(t0))/float64(span)))
}

// splitNote separates a value from the remark in the text after it ("4.7 GiB as of 1h ago (io pressure 28%)"),
// so a table can keep its numbers in a column and the remark beside them.
func splitNote(s string) (value, note string) {
	if strings.HasPrefix(s, "in use") {
		return s, ""
	}
	i := strings.Index(s, " as of ")
	if p := strings.Index(s, " ("); p >= 0 && (i < 0 || p < i) {
		i = p
	}
	if i < 0 {
		return s, ""
	}
	note = strings.TrimSpace(s[i:])
	if strings.HasPrefix(note, "(") && strings.HasSuffix(note, ")") {
		note = note[1 : len(note)-1]
	}
	return s[:i], note
}
