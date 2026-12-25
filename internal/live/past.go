package live

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/internal/spend"
	"github.com/prem0x01/costblame/pkg/models"
)

const (
	// lookBackDays is how far back spikes are looked for: on a new connection, and
	// after a time in which costblame wasn't running.
	lookBackDays = 30
	// settleDays are judged again on later checks, because AWS keeps adding to a
	// day's bill after the day is over.
	settleDays = 2
)

// judgeFrom is the first day to look for spikes in when checking the bill for
// the day `day`. through is the newest day checked before; zero means never.
func judgeFrom(day, through time.Time) time.Time {
	from := day.AddDate(0, 0, -settleDays)
	if next := spend.Day(through).AddDate(0, 0, 1); next.Before(from) {
		from = next
	}
	if oldest := day.AddDate(0, 0, 1-lookBackDays); from.Before(oldest) {
		from = oldest
	}
	return from
}

// savePast stores the days before `day`, which were judged from the day `from` on,
// and remembers how far spend was checked.
func (m *Manager) savePast(ctx context.Context, source string, history, current []models.CostSnapshot, from, day time.Time) error {
	flagged, err := m.store.FlaggedDays(ctx, from)
	if err != nil {
		return err
	}
	known := map[uuid.UUID]bool{}
	for _, f := range flagged {
		known[f.ID] = true
	}
	if err := m.store.SaveCostHistory(ctx, history); err != nil {
		return err
	}
	if err := m.closePast(ctx, history, current, known, day); err != nil {
		return err
	}
	if !complete(history, from) {
		return nil
	}
	return m.store.SetCheckedThrough(ctx, source, day)
}

// complete reports whether the bill reaches back to the start of the window that
// was asked for, and covers the days to judge, which begin at from. Right after Cost Explorer is turned on it is empty, and then AWS
// takes days to fill in earlier months. Until it has, the same days are judged
// again on every check; so are those of an AWS account that is itself that new.
func complete(history []models.CostSnapshot, from time.Time) bool {
	var start, first time.Time
	for _, s := range history {
		if start.IsZero() || s.PeriodStart.Before(start) {
			start = s.PeriodStart
		}
		if s.AmountUSD > 0 && (first.IsZero() || s.PeriodStart.Before(first)) {
			first = s.PeriodStart
		}
	}
	return !first.IsZero() && first.Equal(start) && !start.After(from)
}

// closePast closes the spikes in history that came and went before costblame saw
// them. Nobody can act on those any more. Spikes that still cost money stay open,
// and so do any with a deploy nearby, since that one may be to blame. known are
// the ones found on an earlier check: whether they are closed is up to people.
func (m *Manager) closePast(ctx context.Context, history, current []models.CostSnapshot, known map[uuid.UUID]bool, day time.Time) error {
	var rows []models.ServiceDay
	for _, part := range [][]models.CostSnapshot{history, current} {
		for _, s := range part {
			rows = append(rows, models.ServiceDay{Day: s.PeriodStart, Service: s.Service, USD: s.AmountUSD, Spike: s.IsAnomaly})
		}
	}
	series := spend.NewSeries(rows)
	found, over := 0, 0
	for _, s := range history {
		if !s.IsAnomaly || known[s.ID] || !s.PeriodStart.Before(day.AddDate(0, 0, -settleDays)) {
			continue
		}
		found++
		if series.Course(s).Running() {
			continue
		}
		deploys, err := m.store.DeploysBetween(ctx, s.PeriodStart.Add(-correlate.CandidateWindow), s.PeriodEnd)
		if err != nil {
			return err
		}
		if len(deploys) > 0 {
			continue
		}
		if err := m.store.CloseSpike(ctx, models.Closure{SnapshotID: s.ID, Reason: models.ClosedPast, By: "costblame", At: time.Now()}); err != nil {
			return err
		}
		over++
	}
	if found > 0 {
		slog.Info("found spikes in earlier spend", "spikes", found, "already_over", over)
	}
	return nil
}
