package notify

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

func TestDescribe(t *testing.T) {
	d := func(n int) time.Time { return time.Date(2026, 7, n, 0, 0, 0, 0, time.UTC) }
	for _, tt := range []struct {
		a    models.Alert
		want []string
	}{
		{models.Alert{Kind: models.AlertUnexplained, Service: "Amazon EC2", ExtraUSD: 380, NormalUSD: 120, Spike: &models.CostSnapshot{AmountUSD: 500, PeriodStart: d(8)}},
			[]string{"Cost spike with no clear cause: Amazon EC2 is up $380 a day", "no deploy that explains it", "$500 on Jul 8", "$11,400 extra a month"}},
		{models.Alert{Kind: models.AlertUnexplained, Service: "X", Suspects: 1}, []string{"One deploy landed"}},
		{models.Alert{Kind: models.AlertUnexplained, Service: "X", Suspects: 2, Narrative: "NAT traffic rose.", NarrativeBy: "ollama",
			Spike: &models.CostSnapshot{Parts: []models.CostPart{{Usage: "NatGateway-Bytes", Region: "eu-west-1", USD: 400, NormalUSD: 10}}}},
			[]string{"NAT traffic rose.", "2, none a strong match", "Written by AI", "Data through NAT gateways in eu-west-1, $390 more than usual"}},
		{models.Alert{Kind: models.AlertOver, Service: "Amazon EC2", Since: d(8), Day: d(10), Days: 3, ExtraUSD: 1240, NowUSD: 118, NormalUSD: 120},
			[]string{"Back to normal: Amazon EC2", "$118 a day again", "Jul 8 to Jul 10 (3 days)", "$1,240"}},
		{models.Alert{Kind: models.AlertOver, Service: "Amazon EC2", Since: d(8), Day: d(8), Days: 1, Settled: true, NowUSD: 500, NormalUSD: 120},
			[]string{"settled at a higher cost", "$500 a day, up from $120", "Jul 8 (1 day)"}},
		{models.Alert{Kind: models.AlertCheckFailed, Reason: "key expired", Since: d(8)}, []string{"can't read your cloud bill", "key expired", "Jul 8, 00:00 UTC"}},
		{models.Alert{Kind: models.AlertCheckOK}, []string{"again"}},
	} {
		got := fmt.Sprintf("%+v", Describe(tt.a))
		for _, w := range tt.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q not in %s", tt.a.Kind, w, got)
			}
		}
	}
	for f, want := range map[float64]string{0: "$0.00", 9.5: "$9.50", 999.6: "$1,000", 1234567: "$1,234,567", -5: "-$5.00"} {
		if USD(f) != want {
			t.Errorf("USD(%v) = %s, want %s", f, USD(f), want)
		}
	}
}
