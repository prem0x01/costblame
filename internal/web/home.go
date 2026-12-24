package web

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/internal/spend"
	"github.com/prem0x01/costblame/pkg/models"
)

const (
	homeSpikes  = 6  // spikes listed on the home page
	spendDays   = 30 // days of spend on the home page
	topServices = 6  // services listed by name; the rest are summed
)

// homeData backs templates/pages/home.html.
//
// The page shows only what is true of this install. Until something real has
// been collected that is the setup guide and nothing else: a wall of zeros tells
// a new user nothing. Every count is an exact COUNT from the store.
type homeData struct {
	pageBase
	Guide *setupGuide // the steps left to do; nil once both connections work
	Fresh bool        // nothing collected yet: the guide is the whole page

	CostError string    // the bill was readable before and now is not
	Checked   time.Time // last successful look at the bill; zero if unknown

	Spend *spendView // nil until there is spend to show
	Field *fieldView // the same days by service; nil until there are enough of them

	Total      int // spikes ever flagged
	Unblamed   int
	Candidates int
	Resolved   int
	Confirmed  int

	Open      []spikeCard
	OpenCount int
	Tally     spend.Tally // what the open spikes cost, now and so far
	Month     *spend.Month
}

// ---- the setup guide ----

type guideStep struct {
	Num    int
	Title  string
	Text   string
	State  string // done, current, todo
	Detail string // what was found, once done
	URL    string
	Action string
}

type setupGuide struct {
	Done, Total int
	Steps       []guideStep
	CanEdit     bool
}

func sourceTitle(name string) string {
	if s, ok := sourceByName(name); ok {
		return s.Title
	}
	return name
}

// connectedSources names the deploy sources that work, for people.
func connectedSources(st live.Status) string {
	var names []string
	for _, s := range st.Sources {
		if s.Connected() {
			names = append(names, sourceTitle(s.Name))
		}
	}
	return strings.Join(names, ", ")
}

// newGuide lays out the steps. cost and deploys say which are done.
func newGuide(st live.Status, cost, deploys, canEdit bool) *setupGuide {
	g := &setupGuide{Total: 2, CanEdit: canEdit, Steps: []guideStep{
		{Num: 1, Title: "Connect your cloud bill", URL: "/setup/cost", Action: "Connect AWS",
			Text: "Give costblame read-only access to AWS Cost Explorer, so it can learn what each service normally costs."},
		{Num: 2, Title: "Connect where you deploy", URL: "/setup/deploys", Action: "Connect deploys",
			Text: "Tell GitHub, GitLab or ArgoCD to notify costblame when something ships."},
		{Num: 3, Title: "costblame takes it from here",
			Text: "When a service starts costing more than usual, you get the deploy that most likely did it."},
	}}
	for i, done := range []bool{cost, deploys} {
		s := &g.Steps[i]
		switch {
		case done:
			s.State = "done"
			g.Done++
		case i == 0 || cost:
			s.State = "current"
		default:
			s.State = "todo"
		}
	}
	g.Steps[2].State = "todo"
	if cost {
		g.Steps[0].Detail = "Reading your AWS bill"
	}
	if deploys {
		g.Steps[1].Detail = connectedSources(st) + " connected"
	}
	return g
}

// ---- spend ----

type spendDay struct {
	Day    time.Time
	USD    float64
	Spikes []string // services flagged that day
}

type serviceSpend struct {
	Name  string
	USD   float64
	Share float64 // of the largest service, for the bar
}

// spendView is the last 30 days of spend: by day for the chart, by service for
// the list beside it.
type spendView struct {
	Days     []spendDay
	Services []serviceSpend // largest first
	Other    serviceSpend   // everything past topServices, summed
	OtherN   int
	Count    int // services with any spend
	Total    float64
	PerDay   float64
	Latest   spendDay
}

// AnySpike reports whether the chart needs its "spike" legend entry.
func (v *spendView) AnySpike() bool {
	for _, d := range v.Days {
		if len(d.Spikes) > 0 {
			return true
		}
	}
	return false
}

