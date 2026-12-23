package slack

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	slackapi "github.com/slack-go/slack"

	"github.com/prem0x01/costblame/pkg/models"
)

const (
	actionConfirm = "confirm_blame"
	actionDismiss = "dismiss_blame"
	actionsBlock  = "blame_actions"
)

// Click is one press of an alert's button.
type Click struct {
	EdgeID uuid.UUID
	Status models.BlameStatus // confirmed or dismissed
	UserID string             // Slack's ID for the person, e.g. "U012AB3CD"
	User   string             // their Slack handle
}

// Verdict is how the suspect stands after a click.
type Verdict struct {
	Status models.BlameStatus
	// By is who decided, when that was someone else before this click. A click on
	// an old alert must not overturn a decision already made.
	By string
}

// Reviewer applies a click. It returns sql.ErrNoRows when the suspect is gone.
type Reviewer func(ctx context.Context, c Click) (Verdict, error)

// Interactions receives button clicks from Slack. Slack signs each request with
// the app's signing secret, which is the only thing that authenticates it: this
// endpoint is public, so nothing in the body is looked at before that check.
type Interactions struct {
	secret string
	review Reviewer
	// respond sends the follow-up message; tests replace it.
	respond func(ctx context.Context, responseURL string, msg *slackapi.WebhookMessage) error
}

// NewInteractions builds the receiver for the app with this signing secret.
func NewInteractions(signingSecret string, review Reviewer) *Interactions {
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return &Interactions{secret: signingSecret, review: review,
		respond: func(ctx context.Context, u string, msg *slackapi.WebhookMessage) error {
			return slackapi.PostWebhookCustomHTTPContext(ctx, u, client, msg)
		}}
}

func (h *Interactions) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if !h.verified(r.Header, body) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}
	form, err := url.ParseQuery(string(body))
	if err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	var cb slackapi.InteractionCallback
	if err := json.Unmarshal([]byte(form.Get("payload")), &cb); err != nil {
		http.Error(w, "malformed payload", http.StatusBadRequest)
		return
	}
	click, ok := clickFrom(cb)
	if !ok { // another kind of interaction, or a button that isn't ours
		w.WriteHeader(http.StatusOK)
		return
	}

	verdict, err := h.review(r.Context(), click)
	msg := &slackapi.WebhookMessage{ResponseType: "ephemeral"}
	switch {
	case errors.Is(err, sql.ErrNoRows):
		msg.Text = "costblame no longer has this suspect, so nothing changed."
	case err != nil:
		slog.Error("slack: applying a click", "edge", click.EdgeID, "err", err)
		msg.Text = "costblame couldn't save that. Try again, or decide it in costblame."
	default:
		msg = decided(cb.Message, click, verdict)
	}
	// Slack wants its answer within three seconds, so the message is updated after
	// the reply.
	w.WriteHeader(http.StatusOK)
	if !slackHost(cb.ResponseURL) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := h.respond(ctx, cb.ResponseURL, msg); err != nil {
			slog.Warn("slack: the click was handled, but updating the message failed", "edge", click.EdgeID, "err", err)
		}
	}()
}

// verified checks Slack's signature and that the request is under five minutes
// old. The library's error text holds the expected signature: never return or
// log it.
func (h *Interactions) verified(header http.Header, body []byte) bool {
	if h.secret == "" {
		return false
	}
	v, err := slackapi.NewSecretsVerifier(header, h.secret)
	if err != nil {
		return false
	}
	_, _ = v.Write(body)
	return v.Ensure() == nil
}

func clickFrom(cb slackapi.InteractionCallback) (Click, bool) {
	if cb.Type != slackapi.InteractionTypeBlockActions {
		return Click{}, false
	}
	for _, a := range cb.ActionCallback.BlockActions {
		c := Click{UserID: cb.User.ID, User: cb.User.Name}
		switch a.ActionID {
		case actionConfirm:
			c.Status = models.BlameStatusConfirmed
		case actionDismiss:
			c.Status = models.BlameStatusDismissed
		default:
			continue
		}
		id, err := uuid.Parse(a.Value)
		if err != nil {
			return Click{}, false
		}
		c.EdgeID = id
		return c, true
	}
	return Click{}, false
}

var slackUserID = regexp.MustCompile(`^[UW][A-Z0-9]{2,20}$`)

// decided is the alert again with its buttons replaced by the outcome, so the
// channel sees who decided and nobody clicks twice.
func decided(orig slackapi.Message, c Click, v Verdict) *slackapi.WebhookMessage {
	who := escape(v.By)
	if who == "" {
		who = escape(c.User)
		if slackUserID.MatchString(c.UserID) {
			who = "<@" + c.UserID + ">"
		}
	}
	text := ":no_entry_sign: Ruled out by " + who
	if v.Status == models.BlameStatusConfirmed {
		text = ":white_check_mark: Confirmed as the cause by " + who
	}
	blocks := slackapi.Blocks{}
	for _, b := range orig.Blocks.BlockSet {
		if b.BlockType() != slackapi.MBTAction {
			blocks.BlockSet = append(blocks.BlockSet, b)
		}
	}
	blocks.BlockSet = append(blocks.BlockSet, slackapi.NewContextBlock("",
		slackapi.NewTextBlockObject("mrkdwn", text, false, false)))
	return &slackapi.WebhookMessage{ReplaceOriginal: true, Text: text, Blocks: &blocks}
}

// slackHost reports whether u is one of Slack's own addresses. The request is
// signed, but there is no reason to ever post anywhere else.
func slackHost(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.User != nil {
		return false
	}
	h := strings.ToLower(u.Host)
	return h == "hooks.slack.com" || h == "hooks.slack-gov.com"
}
