package demo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

func use(t *testing.T, s *Space, r *http.Request, fn func(ctx context.Context)) {
	t.Helper()
	rec := httptest.NewRecorder()
	s.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { fn(r.Context()) })).ServeHTTP(rec, r)
	if rec.Code != http.StatusOK {
		t.Fatalf("demo answered %d: %s", rec.Code, rec.Body)
	}
}

func req() *http.Request { return httptest.NewRequest("GET", "/demo", nil) }

func TestDemo_RunsTheRealEngineOverSampleData(t *testing.T) {
	s := New()
	s.now = func() time.Time { return time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC) }
	use(t, s, req(), func(ctx context.Context) {
		states, _ := s.AnomalyStateCounts(ctx)
		if states[models.AnomalyStateConfirmed] == 0 || states[models.AnomalyStateResolved] == 0 {
			t.Errorf("the demo should hold confirmed and alerted spikes, got %v", states)
		}
		// The real engine scored the Lambda spike: alice's provisioned-concurrency
		// change must come out on top and be alerted.
		edges, err := s.ListBlameEdges(ctx, models.BlameEdgeFilter{Statuses: []models.BlameStatus{models.BlameStatusResolved}})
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
	})
}

// The database lives in one in-memory connection. A visitor who navigates away
// cancels their request; that must not take the demo down with it.
func TestDemo_SurvivesCancelledRequests(t *testing.T) {
	s := New()
	use(t, s, req(), func(context.Context) {})
	for i := 0; i < 20; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		use(t, s, req().WithContext(ctx), func(ctx context.Context) {
			_, _ = s.ListAnomalies(ctx, models.AnomalyFilter{})
		})
	}
	use(t, s, req(), func(ctx context.Context) {
		if n, err := s.DeployCount(ctx); err != nil || n == 0 {
			t.Errorf("the demo is gone after cancelled requests: %d deploys, %v", n, err)
		}
	})
}

func TestDemo_ResetUndoesReviewsAndRebuildsWhenStale(t *testing.T) {
	s := New()
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	pending := func() (n int) {
		use(t, s, req(), func(ctx context.Context) {
			c, _ := s.BlameStatusCounts(ctx)
			n = c[models.BlameStatusResolved]
		})
		return n
	}
	before := pending()
	use(t, s, req(), func(ctx context.Context) {
		edges, _ := s.ListBlameEdges(ctx, models.BlameEdgeFilter{Statuses: []models.BlameStatus{models.BlameStatusResolved}})
		if err := s.ReviewBlameEdge(ctx, edges[0].ID, models.BlameStatusConfirmed, "me", now); err != nil {
			t.Fatal(err)
		}
	})
	if pending() != before-1 {
		t.Fatal("a review in the demo should stick")
	}
	if err := s.Reset(); err != nil {
		t.Fatal(err)
	}
	if got := pending(); got != before {
		t.Errorf("after a reset %d alerted suspects, want %d", got, before)
	}

	now = now.AddDate(0, 0, 3)
	use(t, s, req(), func(ctx context.Context) {
		a, _ := s.ListAnomalies(ctx, models.AnomalyFilter{Limit: 1})
		if len(a) == 0 || now.Sub(a[0].PeriodStart) > 48*time.Hour {
			t.Errorf("a stale demo was not rebuilt around today: %+v", a)
		}
	})
}

func TestDemo_ConcurrentUseAndReset(t *testing.T) {
	s := New()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%4 == 0 {
				if err := s.Reset(); err != nil {
					t.Error(err)
				}
				return
			}
			s.Handler(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				if n, err := s.DeployCount(r.Context()); err != nil || n == 0 {
					t.Errorf("%d deploys, %v", n, err)
				}
			})).ServeHTTP(httptest.NewRecorder(), req())
		}(i)
	}
	wg.Wait()
}
