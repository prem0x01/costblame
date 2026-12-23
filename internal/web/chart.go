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

// Charts are rendered here on the server: no chart library, nothing for the CSP
// to allow, and they draw only the rows the store returned. Every string placed
// in the markup is escaped, because deploy references come from webhook payloads.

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

// costChart draws the service's spend over time with its normal level, shades
// the spike's period, and marks each suspect deploy where it landed (the best
// suspect first, with its name). With fewer than three periods of history a line
// would say nothing, so it compares the normal level with the spike.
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
	xAt := func(t time.Time) float64 { return 100 * t.Sub(x0).Seconds() / span }

	maxV := 0.0
	for _, p := range pts {
		maxV = max(maxV, p.AmountUSD)
	}
	maxV = niceMax(maxV*1.1, 3)
	yAt := func(v float64) float64 { return 100 * (1 - v/maxV) }

	var svg, plot, axis, end strings.Builder
	for i := 0; i <= 3; i++ {
		v := maxV * float64(i) / 3
		fmt.Fprintf(&svg, `<line class="cc-grid" x1="0" x2="1000" y1="%.1f" y2="%.1f"/>`, 10*yAt(v), 10*yAt(v))
		fmt.Fprintf(&axis, `<span style="top:%.1f%%">%s</span>`, yAt(v), esc(moneyShort(v)))
	}

	// The spike's period.
	sx0, sx1 := xAt(spike.PeriodStart), xAt(spike.PeriodEnd)
	fmt.Fprintf(&svg, `<rect class="cc-spike" x="%.1f" y="0" width="%.1f" height="1000"/>`, 10*sx0, 10*(sx1-sx0))

	// Normal level: the median of the periods before the spike.
	normal := maxV
	if base, ok := baseline(pts, spike); ok {
		normal = base
		fmt.Fprintf(&svg, `<line class="cc-base" x1="0" x2="1000" y1="%.1f" y2="%.1f"/>`, 10*yAt(base), 10*yAt(base))
		fmt.Fprintf(&end, `<span class="cc-normal" style="top:%.1f%%">%s normal</span>`, yAt(base), esc(money(base)))
	}

	// Spend: one point per period, at the period's middle.
	var line [][2]float64
	scrub := scrubData{R: make([][]string, 1)}
	for _, p := range pts {
		x, y := xAt(p.PeriodStart.Add(p.PeriodEnd.Sub(p.PeriodStart)/2)), yAt(p.AmountUSD)
		line = append(line, [2]float64{10 * x, 10 * y})
		scrub.X, scrub.Y = append(scrub.X, x), append(scrub.Y, y)
		scrub.D = append(scrub.D, day(p.PeriodStart, p.Granularity))
		scrub.R[0] = append(scrub.R[0], money(p.AmountUSD))
	}
	d := smooth(line)
	last := line[len(line)-1]
	fmt.Fprintf(&svg, `<path class="cc-area" d="%sV1000H%.1fz"/><path class="cc-line" d="%s"/>`, d, line[0][0], d)
	fmt.Fprintf(&plot, `<i class="cc-peak" style="left:%.2f%%;top:%.2f%%"></i>`, last[0]/10, last[1]/10)
	fmt.Fprintf(&end, `<b class="cc-peak-label" style="top:%.1f%%">%s</b>`, last[1]/10, esc(money(pts[len(pts)-1].AmountUSD)))

	// Suspect deploys, worst first so the best one is drawn on top. Only the best
	// is named: nearby deploys would overlap.
	for i := len(suspects) - 1; i >= 0; i-- {
		e := suspects[i]
		if e.DeployEvent == nil || e.Status == models.BlameStatusDismissed {
			continue
		}
		x := xAt(e.DeployEvent.OccurredAt)
		cls, ref := "cc-deploy", esc(deployRef(e.DeployEvent))
		if i == 0 {
			cls += " cc-deploy-top"
		}
		fmt.Fprintf(&plot, `<i class="%s" data-pin="%s" style="left:%.2f%%;--x:%.0f" title="%s"><span class="cc-ref">%s</span></i>`,
			cls, e.ID, x, x, esc(deployRef(e.DeployEvent)+" "+deployTitle(e.DeployEvent)), ref)
	}

	// X labels: first, middle and last period.
	for _, i := range []int{0, len(pts) / 2, len(pts) - 1} {
		fmt.Fprintf(&plot, `<span class="cc-x" style="left:%.2f%%">%s</span>`, scrub.X[i], esc(pts[i].PeriodStart.UTC().Format("Jan 2")))
	}
	return template.HTML(fmt.Sprintf(`<div class="cost-chart" role="img" aria-label="%s spend over time, with the spike and suspect deploys marked" data-scrub="%s">`+
		`<div class="cc-y">%s</div><div class="cc-plot"><svg viewBox="0 0 1000 1000" preserveAspectRatio="none">%s%s</svg>%s</div><div class="cc-end">%s</div></div>`,
		esc(spike.Service), scrub.attr(), axis.String(), heatDefs("c", 10*yAt(normal), last[1]), svg.String(), plot.String(), end.String()))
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

// spendChart draws one bar per day. A day on which any service was flagged is
// marked in the spike colour. The tooltip text sits on the full-height column,
// so short bars are as easy to point at as tall ones.
func spendChart(v *spendView) template.HTML {
	if v == nil || len(v.Days) == 0 {
		return ""
	}
	first := v.Days[0].Day
	maxV := 0.0
	byDay := make(map[int]spendDay, len(v.Days))
	for _, d := range v.Days {
		maxV = max(maxV, d.USD)
		byDay[int(d.Day.Sub(first).Hours()/24)] = d
	}
	maxV = niceMax(maxV*1.05, 3)
	// One column per calendar day, so a day without data leaves a gap instead of
	// quietly closing up.
	last := int(v.Latest.Day.Sub(first).Hours() / 24)

	var b strings.Builder
	fmt.Fprintf(&b, `<div class="spend-chart" role="img" aria-label="Total spend per day, %s to %s"><div class="sc-y">`, first.Format("Jan 2"), v.Latest.Day.Format("Jan 2"))
	for i := 3; i >= 0; i-- {
		fmt.Fprintf(&b, `<span>%s</span>`, esc(moneyShort(maxV*float64(i)/3)))
	}
	b.WriteString(`</div><div class="sc-plot">`)
	for i := 0; i <= last; i++ {
		date := ""
		if i == last || i%7 == 0 && last-i >= 4 {
			date = fmt.Sprintf(`<small>%s</small>`, first.AddDate(0, 0, i).Format("Jan 2"))
		}
		d, ok := byDay[i]
		if !ok {
			fmt.Fprintf(&b, `<div class="sc-day">%s</div>`, date)
			continue
		}
		tip, cls := fmt.Sprintf("%s: %s", d.Day.Format("Mon, Jan 2"), money(d.USD)), "sc-bar"
		if len(d.Spikes) > 0 {
			cls = "sc-bar sc-spike"
			tip += ", spike in " + strings.Join(d.Spikes, ", ")
		}
		fmt.Fprintf(&b, `<div class="sc-day" data-tip="%s"><i class="%s" style="height:%.1f%%;--i:%d"></i>%s</div>`,
			esc(tip), cls, max(100*d.USD/maxV, 0), i, date)
	}
	b.WriteString(`</div></div>`)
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
