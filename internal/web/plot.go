package web

import (
	"encoding/json"
	"fmt"
	"html/template"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

// Plots are a stretched SVG for the lines with HTML on top for every label and
// marker, placed in percent. That way text stays the same size on a phone and a
// wide screen, and nothing has to be measured or drawn by script.

// scrubData is what app.js needs to read a plot back under the pointer: the
// position and name of each period, and the figure for each row in it.
type scrubData struct {
	X []float64  `json:"x"`           // percent across the plot
	Y []float64  `json:"y,omitempty"` // percent down, for a plot with one line
	D []string   `json:"d"`           // period names
	R [][]string `json:"r"`           // figures, by row then period
}

// attr is the data as an escaped attribute value.
func (s scrubData) attr() string {
	for _, xs := range [][]float64{s.X, s.Y} {
		for i, x := range xs {
			xs[i] = math.Round(x*100) / 100
		}
	}
	b, err := json.Marshal(s)
	if err != nil {
		return ""
	}
	return esc(string(b))
}

// smooth draws a curve through pts that never overshoots them (monotone cubic
// interpolation), so the line cannot show spend that did not happen.
func smooth(pts [][2]float64) string {
	n := len(pts)
	if n == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "M%.1f %.1f", pts[0][0], pts[0][1])
	if n == 1 {
		return b.String()
	}
	slope := make([]float64, n-1)
	for i := range slope {
		if dx := pts[i+1][0] - pts[i][0]; dx > 0 {
			slope[i] = (pts[i+1][1] - pts[i][1]) / dx
		}
	}
	tan := make([]float64, n)
	tan[0], tan[n-1] = slope[0], slope[n-2]
	for i := 1; i < n-1; i++ {
		if a, c := slope[i-1], slope[i]; a*c > 0 {
			tan[i] = 2 * a * c / (a + c)
		}
	}
	for i := 0; i < n-1; i++ {
		third := (pts[i+1][0] - pts[i][0]) / 3
		fmt.Fprintf(&b, "C%.1f %.1f %.1f %.1f %.1f %.1f",
			pts[i][0]+third, pts[i][1]+tan[i]*third, pts[i+1][0]-third, pts[i+1][1]-tan[i+1]*third, pts[i+1][0], pts[i+1][1])
	}
	return b.String()
}

// ---- the thermal field on the home page ----

const (
	fieldRows  = 8     // services shown
	fieldStep  = 50.0  // pixels between two services
	fieldAmp   = 150.0 // height of the hottest peak
	fieldTop   = 150.0 // room above the first service for its peak
	fieldFoot  = 34.0  // room for the dates
	fieldWidth = 1000.0
)

// fieldSpike is an open spike marked on the field.
type fieldSpike struct {
	ID   string
	Slot int
	USD  float64 // extra spend
	Per  models.Granularity
	Who  string // the best suspect, or why there is none
}

type fieldRow struct {
	Name   string
	Normal float64   // median day
	USD    []float64 // by day; NaN when nothing was reported
	Total  float64
	Flag   bool // flagged at least once
	Open   *fieldSpike
}

// fieldView is every service's last 30 days, each measured against its own
// normal: a $200 jump in a small service stands as tall as it should, instead of
// disappearing under a large one.
type fieldView struct {
	First time.Time
	Slots int
	Rows  []fieldRow // largest spend first
}

// minFieldDays is how much history a "normal" needs before it means anything.
const minFieldDays = 5

