package live

import (
	"testing"
	"time"
)

func TestNextDelay(t *testing.T) {
	for _, tt := range []struct {
		interval time.Duration
		fails    int
		want     time.Duration
	}{
		{6 * time.Hour, 0, 6 * time.Hour},
		{6 * time.Hour, 1, 5 * time.Minute},
		{6 * time.Hour, 2, 10 * time.Minute},
		{6 * time.Hour, 4, 40 * time.Minute},
		{6 * time.Hour, 50, 6 * time.Hour},
		{time.Minute, 1, time.Minute}, // never slower than normal
	} {
		if got := nextDelay(tt.interval, tt.fails); got != tt.want {
			t.Errorf("nextDelay(%v, %d) = %v, want %v", tt.interval, tt.fails, got, tt.want)
		}
	}
}

// A check someone just made by hand counts: the poller must not pay for another.
func TestUntilNextCheck_CountsFromTheLastCheckByAnyone(t *testing.T) {
	m := &Manager{}
	if got := m.untilNextCheck(6 * time.Hour); got != 0 {
		t.Errorf("never checked: wait %v, want none", got)
	}
	m.cost.LastAttempt = time.Now().Add(-time.Hour)
	if got := m.untilNextCheck(6 * time.Hour); got < 4*time.Hour+59*time.Minute || got > 5*time.Hour {
		t.Errorf("checked an hour ago: wait %v, want about 5h", got)
	}
	m.costFails = 1
	if got := m.untilNextCheck(6 * time.Hour); got > 0 {
		t.Errorf("failed an hour ago: wait %v, want an immediate retry", got)
	}
}
