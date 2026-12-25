package live_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/pkg/models"
)

// The whole path: a spike in the store, the watcher that Start runs, a real
// HTTP call to the configured destination, and the delivery log.
func TestAlerts_ReachTheDestination(t *testing.T) {
	got := make(chan map[string]any, 4)
	hook := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		got <- m
	}))
	defer hook.Close()
	base := &config.Config{}
	base.Notify.Webhook.URL = hook.URL + "/secret-path"
	base.Server.PublicURL = "https://cb.example.com/"
	e := newEnv(t, base)
	ctx := context.Background()

	snap := models.CostSnapshot{PeriodStart: time.Now().UTC().Truncate(24 * time.Hour), Service: "AWS Lambda", AmountUSD: 500, DeltaPct: 400}
	must(t, e.m.Notifier().Send(ctx, models.BlameGraph{Anomaly: snap, TopBlame: &models.BlameEdge{ConfidenceScore: 0.8,
		DeployEvent: &models.DeployEvent{PRNumber: 7, PRAuthor: "alice"}}}))
	select {
	case m := <-got:
		if m["event"] != "cost_spike" || m["service"] != "AWS Lambda" || m["pr_author"] != "alice" ||
			m["url"] != "https://cb.example.com/anomalies/"+snap.ID.String() {
			t.Errorf("payload = %v", m)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the alert was not delivered within 5 seconds")
	}
	for i := 0; ; i++ {
		recs, err := e.store.RecentAlerts(ctx, 5)
		must(t, err)
		if len(recs) == 1 && recs[0].Deliveries[0].State == models.DeliverySent {
			break
		}
		if i > 100 {
			t.Fatalf("not recorded as sent: %+v", recs)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// One bad destination must not take the others down with it.
func TestAlerts_ABadEmailConfigIsReported(t *testing.T) {
	base := &config.Config{}
	base.Notify.Email = config.EmailConfig{Host: "smtp.example.com", From: "not an address", To: []string{"a@example.com"}}
	base.Notify.Webhook.URL = "http://127.0.0.1:1/x"
	e := newEnv(t, base)
	st := e.m.Status(context.Background())
	if st.Problems[config.SecEmail] == "" || st.EmailConfigured || !st.WebhookSet || !st.AlertsOn() {
		t.Errorf("status = %+v", st)
	}
}

func TestFriendlyEmailError(t *testing.T) {
	if live.FriendlyEmailError(nil) != "" || live.FriendlyEmailError(errors.New("odd")) != "Sending failed: odd" {
		t.Error("unexpected wording")
	}
	for _, msg := range []string{"5.7.139 Authentication unsuccessful, basic authentication is disabled.", "5.7.3 Authentication unsuccessful [AB1.PROD.OUTLOOK.COM]"} {
		if got := live.FriendlyEmailError(&textproto.Error{Code: 535, Msg: msg}); !strings.Contains(got, "Microsoft 365") {
			t.Errorf("%s: got %q", msg, got)
		}
	}
}