func newField(rows []models.ServiceDay, open []spikeCard) *fieldView {
	if len(rows) == 0 {
		return nil
	}
	dayOf := func(t time.Time) time.Time { return t.UTC().Truncate(24 * time.Hour) }
	first, last := dayOf(rows[0].Day), dayOf(rows[0].Day)
	for _, r := range rows {
		if d := dayOf(r.Day); d.Before(first) {
			first = d
		} else if d.After(last) {
			last = d
		}
	}
	f := &fieldView{First: first, Slots: int(last.Sub(first).Hours()/24) + 1}
	if f.Slots < minFieldDays {
		return nil
	}
	by := map[string]*fieldRow{}
	for _, r := range rows {
		s := by[r.Service]
		if s == nil {
			s = &fieldRow{Name: r.Service, USD: make([]float64, f.Slots)}
			for i := range s.USD {
				s.USD[i] = math.NaN()
			}
			by[r.Service] = s
		}
		i := int(dayOf(r.Day).Sub(first).Hours() / 24)
		if math.IsNaN(s.USD[i]) {
			s.USD[i] = 0
		}
		s.USD[i] += r.USD
		s.Total += r.USD
		s.Flag = s.Flag || r.Spike
	}
	for i := range open {
		c := &open[i]
		s := by[c.Spike.Service]
		slot := int(dayOf(c.Spike.PeriodStart).Sub(first).Hours() / 24)
		if s == nil || s.Open != nil || slot < 0 || slot >= f.Slots {
			continue // cards come newest first: keep the newest per service
		}
		s.Open = &fieldSpike{ID: c.Spike.ID.String(), Slot: slot, USD: c.Spike.DeltaUSD, Per: c.Spike.Granularity, Who: "no suspect"}
		if c.Top != nil && c.Top.DeployEvent != nil {
			s.Open.Who = deployRef(c.Top.DeployEvent)
			if a := c.Top.DeployEvent.PRAuthor; a != "" {
				s.Open.Who = "@" + a
			}
		}
	}
	for _, s := range by {
		if s.Total <= 0 {
			continue
		}
		var v []float64
		for _, u := range s.USD {
			if !math.IsNaN(u) {
				v = append(v, u)
			}
		}
		sort.Float64s(v)
		s.Normal = v[len(v)/2]
		f.Rows = append(f.Rows, *s)
	}
	// Keep the services worth looking at, then list them by size.
	rank := func(r fieldRow) int {
		switch {
		case r.Open != nil:
			return 0
		case r.Flag:
			return 1
		}
		return 2
	}
	bySize := func(a, b fieldRow) bool { return a.Total > b.Total || a.Total == b.Total && a.Name < b.Name }
	sort.Slice(f.Rows, func(i, j int) bool {
		a, b := f.Rows[i], f.Rows[j]
		if rank(a) != rank(b) {
			return rank(a) < rank(b)
		}
		return bySize(a, b)
	})
	if len(f.Rows) > fieldRows {
		f.Rows = f.Rows[:fieldRows]
	}
	sort.Slice(f.Rows, func(i, j int) bool { return bySize(f.Rows[i], f.Rows[j]) })
	return f
}

