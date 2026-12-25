package web_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/pkg/models"
)

func TestHome_ShowsRealSpendAndSaysWhenNothingIsWrong(t *testing.T) {
	srv, store := newTestServer(t)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	var snaps []models.CostSnapshot
	for i := 1; i <= 10; i++ {
		start := today.AddDate(0, 0, -i)
		snaps = append(snaps, models.CostSnapshot{
			ID: uuid.New(), CollectedAt: today, PeriodStart: start, PeriodEnd: start.AddDate(0, 0, 1),
			Source: "aws", Service: "AWS Lambda", AmountUSD: 100, Granularity: models.GranularityDaily,
		})
	}
	if err := store.SaveCostHistory(context.Background(), snaps); err != nil {
		t.Fatal(err)
	}
	_, body := get(t, srv.URL+"/")
	for _, want := range []string{"No open spikes", "last 10 days", "$1,000", "spend-chart", "AWS Lambda"} {
		if !strings.Contains(body, want) {
			t.Errorf("home is missing %q", want)
		}
	}
	if strings.Contains(body, "sc-spike") {
		t.Error("a normal day is drawn as a spike")
	}
}

func TestHome_WithoutDataShowsNoZeros(t *testing.T) {
	srv, _ := newTestServer(t)
	_, body := get(t, srv.URL+"/")
	if !strings.Contains(body, "Waiting for your first spend data") || strings.Contains(body, "data-countup") || strings.Contains(body, "$0") {
		t.Errorf("an install with no data should explain that instead of showing zeros:\n%s", body)
	}
}

func TestDeploys_ListsWhatArrived(t *testing.T) {
	srv, store := newTestServer(t)
	if _, body := get(t, srv.URL+"/deploys"); !strings.Contains(body, "waiting for your first deploy") {
		t.Error("an empty list should say what happens next")
	}
	snap := seedAnomaly(t, store, "AWS Lambda", 0)
	seedEdge(t, store, snap, "alice", models.BlameStatusPending, 0.4)
	_, body := get(t, srv.URL+"/deploys")
	if !strings.Contains(body, "@alice") || !strings.Contains(body, "acme/payments") {
		t.Error("the deploy that arrived is not listed")
	}
	if !strings.Contains(body, "None of these deploys is tied to a cloud service") {
		t.Error("the page does not say why these deploys can never raise an alert")
	}
}

func TestGuide_Renders(t *testing.T) {
	srv, _ := newTestServer(t)
	if code, body := get(t, srv.URL+"/guide"); code != 200 || !strings.Contains(body, "When a spike appears") {
		t.Errorf("guide: status %d", code)
	}
}

func TestJump_ListsSpikesAndSuspects(t *testing.T) {
	srv, store := newTestServer(t)
	if code, body := get(t, srv.URL+"/jump"); code != 200 || strings.TrimSpace(body) != "[]" {
		t.Errorf("an empty install should give an empty list, got %d %s", code, body)
	}
	snap := seedAnomaly(t, store, "AWS Lambda", 0)
	seedEdge(t, store, snap, "alice", models.BlameStatusPending, 0.4)
	_, body := get(t, srv.URL+"/jump")
	for _, want := range []string{`"/anomalies/` + snap.ID.String(), "AWS Lambda", "@alice", `"/blame/`} {
		if !strings.Contains(body, want) {
			t.Errorf("the jump list is missing %q: %s", want, body)
		}
	}
}
