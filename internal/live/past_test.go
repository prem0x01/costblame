package live_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/collect"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/pkg/models"
)

// past is a bill with spikes in it, by days before yesterday.
type past struct {
	mu    sync.Mutex // the poller checks too
	usd   map[string]func(ago int) (usd float64, spike bool)
	asked []int // how many days before yesterday each check judged from
	days  int   // how far back the bill goes; AWS fills in older months later
}

func (*past) Name() string { return "aws" }
func (p *past) Collect(ctx context.Context, from, to time.Time) ([]models.CostSnapshot, error) {
	cur, _, err := p.CollectWithHistory(ctx, from, to, from)
	return cur, err
}
func (p *past) CollectWithHistory(_ context.Context, from, _, judgeFrom time.Time) (current, history []models.CostSnapshot, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked = append(p.asked, int(from.Sub(judgeFrom).Hours()/24))
	for svc, f := range p.usd {
		for ago := 59; ago >= 0; ago-- {
			d := from.AddDate(0, 0, -ago)
			usd, spike := f(ago)
			if ago > p.days {
				usd, spike = 0, false
			}
			s := models.CostSnapshot{ID: pastID(svc, d), Source: "aws", Service: svc, PeriodStart: d, PeriodEnd: d.AddDate(0, 0, 1),
				AmountUSD: usd, PrevAmountUSD: 10, IsAnomaly: spike && !d.Before(judgeFrom), Granularity: models.GranularityDaily}
			if ago == 0 {
				current = append(current, s)
			} else {
				history = append(history, s)
			}
		}
	}
	return current, history, nil
}

func pastID(svc string, d time.Time) uuid.UUID {
	return models.SnapshotID("aws", svc, d, d.AddDate(0, 0, 1), models.GranularityDaily)
}

func oneDay(at int) func(int) (float64, bool) {
	return func(ago int) (float64, bool) {
		if ago == at {
			return 200, true
		}
		return 10, false
	}
}

func TestFirstCheck_FindsPastSpikesAndClosesTheOnesThatAreOver(t *testing.T) {
	src := &past{days: 15, usd: map[string]func(int) (float64, bool){
		"Over":     oneDay(12),
		"Deployed": oneDay(20),
		"Recent":   oneDay(2), // within the days it watches anyway
		"TooOld":   oneDay(40),
		"Running": func(ago int) (float64, bool) {
			if ago <= 9 {
				return 90, ago == 9
			}
			return 10, false
		},
	}}
	e := newEnv(t, &config.Config{})
	e.m.SetVerifyInterval(0)
	e.m.SetCostSourceFactory(func(context.Context, config.CostConfig) (collect.CostSource, error) { return src, nil })
	ctx := context.Background()
	yesterday := time.Now().UTC().Truncate(24*time.Hour).AddDate(0, 0, -1)
	must(t, e.store.UpsertDeployEvent(ctx, models.DeployEvent{ID: uuid.New(), OccurredAt: yesterday.AddDate(0, 0, -21), Source: models.DeploySourceGitHubActions}))
	must(t, e.set.Replace(ctx, config.SecAWS, map[string]string{"region": "eu-west-1"}, "t"))
	must(t, e.m.Reload(ctx))
	check := func() map[string]models.AnomalyState {
		t.Helper()
		_, err := e.m.VerifyCost(ctx)
		must(t, err)
		list, err := e.store.ListAnomalies(ctx, models.AnomalyFilter{})
		must(t, err)
		got := map[string]models.AnomalyState{}
		for _, a := range list {
			got[a.Service] = a.State
		}
		return got
	}

	// Cost Explorer was only just turned on, so there is little to go by yet.
	got := check()
	if got["Over"] != models.AnomalyStateClosed || got["Deployed"] != "" {
		t.Errorf("with half a month on the bill: %v", got)
	}
	src.mu.Lock()
	src.days = 59
	src.mu.Unlock()
	got = check()
	want := map[string]models.AnomalyState{"Over": models.AnomalyStateClosed, "Deployed": models.AnomalyStateUnblamed,
		"Recent": models.AnomalyStateUnblamed, "Running": models.AnomalyStateUnblamed}
	for svc, st := range want {
		if got[svc] != st {
			t.Errorf("%s is %q, want %q", svc, got[svc], st)
		}
	}
	if len(got) != len(want) {
		t.Errorf("found %v", got)
	}
	over := pastID("Over", yesterday.AddDate(0, 0, -12))
	if c, err := e.store.SpikeClosure(ctx, over); err != nil || c == nil || c.Reason != models.ClosedPast || c.Reason.Label() == "" {
		t.Errorf("closure = %+v, %v", c, err)
	}

	// Someone wants to look into it after all; the next check leaves that alone.
	must(t, e.store.ReopenSpike(ctx, over))
	if got = check(); got["Over"] != models.AnomalyStateUnblamed {
		t.Errorf("a reopened spike was closed again: %v", got)
	}
	src.mu.Lock()
	defer src.mu.Unlock()
	if n := len(src.asked); src.asked[1] != 29 || src.asked[n-1] != 2 {
		t.Errorf("judged from %v days back, want 29 until the bill is all there, then 2", src.asked)
	}
}
