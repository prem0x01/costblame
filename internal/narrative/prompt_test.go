package narrative

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

func TestDeployTiming(t *testing.T) {
	start := time.Date(2026, 7, 8, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		deploy time.Time
		want   string
	}{
		{"before period", start.Add(-6 * time.Hour), "6.0 hours before the cost period began"},
		{"during period", start.Add(3 * time.Hour), "3.0 hours into the cost period"},
	}
	for _, tc := range cases {
		if got := deployTiming(start, tc.deploy); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestNoopNarrativeNeverPrintsEmptyPlaceholders(t *testing.T) {
	snap := &models.CostSnapshot{Service: "AWS Lambda", DeltaPct: 156, PrevAmountUSD: 160, AmountUSD: 410, PeriodStart: time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)}
	for _, tc := range []struct {
		deploy models.DeployEvent
		want   string
	}{
		{models.DeployEvent{PRNumber: 847, PRTitle: "Raise concurrency", PRAuthor: "alice"}, `PR #847 ("Raise concurrency" by @alice)`},
		{models.DeployEvent{PRNumber: 847}, "PR #847 deployed"},
		{models.DeployEvent{CommitSHA: "a1a1a1a1a1a1", Repository: "acme/payments"}, "Commit a1a1a1a to acme/payments deployed"},
	} {
		d := tc.deploy
		d.OccurredAt = snap.PeriodStart.Add(-6 * time.Hour)
		got, err := (&NoopGenerator{}).Generate(context.Background(), models.BlameEdge{CostSnapshot: snap, DeployEvent: &d, ConfidenceScore: 0.8})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, tc.want) || strings.Contains(got, "PR #0") || strings.Contains(got, `""`) || strings.Contains(got, "@ ") {
			t.Errorf("narrative %q, want it to contain %q and no empty placeholders", got, tc.want)
		}
	}
}
