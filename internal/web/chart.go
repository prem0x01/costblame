package web

import (
	"fmt"
	"html/template"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

// Charts are plain server-rendered SVG: no chart library, nothing for the CSP to
// allow, and they draw only the rows the store returned. Every string placed in
// the SVG is escaped, because deploy references come from webhook payloads.

var esc = template.HTMLEscapeString

// ---- sparkline: the small trend line on spike cards ----

const (
	sparkW = 160.0
	sparkH = 40.0
)

// sparkline draws a service's recent spend, ending in the spike. With fewer than
// two points there is no trend to draw, and it returns nothing.
func sparkline(snaps []models.CostSnapshot) template.HTML {
	if len(snaps) < 2 {
		return ""
	}
	maxV := 0.0
	for _, s := range snaps {
		if s.AmountUSD > maxV {
			maxV = s.AmountUSD
		}
	}
	if maxV == 0 {
		maxV = 1
	}
	step := (sparkW - 8) / float64(len(snaps)-1)
	pts := make([]string, len(snaps))
	var lx, ly float64
	for i, s := range snaps {
		lx = 4 + step*float64(i)
		ly = 5 + (sparkH-10)*(1-s.AmountUSD/maxV)
		pts[i] = fmt.Sprintf("%.1f,%.1f", lx, ly)
	}
	return template.HTML(fmt.Sprintf(`<svg class="spark" viewBox="0 0 %.0f %.0f" role="img" aria-label="recent spend trend">`+
		`<polyline class="spark-line" points="%s"/><polyline class="spark-line spark-rise" points="%s"/><circle class="spark-dot" cx="%.1f" cy="%.1f" r="4"/></svg>`,
		sparkW, sparkH, strings.Join(pts[:len(pts)-1], " "), strings.Join(pts[len(pts)-2:], " "), lx, ly))
}

// ---- costChart: the spend timeline on the spike and suspect pages ----

const (
	chartW     = 1100.0
	chartH     = 280.0
	chartLeft  = 48.0
	chartRight = 104.0 // room for the labels at the end of the line
	chartTop   = 28.0
	chartBot   = 30.0
)

// costChart draws the service's spend over time with its normal level, shades
// the spike's period, and marks each suspect deploy where it landed (the best
// suspect first, in the accent colour). With fewer than three periods of history
// a line would say nothing, so it compares the normal level with the spike.
func costChart(history []models.CostSnapshot, spike models.CostSnapshot, suspects []models.BlameEdge) template.HTML {
	pts := withSpike(history, spike)
	if len(pts) < 3 {
		return beforeAfter(spike)
	}

	// Time range: the history, widened to show every suspect deploy.
	x0, x1 := pts[0].PeriodStart, pts[len(pts)-1].PeriodEnd
	for _, e := range suspects {
		if e.DeployEvent != nil && e.DeployEvent.OccurredAt.Before(x0) {
			x0 = e.DeployEvent.OccurredAt.Add(-6 * time.Hour)
		}
	}
	span := x1.Sub(x0).Seconds()
	if span <= 0 {
		return beforeAfter(spike)
	}
	innerW, innerH := chartW-chartLeft-chartRight, chartH-chartTop-chartBot
	xAt := func(t time.Time) float64 { return chartLeft + innerW*t.Sub(x0).Seconds()/span }

	maxV := 0.0
	for _, p := range pts {
		if p.AmountUSD > maxV {
			maxV = p.AmountUSD
		}
	}
	maxV = niceMax(maxV*1.1, 3)
	yAt := func(v float64) float64 { return chartTop + innerH*(1-v/maxV) }

	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="cost-chart" viewBox="0 0 %.0f %.0f" role="img" aria-label="%s spend over time, with the spike and suspect deploys marked">`,
		chartW, chartH, esc(spike.Service))

	// Grid and y labels.
	for i := 0; i <= 3; i++ {
		v := maxV * float64(i) / 3
		y := yAt(v)
		fmt.Fprintf(&b, `<line class="cc-grid" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, chartLeft, chartW-chartRight, y, y)
		fmt.Fprintf(&b, `<text class="cc-axis" x="%.1f" y="%.1f" text-anchor="end">%s</text>`, chartLeft-8, y+4, esc(moneyShort(v)))
	}

	// The spike's period.
	sx0, sx1 := xAt(spike.PeriodStart), xAt(spike.PeriodEnd)
	fmt.Fprintf(&b, `<rect class="cc-spike" x="%.1f" y="%.1f" width="%.1f" height="%.1f"/>`, sx0, chartTop, sx1-sx0, innerH)

	// Normal level: the median of the periods before the spike.
	if base, ok := baseline(pts, spike); ok {
		y := yAt(base)
		fmt.Fprintf(&b, `<line class="cc-base" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, chartLeft, chartW-chartRight, y, y)
		fmt.Fprintf(&b, `<text class="cc-axis cc-base-label" x="%.1f" y="%.1f">%s normal</text>`, chartW-chartRight+8, y+4, esc(money(base)))
	}

	// Spend: one point per period, at the period's middle.
	coords := make([]string, len(pts))
	var lastX, lastY float64
	for i, p := range pts {
		mid := p.PeriodStart.Add(p.PeriodEnd.Sub(p.PeriodStart) / 2)
		lastX, lastY = xAt(mid), yAt(p.AmountUSD)
		coords[i] = fmt.Sprintf("%.1f,%.1f", lastX, lastY)
	}
	bottom := chartTop + innerH
	fmt.Fprintf(&b, `<polyline class="cc-line" points="%s"/>`, strings.Join(coords[:len(coords)-1], " "))
	// The last step is the spike itself, drawn in the cost colour.
	fmt.Fprintf(&b, `<polyline class="cc-rise" points="%s"/>`, strings.Join(coords[len(coords)-2:], " "))
	fmt.Fprintf(&b, `<circle class="cc-peak" cx="%.1f" cy="%.1f" r="5"/>`, lastX, lastY)
	fmt.Fprintf(&b, `<text class="cc-peak-label" x="%.1f" y="%.1f">%s</text>`, chartW-chartRight+8, lastY+5, esc(money(pts[len(pts)-1].AmountUSD)))

	// Suspect deploys, worst first so the best one is drawn on top.
	for i := len(suspects) - 1; i >= 0; i-- {
		e := suspects[i]
		if e.DeployEvent == nil || e.Status == models.BlameStatusDismissed {
			continue
		}
		x := xAt(e.DeployEvent.OccurredAt)
		title := esc(deployRef(e.DeployEvent) + " " + deployTitle(e.DeployEvent))
		if i != 0 {
			// Only the best suspect is labelled: nearby deploys would overlap.
			fmt.Fprintf(&b, `<g class="cc-deploy"><title>%s</title><line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/><circle cx="%.1f" cy="%.1f" r="3.5"/></g>`,
				title, x, x, chartTop, bottom, x, chartTop)
			continue
		}
		anchor := "middle"
		if x > chartW-chartRight-40 {
			anchor = "end"
		}
		fmt.Fprintf(&b, `<g class="cc-deploy cc-deploy-top"><title>%s</title><line x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/><circle cx="%.1f" cy="%.1f" r="4.5"/><text x="%.1f" y="%.1f" text-anchor="%s">%s</text></g>`,
			title, x, x, chartTop, bottom, x, chartTop, x, chartTop-10, anchor, esc(deployRef(e.DeployEvent)))
	}

	// X labels: first, middle and last period.
	for _, i := range []int{0, len(pts) / 2, len(pts) - 1} {
		p := pts[i]
		mid := p.PeriodStart.Add(p.PeriodEnd.Sub(p.PeriodStart) / 2)
		anchor := "middle"
		if i == 0 {
			anchor = "start"
		} else if i == len(pts)-1 {
			anchor = "end"
		}
		fmt.Fprintf(&b, `<text class="cc-axis" x="%.1f" y="%.1f" text-anchor="%s">%s</text>`, xAt(mid), chartH-8, anchor, esc(p.PeriodStart.UTC().Format("Jan 2")))
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// beforeAfter is the chart for a spike without enough history for a line: two
// bars, the normal level and the spike.
func beforeAfter(s models.CostSnapshot) template.HTML {
	maxV := s.AmountUSD
	if s.PrevAmountUSD > maxV {
		maxV = s.PrevAmountUSD
	}
	if maxV <= 0 {
		return template.HTML(`<p class="muted">No spend recorded for this period.</p>`)
	}
	bar := func(label, cls string, v float64) string {
		return fmt.Sprintf(`<div class="ba-row"><span class="ba-label">%s</span><span class="ba-track"><span class="ba-bar %s" style="width:%s"></span></span><span class="ba-value">%s%s</span></div>`,
			label, cls, scoreWidth(v/maxV), esc(money(v)), per(s.Granularity))
	}
	return template.HTML(`<div class="before-after">` +
		bar("Before", "ba-before", s.PrevAmountUSD) + bar("Spike", "ba-spike", s.AmountUSD) +
		`<p class="ba-note">A timeline appears after a few more days of data.</p></div>`)
}

// ---- spendChart: total spend per day on the home page ----

const (
	spendW    = 1100.0
	spendH    = 230.0
	spendLeft = 48.0
	spendTop  = 10.0
	spendBot  = 26.0
)

// spendChart draws one bar per day. A day on which any service was flagged is
// marked in the spike colour. The tooltip text sits on a full-height target, so
// short bars are as easy to point at as tall ones.
func spendChart(v *spendView) template.HTML {
	if v == nil || len(v.Days) == 0 {
		return ""
	}
	// Place bars by date, so a day without data leaves a gap instead of
	// quietly closing up.
	first := v.Days[0].Day
	slots := int(v.Latest.Day.Sub(first).Hours()/24) + 1
	maxV := 0.0
	for _, d := range v.Days {
		maxV = max(maxV, d.USD)
	}
	maxV = niceMax(maxV*1.05, 3)
	innerW, innerH := spendW-spendLeft, spendH-spendTop-spendBot
	step := min(innerW/float64(slots), 60)
	bar := min(step-6, 36)
	bottom := spendTop + innerH

	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="spend-chart" viewBox="0 0 %.0f %.0f" role="img" aria-label="Total spend per day, %s to %s">`,
		spendW, spendH, first.Format("Jan 2"), v.Latest.Day.Format("Jan 2"))
	for i := 0; i <= 3; i++ {
		y := spendTop + innerH*(1-float64(i)/3)
		fmt.Fprintf(&b, `<line class="cc-grid" x1="%.1f" x2="%.1f" y1="%.1f" y2="%.1f"/>`, spendLeft, spendW, y, y)
		fmt.Fprintf(&b, `<text class="cc-axis" x="%.1f" y="%.1f" text-anchor="end">%s</text>`, spendLeft-8, y+4, esc(moneyShort(maxV*float64(i)/3)))
	}
	for i, d := range v.Days {
		slot := d.Day.Sub(first).Hours() / 24
		x := spendLeft + step*slot + (step-bar)/2
		tip := fmt.Sprintf("%s · %s", d.Day.Format("Mon, Jan 2"), money(d.USD))
		cls := "sc-bar"
		if len(d.Spikes) > 0 {
			cls = "sc-bar sc-spike"
			tip += " · spike in " + strings.Join(d.Spikes, ", ")
		}
		hgt := max(innerH*d.USD/maxV, 0)
		r := min(2, hgt, bar/2)
		fmt.Fprintf(&b, `<g class="sc-day" data-tip="%s"><rect class="sc-hit" x="%.1f" y="%.1f" width="%.1f" height="%.1f"/>`+
			`<path class="%s" d="M%.1f %.1fV%.1fq0 %.1f %.1f %.1fH%.1fq%.1f 0 %.1f %.1fV%.1fz"/></g>`,
			esc(tip), spendLeft+step*slot, spendTop, step, innerH,
			cls, x, bottom, bottom-hgt+r, -r, r, -r, x+bar-r, r, r, r, bottom)
		// First day, last day, and roughly weekly in between, never crowding the last.
		if last := len(v.Days) - 1; i == last || i%7 == 0 && last-i >= 4 {
			// The last label ends at its bar, so it never runs off the chart.
			at, anchor := x+bar/2, "middle"
			if i == last && i > 0 {
				at, anchor = x+bar, "end"
			}
			fmt.Fprintf(&b, `<text class="cc-axis" x="%.1f" y="%.1f" text-anchor="%s">%s</text>`, at, spendH-6, anchor, d.Day.Format("Jan 2"))
		}
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// withSpike returns history sorted by time with the spike in it exactly once.
func withSpike(history []models.CostSnapshot, spike models.CostSnapshot) []models.CostSnapshot {
	out := make([]models.CostSnapshot, 0, len(history)+1)
	seen := false
	for _, h := range history {
		if h.Granularity != spike.Granularity {
			continue
		}
		if h.ID == spike.ID || h.PeriodStart.Equal(spike.PeriodStart) {
			if seen {
				continue
			}
			seen = true
			h = spike
		}
		out = append(out, h)
	}
	if !seen && spike.AmountUSD > 0 {
		out = append(out, spike)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PeriodStart.Before(out[j].PeriodStart) })
	return out
}

// baseline is the median spend of the periods before the spike.
func baseline(pts []models.CostSnapshot, spike models.CostSnapshot) (float64, bool) {
	var vals []float64
	for _, p := range pts {
		if p.PeriodStart.Before(spike.PeriodStart) {
			vals = append(vals, p.AmountUSD)
		}
	}
	if len(vals) < 2 {
		return 0, false
	}
	sort.Float64s(vals)
	m := len(vals) / 2
	if len(vals)%2 == 1 {
		return vals[m], true
	}
	return (vals[m-1] + vals[m]) / 2, true
}

// niceMax returns the top of an axis split into n equal parts, chosen so that
// every gridline is a round number and little of the plot is left empty.
func niceMax(v float64, n int) float64 {
	if v <= 0 {
		return float64(n)
	}
	step := v / float64(n)
	p := math.Pow(10, math.Floor(math.Log10(step)))
	for _, m := range []float64{1, 1.5, 2, 2.5, 3, 4, 5, 6, 8} {
		if m*p >= step {
			return m * p * float64(n)
		}
	}
	return 10 * p * float64(n)
}