// thermalField draws the field. base is the address of the workspace it links
// into: "" or "/demo".
func thermalField(f *fieldView, base string) template.HTML {
	if f == nil || len(f.Rows) == 0 {
		return ""
	}
	slotX := func(i int) float64 { return float64(i) / float64(f.Slots-1) * 100 }
	ratio := func(r fieldRow, i int) float64 {
		if r.Normal <= 0 {
			return 1
		}
		return r.USD[i] / r.Normal
	}
	// The hottest day sets the scale, but never less than twice normal, so an
	// ordinary month looks calm rather than being stretched into mountains.
	top := 2.0
	for _, r := range f.Rows {
		for i := range r.USD {
			if v := ratio(r, i); !math.IsNaN(v) {
				top = max(top, min(v, 5))
			}
		}
	}
	rise := func(v float64) float64 { return max(-18, fieldAmp*(min(v, 5)-1)/(top-1)) }

	height := fieldTop + fieldStep*float64(len(f.Rows)-1) + fieldFoot
	scrub := scrubData{}
	for i := 0; i < f.Slots; i++ {
		scrub.X = append(scrub.X, slotX(i))
		scrub.D = append(scrub.D, f.First.AddDate(0, 0, i).Format("Mon, Jan 2"))
	}

	var svg, names, marks, reads strings.Builder
	for n, r := range f.Rows {
		y0 := fieldTop + fieldStep*float64(n)
		var pts [][2]float64
		var figs []string
		for i, u := range r.USD {
			if math.IsNaN(u) {
				figs = append(figs, "no data")
				continue
			}
			figs = append(figs, money(u))
			pts = append(pts, [2]float64{slotX(i) * fieldWidth / 100, -rise(ratio(r, i))})
		}
		scrub.R = append(scrub.R, figs)
		d := smooth(pts)
		area := fmt.Sprintf("%sV%.0fH%.1fz", d, fieldFoot, pts[0][0])
		fmt.Fprintf(&svg, `<g transform="translate(0 %.0f)"><g class="ridge" data-row="%d" style="--i:%d"><path class="r-mask" d="%s"/><path class="r-heat" d="%s"/><path class="r-line" d="%s"/></g></g>`,
			y0, n, n, area, area, d)
		fmt.Fprintf(&names, `<a class="f-name" data-row="%d" href="%s" style="top:%.0fpx" title="%s">%s</a>`, n, esc(base+servicePath(r.Name)), y0, esc(r.Name), esc(shortService(r.Name)))
		if r.Open == nil {
			fmt.Fprintf(&reads, `<span class="f-read" data-row="%d" style="top:%.0fpx"><b>%s</b><small>a day</small></span>`, n, y0, esc(money(r.Normal)))
			continue
		}
		o := r.Open
		y := y0
		if v := ratio(r, o.Slot); !math.IsNaN(v) {
			y -= rise(v)
		}
		href := esc(base + "/anomalies/" + o.ID)
		fmt.Fprintf(&marks, `<a class="f-mark" data-row="%d" href="%s" style="left:%.2f%%;top:%.1fpx;--x:%.0f" aria-label="Open the %s spike, %s"></a>`,
			n, href, slotX(o.Slot), y, slotX(o.Slot), esc(r.Name), esc(signedMoney(o.USD)))
		fmt.Fprintf(&reads, `<a class="f-read hot" data-row="%d" href="%s" style="top:%.0fpx" tabindex="-1"><b>%s</b><small>%s</small></a>`,
			n, href, y0, esc(signedMoney(o.USD)), esc(o.Who))
	}
	var dates strings.Builder
	for i := 0; i < f.Slots; i++ {
		if last := f.Slots - 1; i == last || i%7 == 0 && last-i >= 4 {
			cls := "f-date"
			if i == last {
				cls += " last"
			} else if i%14 != 0 {
				cls += " odd" // left out on a phone
			}
			fmt.Fprintf(&dates, `<span class="%s" style="left:%.2f%%">%s</span>`, cls, slotX(i), f.First.AddDate(0, 0, i).Format("Jan 2"))
		}
	}
	return template.HTML(fmt.Sprintf(`<div class="field" role="group" tabindex="0" aria-label="Daily spend of %d services over %d days, each against its own normal. Use the arrow keys to read a day." data-scrub="%s" style="height:%.0fpx">`+
		`<div class="f-names">%s</div><div class="f-plot"><svg viewBox="0 0 %.0f %.0f" preserveAspectRatio="none" aria-hidden="true">%s%s</svg>%s%s</div><div class="f-reads">%s</div></div>`,
		len(f.Rows), f.Slots, scrub.attr(), height, names.String(), fieldWidth, height, heatDefs("f", 0, -fieldAmp), svg.String(), dates.String(), marks.String(), reads.String()))
}