// newSpendView sums rows by day and by service; nil when nothing was spent.
func newSpendView(rows []models.ServiceDay) *spendView {
	byDay := map[time.Time]*spendDay{}
	bySvc := map[string]float64{}
	v := &spendView{}
	for _, r := range rows {
		k := r.Day.UTC().Truncate(24 * time.Hour)
		d := byDay[k]
		if d == nil {
			d = &spendDay{Day: k}
			byDay[k] = d
		}
		d.USD += r.USD
		if r.Spike {
			d.Spikes = append(d.Spikes, r.Service)
		}
		if r.USD > 0 {
			bySvc[r.Service] += r.USD
		}
		v.Total += r.USD
	}
	if len(bySvc) == 0 {
		return nil
	}
	for _, d := range byDay {
		v.Days = append(v.Days, *d)
	}
	sort.Slice(v.Days, func(i, j int) bool { return v.Days[i].Day.Before(v.Days[j].Day) })
	v.Latest = v.Days[len(v.Days)-1]
	v.PerDay = v.Total / float64(len(v.Days))

	for name, usd := range bySvc {
		v.Services = append(v.Services, serviceSpend{Name: name, USD: usd})
	}
	sort.Slice(v.Services, func(i, j int) bool {
		a, b := v.Services[i], v.Services[j]
		return a.USD > b.USD || a.USD == b.USD && a.Name < b.Name
	})
	v.Count = len(v.Services)
	largest := v.Services[0].USD
	if v.Count > topServices {
		for _, s := range v.Services[topServices:] {
			v.Other.USD += s.USD
			v.OtherN++
		}
		v.Services = v.Services[:topServices]
		v.Other.Share = min(v.Other.USD/largest, 1)
	}
	for i := range v.Services {
		v.Services[i].Share = v.Services[i].USD / largest
	}
	return v
}

// recentSpend is the last 30 days of spend.
func (h *Handler) recentSpend(r *http.Request) (*spendView, error) {
	rows, err := h.store.SpendSince(r.Context(), spend.Day(time.Now()).AddDate(0, 0, -spendDays))
	if err != nil {
		return nil, err
	}
	return newSpendView(rows), nil
}

// foundView is what the last 30 days held, for the page that connects the bill.
type foundView struct {
	Count, Running int
	Extra          float64
}

// foundSpikes adds up the spikes of the last 30 days; nil if that can't be read.
func (h *Handler) foundSpikes(r *http.Request) *foundView {
	list, err := h.store.ListAnomalies(r.Context(), models.AnomalyFilter{Limit: followMax})
	if err != nil {
		return nil
	}
	from := spend.Day(time.Now()).AddDate(0, 0, -spendDays)
	list = slices.DeleteFunc(list, func(a models.AnomalySummary) bool { return a.PeriodStart.Before(from) })
	rows, err := h.spendFor(r, from, list)
	if err != nil {
		return nil
	}
	series := spend.NewSeries(rows)
	tracked := make([]spend.Tracked, len(list))
	for i, a := range list {
		tracked[i] = spend.Tracked{Snap: a.CostSnapshot, Course: series.Course(a.CostSnapshot)}
	}
	t := spend.Add(tracked)
	return &foundView{Count: len(list), Running: t.Running, Extra: t.Extra}
}

// ---- open spikes ----

const (
	followMax  = 500 // spikes followed at once
	followDays = 400 // how far back spend is read to follow an old one
	trendDays  = 10  // days before a spike on its small chart...
	trendAfter = 14  // ...and after
)

// spikeCard is one open spike: the spike, its best suspect and how it went on.
type spikeCard struct {
	Spike     models.AnomalySummary
	Course    spend.Course
	Top       *models.BlameEdge // the confirmed suspect, or the best not ruled out; nil if none
	Suspects  int
	NoDeploys bool // no deploy tool is connected, so nothing could be suspected
	Trend     trend
}

// openStates are the spike states someone may still need to act on.
var openStates = []models.AnomalyState{models.AnomalyStateCandidates, models.AnomalyStateResolved, models.AnomalyStateUnblamed}

// followedStates are the spikes that may be open. One whose cause is known, or
// whose suspects were all ruled out, is open for as long as it costs money: a
// verdict does not make the bill go down. Closing a spike does take it off.
var followedStates = append([]models.AnomalyState{models.AnomalyStateConfirmed, models.AnomalyStateDismissed}, openStates...)

func isOpen(s models.AnomalyState, c spend.Course) bool {
	return slices.Contains(openStates, s) || c.Running() && s != models.AnomalyStateClosed
}

// spendFor reads spend from the given day on, or from longer ago if that is what
// following the spikes takes.
func (h *Handler) spendFor(r *http.Request, from time.Time, spikes []models.AnomalySummary) ([]models.ServiceDay, error) {
	for _, a := range spikes {
		if d := spend.Day(a.PeriodStart).AddDate(0, 0, -spend.NormalDays); d.Before(from) {
			from = d
		}
	}
	if oldest := spend.Day(time.Now()).AddDate(0, 0, -followDays); from.Before(oldest) {
		from = oldest
	}
	return h.store.SpendSince(r.Context(), from)
}

