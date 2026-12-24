package sqlite_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/pkg/models"
)

func TestCloseAndReopenSpike(t *testing.T) {
	ctx, s := context.Background(), newTestStore(t)
	spike, ordinary := anomalyDay(t, s, 0, true), anomalyDay(t, s, 1, false)
	at := time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)
	c := models.Closure{SnapshotID: spike.ID, Reason: models.ClosedPlanned, Note: "Load test", By: "priya", At: at}

	for _, id := range []uuid.UUID{ordinary.ID, uuid.New()} {
		bad := c
		bad.SnapshotID = id
		if err := s.CloseSpike(ctx, bad); !errors.Is(err, sql.ErrNoRows) {
			t.Errorf("closing something that is no spike: %v", err)
		}
	}
	if got, err := s.SpikeClosure(ctx, spike.ID); got != nil || err != nil {
		t.Errorf("an open spike: %+v, %v", got, err)
	}
	if err := s.CloseSpike(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got, err := s.SpikeClosure(ctx, spike.ID); err != nil || got == nil || *got != c {
		t.Errorf("closure = %+v, %v", got, err)
	}
	// Nothing goes looking for a deploy to blame while it is closed.
	if got, _ := s.UnscoredAnomalies(ctx); len(got) != 0 {
		t.Errorf("a closed spike is still being scored: %+v", got)
	}
	if err := s.MarkAnomalyScored(ctx, spike.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.RecentlyScoredAnomalies(ctx, at.AddDate(-1, 0, 0)); len(got) != 0 {
		t.Errorf("a closed spike is still being re-scored: %+v", got)
	}
	if days, err := s.FlaggedDays(ctx, spike.PeriodStart); err != nil || len(days) != 1 || !days[0].Closed {
		t.Errorf("flagged days = %+v, %v", days, err)
	}

	c.Reason, c.Note = models.ClosedOther, ""
	if err := s.CloseSpike(ctx, c); err != nil { // someone changed their mind
		t.Fatal(err)
	}
	if got, _ := s.SpikeClosure(ctx, spike.ID); got == nil || got.Reason != models.ClosedOther || got.Note != "" {
		t.Errorf("closure = %+v", got)
	}
	if err := s.ReopenSpike(ctx, spike.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.ReopenSpike(ctx, spike.ID); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("reopening an open spike: %v", err)
	}
	if got, _ := s.ListAnomalies(ctx, models.AnomalyFilter{States: []models.AnomalyState{models.AnomalyStateUnblamed}, Service: spike.Service}); len(got) != 1 {
		t.Errorf("a reopened spike should be open again: %+v", got)
	}
	if got, _ := s.ListAnomalies(ctx, models.AnomalyFilter{Service: "another service"}); len(got) != 0 {
		t.Errorf("the service filter let through %+v", got)
	}
}

func TestCheckedThrough(t *testing.T) {
	ctx, s := context.Background(), newTestStore(t)
	d := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	is := func(want time.Time) {
		t.Helper()
		if got, err := s.CheckedThrough(ctx, "aws"); err != nil || !got.Equal(want) {
			t.Errorf("checked through %v, %v; want %v", got, err, want)
		}
	}
	is(time.Time{})
	for _, set := range []time.Time{d, d.AddDate(0, 0, 2), d.AddDate(0, 0, 1)} { // a wrong clock must not take it back
		if err := s.SetCheckedThrough(ctx, "aws", set); err != nil {
			t.Fatal(err)
		}
	}
	is(d.AddDate(0, 0, 2))
}
