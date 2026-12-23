package web

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/pkg/models"
)

func fieldRowsFor(service string, first time.Time, usd ...float64) []models.ServiceDay {
	var out []models.ServiceDay
	for i, u := range usd {
		out = append(out, models.ServiceDay{Day: first.AddDate(0, 0, i), Service: service, USD: u, Spike: i > 0 && u > 2*usd[0]})
	}
	return out
}

// Service names come from the bill and authors from webhook payloads, so all of
// it must be escaped wherever the field puts it.
func TestThermalField(t *testing.T) {
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	rows := append(fieldRowsFor("Big", first, 1000, 1010, 990, 1000, 1000, 1005), fieldRowsFor("<b>Small", first, 10, 10, 10, 10, 10, 40)...)
	spike := models.AnomalySummary{CostSnapshot: models.CostSnapshot{
		ID: uuid.New(), Service: "<b>Small", PeriodStart: first.AddDate(0, 0, 5), DeltaUSD: 30, Granularity: models.GranularityDaily}}
	top := &models.BlameEdge{DeployEvent: &models.DeployEvent{PRAuthor: `"><script>x`, PRNumber: 7}}
	f := newField(rows, []spikeCard{{Spike: spike, Top: top}})
	if f == nil || f.Slots != 6 || len(f.Rows) != 2 || f.Rows[0].Name != "Big" || f.Rows[1].Normal != 10 || f.Rows[1].Open == nil || f.Rows[1].Open.Slot != 5 {
		t.Fatalf("field = %+v", f)
	}
	got := string(thermalField(f, "/demo/anomalies"))
	for _, bad := range []string{"<b>Small", "<script>", "NaN"} {
		if strings.Contains(got, bad) {
			t.Errorf("the field contains %q", bad)
		}
	}
	if strings.Count(got, `class="f-mark"`) != 1 || !strings.Contains(got, `href="/demo/anomalies/`+spike.ID.String()) {
		t.Error("the open spike should be marked once and link to its page in this workspace")
	}
}

func TestThermalField_NeedsHistoryAndSurvivesGaps(t *testing.T) {
	first := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if newField(nil, nil) != nil || newField(fieldRowsFor("A", first, 1, 2, 3), nil) != nil {
		t.Error("too few days have no normal to compare with")
	}
	rows := fieldRowsFor("A", first, 5, 5, 5, 5, 5, 5)
	rows = append(rows, models.ServiceDay{Day: first.AddDate(0, 0, 3), Service: "B", USD: 9}, models.ServiceDay{Day: first, Service: "Free", USD: 0})
	f := newField(rows, nil)
	if f == nil || len(f.Rows) != 2 {
		t.Fatalf("a service without spend has no line: %+v", f)
	}
	if got := string(thermalField(f, "/anomalies")); strings.Contains(got, "NaN") || !strings.Contains(got, "no data") {
		t.Error("days without data should say so")
	}
}

func TestScorePointsAddUpToTheScore(t *testing.T) {
	e := models.BlameEdge{ConfidenceScore: 0.8, ConfidenceFactors: []models.ConfidenceFactor{
		{Weight: 0.5, Score: 0.85}, {Weight: 0.375, Score: 1}, {Weight: 0, Score: 0}, {Weight: 0.125, Score: 0}}}
	p := scorePoints(e)
	if p[0]+p[1]+p[2]+p[3] != 80 || p[2] != 0 || p[3] != 0 {
		t.Errorf("points = %v, want them to add up to 80", p)
	}
	if len(scorePoints(models.BlameEdge{ConfidenceScore: 0.4})) != 0 {
		t.Error("no checks, no points")
	}
}

func TestSmoothNeverOvershoots(t *testing.T) {
	if got := smooth([][2]float64{{0, 5}, {10, 5}, {20, 0}}); !strings.HasPrefix(got, "M0.0 5.0C3.3 5.0 6.7 5.0 10.0 5.0") {
		t.Errorf("a flat stretch must stay flat: %s", got)
	}
}
