package web

import (
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/internal/spend"
	"github.com/prem0x01/costblame/pkg/models"
)

const (
	servicesDays   = 60  // spend read for the list: enough for "normal" and two weeks
	serviceDays    = 90  // days on a service's chart
	serviceSpikes  = 20  // spikes listed on its page
	serviceDeploys = 10  // deploys listed on its page...
	deploysToScan  = 500 // ...out of the newest this many
)

// servicePath is the address of a service's page within a workspace.
func servicePath(name string) string { return "/services/" + url.PathEscape(name) }

// serviceRow is one line of the services list.
type serviceRow struct {
	spend.Service
	Trend trend
}

// Rising and Falling say whether the week's change is worth pointing out: a
// tenth of the week before, and at least a dollar a day.
func (v serviceRow) Rising() bool  { return v.HasPrev && v.Change() > max(7, v.PrevWeek/10) }
func (v serviceRow) Falling() bool { return v.HasPrev && -v.Change() > max(7, v.PrevWeek/10) }

type servicesData struct {
	pageBase
	Services []serviceRow
	Total    float64
	Days     int
}

func newServiceRow(v spend.Service) serviceRow {
	return serviceRow{Service: v, Trend: trend{USD: v.Daily, From: -1}}
}

// Services handles GET /services: where the money goes, and which way it's heading.
func (h *Handler) Services(w http.ResponseWriter, r *http.Request) {
	rows, err := h.store.SpendSince(r.Context(), spend.Day(time.Now()).AddDate(0, 0, -servicesDays))
	if err != nil {
		http.Error(w, "reading spend", http.StatusInternalServerError)
		return
	}
	d := servicesData{pageBase: h.base(r, "services")}
	for _, v := range spend.NewSeries(rows).Services() {
		d.Services = append(d.Services, newServiceRow(v))
		d.Total += v.Month
		d.Days = len(v.Daily)
	}
	h.templates.renderPage(w, "services.html", d)
}

// serviceSpike is one past or present spike of a service, and what became of it.
type serviceSpike struct {
	Spike  models.AnomalySummary
	Course spend.Course
	Cause  string
	Note   string // how sure that is
}

type serviceData struct {
	pageBase
	Name    string
	Service serviceRow
	First   time.Time
	Daily   []float64
	Spikes  []serviceSpike
	Tally   spend.Tally
	Deploys []models.DeployEvent
}

// Service handles GET /services/{name}: everything known about one service.
func (h *Handler) Service(w http.ResponseWriter, r *http.Request) {
	ctx, name := r.Context(), r.PathValue("name")
	spikes, err := h.store.ListAnomalies(ctx, models.AnomalyFilter{Service: name, Limit: serviceSpikes})
	if err != nil {
		http.Error(w, "fetching spikes", http.StatusInternalServerError)
		return
	}
	today := spend.Day(time.Now())
	rows, err := h.spendFor(r, today.AddDate(0, 0, -serviceDays), spikes)
	if err != nil {
		http.Error(w, "reading spend", http.StatusInternalServerError)
		return
	}
	known := len(spikes) > 0
	for _, row := range rows {
		known = known || row.Service == name
	}
	if !known {
		http.Error(w, "costblame has no record of this service", http.StatusNotFound)
		return
	}
	series := spend.NewSeries(rows)
	d := serviceData{pageBase: h.base(r, "services"), Name: name, Service: newServiceRow(series.Service(name))}
	d.First, d.Daily = series.Daily(name, today.AddDate(0, 0, -serviceDays), today.AddDate(0, 0, 1))

	var tracked []spend.Tracked
	for _, a := range spikes {
		sp := serviceSpike{Spike: a, Course: series.Course(a.CostSnapshot)}
		sp.Cause, sp.Note = h.causeOf(r, a)
		d.Spikes = append(d.Spikes, sp)
		tracked = append(tracked, spend.Tracked{Snap: a.CostSnapshot, Course: sp.Course})
	}
	d.Tally = spend.Add(tracked)

	deploys, err := h.store.RecentDeploys(ctx, deploysToScan)
	if err != nil {
		http.Error(w, "fetching deploys", http.StatusInternalServerError)
		return
	}
	for _, dep := range deploys {
		if len(d.Deploys) == serviceDeploys {
			break
		}
		if touches(dep, name) {
			d.Deploys = append(d.Deploys, dep)
		}
	}
	h.templates.renderPage(w, "service.html", d)
}

func touches(d models.DeployEvent, service string) bool {
	want := correlate.CanonicalService(service)
	for _, s := range d.InferredServices {
		if correlate.CanonicalService(s) == want {
			return true
		}
	}
	return false
}

// causeOf says in a few words why a spike happened, as far as anyone knows.
func (h *Handler) causeOf(r *http.Request, a models.AnomalySummary) (cause, note string) {
	if a.State == models.AnomalyStateClosed {
		if c, err := h.store.SpikeClosure(r.Context(), a.ID); err == nil && c != nil {
			return c.Reason.Label(), c.Note
		}
	}
	if a.Edges.Total() == 0 {
		return "", ""
	}
	edges, err := h.store.BlameEdgesBySnapshot(r.Context(), a.ID)
	top := mainSuspect(edges)
	if err != nil || top == nil {
		return "", ""
	}
	note = "confirmed"
	if top.Status != models.BlameStatusConfirmed {
		note = confidenceLabel(top.ConfidenceScore) + ", " + pctText(top.ConfidenceScore)
	}
	if d := top.DeployEvent; d != nil && d.PRAuthor != "" {
		note = "@" + d.PRAuthor + ", " + strings.ToLower(note)
	}
	return deployTitle(top.DeployEvent), note
}

