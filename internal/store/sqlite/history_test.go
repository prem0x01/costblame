package sqlite

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/pkg/models"
)

// Filling in past days must never undo a spike that was already flagged: its
// suspects and reviews hang off that row.
func TestSaveCostHistory_RefreshesAmountsButNeverSpikes(t *testing.T) {
	ctx := context.Background()
	s, err := New(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	day := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	snap := func(d int, usd float64, spike bool) models.CostSnapshot {
		start := day.AddDate(0, 0, d)
		return models.CostSnapshot{
			ID: uuid.NewSHA1(uuid.NameSpaceOID, []byte(start.String())), CollectedAt: day, PeriodStart: start,
			PeriodEnd: start.AddDate(0, 0, 1), Source: "aws", Service: "AWS Lambda", AmountUSD: usd,
			IsAnomaly: spike, Granularity: models.GranularityDaily,
		}
	}
	if err := s.SaveCostSnapshots(ctx, []models.CostSnapshot{snap(2, 500, true)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCostHistory(ctx, []models.CostSnapshot{snap(0, 90, false), snap(1, 100, false), snap(2, 480, false)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCostHistory(ctx, []models.CostSnapshot{snap(1, 110, false)}); err != nil {
		t.Fatal(err)
	}

	// The bill for a day grew after it was first read, and now it is a spike.
	if err := s.SaveCostHistory(ctx, []models.CostSnapshot{snap(3, 100, false)}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCostHistory(ctx, []models.CostSnapshot{snap(3, 700, true)}); err != nil {
		t.Fatal(err)
	}
	if late, err := s.UnscoredAnomalies(ctx); err != nil || len(late) != 2 {
		t.Errorf("spikes waiting for suspects = %+v, %v", late, err)
	}

	got, err := s.SpendSince(ctx, day.AddDate(0, 0, 1))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("got %d days, want the 3 from the start date on: %+v", len(got), got)
	}
	for _, d := range got {
		switch {
		case d.Day.Equal(day.AddDate(0, 0, 1)):
			if d.USD != 110 || d.Spike {
				t.Errorf("a normal day was not refreshed: %+v", d)
			}
		case d.Day.Equal(day.AddDate(0, 0, 3)):
			if d.USD != 700 || !d.Spike {
				t.Errorf("a spike seen late was lost: %+v", d)
			}
		case d.USD != 500 || !d.Spike:
			t.Errorf("history overwrote a flagged spike: %+v", d)
		}
	}
}
