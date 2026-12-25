package slack

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	slackapi "github.com/slack-go/slack"

	"github.com/prem0x01/costblame/pkg/models"
)

const secret = "0123456789abcdef0123456789abcdef"

var edgeID = uuid.MustParse("11111111-2222-3333-4444-555555555555")

func payload(action, value, responseURL string) string {
	return fmt.Sprintf(`{"type":"block_actions","user":{"id":"U012AB3CD","username":"alice","name":"alice"},"response_url":%q,
	"message":{"type":"message","blocks":[
	  {"type":"section","text":{"type":"mrkdwn","text":"*Cost spike*"}},
	  {"type":"actions","block_id":"blame_actions","elements":[{"type":"button","action_id":"confirm_blame","text":{"type":"plain_text","text":"Confirm"},"value":"x"}]}]},
	"actions":[{"type":"button","block_id":"blame_actions","action_id":%q,"value":%q}]}`, responseURL, action, value)
}

type harness struct {
	h      *Interactions
	clicks []Click
	sent   chan *slackapi.WebhookMessage
}

func newHarness(v Verdict, err error) *harness {
	x := &harness{sent: make(chan *slackapi.WebhookMessage, 1)}
	x.h = NewInteractions(secret, func(_ context.Context, c Click) (Verdict, error) {
		x.clicks = append(x.clicks, c)
		out := v
		if out.Status == "" {
			out.Status = c.Status
		}
		return out, err
	})
	x.h.respond = func(_ context.Context, _ string, m *slackapi.WebhookMessage) error { x.sent <- m; return nil }
	return x
}

func (x *harness) post(key, payload string, at time.Time) int {
	body := url.Values{"payload": {payload}}.Encode()
	ts := fmt.Sprint(at.Unix())
	mac := hmac.New(sha256.New, []byte(key))
	fmt.Fprintf(mac, "v0:%s:%s", ts, body)
	r := httptest.NewRequest("POST", "/webhooks/slack", strings.NewReader(body))
	r.Header.Set("X-Slack-Request-Timestamp", ts)
	if key != "" {
		r.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
	}
	w := httptest.NewRecorder()
	x.h.ServeHTTP(w, r)
	if w.Code == 401 && strings.Contains(w.Body.String(), "unexpected signature") {
		panic("the reply leaks the expected signature")
	}
	return w.Code
}

func (x *harness) message(t *testing.T) (*slackapi.WebhookMessage, string) {
	t.Helper()
	select {
	case m := <-x.sent:
		raw, _ := json.Marshal(m)
		return m, string(raw)
	case <-time.After(2 * time.Second):
		t.Fatal("no follow-up message")
		return nil, ""
	}
}

const respURL = "https://hooks.slack.com/actions/T/1/x"

func TestInteractions_AppliesASignedClick(t *testing.T) {
	x := newHarness(Verdict{}, nil)
	if code := x.post(secret, payload("confirm_blame", edgeID.String(), respURL), time.Now()); code != 200 {
		t.Fatalf("status %d", code)
	}
	if len(x.clicks) != 1 || x.clicks[0] != (Click{EdgeID: edgeID, Status: models.BlameStatusConfirmed, UserID: "U012AB3CD", User: "alice"}) {
		t.Fatalf("clicks = %+v", x.clicks)
	}
	m, raw := x.message(t)
	if !m.ReplaceOriginal || strings.Contains(raw, `"actions"`) || !strings.Contains(raw, "Cost spike") || !strings.Contains(m.Text, "Confirmed as the cause by <@U012AB3CD>") {
		t.Errorf("the alert should keep its text and trade its buttons for the outcome: %s", raw)
	}
	x.post(secret, payload("dismiss_blame", edgeID.String(), respURL), time.Now())
	if m, _ := x.message(t); x.clicks[1].Status != models.BlameStatusDismissed || !strings.Contains(m.Text, "Ruled out") {
		t.Errorf("dismiss: %+v, %q", x.clicks[1], m.Text)
	}
}

func TestInteractions_RefusesWhatSlackDidNotSend(t *testing.T) {
	good := payload("confirm_blame", edgeID.String(), respURL)
	x := newHarness(Verdict{}, nil)
	for name, code := range map[string]int{
		"wrong secret": x.post("another-secret-another-secret-00", good, time.Now()),
		"unsigned":     x.post("", good, time.Now()),
		"replayed":     x.post(secret, good, time.Now().Add(-6*time.Minute)),
		"from later":   x.post(secret, good, time.Now().Add(6*time.Minute)),
	} {
		if code != 401 {
			t.Errorf("%s: status %d, want 401", name, code)
		}
	}
	x.h.secret = ""
	if code := x.post("", good, time.Now()); code != 401 {
		t.Errorf("no secret configured: status %d, want 401", code)
	}
	if len(x.clicks) != 0 {
		t.Errorf("an unverified request changed something: %+v", x.clicks)
	}
}

func TestInteractions_IgnoresOtherButtonsAndBadIDs(t *testing.T) {
	x := newHarness(Verdict{}, nil)
	for _, p := range []string{payload("something_else", edgeID.String(), respURL), payload("confirm_blame", "not-an-id", respURL), `{"type":"view_submission"}`} {
		if code := x.post(secret, p, time.Now()); code != 200 {
			t.Errorf("status %d, want 200", code)
		}
	}
	if code := x.post(secret, "not json", time.Now()); code != 400 {
		t.Errorf("garbage: status %d, want 400", code)
	}
	if len(x.clicks) != 0 {
		t.Errorf("clicks = %+v", x.clicks)
	}
}

func TestInteractions_ExplainsWhatWentWrong(t *testing.T) {
	x := newHarness(Verdict{}, sql.ErrNoRows)
	x.post(secret, payload("confirm_blame", edgeID.String(), respURL), time.Now())
	if m, _ := x.message(t); m.ReplaceOriginal || !strings.Contains(m.Text, "no longer has") {
		t.Errorf("unknown suspect: %+v", m)
	}
	x = newHarness(Verdict{}, errors.New("disk full"))
	x.post(secret, payload("confirm_blame", edgeID.String(), respURL), time.Now())
	if m, _ := x.message(t); m.ReplaceOriginal || strings.Contains(m.Text, "disk") {
		t.Errorf("a failure must keep the buttons and not expose details: %+v", m)
	}
	x = newHarness(Verdict{Status: models.BlameStatusDismissed, By: "bob <!channel>"}, nil)
	x.post(secret, payload("confirm_blame", edgeID.String(), respURL), time.Now())
	if m, _ := x.message(t); !strings.Contains(m.Text, "Ruled out by bob &lt;!channel&gt;") {
		t.Errorf("an earlier decision should be shown, escaped: %q", m.Text)
	}
}

func TestInteractions_OnlyRepliesToSlack(t *testing.T) {
	for u, want := range map[string]bool{
		respURL: true, "http://hooks.slack.com/x": false, "https://hooks.slack.com.evil.example/x": false,
		"https://x@hooks.slack.com/": false, "https://169.254.169.254/": false, "": false,
	} {
		if slackHost(u) != want {
			t.Errorf("slackHost(%q) = %v", u, !want)
		}
	}
}
