package spend

import (
	"math"
	"testing"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

// Tuesday 1 December 2026.
var d0 = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func rows(service string, from time.Time, usd ...float64) []models.ServiceDay {
	var out []models.ServiceDay
	for i, u := range usd {
		out = append(out, models.ServiceDay{Service: service, Day: from.AddDate(0, 0, i), USD: u})
	}
	return out
}

func flat(n int, usd float64) []float64 {
	out := make([]float64, n)
	for i := range out {
		out[i] = usd
	}
	return out
}

func snap(service string, start time.Time, usd, prev float64) models.CostSnapshot {
	return models.CostSnapshot{Service: service, PeriodStart: start, PeriodEnd: start.AddDate(0, 0, 1), AmountUSD: usd, PrevAmountUSD: prev, IsAnomaly: true}
}

func TestCourse(t *testing.T) {
	for _, tc := range []struct {
		name  string
		after []float64 // days after a jump from 100 to 300
		state State
		days  int
		extra float64
		cur   float64
	}{
		{"nothing after it yet", nil, New, 1, 200, 200},
		{"still up", []float64{290, 310}, Running, 3, 600, 210},
		{"only the newest day is lower", []float64{300, 100}, Easing, 2, 400, 200},
		{"back down for two days", []float64{300, 110, 100}, Over, 2, 400, 200},
		{"a quiet weekend is not the end", []float64{300, 150, 150, 300}, Running, 5, 700, 200},
		{"a later spike is another one", append(append([]float64{}, flat(7, 100)...), 300, 300), Over, 1, 200, 200},
		{"settling just above half is still up", []float64{201, 201, 201}, Running, 4, 503, 101},
		{"cheaper than before counts as nothing, not as savings", []float64{20, 20}, Over, 1, 200, 200},
	} {
		s := NewSeries(rows("x", d0, append(append(flat(14, 100), 300), tc.after...)...))
		c := s.Course(snap("x", d0.AddDate(0, 0, 14), 300, 100))
		if c.State != tc.state || c.Days != tc.days || math.Abs(c.Extra-tc.extra) > 0.01 || math.Abs(c.Current-tc.cur) > 0.01 || c.Normal != 100 {
			t.Errorf("%s: %+v, want %s, %d days, extra %v, current %v", tc.name, c, tc.state, tc.days, tc.extra, tc.cur)
		}
		if tc.state == Over && !c.End.Equal(d0.AddDate(0, 0, 14+tc.days)) {
			t.Errorf("%s: ended on %v", tc.name, c.End)
		}
	}
}

func TestCourse_NormalIgnoresEarlierSpikes(t *testing.T) {
	r := rows("x", d0, 100, 100, 100, 900, 900, 900, 900, 400)
	for i := 3; i < 7; i++ {
		r[i].Spike = true
	}
	if c := NewSeries(r).Course(snap("x", d0.AddDate(0, 0, 7), 400, 900)); c.Normal != 100 {
		t.Errorf("normal = %v, want 100", c.Normal)
	}
	// Too little history: the day before has to do.
	if c := NewSeries(rows("x", d0, 40, 90)).Course(snap("x", d0.AddDate(0, 0, 1), 90, 40)); c.Normal != 40 || c.Extra != 50 {
		t.Errorf("without history: %+v", c)
	}
}

// A service that stops being billed has no rows at all after that; the days are
// known from the other services.
func TestCourse_NoRowsMeansNothingWasSpent(t *testing.T) {
	s := NewSeries(append(rows("x", d0, append(flat(14, 100), 300)...), rows("y", d0, flat(20, 5)...)...))
	if c := s.Course(snap("x", d0.AddDate(0, 0, 14), 300, 100)); c.State != Over || c.Now != 0 {
		t.Errorf("%+v", c)
	}
}

func TestAdd_CountsMoneyOnce(t *testing.T) {
	// 100 a day, a jump to 200, then a second jump to 500 while the first lasts.
	r := rows("x", d0, append(flat(14, 100), 200, 200, 500, 500)...)
	r[14].Spike, r[16].Spike = true, true
	r = append(r, rows("y", d0, append(flat(14, 10), 50, 10, 10, 10)...)...)
	r[14+18].Spike = true
	s := NewSeries(r)
	var list []Tracked
	for _, sn := range []models.CostSnapshot{snap("x", d0.AddDate(0, 0, 16), 500, 200), snap("y", d0.AddDate(0, 0, 14), 50, 10), snap("x", d0.AddDate(0, 0, 14), 200, 100)} {
		list = append(list, Tracked{sn, s.Course(sn)})
	}
	got := Add(list)
	// x: 100+100+400+400 once, y: 40 and over.
	if got.Running != 2 || got.PerDay != 400 || got.Extra != 1040 {
		t.Errorf("%+v, want 2 running, 400 a day, 1040 in total", got)
	}
}

func TestMonth(t *testing.T) {
	// All of November, and December up to the 10th, whose bill is half finished.
	r := append(rows("x", d0.AddDate(0, -1, 0), flat(30, 10)...), rows("x", d0, append(flat(9, 20), 5)...)...)
	m, ok := NewSeries(r).Month()
	if !ok || m.SoFar != 185 || m.DaysLeft != 21 || m.Last != 300 {
		t.Fatalf("%+v %v", m, ok)
	}
	if want := 180.0 + 20*22; m.Forecast != want {
		t.Errorf("forecast %v, want %v: the unfinished day must not drag it down", m.Forecast, want)
	}

	if _, ok := NewSeries(rows("x", d0.AddDate(0, 0, 3), flat(10, 5)...)).Month(); ok {
		t.Error("a month whose first days were never read can't be totalled")
	}
	if m, ok := NewSeries(rows("x", d0.AddDate(0, 0, -10), flat(15, 5)...)).Month(); !ok || m.Last != 0 {
		t.Errorf("last month is incomplete, so there is nothing to compare with: %+v %v", m, ok)
	}
	// The last day of the month: nothing is left to forecast.
	if m, ok := NewSeries(rows("x", d0, flat(31, 10)...)).Month(); !ok || m.DaysLeft != 0 || m.Forecast != 310 {
		t.Errorf("%+v %v", m, ok)
	}
	if _, ok := NewSeries(nil).Month(); ok {
		t.Error("no data, no month")
	}
}

func TestServices(t *testing.T) {
	// Two full weeks and an unfinished newest day.
	r := append(rows("big", d0, append(flat(7, 100), append(flat(7, 150), 1)...)...), rows("small", d0, flat(15, 2)...)...)
	r[8].Spike = true
	got := NewSeries(append(r, rows("free", d0, 0, 0)...)).Services()
	if len(got) != 2 || got[0].Name != "big" || got[1].Name != "small" {
		t.Fatalf("%+v", got)
	}
	b := got[0]
	if b.Week != 1050 || b.PrevWeek != 700 || !b.HasPrev || b.Change() != 350 || b.Spikes != 1 || b.Latest != 1 || len(b.Daily) != 15 {
		t.Errorf("%+v", b)
	}
	if v := NewSeries(rows("x", d0, flat(10, 1)...)).Service("x"); v.HasPrev {
		t.Error("ten days can't hold two weeks")
	}
}

func TestWeek(t *testing.T) {
	mon := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	r := append(rows("x", mon.AddDate(0, 0, -7), append(flat(7, 10), append(flat(7, 30), 1)...)...), rows("y", mon.AddDate(0, 0, -7), flat(15, 5)...)...)
	r[9].Spike = true
	w, ok := NewSeries(r).Week()
	if !ok || !w.Start.Equal(mon) || w.Total != 245 || w.Prev != 105 || len(w.Movers) != 1 || w.Movers[0] != (Mover{"x", 210, 70}) || len(w.NewSpikes) != 1 {
		t.Errorf("%+v %v", w, ok)
	}
	// Up to Sunday only: Sunday may be unfinished, so the week before is newest.
	w, ok = NewSeries(r[:14]).Week()
	if !ok || !w.Start.Equal(mon.AddDate(0, 0, -7)) || w.HasPrev || w.Movers != nil {
		t.Errorf("%+v %v", w, ok)
	}
	if _, ok := NewSeries(rows("x", mon, 1, 2, 3)).Week(); ok {
		t.Error("three days are not a week")
	}
}