// heatDefs is the cold-to-hot gradient, from y0 (normal) to y1 (hottest). The
// colours are in the stylesheet, so they follow the theme.
func heatDefs(id string, y0, y1 float64) string {
	stops := `<stop class="h0" offset="0"/><stop class="h1" offset=".07"/><stop class="h1b" offset=".2"/><stop class="h2" offset=".34"/><stop class="h3" offset=".62"/>`
	return fmt.Sprintf(`<defs><linearGradient id="%s-line" gradientUnits="userSpaceOnUse" x1="0" x2="0" y1="%.0f" y2="%.0f">%s</linearGradient>`+
		`<linearGradient id="%s-glow" gradientUnits="userSpaceOnUse" x1="0" x2="0" y1="%.0f" y2="%.0f"><stop class="g0" offset="0"/><stop class="g1" offset="1"/></linearGradient></defs>`,
		id, y0, y1, stops, id, y0, y1)
}

// ---- the score ring on suspects ----

// scoreRing draws a suspect's score as a ring with one arc per check, as long as
// the points that check added.
func scoreRing(e models.BlameEdge) template.HTML {
	const gap = 1.4
	var b strings.Builder
	b.WriteString(`<svg class="ring" viewBox="0 0 64 64" aria-hidden="true"><circle class="ring-track" cx="32" cy="32" r="27"/>`)
	at := 0.0
	for i, f := range e.ConfidenceFactors {
		n := f.Weight * f.Score * 100
		if n > gap {
			fmt.Fprintf(&b, `<circle class="ring-arc a%d" cx="32" cy="32" r="27" pathLength="100" stroke-dasharray="%.1f 100" stroke-dashoffset="%.1f"/>`, i, n-gap, -at)
		}
		at += n
	}
	if at == 0 && e.ConfidenceScore > 0 { // scored before checks were kept
		fmt.Fprintf(&b, `<circle class="ring-arc a0" cx="32" cy="32" r="27" pathLength="100" stroke-dasharray="%.1f 100"/>`, e.ConfidenceScore*100)
	}
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// scorePoints is how many points each check added, in whole numbers that add up
// to the score shown beside them. Rounding each on its own could be off by one,
// so what is left over goes to the checks that lost most to rounding down.
func scorePoints(e models.BlameEdge) []int {
	out := make([]int, len(e.ConfidenceFactors))
	order := make([]int, len(out))
	frac := make([]float64, len(out))
	sum := 0.0
	left := 0
	for i, f := range e.ConfidenceFactors {
		v := f.Weight * f.Score * 100
		sum += v
		out[i], frac[i], order[i] = int(v), v-math.Floor(v), i
		left -= out[i]
	}
	// Match pct, which rounds the score to a whole number the same way.
	total, _ := strconv.Atoi(fmt.Sprintf("%.0f", sum))
	if math.Abs(sum-e.ConfidenceScore*100) < 1 {
		total, _ = strconv.Atoi(fmt.Sprintf("%.0f", e.ConfidenceScore*100))
	}
	left += total
	sort.SliceStable(order, func(a, b int) bool { return frac[order[a]] > frac[order[b]] })
	for k := 0; k < left && k < len(order); k++ {
		out[order[k]]++
	}
	return out
}

// shortService is the name people use for an AWS service.
func shortService(name string) string {
	switch name {
	case "Amazon Elastic Compute Cloud - Compute":
		return "EC2"
	case "EC2 - Other":
		return "EC2 other"
	case "Amazon Relational Database Service":
		return "RDS"
	case "Amazon Simple Storage Service":
		return "S3"
	case "Amazon Simple Queue Service":
		return "SQS"
	case "Amazon Simple Notification Service":
		return "SNS"
	case "Amazon Elastic Container Service":
		return "ECS"
	case "Amazon Elastic Container Service for Kubernetes", "Amazon Elastic Kubernetes Service":
		return "EKS"
	case "Amazon Virtual Private Cloud":
		return "VPC"
	case "Elastic Load Balancing", "Amazon Elastic Load Balancing":
		return "Load balancing"
	case "AmazonCloudWatch":
		return "CloudWatch"
	}
	for _, p := range []string{"Amazon ", "AWS "} {
		if s, ok := strings.CutPrefix(name, p); ok && s != "" {
			return s
		}
	}
	return name
}
