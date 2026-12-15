package main

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	sqlitestore "github.com/prem0x01/costblame/internal/store/sqlite"
	"github.com/prem0x01/costblame/pkg/models"
)

func TestDemo_SeedsScoredSuspectsAndNeverOverwrites(t *testing.T) {
	dsn := filepath.Join(t.TempDir(), "demo.db")
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	if err := runDemo(context.Background(), dsn, now); err != nil {
		t.Fatal(err)
	}

	store, err := sqlitestore.New(dsn)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	states, _ := store.AnomalyStateCounts(ctx)
	if states[models.AnomalyStateConfirmed] == 0 || states[models.AnomalyStateResolved] == 0 {
		t.Errorf("the demo should hold confirmed and alerted spikes, got %v", states)
	}
	// The real engine scored the Lambda spike: alice's provisioned-concurrency
	// change must come out on top and be alerted.
	edges, err := store.ListBlameEdges(ctx, models.BlameEdgeFilter{Statuses: []models.BlameStatus{models.BlameStatusResolved}})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range edges {
		if e.CostSnapshot != nil && e.CostSnapshot.Service == "AWS Lambda" {
			found = e.DeployEvent != nil && e.DeployEvent.PRNumber == 847 && e.Narrative != ""
		}
	}
	if !found {
		t.Error("the Lambda spike should be alerted on PR #847 with a narrative")
	}
	store.Close()

	err = runDemo(ctx, dsn, now)
	if err == nil || !strings.Contains(err.Error(), "already holds data") {
		t.Errorf("a second run must refuse to touch the database, got %v", err)
	}
}
