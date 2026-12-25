// Package spend works out what daily spend means: what a spike has cost so far
// and whether it is over, how services are trending, and where the month is
// heading. It only does arithmetic, so pages and alerts give the same figures.
package spend

import (
	"slices"
	"sort"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

const (
	day = 24 * time.Hour

	// NormalDays is how many days before a spike say what was normal.
	NormalDays = 14
	weekDays   = 7

	// downToEnd is how many days in a row a cost must stay down before a spike
	// counts as over. The newest day alone can't say: its bill may be unfinished.
	downToEnd = 2
	// downForGood is when it is over whatever happens later. Before that, a cost
	// that climbs back (after a quiet weekend, say) is still the same spike.
	downForGood = 7
)

// Series is daily spend by service. A day a service has no figure for, within
// the days on record, means it cost nothing.
type Series struct {
	first, last time.Time
	usd         map[string]map[time.Time]float64
	flagged     map[string]map[time.Time]bool
	read        map[time.Time]bool // days with any figure at all
}

// NewSeries sums rows by service and day.
func NewSeries(rows []models.ServiceDay) *Series {
	s := &Series{usd: map[string]map[time.Time]float64{}, flagged: map[string]map[time.Time]bool{}, read: map[time.Time]bool{}}
	for _, r := range rows {
		d := Day(r.Day)
		if s.usd[r.Service] == nil {
			s.usd[r.Service], s.flagged[r.Service] = map[time.Time]float64{}, map[time.Time]bool{}
		}
		s.usd[r.Service][d] += r.USD
		if r.Spike {
			s.flagged[r.Service][d] = true
		}
		s.read[d] = true
		if s.first.IsZero() || d.Before(s.first) {
			s.first = d
		}
		if d.After(s.last) {
			s.last = d
		}
	}
	return s
}

// Day is the UTC day t falls on.
func Day(t time.Time) time.Time { return t.UTC().Truncate(day) }

// Latest is the newest day on record; zero if there is none. AWS may still be
// adding to it.
func (s *Series) Latest() time.Time { return s.last }

// sum adds up a service's spend over [from, to), or everything's if service is "".
func (s *Series) sum(service string, from, to time.Time) float64 {
	t := 0.0
	for name, days := range s.usd {
		if service != "" && name != service {
			continue
		}
		for d := from; d.Before(to); d = d.Add(day) {
			t += days[d]
		}
	}
	return t
}

// covers reports whether the bill was read for every day of [from, to).
func (s *Series) covers(from, to time.Time) bool {
	for d := from; d.Before(to); d = d.Add(day) {
		if !s.read[d] {
			return false
		}
	}
	return true
}

// normal is the median ordinary day of [from, to): spikes don't count. ok is
// false with fewer than two such days.
func (s *Series) normal(service string, from, to time.Time) (float64, bool) {
	if from.Before(s.first) {
		from = s.first
	}
	var v []float64
	for d := from; d.Before(to); d = d.Add(day) {
		if s.read[d] && !s.flagged[service][d] {
			v = append(v, s.usd[service][d])
		}
	}
	if len(v) < 2 {
		return 0, false
	}
	return median(v), true
}

func median(v []float64) float64 {
	slices.Sort(v)
	n := len(v)
	return (v[(n-1)/2] + v[n/2]) / 2
}

// ---- how a spike went on ----

// State is where a spike stands now, by its cost alone.
type State string

const (
	New     State = "new"     // no later day is on record
	Running State = "running" // the cost is still up
	Easing  State = "easing"  // only the newest day is lower, which may not last
	Over    State = "over"    // the cost came back down
)

// Course is what happened to a service's cost from a spike on.
type Course struct {
	Normal  float64 // an ordinary day before it
	State   State
	Days    int       // how long it lasted, or has lasted
	Extra   float64   // spent above normal over those days
	Current float64   // extra on the newest day it was still up
	Now     float64   // the newest day's cost
	Latest  time.Time // ...and which day that is
	End     time.Time // Over: the first day back down
}

// Running reports whether the spike still costs money.
func (c Course) Running() bool { return c.State != Over }

// Until is the end of the last day the spike lasted.
func (c Course) Until() time.Time {
	if c.State == Over {
		return c.End
	}
	return c.Latest.Add(day)
}

// Course follows a spike that began on the day of snap.
func (s *Series) Course(snap models.CostSnapshot) Course {
	if snap.Granularity == models.GranularityHourly { // from an older version; judge its day
		return s.Follow(snap.Service, snap.PeriodStart, s.usd[snap.Service][Day(snap.PeriodStart)], snap.PrevAmountUSD*24)
	}
	return s.Follow(snap.Service, snap.PeriodStart, snap.AmountUSD, snap.PrevAmountUSD)
}

// Follow is Course for a spike known by its first day, its height, and what the
// day before cost, which stands in for normal when there is too little history.
//
// A day counts as "still up" while more than half of the rise is left.
func (s *Series) Follow(service string, start time.Time, height, before float64) Course {
	start = Day(start)
	c := Course{Normal: before, State: New, Days: 1, Now: height, Latest: start}
	if n, ok := s.normal(service, start.AddDate(0, 0, -NormalDays), start); ok {
		c.Normal = n
	}
	extra := func(usd float64) float64 { return max(0, usd-c.Normal) }
	c.Extra, c.Current = extra(height), extra(height)
	line := c.Normal + (height-c.Normal)/2

	down, dip := 0, 0.0 // the current run of days back down, and their extra
	for d := start.Add(day); !d.After(s.last); d = d.Add(day) {
		usd := s.usd[service][d]
		c.Now, c.Latest = usd, d
		if usd <= line {
			down++
			dip += extra(usd)
			if down == downForGood {
				break
			}
			continue
		}
		// Still up, so any dip before this day was part of it.
		c.Extra += dip + extra(usd)
		c.Days += down + 1
		c.Current = extra(usd)
		down, dip = 0, 0
	}
	switch {
	case down >= downToEnd:
		c.State, c.End = Over, start.AddDate(0, 0, c.Days)
		c.Now, c.Latest = s.usd[service][s.last], s.last
	case down == 1:
		c.State = Easing
	case c.Latest.After(start):
		c.State = Running
	}
	return c
}

// Tally adds up several spikes without counting the same money twice: a second
// spike in a service whose first is still going is part of the same extra.
type Tally struct {
	Running int     // spikes still running
	PerDay  float64 // extra per day right now
	Extra   float64 // spent on all of them so far
}

// Tracked is a spike with its course.
type Tracked struct {
	Snap   models.CostSnapshot
	Course Course
}

// Add tallies the spikes, in any order.
func Add(spikes []Tracked) Tally {
	byService := map[string][]Tracked{}
	for _, sp := range spikes {
		byService[sp.Snap.Service] = append(byService[sp.Snap.Service], sp)
	}
	var t Tally
	for _, list := range byService {
		sort.Slice(list, func(i, j int) bool { return list[i].Snap.PeriodStart.Before(list[j].Snap.PeriodStart) })
		var until time.Time
		now := 0.0
		for _, sp := range list {
			if sp.Course.Running() {
				t.Running++
				now = max(now, sp.Course.Current)
			}
			if !Day(sp.Snap.PeriodStart).Before(until) {
				t.Extra += sp.Course.Extra
			}
			if u := sp.Course.Until(); u.After(until) {
				until = u
			}
		}
		t.PerDay += now
	}
	return t
}

// ---- the month ----

// Month is a calendar month's bill so far and where it is heading.
type Month struct {
	Start    time.Time
	SoFar    float64
	Forecast float64 // the whole month, if days keep costing what the last week's did
	DaysLeft int     // days after the newest one on record
	Last     float64 // the month before; 0 when it isn't fully on record
}

// Month is the month of the newest day. ok is false until the whole month so far
// and a full week are on record: anything less would be a guess.
func (s *Series) Month() (m Month, ok bool) {
	if s.last.IsZero() {
		return m, false
	}
	m.Start = time.Date(s.last.Year(), s.last.Month(), 1, 0, 0, 0, 0, time.UTC)
	end := m.Start.AddDate(0, 1, 0)
	week := s.last.AddDate(0, 0, -weekDays)
	if !s.covers(m.Start, s.last) || !s.covers(week, s.last) {
		return m, false
	}
	m.SoFar = s.sum("", m.Start, s.last.Add(day))
	m.DaysLeft = int(end.Sub(s.last)/day) - 1
	m.Forecast = m.SoFar
	if m.DaysLeft > 0 {
		// The newest day may be unfinished, so it is estimated like the days to come.
		rate := s.sum("", week, s.last) / weekDays
		m.Forecast = max(m.SoFar, s.sum("", m.Start, s.last)+rate*float64(m.DaysLeft+1))
	}
	if before := m.Start.AddDate(0, -1, 0); s.covers(before, m.Start) {
		m.Last = s.sum("", before, m.Start)
	}
	return m, true
}

// ---- services ----

// Service is one service's recent spend. Weeks leave out the newest day, whose
// bill may be unfinished.
type Service struct {
	Name     string
	Normal   float64 // an ordinary day over the last 30
	Latest   float64
	Week     float64 // the last 7 full days
	PrevWeek float64 // the 7 before
	HasPrev  bool    // PrevWeek is fully on record
	Month    float64 // the last 30 days
	Daily    []float64
	Spikes   int // days flagged in the last 30
}

// Change is how much more the last week cost than the one before.
func (v Service) Change() float64 { return v.Week - v.PrevWeek }

const monthDays = 30

// Services lists every service that cost anything in the last 30 days, the most
// expensive first.
func (s *Series) Services() []Service {
	var out []Service
	for name := range s.usd {
		if v := s.Service(name); v.Month > 0 {
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		return a.Month > b.Month || a.Month == b.Month && a.Name < b.Name
	})
	return out
}

// Service sums up one service.
func (s *Series) Service(name string) Service {
	from := s.last.AddDate(0, 0, 1-monthDays)
	if from.Before(s.first) {
		from = s.first
	}
	end := s.last.Add(day)
	w1, w0 := s.last.AddDate(0, 0, -weekDays), s.last.AddDate(0, 0, -2*weekDays)
	v := Service{Name: name, Latest: s.usd[name][s.last], Month: s.sum(name, from, end),
		Week: s.sum(name, w1, s.last), PrevWeek: s.sum(name, w0, w1), HasPrev: s.covers(w0, s.last)}
	v.Normal, _ = s.normal(name, from, end)
	for d := from; d.Before(end); d = d.Add(day) {
		v.Daily = append(v.Daily, s.usd[name][d])
		if s.flagged[name][d] {
			v.Spikes++
		}
	}
	return v
}

// ---- a week ----

// Week is a full Monday-to-Sunday week next to the one before.
type Week struct {
	Start     time.Time
	Total     float64
	Prev      float64
	HasPrev   bool
	Movers    []Mover // biggest increase first; increases only
	NewSpikes []string
}

// Mover is a service that cost more than the week before.
type Mover struct {
	Service   string
	USD, Prev float64
}

// minMove keeps small change out of the movers: a rise must be at least this
// share of the week's total.
const minMove = 0.005

// Week is the newest week whose bill is complete: a later day must be on record.
func (s *Series) Week() (w Week, ok bool) {
	if s.last.IsZero() {
		return w, false
	}
	sinceMonday := (int(s.last.Weekday()) + 6) % 7
	w.Start = s.last.AddDate(0, 0, -sinceMonday-weekDays)
	end, prev := w.Start.AddDate(0, 0, weekDays), w.Start.AddDate(0, 0, -weekDays)
	if !s.covers(w.Start, end) {
		return w, false
	}
	w.Total, w.HasPrev = s.sum("", w.Start, end), s.covers(prev, w.Start)
	if w.HasPrev {
		w.Prev = s.sum("", prev, w.Start)
	}
	for name := range s.usd {
		m := Mover{Service: name, USD: s.sum(name, w.Start, end), Prev: s.sum(name, prev, w.Start)}
		if w.HasPrev && m.USD-m.Prev >= max(1, minMove*w.Total) {
			w.Movers = append(w.Movers, m)
		}
		for d := w.Start; d.Before(end); d = d.Add(day) {
			if s.flagged[name][d] {
				w.NewSpikes = append(w.NewSpikes, name)
				break
			}
		}
	}
	sort.Slice(w.Movers, func(i, j int) bool {
		a, b := w.Movers[i], w.Movers[j]
		return a.USD-a.Prev > b.USD-b.Prev || a.USD-a.Prev == b.USD-b.Prev && a.Service < b.Service
	})
	sort.Strings(w.NewSpikes)
	return w, true
}

// Daily is a service's spend for each day of [from, to) on record, and the first
// of those days.
func (s *Series) Daily(service string, from, to time.Time) (first time.Time, usd []float64) {
	first = Day(from)
	if first.Before(s.first) {
		first = s.first
	}
	for d := first; d.Before(to) && !d.After(s.last); d = d.Add(day) {
		usd = append(usd, s.usd[service][d])
	}
	return first, usd
}
