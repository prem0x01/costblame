package live_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prem0x01/costblame/internal/collect"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/internal/settings"
	"github.com/prem0x01/costblame/internal/store/sqlite"
	"github.com/prem0x01/costblame/pkg/models"
)

type fakeCost struct {
	calls atomic.Int64
	err   error
}

func (f *fakeCost) Name() string { return "aws" }
func (f *fakeCost) Collect(_ context.Context, _, _ time.Time) ([]models.CostSnapshot, error) {
	f.calls.Add(1)
	return nil, f.err
}

type env struct {
	t     *testing.T
	m     *live.Manager
	store *sqlite.Store
	set   *settings.Service
	mu    sync.Mutex
	srcs  []*fakeCost
	next  error
}

func newEnv(t *testing.T, base *config.Config) *env {
	t.Helper()
	f, _ := os.CreateTemp("", "costblame-live-*.db")
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })
	store, err := sqlite.New(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	box, _ := settings.LoadBox("")
	set := settings.NewService(store, box)
	if base == nil {
		base = &config.Config{}
	}
	base.Cost.PollInterval = 20 * time.Millisecond
	m, err := live.New(base, store, set)
	if err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, m: m, store: store, set: set}
	m.SetCostSourceFactory(func(context.Context, config.CostConfig) (collect.CostSource, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		src := &fakeCost{err: e.next}
		e.srcs = append(e.srcs, src)
		return src, nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) sources() []*fakeCost {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]*fakeCost(nil), e.srcs...)
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func deliver(m *live.Manager, source, sig string, body []byte) int {
	req := httptest.NewRequest("POST", "/webhooks/"+source, bytes.NewReader(body))
	req.SetPathValue("source", source)
	req.Header.Set("X-Hub-Signature-256", sig)
	req.Header.Set("X-GitHub-Event", "ping")
	rec := httptest.NewRecorder()
	m.Webhooks().ServeHTTP(rec, req)
	return rec.Code
}

func TestWebhooks_OnlyVerifiedDeliveriesCount(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	body := []byte(`{"zen":"hi"}`)

	if got := deliver(e.m, "github", sign("s3cret", body), body); got != http.StatusNotFound {
		t.Errorf("an unconnected source answered %d, want 404", got)
	}

	must(t, e.set.Save(ctx, config.SecGitHub, map[string]string{"webhook_secret": "s3cret"}, "admin"))
	must(t, e.m.Reload(ctx))
	if !e.m.Status(ctx).Source("github").Enabled || e.m.Status(ctx).Source("github").Connected() {
		t.Fatal("a configured source must be enabled but not yet connected")
	}

	if got := deliver(e.m, "github", sign("wrong-secret", body), body); got != http.StatusUnauthorized {
		t.Errorf("forged signature answered %d, want 401", got)
	}
	if got := deliver(e.m, "github", "", body); got != http.StatusUnauthorized {
		t.Errorf("unsigned request answered %d, want 401", got)
	}
	if e.m.Status(ctx).Source("github").Connected() {
		t.Fatal("a delivery that failed verification marked the source connected")
	}

	if got := deliver(e.m, "github", sign("s3cret", body), body); got != http.StatusOK {
		t.Fatalf("signed ping answered %d, want 200", got)
	}
	if !e.m.Status(ctx).Source("github").Connected() {
		t.Error("a verified delivery did not mark the source connected")
	}
}

func TestWebhooks_DisconnectStopsAccepting(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	body := []byte(`{}`)
	must(t, e.set.Save(ctx, config.SecGitHub, map[string]string{"webhook_secret": "s3cret"}, "a"))
	must(t, e.m.Reload(ctx))
	must(t, e.set.Delete(ctx, config.SecGitHub))
	must(t, e.m.Reload(ctx))
	if got := deliver(e.m, "github", sign("s3cret", body), body); got != http.StatusNotFound {
		t.Errorf("a disconnected source answered %d, want 404", got)
	}
}

func TestWebhooks_RotatingASecretRejectsTheOldOne(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	body := []byte(`{}`)
	must(t, e.set.Save(ctx, config.SecGitHub, map[string]string{"webhook_secret": "old"}, "a"))
	must(t, e.m.Reload(ctx))
	must(t, e.set.Save(ctx, config.SecGitHub, map[string]string{"webhook_secret": "new"}, "a"))
	must(t, e.m.Reload(ctx))
	if got := deliver(e.m, "github", sign("old", body), body); got != http.StatusUnauthorized {
		t.Errorf("the old secret answered %d, want 401", got)
	}
	if got := deliver(e.m, "github", sign("new", body), body); got != http.StatusOK {
		t.Errorf("the new secret answered %d, want 200", got)
	}
}

