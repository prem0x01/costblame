package web

import (
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/pkg/models"
)

const (
	homeSpikes    = 6   // spike cards on the home page
	openSpikesMax = 500 // open spikes summed for the headline figure
	spendDays     = 30  // days of spend on the home page
	topServices   = 6   // services listed by name; the rest are summed
	sparkLookback = 10 * 24 * time.Hour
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

	Open        []spikeCard
	OpenCount   int
	ExtraPerDay float64 // extra spend across every open spike, per day
	ExtraMonth  float64 // the same, projected over 30 days if it continues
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

// spendRows is each service's spend per day over the last 30 days.
func (h *Handler) spendRows(r *http.Request) ([]models.ServiceDay, error) {
	return h.store.SpendSince(r.Context(), time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -spendDays))
}

func (h *Handler) spend(r *http.Request) (*spendView, error) {
	rows, err := h.spendRows(r)
	if err != nil {
		return nil, err
	}
	return newSpendView(rows), nil
}

// ---- open spikes ----

// spikeCard is one open spike: the spike, its best suspect and its recent spend.
type spikeCard struct {
	Spike     models.AnomalySummary
	Top       *models.BlameEdge // best suspect not dismissed; nil if none
	Suspects  int
	NoDeploys bool // no deploy tool is connected, so nothing could be suspected
	History   []models.CostSnapshot
}

// openStates are the spike states someone may still need to act on.
var openStates = []models.AnomalyState{models.AnomalyStateCandidates, models.AnomalyStateResolved, models.AnomalyStateUnblamed}

// openSpikes lists the open spikes, sums their extra spend and builds cards for
// the newest few.
func (h *Handler) openSpikes(r *http.Request) (cards []spikeCard, count int, perDay, month float64, err error) {
	open, err := h.store.ListAnomalies(r.Context(), models.AnomalyFilter{States: openStates, Limit: openSpikesMax})
	if err != nil {
		return nil, 0, 0, 0, err
	}
	for _, a := range open {
		d := a.DeltaUSD
		if a.Granularity == models.GranularityHourly {
			d *= 24
		}
		if d > 0 {
			perDay += d
			month += monthly(a.CostSnapshot)
		}
	}
	for i, a := range open {
		if i == homeSpikes {
			break
		}
		c := spikeCard{Spike: a, Suspects: a.Edges.Total()}
		if edges, err := h.store.BlameEdgesBySnapshot(r.Context(), a.ID); err == nil {
			for j := range edges {
				if edges[j].Status != models.BlameStatusDismissed {
					c.Top = &edges[j]
					break
				}
			}
		}
		if hist, err := h.store.CostSnapshotsByService(r.Context(), a.Service, a.PeriodStart.Add(-sparkLookback), a.PeriodEnd); err == nil {
			c.History = withSpike(hist, a.CostSnapshot)
		}
		cards = append(cards, c)
	}
	return cards, len(open), perDay, month, nil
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
	rows, err := h.spendRows(r)
	if err != nil {
		http.Error(w, "reading spend", http.StatusInternalServerError)
		return
	}
	spend := newSpendView(rows)
	d := homeData{
		pageBase:   h.base(r, "home"),
		Spend:      spend,
		Unblamed:   anomalies[models.AnomalyStateUnblamed],
		Candidates: anomalies[models.AnomalyStateCandidates],
		Resolved:   edges[models.BlameStatusResolved],
		Confirmed:  edges[models.BlameStatusConfirmed],
	}
	for _, n := range anomalies {
		d.Total += n
	}
	if d.Open, d.OpenCount, d.ExtraPerDay, d.ExtraMonth, err = h.openSpikes(r); err != nil {
		http.Error(w, "fetching open spikes", http.StatusInternalServerError)
		return
	}
	d.Field = newField(rows, d.Open)

	if h.setup != nil {
		st := h.setup.Status(r.Context())
		d.Checked = st.Cost.LastSuccess
		// Stored spend proves the bill was readable, which keeps an established
		// install off the first-run guide while it restarts or AWS has a bad day.
		hasData := spend != nil || d.Total > 0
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
