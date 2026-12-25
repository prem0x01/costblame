package live

import (
	"testing"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

func TestComplete(t *testing.T) {
	day := func(d int) time.Time { return time.Date(2026, 12, d, 0, 0, 0, 0, time.UTC) }
	history := []models.CostSnapshot{{PeriodStart: day(1), AmountUSD: 5}, {PeriodStart: day(2), AmountUSD: 5}}
	if !complete(history, day(2)) {
		t.Error("a bill that covers the days to judge is complete")
	}
	if complete(history, day(1).AddDate(0, 0, -6)) {
		t.Error("complete, although the first days to judge are missing: they would never be checked")
	}
	history[0].AmountUSD = 0
	if complete(history, day(2)) {
		t.Error("complete, although AWS had nothing for the first day")
	}
}
