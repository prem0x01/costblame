package live

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/prem0x01/costblame/internal/alert"
	githubcollect "github.com/prem0x01/costblame/internal/collect/github"
	gitlabcollect "github.com/prem0x01/costblame/internal/collect/gitlab"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/internal/narrative"
	"github.com/prem0x01/costblame/pkg/models"
)

// CostStatus is how the cloud-bill connection is doing.
type CostStatus struct {
	Provider    string
	LastAttempt time.Time
	LastSuccess time.Time
	// LastError is a plain-language reason the last attempt failed; empty if it worked.
	LastError string
	Snapshots int
}

// Connected is true once a collection has succeeded and the latest one did not fail.
func (c CostStatus) Connected() bool { return !c.LastSuccess.IsZero() && c.LastError == "" }

// SourceStatus is one deploy source.
type SourceStatus struct {
	Name         string
	Enabled      bool
	HasDelivery  bool
	LastDelivery time.Time
	Warnings     []string
	Problem      string // why the latest deploy could not be looked up; empty if it worked
}

// Connected is true once a verified delivery has arrived.
func (s SourceStatus) Connected() bool { return s.Enabled && s.HasDelivery }

// Status is everything the setup pages and the dashboard need.
type Status struct {
	Cost            CostStatus
	Sources         []SourceStatus
	PollInterval    time.Duration // how often the bill is checked
	Narrative       string        // "template" or the LLM provider
	AIProblem       string        // why the latest AI explanation failed; empty if it worked
	SlackConfigured bool
	SlackButtons    bool // alerts can be confirmed or dismissed in Slack
	EmailConfigured bool
	AlertRules      alert.Rules
	WebhookSet      bool
	PublicURL       string              // address used for links in alerts
	Problems        map[string]string   // section -> why it could not start
	Unreadable      map[string][]string // section -> secrets that must be entered again
}

// CostStatus returns the current cloud-bill status.
func (m *Manager) CostStatus() CostStatus {
	m.stMu.RLock()
	defer m.stMu.RUnlock()
	return m.cost
}

// AlertsOn is true when alerts have somewhere to go.
func (s Status) AlertsOn() bool { return s.SlackConfigured || s.EmailConfigured || s.WebhookSet }

// AnySourceConnected is true when at least one deploy source has received a
// verified delivery.
func (s Status) AnySourceConnected() bool {
	for _, src := range s.Sources {
		if src.Connected() {
			return true
		}
	}
	return false
}

// Source returns the named source's status.
func (s Status) Source(name string) SourceStatus {
	for _, src := range s.Sources {
		if src.Name == name {
			return src
		}
	}
	return SourceStatus{Name: name}
}

// RequiredDone counts the finished required steps (cloud bill, deploys); 2 is all.
func (s Status) RequiredDone() int {
	n := 0
	if s.Cost.Connected() {
		n++
	}
	if s.AnySourceConnected() {
		n++
	}
	return n
}

// Complete is true when both required steps are done.
func (s Status) Complete() bool { return s.RequiredDone() == 2 }

// Status gathers the current state.
func (m *Manager) Status(ctx context.Context) Status {
	m.mu.Lock()
	cur := m.cur
	m.mu.Unlock()

	m.stMu.RLock()
	st := Status{Cost: m.cost, Narrative: m.narrative, SlackConfigured: m.slackOn, SlackButtons: m.slackButtons,
		EmailConfigured: m.emailOn, AlertRules: m.rules, WebhookSet: m.webhookOn,
		AIProblem: FriendlyAIError(m.aiErr), Problems: m.problems, Unreadable: m.unreadable}
	m.stMu.RUnlock()

	if cur != nil {
		st.PollInterval, st.PublicURL = cur.Cost.PollInterval, cur.Server.PublicURL
	}
	enabled := (*m.hooks.Load())
	for _, name := range SourceNames {
		s := SourceStatus{Name: name}
		if h, ok := enabled[name]; ok {
			s.Enabled = true
			if rc, ok := h.(*recorder); ok {
				if p, ok := rc.next.(interface{ Problem() string }); ok {
					s.Problem = p.Problem()
				}
			}
			if t, ok, err := m.store.LastDelivery(ctx, name); err == nil && ok {
				s.HasDelivery, s.LastDelivery = true, t
			}
			if cur != nil {
				s.Warnings = sourceHints(name, cur.Sources, m.sm)
			}
		}
		st.Sources = append(st.Sources, s)
	}
	return st
}

