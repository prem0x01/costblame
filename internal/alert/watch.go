package alert

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

const (
	day = 24 * time.Hour

	lookback     = 120 * day // longer than any spike stays flagged
	baselineDays = 14        // days before a spike that say what was normal

	// graceForCause is how long deploys and their details get to arrive before a
	// spike is announced as having no clear cause.
	graceForCause = 30 * time.Minute
	// failingFor keeps a single hiccup quiet: checks are retried within minutes.
	failingFor = 30 * time.Minute

	watchEvery = time.Minute
)

// Rules say which alerts are wanted besides "this deploy probably did it".
type Rules struct {
	Unexplained bool    // spikes no deploy explains
	MinExtraUSD float64 // ...that cost at least this much more than a usual day
	Over        bool    // an alerted spike has ended
	CheckFailed bool    // the bill can no longer be read
}

// Health is how reading the bill is going.
type Health struct {
	Worked       bool      // it has worked before, so failing is news
	LastSuccess  time.Time // zero if unknown
	FailingSince time.Time // zero while it works
	Reason       string
}

// Watcher raises the alerts that no single deploy triggers, and drives delivery.
type Watcher struct {
	store  Store
	out    *Outbox
	rules  func() Rules
	health func() Health
	now    func() time.Time

	// Explain, if set, writes an explanation for a spike with no clear cause. It
	// may return nothing.
	Explain func(context.Context, models.CostSnapshot) models.Narrative
}

// NewWatcher returns a Watcher that raises alerts through out.
func NewWatcher(store Store, out *Outbox, rules func() Rules, health func() Health) *Watcher {
	return &Watcher{store: store, out: out, rules: rules, health: health, now: time.Now}
}

// Run watches until ctx ends.
func (w *Watcher) Run(ctx context.Context) {
	t := time.NewTicker(watchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.out.kick:
		case <-t.C:
			if err := w.Check(ctx); err != nil && ctx.Err() == nil {
				slog.Error("alerts: checking", "err", err)
			}
		}
		w.out.Flush(ctx)
	}
}

// Check raises whatever is due now. Raising is idempotent.
func (w *Watcher) Check(ctx context.Context) error {
	if len(w.out.names()) == 0 {
		return nil
	}
	sent, err := w.store.AlertsSince(ctx, w.now().Add(-lookback))
	if err != nil {
		return err
	}
	rules := w.rules()
	if rules.CheckFailed {
		if err := w.checkHealth(ctx, sent); err != nil {
			return err
		}
	}
	if !rules.Unexplained && !rules.Over {
		return nil
	}
	latest, _, ok, err := w.store.LatestCostDay(ctx)
	if err != nil || !ok {
		return err
	}
	flagged, err := w.store.FlaggedDays(ctx, w.now().Add(-lookback))
	if err != nil {
		return err
	}
	for _, sp := range currentSpikes(flagged, sent) {
		if err := w.checkSpike(ctx, sp, latest, rules); err != nil {
			return err
		}
	}
	return nil
}

func (w *Watcher) checkHealth(ctx context.Context, sent []models.Alert) error {
	h, now := w.health(), w.now().UTC()
	var last models.Alert // the newest word on this
	for _, a := range sent {
		if a.Kind == models.AlertCheckFailed || a.Kind == models.AlertCheckOK {
			last = a
		}
	}
	told := last.Kind == models.AlertCheckFailed
	switch {
	case !told && h.Worked && !h.FailingSince.IsZero() && now.Sub(h.FailingSince) >= failingFor:
		return w.out.Queue(ctx, models.Alert{
			ID: fmt.Sprintf("check-failed:%d", h.FailingSince.Unix()), Kind: models.AlertCheckFailed,
			At: h.FailingSince.UTC(), Since: h.LastSuccess, Reason: h.Reason, URL: "/setup/cost",
		})
	case told && h.FailingSince.IsZero() && h.LastSuccess.After(last.At):
		return w.out.Queue(ctx, models.Alert{ID: "check-ok:" + last.ID, Kind: models.AlertCheckOK, At: now, URL: "/"})
	}
	return nil
}

// spike is a run of days on which one service was flagged. A single unflagged
// day does not end it.
type spike struct {
	Service string
	Days    []models.FlaggedDay // oldest first, never empty
	Alerted bool                // people were told about it
	Closed  bool                // ...and told that it ended
}

func (s spike) first() models.FlaggedDay { return s.Days[0] }
func (s spike) last() models.FlaggedDay  { return s.Days[len(s.Days)-1] }