// Deliveries arriving while settings change must never panic or race.
func TestReload_SwapsSafelyUnderTraffic(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	body := []byte(`{}`)
	must(t, e.set.Save(ctx, config.SecGitHub, map[string]string{"webhook_secret": "a"}, "x"))
	must(t, e.m.Reload(ctx))

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					deliver(e.m, "github", sign("a", body), body)
					deliver(e.m, "gitlab", "", body)
					e.m.Status(ctx)
				}
			}
		}()
	}
	for i := 0; i < 30; i++ {
		secret := "a"
		if i%2 == 1 {
			secret = "b"
		}
		must(t, e.set.Save(ctx, config.SecGitHub, map[string]string{"webhook_secret": secret}, "x"))
		must(t, e.set.Save(ctx, config.SecLLM, map[string]string{"provider": "none"}, "x"))
		must(t, e.m.Reload(ctx))
	}
	close(stop)
	wg.Wait()
}

func TestCost_OnePollerAfterManyReloads(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	for _, region := range []string{"eu-west-1", "us-west-2", "ap-south-1"} {
		must(t, e.set.Save(ctx, config.SecAWS, map[string]string{"region": region}, "x"))
		must(t, e.m.Reload(ctx))
	}
	srcs := e.sources()
	if len(srcs) != 4 { // the initial one plus one per changed setting
		t.Fatalf("built %d cost sources, want 4", len(srcs))
	}
	time.Sleep(30 * time.Millisecond) // anything still polling would keep counting
	before := make([]int64, len(srcs))
	for i, s := range srcs {
		before[i] = s.calls.Load()
	}
	time.Sleep(150 * time.Millisecond)
	for i, s := range srcs[:len(srcs)-1] {
		if s.calls.Load() != before[i] {
			t.Errorf("replaced cost source #%d is still being polled", i)
		}
	}
	if last := srcs[len(srcs)-1]; last.calls.Load() == before[len(srcs)-1] {
		t.Error("the current cost source is not being polled")
	}
}

func TestCost_UnchangedSettingsKeepThePoller(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	must(t, e.set.Save(ctx, config.SecSlack, map[string]string{"bot_token": "x", "channel": "#a"}, "x"))
	must(t, e.m.Reload(ctx))
	if n := len(e.sources()); n != 1 {
		t.Errorf("changing Slack rebuilt the cost source (%d sources)", n)
	}
}

func TestVerifyCost_ReportsAndRateLimits(t *testing.T) {
	e := newEnv(t, nil)
	ctx := context.Background()
	e.mu.Lock()
	e.next = errors.New("operation error: get credentials: failed to refresh cached credentials, no EC2 IMDS role found")
	e.mu.Unlock()
	must(t, e.set.Save(ctx, config.SecAWS, map[string]string{"region": "eu-west-1"}, "x"))
	must(t, e.m.Reload(ctx))

	st, err := e.m.VerifyCost(ctx)
	if err == nil || st.Connected() {
		t.Fatalf("a failing source reported connected: %+v, %v", st, err)
	}
	if st.LastError == "" || len(st.LastError) > 200 {
		t.Errorf("the error should be short plain language, got %q", st.LastError)
	}
	if _, err := e.m.VerifyCost(ctx); !errors.Is(err, live.ErrTooSoon) {
		t.Errorf("a second check right away: err = %v, want ErrTooSoon", err)
	}
}

func TestPreviewNarrative_UsesTheActiveGenerator(t *testing.T) {
	e := newEnv(t, nil)
	n, err := e.m.PreviewNarrative(context.Background())
	if err != nil || n.By != "" || n.Text == "" {
		t.Errorf("template preview = %+v, %v", n, err)
	}
}

func TestFriendlyCostError(t *testing.T) {
	for in, want := range map[string]string{
		"get credentials: failed to refresh cached credentials":            "can't find AWS credentials",
		"AccessDeniedException: User is not authorized":                    "not allowed to read costs",
		"InvalidClientTokenId: The security token":                         "rejected this access key",
		"OptInRequired: not subscribed":                                    "isn't turned on",
		"AccessDeniedException: User not enabled for cost explorer access": "isn't turned on",
	} {
		if got := live.FriendlyCostError(errors.New(in)); !bytes.Contains([]byte(got), []byte(want)) {
			t.Errorf("FriendlyCostError(%q) = %q, want it to mention %q", in, got, want)
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