// Locked reports whether the config file or environment set a section, which
// makes it read-only in the UI.
func (m *Manager) Locked(section string) bool { return m.base.External[section] }

// FriendlyCostError turns an AWS SDK error into something a person can act on.
func FriendlyCostError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	has := func(subs ...string) bool {
		for _, s := range subs {
			if strings.Contains(msg, s) {
				return true
			}
		}
		return false
	}
	switch {
	case has("failed to refresh cached credentials", "NoCredentialProviders", "no EC2 IMDS role", "context deadline exceeded", "get credentials"):
		return "costblame can't find AWS credentials on this server. Enter an access key, or run costblame with an AWS role."
	case has("InvalidClientTokenId", "SignatureDoesNotMatch", "UnrecognizedClientException"):
		return "AWS rejected this access key. Check that the key ID and secret are correct and the key is active."
	case has("ExpiredToken"):
		return "These AWS credentials have expired. Use a long-lived access key or a role."
	case has("not enabled for cost explorer"): // AWS sends this as an AccessDeniedException too
		return "Cost Explorer isn't turned on for this AWS account, or your organization's management account doesn't let this account use it. Open Cost Explorer once in the AWS console; the first data takes about 24 hours."
	case has("AccessDenied", "not authorized"):
		return "The credentials work but are not allowed to read costs. Allow the ce:GetCostAndUsage action for this user or role."
	case has("DataUnavailable"):
		return "AWS is still preparing this account's cost data. That takes about 24 hours after Cost Explorer is first opened. costblame keeps trying by itself."
	case has("OptInRequired", "not enabled", "has not been enabled"):
		return "Cost Explorer isn't turned on for this AWS account. Open Cost Explorer once in the AWS console; the first data takes about 24 hours."
	}
	if len(msg) > 300 {
		msg = msg[:300] + "…"
	}
	return "AWS returned an error: " + msg
}

// SampleEdge is a made-up blame used to preview narratives and alerts.
func SampleEdge() models.BlameEdge {
	now := time.Now().UTC()
	return models.BlameEdge{
		ConfidenceScore: 0.82,
		CostSnapshot: &models.CostSnapshot{Service: "AWS Lambda", PeriodStart: now.Add(-24 * time.Hour), PeriodEnd: now,
			AmountUSD: 184.20, PrevAmountUSD: 61.40, DeltaPct: 200, AnomalyScore: 6.2},
		DeployEvent: &models.DeployEvent{PRNumber: 1423, PRTitle: "Raise the worker memory limit", PRAuthor: "sample-dev",
			PRTeam: "platform", OccurredAt: now.Add(-26 * time.Hour), Environment: "production",
			ChangedFiles: []string{"services/worker/handler.go"}},
	}
}

// AIWait is the longest a person waits for the AI on a page.
const AIWait = 60 * time.Second

// PreviewNarrative explains a sample blame, so a person sees what their alerts
// will read like and that the provider works.
func (m *Manager) PreviewNarrative(ctx context.Context) (models.Narrative, error) {
	w := m.gen.Load()
	if w.Provider == nil {
		return w.Write(ctx, SampleEdge()), nil
	}
	return m.Explain(ctx, SampleEdge())
}

// ErrAIBusy means the AI is still writing something else.
var ErrAIBusy = errors.New("the AI is still writing another explanation")

// Explain asks the AI about any suspect, including ones no alert was sent for, or
// about a spike by itself when edge has no deploy.
// Requests cost money, so there is only ever one at a time.
func (m *Manager) Explain(ctx context.Context, edge models.BlameEdge) (models.Narrative, error) {
	if !m.aiMu.TryLock() {
		return models.Narrative{}, ErrAIBusy
	}
	defer m.aiMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, AIWait)
	defer cancel()
	return m.gen.Load().Ask(ctx, m.withParts(ctx, edge))
}

// noteAI remembers how the latest request went, unless the settings have
// changed since it was sent.
func (m *Manager) noteAI(w *narrative.Writer, err error) {
	m.stMu.Lock()
	defer m.stMu.Unlock()
	if m.gen.Load() == w {
		m.aiErr = err
	}
}

