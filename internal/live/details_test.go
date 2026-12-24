package live_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prem0x01/costblame/internal/collect"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/pkg/models"
)

// spiky reports one spike a day and can say what rose.
type spiky struct {
	mu    sync.Mutex
	asked int
	fail  bool
}

func (*spiky) Name() string { return "aws" }
func (*spiky) Collect(_ context.Context, from, to time.Time) ([]models.CostSnapshot, error) {
	return []models.CostSnapshot{{ID: models.SnapshotID("aws", "Amazon EC2", from, to, models.GranularityDaily), Source: "aws", Service: "Amazon EC2",
		PeriodStart: from, PeriodEnd: to, AmountUSD: 500, PrevAmountUSD: 100, DeltaUSD: 400, IsAnomaly: true, Granularity: models.GranularityDaily}}, nil
}
func (s *spiky) Details(context.Context, string, time.Time) ([]models.CostPart, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked++
	if s.fail {
		return nil, errors.New("throttled")
	}
	return []models.CostPart{{Usage: "NatGateway-Bytes", Region: "eu-west-1", USD: 400, NormalUSD: 10}}, nil
}
func (s *spiky) set(fail bool) { s.mu.Lock(); s.fail = fail; s.mu.Unlock() }
func (s *spiky) count() int    { s.mu.Lock(); defer s.mu.Unlock(); return s.asked }

func TestSpikeDetails_AskedOncePerSpikeAndNeverFailACheck(t *testing.T) {
	for _, on := range []bool{true, false} {
		src := &spiky{fail: true}
		base := &config.Config{}
		base.Cost.AWS.SpikeDetails = on
		e := newEnv(t, base)
		e.m.SetVerifyInterval(0)
		e.m.SetCostSourceFactory(func(context.Context, config.CostConfig) (collect.CostSource, error) { return src, nil })
		ctx := context.Background()
		must(t, e.set.Replace(ctx, config.SecAWS, map[string]string{"region": "eu-west-1"}, "t"))
		must(t, e.m.Reload(ctx))

		if st, err := e.m.VerifyCost(ctx); err != nil || st.LastError != "" {
			t.Fatalf("on=%v: the check failed: %+v, %v", on, st, err)
		}
		if !on {
			time.Sleep(100 * time.Millisecond)
			if src.count() != 0 {
				t.Error("turned off, but asked anyway")
			}
			continue
		}
		waitFor(t, "the first try", func() bool { return src.count() > 0 })
		src.set(false)
		now := time.Now().UTC().Truncate(24 * time.Hour)
		id := models.SnapshotID("aws", "Amazon EC2", now.Add(-24*time.Hour), now, models.GranularityDaily)
		waitFor(t, "a later check to fill it in", func() bool {
			_, _ = e.m.VerifyCost(ctx)
			d, err := e.store.CostDetails(ctx, id)
			return err == nil && len(d.Parts) == 1
		})
		n := src.count()
		for range 3 {
			_, err := e.m.VerifyCost(ctx)
			must(t, err)
		}
		time.Sleep(100 * time.Millisecond)
		if src.count() != n {
			t.Errorf("asked AWS again about a spike already looked up: %d then %d", n, src.count())
		}
	}
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("gave up waiting for %s", what)
		}
	}
}

// The AI is told what rose, whether a deploy is suspected or not.
func TestExplain_KnowsWhatRose(t *testing.T) {
	var mu sync.Mutex
	var prompt string
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct{ Messages []struct{ Content string } }
		_ = json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		prompt = ""
		for _, m := range in.Messages {
			prompt += m.Content
		}
		mu.Unlock()
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"NAT traffic rose."}}]}`))
	}))
	defer llm.Close()
	base := &config.Config{}
	base.LLM = config.LLMConfig{Provider: "openai", APIKey: "k", BaseURL: llm.URL + "/v1", Model: "m"}
	e := newEnv(t, base)
	ctx := context.Background()
	to := time.Now().UTC().Truncate(24 * time.Hour)
	snaps, _ := (&spiky{}).Collect(ctx, to.Add(-24*time.Hour), to)
	must(t, e.store.SaveCostSnapshots(ctx, snaps))
	if _, err := e.m.Explain(ctx, models.BlameEdge{CostSnapshot: &snaps[0]}); err == nil {
		t.Error("explained a spike nothing is known about")
	}
	must(t, e.store.SaveCostDetails(ctx, snaps[0], []models.CostPart{{Usage: "NatGateway-Bytes", Region: "eu-west-1", USD: 400, NormalUSD: 10}}, to))
	for _, d := range []*models.DeployEvent{nil, {PRTitle: "Move uploads", OccurredAt: to.Add(-30 * time.Hour)}} {
		n, err := e.m.Explain(ctx, models.BlameEdge{CostSnapshot: &snaps[0], DeployEvent: d})
		must(t, err)
		mu.Lock()
		if n.By != "openai" || !strings.Contains(prompt, "NatGateway-Bytes") || !strings.Contains(prompt, "$400.00") || strings.Contains(prompt, "Move uploads") != (d != nil) ||
			strings.Contains(prompt, "the cause isn't known") != (d == nil) {
			t.Errorf("deploy %v: %+v\n%s", d, n, prompt)
		}
		mu.Unlock()
	}
}