// openSpikes picks the open spikes, adds up what they cost and builds cards for
// the first few: those still running, then the rest, newest first.
func (h *Handler) openSpikes(r *http.Request, spikes []models.AnomalySummary, series *spend.Series) (cards []spikeCard, count int, tally spend.Tally) {
	var tracked []spend.Tracked
	for _, a := range spikes {
		c := series.Course(a.CostSnapshot)
		if !isOpen(a.State, c) {
			continue
		}
		tracked = append(tracked, spend.Tracked{Snap: a.CostSnapshot, Course: c})
		cards = append(cards, spikeCard{Spike: a, Course: c, Suspects: a.Edges.Total(), Trend: newTrend(series, a.CostSnapshot, c)})
	}
	sort.SliceStable(cards, func(i, j int) bool { return cards[i].Course.Running() && !cards[j].Course.Running() })
	count = len(cards)
	cards = cards[:min(count, homeSpikes)]
	for i := range cards {
		if edges, err := h.store.BlameEdgesBySnapshot(r.Context(), cards[i].Spike.ID); err == nil {
			cards[i].Top = mainSuspect(edges)
		}
	}
	return cards, count, spend.Add(tracked)
}

// trend is the small chart of a service's spend around a spike.
type trend struct {
	USD      []float64
	From, To int // the spike's days within USD; From < 0 without a spike
}

func newTrend(series *spend.Series, snap models.CostSnapshot, c spend.Course) trend {
	at := spend.Day(snap.PeriodStart)
	first, usd := series.Daily(snap.Service, at.AddDate(0, 0, -trendDays), at.AddDate(0, 0, trendAfter+1))
	t := trend{USD: usd, From: int(at.Sub(first).Hours() / 24)}
	t.To = min(t.From+int(c.Until().Sub(at).Hours()/24), len(usd))
	return t
}

// Home handles GET /.
func (h *Handler) Home(w http.ResponseWriter, r *http.Request) {
	if h.setup == nil && !h.status.Ready() {
		http.Redirect(w, r, "/setup", http.StatusFound)
		return
	}
	anomalies, err := h.store.AnomalyStateCounts(r.Context())
	if err != nil {
		http.Error(w, "counting spikes", http.StatusInternalServerError)
		return
	}
	edges, err := h.store.BlameStatusCounts(r.Context())
	if err != nil {
		http.Error(w, "counting suspects", http.StatusInternalServerError)
		return
	}
	spikes, err := h.store.ListAnomalies(r.Context(), models.AnomalyFilter{States: followedStates, Limit: followMax})
	if err != nil {
		http.Error(w, "fetching spikes", http.StatusInternalServerError)
		return
	}
	today := spend.Day(time.Now())
	from := today.AddDate(0, 0, -spendDays)
	rows, err := h.spendFor(r, time.Date(today.Year(), today.Month()-2, 1, 0, 0, 0, 0, time.UTC), spikes)
	if err != nil {
		http.Error(w, "reading spend", http.StatusInternalServerError)
		return
	}
	series := spend.NewSeries(rows)
	for len(rows) > 0 && rows[0].Day.Before(from) { // oldest first
		rows = rows[1:]
	}
	view := newSpendView(rows)
	d := homeData{
		pageBase:   h.base(r, "home"),
		Spend:      view,
		Unblamed:   anomalies[models.AnomalyStateUnblamed],
		Candidates: anomalies[models.AnomalyStateCandidates],
		Resolved:   edges[models.BlameStatusResolved],
		Confirmed:  edges[models.BlameStatusConfirmed],
	}
	for _, n := range anomalies {
		d.Total += n
	}
	if m, ok := series.Month(); ok {
		d.Month = &m
	}
	d.Open, d.OpenCount, d.Tally = h.openSpikes(r, spikes, series)
	d.Field = newField(rows, d.Open)

	if h.setup != nil {
		st := h.setup.Status(r.Context())
		d.Checked = st.Cost.LastSuccess
		// Stored spend proves the bill was readable, which keeps an established
		// install off the first-run guide while it restarts or AWS has a bad day.
		hasData := view != nil || d.Total > 0
		cost, deploys := st.Cost.Connected() || hasData, st.AnySourceConnected()
		if !cost || !deploys {
			d.Guide = newGuide(st, cost, deploys, h.canEdit(r))
		}
		for i := range d.Open {
			d.Open[i].NoDeploys = !deploys
		}
		if hasData {
			d.CostError = st.Cost.LastError
		}
		d.Fresh = d.Guide != nil && !hasData
	}
	h.templates.renderPage(w, "home.html", d)
}