// FriendlyAIError turns an AI provider's error into something a person can act on.
func FriendlyAIError(err error) string {
	if err == nil {
		return ""
	}
	var se *narrative.StatusError
	var ne *net.OpError
	switch {
	case errors.Is(err, ErrAIBusy):
		return "The AI is still writing another explanation. Try again in a moment."
	case errors.Is(err, narrative.ErrUnsafe):
		return "The AI's reply had a link or a mention in it, so costblame didn't use it. Try again, or check the pull request's title for anything odd."
	case errors.Is(err, context.DeadlineExceeded):
		return "The AI took too long to answer. A smaller model may be faster."
	case errors.As(err, &se):
		switch {
		case se.Code == http.StatusUnauthorized || se.Code == http.StatusForbidden:
			return "The AI provider rejected the API key. Check that it's correct and active."
		case se.Code == http.StatusNotFound:
			return "The AI provider doesn't have that model, or the server address is wrong. With Ollama, download the model first."
		case se.Code == http.StatusTooManyRequests:
			return "The AI provider is limiting requests, or the account is out of credit."
		case se.Code >= 500:
			return "The AI provider is having problems. Try again later."
		}
	case errors.As(err, &ne):
		return "costblame can't reach the AI server. Check the address and that it's running."
	}
	msg := err.Error()
	if r := []rune(msg); len(r) > 240 {
		msg = string(r[:240]) + "..."
	}
	return "The AI request failed: " + msg
}

// CheckToken reports whether a deploy tool rejects this access token, in words
// for the person who entered it. "" means it was accepted, or that the tool could
// not be asked.
func (m *Manager) CheckToken(ctx context.Context, source, baseURL, token string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if m.tokenTest(ctx, source, baseURL, token) == nil {
		return ""
	}
	if source == "gitlab" {
		return "GitLab doesn't accept this token, so it wasn't saved. Copy it again, and check the GitLab address if you host it yourself."
	}
	return "GitHub doesn't accept this token, so it wasn't saved. Copy it again, or create a new one."
}

func testToken(ctx context.Context, source, baseURL, token string) error {
	switch source {
	case "github":
		return githubcollect.CheckToken(ctx, token)
	case "gitlab":
		return gitlabcollect.CheckToken(ctx, baseURL, token)
	}
	return nil
}

// TestSlack sends a test message with the configured token and channel.
func (m *Manager) TestSlack(ctx context.Context) error {
	m.mu.Lock()
	cur := m.cur
	m.mu.Unlock()
	if cur == nil || cur.Notify.Slack.BotToken == "" {
		return errNoSlack
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return m.slackTest(ctx, cur.Notify.Slack)
}

// TestEmail sends a test message with the configured mail server.
func (m *Manager) TestEmail(ctx context.Context) error {
	m.mu.Lock()
	cur := m.cur
	m.mu.Unlock()
	if cur == nil || !cur.Notify.Email.Enabled() {
		return errNoEmail
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return m.emailTest(ctx, cur.Notify.Email)
}

// sourceHints explain, in plain language, when a connected source cannot yet
// lead to an alert. Without a service match a deploy scores at most 0.625, under
// the 0.65 alert threshold, so such a source would store candidates but never
// alert; better to say so than to look broken later. (serviceSignalWarnings is
// the same check worded for the log.)
func sourceHints(name string, cfg config.SourcesConfig, sm *correlate.ServiceMap) []string {
	switch {
	case name == "github" && cfg.GitHub.Token == "" && !sm.HasRepoRules():
		return []string{"Add a GitHub access token (step 2 below). Without one costblame can't see which files a deploy changed, so it can't tell which service it affected and won't alert on it."}
	case name == "gitlab" && cfg.GitLab.Token == "" && !sm.HasRepoRules():
		return []string{"Add a GitLab access token with read_api scope (step 2 below). Without one costblame can't see which files a deploy changed, so it can't tell which service it affected and won't alert on it."}
	case name == "argocd" && !sm.HasRepoRules():
		return []string{"ArgoCD events don't say which files changed, so costblame needs to be told which service each application belongs to. Add a correlation.service_map entry in the config file; until then these deploys are listed as candidates but won't trigger alerts."}
	}
	return nil
}
