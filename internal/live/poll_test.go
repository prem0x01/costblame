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

func TestJudgeFrom(t *testing.T) {
	day := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	for name, tt := range map[string]struct {
		through time.Time
		want    int // days before day
	}{
		"never checked":          {time.Time{}, 29},
		"checked today":          {day, 2},
		"checked yesterday":      {day.AddDate(0, 0, -1), 2},
		"off for a week":         {day.AddDate(0, 0, -8), 7},
		"off for longer than 30": {day.AddDate(0, 0, -90), 29},
		"the clock was wrong":    {day.AddDate(0, 0, 5), 2},
	} {
		if got := int(day.Sub(judgeFrom(day, tt.through)).Hours() / 24); got != tt.want {
			t.Errorf("%s: judged from %d days back, want %d", name, got, tt.want)
		}
	}
}
