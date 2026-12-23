package web

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/pkg/models"
)

func TestMoney(t *testing.T) {
	for in, want := range map[float64]string{
		0: "$0.00", 4.5: "$4.50", 37.02: "$37", 409.4: "$409", 2300: "$2,300", 1234567: "$1,234,567", -85.2: "-$85",
	} {
		if got := money(in); got != want {
			t.Errorf("money(%v) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[float64]string{
		940: "$940", 7500: "$7.5k", 7000: "$7k", 14200: "$14k", 1.2e6: "$1.2M",
	} {
		if got := moneyShort(in); got != want {
			t.Errorf("moneyShort(%v) = %q, want %q", in, got, want)
		}
	}
	if got := signedMoney(265); got != "+$265" {
		t.Errorf("signedMoney = %q", got)
	}
}

func TestMonthlyAndPer(t *testing.T) {
	daily := models.CostSnapshot{DeltaUSD: 250, Granularity: models.GranularityDaily}
	hourly := models.CostSnapshot{DeltaUSD: 10, Granularity: models.GranularityHourly}
	if monthly(daily) != 7500 || monthly(hourly) != 7200 {
		t.Errorf("monthly: daily %v, hourly %v", monthly(daily), monthly(hourly))
	}
	if per(models.GranularityDaily) != "/day" || per(models.GranularityHourly) != "/hr" {
		t.Error("per")
	}
}

// A deploy without PR details must never read "PR #0" or show empty quotes.
func TestDeployTitleNeverShowsEmptyPlaceholders(t *testing.T) {
	cases := map[string]*models.DeployEvent{
		"Raise concurrency": {PRNumber: 847, PRTitle: "Raise concurrency"},
		"Pull request #847": {PRNumber: 847},
		"Commit a1a1a1a":    {CommitSHA: "a1a1a1a1a1a1a1"},
		"Unknown deploy":    nil,
	}
	for want, d := range cases {
		if got := deployTitle(d); got != want {
			t.Errorf("deployTitle = %q, want %q", got, want)
		}
	}
	if deployRef(&models.DeployEvent{CommitSHA: "a1a1a1a1a1"}) != "a1a1a1a" || deployRef(&models.DeployEvent{PRNumber: 9}) != "#9" {
		t.Error("deployRef")
	}
}

func TestLabelsAndBuckets(t *testing.T) {
	if statusLabel(models.BlameStatusPending) != "Needs review" || statusLabel(models.BlameStatusResolved) != "Alerted" {
		t.Error("statusLabel")
	}
	if stateLabel(models.AnomalyStateUnblamed) != "No suspect" || stateLabel(models.AnomalyStateCandidates) != "Needs review" {
		t.Error("stateLabel")
	}
	if confidence(0.8) != "strong" || confidence(0.5) != "medium" || confidence(0.2) != "weak" {
		t.Error("confidence buckets")
	}
	if initials("alice") != "AL" || initials("priya shah") != "PS" || initials("") != "?" || initials("@bob-smith") != "BS" {
		t.Errorf("initials: %q %q %q %q", initials("alice"), initials("priya shah"), initials(""), initials("@bob-smith"))
	}
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	if lead(start.Add(-6*time.Hour), start) != "6h before" || lead(start.Add(-72*time.Hour), start) != "3d before" || lead(start.Add(time.Hour), start) != "during the spike" {
		t.Error("lead")
	}
	now := start
	if agoFrom(now.Add(-3*time.Hour), now) != "3h ago" || agoFrom(now.Add(-30*time.Second), now) != "just now" {
		t.Error("ago")
	}
}

func TestEvidencePhrases(t *testing.T) {
	for _, tc := range []struct {
		f    models.ConfidenceFactor
		want string
	}{
		{models.ConfidenceFactor{Name: "temporal_proximity", Reason: "deploy 6.0h before spike (2–6h window)"}, "shipped 6h before"},
		{models.ConfidenceFactor{Name: "temporal_proximity", Reason: "deploy 3.5h into the cost period, 20.5h before it ended"}, "shipped during the spike"},
		{models.ConfidenceFactor{Name: "service_match", Reason: "exact service match: lambda = AWS Lambda"}, "changes lambda"},
		{models.ConfidenceFactor{Name: "service_match", Reason: "no service match found in changed files"}, "doesn't touch this service"},
		{models.ConfidenceFactor{Name: "tag_match", Reason: "2/2 tags matched (team, env)"}, "2 of 2 tags match"},
		{models.ConfidenceFactor{Name: "historical_pattern", Reason: "0 prior confirmed blame(s) for alice on AWS Lambda"}, "first time on this service"},
		{models.ConfidenceFactor{Name: "historical_pattern", Reason: "3 prior confirmed blame(s) for alice on AWS Lambda"}, "caused spikes here 3 times before"},
		{models.ConfidenceFactor{Name: "something_new", Reason: "kept as is"}, "kept as is"},
	} {
		if got := evidence(tc.f); got != tc.want {
			t.Errorf("evidence(%q) = %q, want %q", tc.f.Reason, got, tc.want)
		}
	}
}

func daySnap(service string, start time.Time, amount float64) models.CostSnapshot {
	return models.CostSnapshot{
		ID: uuid.New(), Service: service, PeriodStart: start, PeriodEnd: start.Add(24 * time.Hour),
		AmountUSD: amount, Granularity: models.GranularityDaily,
	}
}

// Deploy references come from webhook payloads: everything placed in the SVG
// must be escaped.
func TestCostChartEscapesDeployText(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var hist []models.CostSnapshot
	for i := 0; i < 10; i++ {
		hist = append(hist, daySnap("AWS <Lambda>", start.AddDate(0, 0, i), 100))
	}
	spike := daySnap("AWS <Lambda>", start.AddDate(0, 0, 10), 400)
	evil := &models.DeployEvent{CommitSHA: `<script>x</script>`, PRTitle: `"><img src=x onerror=alert(1)>`, OccurredAt: spike.PeriodStart.Add(-6 * time.Hour)}
	other := &models.DeployEvent{CommitSHA: "b2b2b2b2", OccurredAt: spike.PeriodStart.Add(-30 * time.Hour)}
	svg := string(costChart(hist, spike, []models.BlameEdge{{DeployEvent: evil}, {DeployEvent: other}}))

	for _, bad := range []string{"<script>", "<img", "<Lambda>"} {
		if strings.Contains(svg, bad) {
			t.Errorf("chart contains unescaped %q", bad)
		}
	}
	if !strings.Contains(svg, "&lt;script") || !strings.Contains(svg, "cc-spike") || !strings.Contains(svg, "normal ≈ $100/day") {
		t.Errorf("chart is missing expected parts:\n%s", svg)
	}
	if strings.Count(svg, "cc-deploy-top") != 1 || strings.Count(svg, "<text x=") != 1 {
		t.Error("only the best suspect should carry a label on the chart")
	}
}

func TestCostChartFallsBackToBeforeAfter(t *testing.T) {
	spike := daySnap("S3", time.Now(), 120)
	spike.PrevAmountUSD = 40
	got := string(costChart(nil, spike, nil))
	if !strings.Contains(got, "before-after") || !strings.Contains(got, "$120/day") || !strings.Contains(got, "$40/day") {
		t.Errorf("fallback = %s", got)
	}
}

func TestWithSpikeAndBaseline(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	spike := daySnap("x", start.AddDate(0, 0, 3), 300)
	hist := []models.CostSnapshot{daySnap("x", start.AddDate(0, 0, 2), 110), daySnap("x", start, 90), daySnap("x", start.AddDate(0, 0, 1), 100)}
	pts := withSpike(hist, spike)
	if len(pts) != 4 || pts[3].AmountUSD != 300 || !pts[0].PeriodStart.Equal(start) {
		t.Fatalf("withSpike = %+v", pts)
	}
	if b, ok := baseline(pts, spike); !ok || b != 100 {
		t.Errorf("baseline = %v %v, want 100", b, ok)
	}
	if niceMax(433, 3) != 450 || niceMax(2900, 3) != 3000 || niceMax(0, 3) != 3 {
		t.Errorf("niceMax: %v %v %v", niceMax(433, 3), niceMax(2900, 3), niceMax(0, 3))
	}
}