// currentSpikes returns the latest spike of each service. A day people were
// alerted about belongs to a spike even if later figures no longer flag it.
func currentSpikes(flagged []models.FlaggedDay, sent []models.Alert) []spike {
	byService := map[string][]models.FlaggedDay{}
	var order []string
	add := func(d models.FlaggedDay) {
		if _, seen := byService[d.Service]; !seen {
			order = append(order, d.Service)
		}
		byService[d.Service] = append(byService[d.Service], d)
	}
	for _, d := range flagged {
		add(d)
	}
	for _, a := range sent {
		if a.Spike == nil || a.Kind != models.AlertCause && a.Kind != models.AlertUnexplained {
			continue
		}
		if !slices.ContainsFunc(byService[a.Service], func(d models.FlaggedDay) bool { return d.PeriodStart.Equal(a.Day) }) {
			add(models.FlaggedDay{CostSnapshot: *a.Spike})
		}
	}

	var out []spike
	for _, svc := range order {
		days := byService[svc]
		slices.SortFunc(days, func(a, b models.FlaggedDay) int { return a.PeriodStart.Compare(b.PeriodStart) })
		start := 0
		for i := 1; i < len(days); i++ {
			if days[i].PeriodStart.Sub(days[i-1].PeriodStart) > 2*day {
				start = i
			}
		}
		sp := spike{Service: svc, Days: days[start:]}
		for _, a := range sent {
			if a.Service != svc || a.Day.Before(sp.first().PeriodStart) {
				continue
			}
			switch a.Kind {
			case models.AlertCause, models.AlertUnexplained:
				sp.Alerted = true
			case models.AlertOver:
				sp.Closed = true
			}
		}
		out = append(out, sp)
	}
	return out
}

func (w *Watcher) checkSpike(ctx context.Context, sp spike, latest time.Time, rules Rules) error {
	last := sp.last()
	quiet := latest.Sub(last.PeriodStart) // how far the bill has moved on since
	// Two days must have passed: the newest day may still be incomplete, and a
	// half-read day looks like a recovery.
	ended := quiet >= 2*day

	unexplained := rules.Unexplained && !ended && !sp.Alerted &&
		!last.ScoredAt.IsZero() && w.now().Sub(last.ScoredAt) >= graceForCause &&
		!slices.ContainsFunc(sp.Days, func(d models.FlaggedDay) bool { return d.Decided > 0 })
	over := rules.Over && ended && sp.Alerted && !sp.Closed
	if !unexplained && !over {
		return nil
	}

	f, err := w.figures(ctx, sp, latest)
	if err != nil {
		return err
	}
	a := models.Alert{At: w.now().UTC(), Service: sp.Service, Day: last.PeriodStart.UTC(), NormalUSD: f.normal,
		URL: "/anomalies/" + last.ID.String()}
	key := ":" + sp.Service + ":" + last.PeriodStart.UTC().Format("2006-01-02")
	if unexplained {
		a.ExtraUSD = last.AmountUSD - f.normal
		if a.ExtraUSD <= 0 || a.ExtraUSD < rules.MinExtraUSD {
			return nil
		}
		snap := last.CostSnapshot
		a.ID, a.Kind, a.Spike, a.Suspects = "unexplained"+key, models.AlertUnexplained, &snap, last.Suspects
		if w.Explain != nil {
			n := w.Explain(ctx, snap)
			a.Narrative, a.NarrativeBy = n.Text, n.By
		}
		return w.out.Queue(ctx, a)
	}
	a.ID, a.Kind = "over"+key, models.AlertOver
	a.Since = sp.first().PeriodStart.UTC()
	a.Days = int(last.PeriodStart.Sub(sp.first().PeriodStart)/day) + 1
	a.ExtraUSD, a.NowUSD = f.extra, f.now
	// More than half of the rise is still there: it was absorbed, not fixed.
	a.Settled = f.now > f.normal+(last.AmountUSD-f.normal)/2 && last.AmountUSD > f.normal
	return w.out.Queue(ctx, a)
}

type figures struct {
	normal float64 // a usual day before the spike
	extra  float64 // spent above that while it lasted
	now    float64 // the newest day that is certainly complete
}

func (w *Watcher) figures(ctx context.Context, sp spike, latest time.Time) (figures, error) {
	first, last := sp.first().PeriodStart, sp.last().PeriodStart
	snaps, err := w.store.CostSnapshotsByService(ctx, sp.Service, first.Add(-baselineDays*day).UTC(), latest.Add(day).UTC())
	if err != nil {
		return figures{}, err
	}
	var f figures
	var before []float64
	complete := latest.Add(-day)
	for _, s := range snaps {
		if s.PeriodStart.Before(first) && !s.IsAnomaly {
			before = append(before, s.AmountUSD)
		}
		if s.PeriodStart.Equal(complete) {
			f.now = s.AmountUSD // no row for a day means nothing was spent
		}
	}
	f.normal = sp.first().PrevAmountUSD
	if n := len(before); n > 0 {
		slices.Sort(before)
		f.normal = (before[(n-1)/2] + before[n/2]) / 2
	}
	for _, s := range snaps {
		if !s.PeriodStart.Before(first) && !s.PeriodStart.After(last) {
			f.extra += max(0, s.AmountUSD-f.normal)
		}
	}
	return f, nil
}