func pctText(f float64) string { return fmt.Sprintf("%.0f%%", f*100) }

// serviceChart draws a service's daily spend with its normal day, a marker on
// each spike that opens it, and a tick where a deploy touched the service.
func serviceChart(d serviceData, base string) template.HTML {
	n := len(d.Daily)
	if n < 3 {
		return template.HTML(`<p class="muted">A chart appears after a few days of data.</p>`)
	}
	top := d.Service.Normal
	for _, v := range d.Daily {
		top = max(top, v)
	}
	maxV := niceMax(top*1.1, 3)
	end := d.First.AddDate(0, 0, n)
	x := func(t time.Time) float64 { return 100 * t.Sub(d.First).Hours() / end.Sub(d.First).Hours() }
	mid := func(i int) float64 { return 100 * (float64(i) + .5) / float64(n) }
	y := func(v float64) float64 { return 100 * (1 - v/maxV) }

	var svg, plot, axis, right strings.Builder
	for i := 0; i <= 3; i++ {
		v := maxV * float64(i) / 3
		fmt.Fprintf(&svg, `<line class="cc-grid" x1="0" x2="1000" y1="%.1f" y2="%.1f"/>`, 10*y(v), 10*y(v))
		fmt.Fprintf(&axis, `<span style="top:%.1f%%">%s</span>`, y(v), esc(moneyShort(v)))
	}
	for _, sp := range d.Spikes {
		from, to := x(sp.Spike.PeriodStart), min(x(sp.Course.Until()), 100)
		if from < 0 || to <= from {
			continue
		}
		fmt.Fprintf(&svg, `<rect class="cc-spike" x="%.1f" y="0" width="%.1f" height="1000"/>`, 10*from, 10*(to-from))
	}
	if d.Service.Normal > 0 {
		fmt.Fprintf(&svg, `<line class="cc-base" x1="0" x2="1000" y1="%.1f" y2="%.1f"/>`, 10*y(d.Service.Normal), 10*y(d.Service.Normal))
		fmt.Fprintf(&right, `<span class="cc-normal" style="top:%.1f%%">%s normal</span>`, y(d.Service.Normal), esc(money(d.Service.Normal)))
	}
	var line [][2]float64
	scrub := scrubData{R: make([][]string, 1)}
	for i, v := range d.Daily {
		line = append(line, [2]float64{10 * mid(i), 10 * y(v)})
		scrub.X, scrub.Y = append(scrub.X, mid(i)), append(scrub.Y, y(v))
		scrub.D = append(scrub.D, day(d.First.AddDate(0, 0, i), models.GranularityDaily))
		scrub.R[0] = append(scrub.R[0], money(v))
	}
	path := smooth(line)
	fmt.Fprintf(&svg, `<path class="cc-area" d="%sV1000H%.1fz"/><path class="cc-line" d="%s"/>`, path, line[0][0], path)

	for _, dep := range d.Deploys {
		if at := x(dep.OccurredAt); at >= 0 && at <= 100 {
			fmt.Fprintf(&plot, `<i class="cc-tick" style="left:%.2f%%" data-tip="%s"></i>`, at, esc(deployRef(&dep)+" "+deployTitle(&dep)))
		}
	}
	for _, sp := range d.Spikes {
		i := int(spend.Day(sp.Spike.PeriodStart).Sub(d.First).Hours() / 24)
		if i < 0 || i >= n {
			continue
		}
		fmt.Fprintf(&plot, `<a class="f-mark" href="%s" style="left:%.2f%%;top:%.2f%%;--x:%.0f" aria-label="Open the spike on %s"></a>`,
			esc(base+"/anomalies/"+sp.Spike.ID.String()), mid(i), y(d.Daily[i]), mid(i), esc(day(sp.Spike.PeriodStart, sp.Spike.Granularity)))
	}
	for _, i := range []int{0, n / 2, n - 1} {
		fmt.Fprintf(&plot, `<span class="cc-x" style="left:%.2f%%">%s</span>`, mid(i), d.First.AddDate(0, 0, i).Format("Jan 2"))
	}
	return template.HTML(fmt.Sprintf(`<div class="cost-chart" role="group" aria-label="%s spend per day over %d days, with its spikes marked" data-scrub="%s">`+
		`<div class="cc-y">%s</div><div class="cc-plot"><svg viewBox="0 0 1000 1000" preserveAspectRatio="none" aria-hidden="true">%s%s</svg>%s</div><div class="cc-end">%s</div></div>`,
		esc(d.Name), n, scrub.attr(), axis.String(), heatDefs("c", 10*y(d.Service.Normal), 10*y(top)), svg.String(), plot.String(), right.String()))
}
