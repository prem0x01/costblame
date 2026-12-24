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

func TestCostDetails(t *testing.T) {
	ctx, s := context.Background(), newTestStore(t)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	old, spike := anomalyDay(t, s, 0, true), anomalyDay(t, s, 10, true)
	anomalyDay(t, s, 11, false)
	since := spike.PeriodStart.AddDate(0, 0, -2)
	missing := func(want int) {
		t.Helper()
		got, err := s.SpikesWithoutDetails(ctx, since, 5)
		must(err)
		if len(got) != want || want == 1 && got[0].ID != spike.ID {
			t.Errorf("missing: %+v, want %d", got, want)
		}
	}
	missing(1) // neither the old spike nor the ordinary day

	if d, err := s.CostDetails(ctx, old.ID); err != nil || d.Parts != nil {
		t.Errorf("nothing saved: %+v, %v", d, err)
	}
	if err := s.SetSpikeNarrative(ctx, uuid.New(), models.Narrative{}); !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("an unknown spike: %v", err)
	}
	part := models.CostPart{Usage: "NatGateway-Bytes", Region: "eu-west-1", USD: 90, NormalUSD: 4}
	must(s.SaveCostDetails(ctx, spike, []models.CostPart{part}, time.Now()))
	must(s.SetSpikeNarrative(ctx, spike.ID, models.Narrative{Text: "NAT rose.", By: "ollama"}))
	missing(0)
	if d, err := s.CostDetails(ctx, spike.ID); err != nil || len(d.Parts) != 1 || d.Parts[0] != part || d.Narrative.By != "ollama" {
		t.Errorf("details = %+v, %v", d, err)
	}

	// AWS corrected the day: small changes don't matter, big ones mean a new look.
	spike.AmountUSD *= 1.05
	must(s.SaveCostSnapshots(ctx, []models.CostSnapshot{spike}))
	missing(0)
	spike.AmountUSD *= 2
	must(s.SaveCostSnapshots(ctx, []models.CostSnapshot{spike}))
	missing(1)
	must(s.SaveCostDetails(ctx, spike, nil, time.Now())) // nothing rose: also an answer
	missing(0)
	if d, err := s.CostDetails(ctx, spike.ID); err != nil || len(d.Parts) != 0 || d.Narrative.Text != "" {
		t.Errorf("an explanation of the old figures was kept: %+v, %v", d, err)
	}
}
