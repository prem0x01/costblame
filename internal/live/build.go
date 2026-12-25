// Package live builds the running parts of costblame (cost poller, deploy
// webhook receivers, narrative generator, alert notifier) from configuration and
// can swap them while the server runs, so settings saved in the setup UI take
// effect without a restart.
package live

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/textproto"
	"os"
	"strings"
	"syscall"

	"github.com/prem0x01/costblame/internal/collect"
	argocdcollect "github.com/prem0x01/costblame/internal/collect/argocd"
	githubcollect "github.com/prem0x01/costblame/internal/collect/github"
	gitlabcollect "github.com/prem0x01/costblame/internal/collect/gitlab"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/internal/narrative"
	"github.com/prem0x01/costblame/internal/notify"
	emailnotify "github.com/prem0x01/costblame/internal/notify/email"
	slacknotify "github.com/prem0x01/costblame/internal/notify/slack"
	webhooknotify "github.com/prem0x01/costblame/internal/notify/webhook"
)

// buildDestinations returns every configured alert destination. One that is
// misconfigured is reported and left out; the others still work.
func buildDestinations(cfg config.NotifyConfig) (dests []notify.Notifier, problems map[string]string) {
	problems = map[string]string{}
	if cfg.Slack.BotToken != "" {
		dests = append(dests, slacknotify.New(cfg.Slack.BotToken, cfg.Slack.Channel, cfg.Slack.MinConfidence, cfg.Slack.SigningSecret != ""))
	}
	if cfg.Email.Enabled() {
		if n, err := newEmail(cfg.Email); err != nil {
			slog.Error("email alerts are off", "err", err)
			problems[config.SecEmail] = err.Error()
		} else {
			dests = append(dests, n)
		}
	}
	if cfg.Webhook.URL != "" {
		dests = append(dests, webhooknotify.New(cfg.Webhook.URL, cfg.Webhook.MinConfidence))
	}
	return dests, problems
}

func newEmail(c config.EmailConfig) (*emailnotify.Notifier, error) {
	return emailnotify.New(emailnotify.Config{Host: c.Host, Port: c.Port, Security: c.Security,
		Username: c.Username, Password: c.Password, From: c.From, To: c.To})
}

// buildDeploySources returns every CI/CD adapter whose credentials are
// configured (via YAML, COSTBLAME_* env vars, or the conventional
// GITHUB_*/GITLAB_* env vars). Filling in a source is what enables it.
func buildDeploySources(cfg config.SourcesConfig, sm *correlate.ServiceMap) map[string]webhookSource {
	sources := make(map[string]webhookSource)
	switch {
	case cfg.GitHub.WebhookSecret != "":
		sources["github"] = githubcollect.NewWebhookHandler(cfg.GitHub.WebhookSecret, cfg.GitHub.Token, cfg.GitHub.DeployWorkflows, sm)
		if len(cfg.GitHub.DeployWorkflows) == 0 {
			slog.Info("github: sources.github.deploy_workflows not set — every successful push-triggered " +
				"workflow run on main/release/deploy branches counts as a deploy (one per commit); " +
				"set it to your deploy workflow(s) for precise deploy times")
		}
	case cfg.GitHub.Token != "":
		// An HMAC computed with an empty key is trivially forgeable, so a
		// receiver without a secret would let anyone inject deploy events.
		slog.Warn("github token configured but sources.github.webhook_secret is empty — " +
			"refusing to mount the GitHub webhook receiver; set a webhook secret to enable it")
	}
	if cfg.GitLab.WebhookSecret != "" {
		sources["gitlab"] = gitlabcollect.New(cfg.GitLab.WebhookSecret, gitlabcollect.Options{
			Token:      cfg.GitLab.Token,
			BaseURL:    cfg.GitLab.BaseURL,
			ServiceMap: sm,
		})
	}
	switch {
	case cfg.ArgoCD.Enabled && cfg.ArgoCD.Token != "":
		sources["argocd"] = argocdcollect.New(cfg.ArgoCD.Token, sm)
	case cfg.ArgoCD.Enabled:
		// Unauthenticated, the endpoint would let anyone inject fake deploys.
		slog.Warn("sources.argocd.enabled is true but sources.argocd.token is empty — " +
			"refusing to mount the ArgoCD webhook receiver; set a token and send it as " +
			"an `Authorization: Bearer <token>` header from ArgoCD's webhook notification")
	}
	for name := range sources {
		slog.Info("deploy source enabled", "source", name)
	}
	for _, w := range serviceSignalWarnings(cfg, sm, sources) {
		slog.Warn(w)
	}
	return sources
}

// NewServiceMap builds the service ownership map from config, failing fast on a
// rule that could never match anything useful.
func NewServiceMap(cfg config.CorrelationConfig) (*correlate.ServiceMap, error) {
	entries := make([]correlate.ServiceMapEntry, 0, len(cfg.ServiceMap))
	for _, e := range cfg.ServiceMap {
		entries = append(entries, correlate.ServiceMapEntry{Match: e.Match, Services: e.Services})
	}
	paths := make([]correlate.PathPattern, 0, len(cfg.PathPatterns))
	for _, p := range cfg.PathPatterns {
		paths = append(paths, correlate.PathPattern{Pattern: p.Pattern, Service: p.Service})
	}
	sm, err := correlate.NewServiceMap(entries, paths)
	if err != nil {
		return nil, fmt.Errorf("correlation config: %w", err)
	}
	return sm, nil
}

// serviceSignalWarnings explains, for each enabled deploy source, when its
// deploys cannot possibly match a spiking service. Without a service match the
// best score is 0.625, under the 0.65 alert threshold, so such a source would
// store candidates but never alert; better to say so at startup than to look
// broken later.
func serviceSignalWarnings(cfg config.SourcesConfig, sm *correlate.ServiceMap, enabled map[string]webhookSource) []string {
	var out []string
	if _, ok := enabled["github"]; ok && cfg.GitHub.Token == "" && !sm.HasRepoRules() {
		out = append(out, "github: no sources.github.token and no correlation.service_map rule — GitHub deploys will carry "+
			"no changed files and no service, so they cannot match a spiking service or reach the alert threshold; "+
			"set a token or add a service_map rule")
	}
	if _, ok := enabled["gitlab"]; ok && cfg.GitLab.Token == "" && !sm.HasRepoRules() {
		out = append(out, "gitlab: no sources.gitlab.token and no correlation.service_map rule — GitLab deploys will carry "+
			"no changed files and no service, so they cannot match a spiking service or reach the alert threshold; "+
			"set a read_api token or add a service_map rule")
	}
	if _, ok := enabled["argocd"]; ok && !sm.HasRepoRules() {
		out = append(out, "argocd: sync events carry no changed files, so ArgoCD deploys can only match a service through "+
			"correlation.service_map; add a rule matching your application name or repository, or they cannot reach the alert threshold")
	}
	return out
}

// webhookSource is a deploy source that receives its events over HTTP.
type webhookSource interface {
	collect.DeploySource
	http.Handler
}

// Models used when none is configured.
const (
	DefaultOpenAIModel = "gpt-6-luna"
	DefaultOllamaModel = "llama3.1"
)

// buildNarrator selects the LLM adapter for the configured provider.
// With no provider set, it auto-detects from whichever conventional env var is
// present (ANTHROPIC_API_KEY, OPENAI_API_KEY, OLLAMA_HOST). A missing key
// degrades to template narratives instead of failing — costblame never
// requires an LLM to run. The returned string is the effective mode
// ("template", "anthropic", "openai", "ollama"), surfaced in the web UI's
// system status so an operator can see what's actually active.
func buildNarrator(cfg config.LLMConfig) (narrative.Provider, string, error) {
	provider := cfg.Provider
	if provider == "" || provider == "auto" {
		provider = detectLLMProvider(cfg)
		if provider != "none" {
			slog.Info("LLM provider auto-detected", "provider", provider)
		}
	}

	switch provider {
	case "none":
		slog.Info("no LLM configured — using template narratives")
		return nil, "template", nil

	case "anthropic":
		key := firstNonEmpty(cfg.APIKey, os.Getenv("ANTHROPIC_API_KEY"))
		if key == "" {
			slog.Warn("llm.provider is anthropic but no API key found — using template narratives")
			return nil, "template", nil
		}
		return narrative.New(key, cfg.Model), "anthropic", nil

	case "openai":
		key := firstNonEmpty(cfg.APIKey, os.Getenv("OPENAI_API_KEY"))
		base := firstNonEmpty(cfg.BaseURL, os.Getenv("OPENAI_BASE_URL"), "https://api.openai.com/v1")
		if key == "" && base == "https://api.openai.com/v1" {
			slog.Warn("llm.provider is openai but no API key found — using template narratives")
			return nil, "template", nil
		}
		model := cfg.Model
		if model == "" {
			if base != "https://api.openai.com/v1" {
				return nil, "", fmt.Errorf("llm.model is required when using a custom base_url (%s)", base)
			}
			model = DefaultOpenAIModel
		}
		return narrative.NewOpenAICompatible(base, key, model), "openai", nil

	case "ollama":
		base := firstNonEmpty(cfg.BaseURL, ollamaBaseURL(os.Getenv("OLLAMA_HOST")), "http://localhost:11434/v1")
		model := firstNonEmpty(cfg.Model, DefaultOllamaModel)
		return narrative.NewOpenAICompatible(base, cfg.APIKey, model), "ollama", nil

	default:
		return nil, "", fmt.Errorf("unknown llm provider %q — built-in: anthropic, openai, ollama, none; add your own by implementing narrative.Provider", cfg.Provider)
	}
}

// detectLLMProvider infers the provider from which credentials are present.
// Config fields win over env vars; the first match in order applies.
func detectLLMProvider(cfg config.LLMConfig) string {
	switch {
	case cfg.BaseURL != "":
		return "openai" // any OpenAI-compatible endpoint, hosted or local
	case cfg.APIKey != "":
		return "anthropic" // bare api_key keeps the historical default
	case os.Getenv("ANTHROPIC_API_KEY") != "":
		return "anthropic"
	case os.Getenv("OPENAI_API_KEY") != "" || os.Getenv("OPENAI_BASE_URL") != "":
		return "openai"
	case os.Getenv("OLLAMA_HOST") != "":
		return "ollama"
	default:
		return "none"
	}
}

// ollamaBaseURL converts an OLLAMA_HOST value ("http://127.0.0.1:11434") into
// the OpenAI-compatible endpoint Ollama serves under /v1.
func ollamaBaseURL(host string) string {
	if host == "" {
		return ""
	}
	host = strings.TrimRight(host, "/")
	if !strings.HasPrefix(host, "http://") && !strings.HasPrefix(host, "https://") {
		host = "http://" + host
	}
	if !strings.HasSuffix(host, "/v1") {
		host += "/v1"
	}
	return host
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

var errNoSlack = errors.New("slack is not set up")

func testSlack(ctx context.Context, cfg config.SlackConfig) error {
	return slacknotify.New(cfg.BotToken, cfg.Channel, cfg.MinConfidence, false).Test(ctx)
}

var errNoEmail = errors.New("email is not set up")

func testEmail(ctx context.Context, cfg config.EmailConfig) error {
	n, err := newEmail(cfg)
	if err != nil {
		return err
	}
	return n.Test(ctx)
}

// FriendlyEmailError turns a mail server's answer into an instruction.
func FriendlyEmailError(err error) string {
	if err == nil {
		return ""
	}
	var (
		rejected *emailnotify.RejectedError
		reply    *textproto.Error
		dns      *net.DNSError
		cert     *tls.CertificateVerificationError
		record   tls.RecordHeaderError
	)
	switch {
	case errors.Is(err, emailnotify.ErrNoStartTLS):
		return "This server doesn't offer encryption on that port. Try port 587 or 465."
	case errors.Is(err, emailnotify.ErrPlainAuth):
		return "Signing in needs an encrypted connection. Turn off \"no encryption\", or leave the username empty."
	case errors.Is(err, emailnotify.ErrNoAuth):
		return "This server doesn't accept a username and password on that port. Try port 587 or 465, or leave the username empty."
	case errors.As(err, &rejected):
		return "The mail server refused these addresses: " + strings.Join(rejected.Addresses, ", ") + "."
	case errors.As(err, &dns):
		return "There is no mail server called " + dns.Name + ". Check the name for typos."
	case errors.As(err, &cert):
		return "The server's certificate isn't valid for that name, so the connection isn't safe. Check the server name."
	case errors.As(err, &record):
		return "The server didn't answer with encryption on that port. Port 465 is encrypted from the start; most others are not. Try port 587."
	case errors.As(err, &reply):
		switch {
		case strings.Contains(reply.Msg, "5.7.139") || strings.Contains(reply.Msg, ".OUTLOOK.COM"):
			return "Microsoft 365 rejected this sign-in. Check the username and password. If they are right, password sign-in for SMTP (Authenticated SMTP) is off for this mailbox or organization: ask an administrator to allow it, or use another mail service."
		case reply.Code == 535 || reply.Code == 534:
			return "The server rejected this username or password. Gmail and some other providers need an app password instead of your normal one."
		case reply.Code == 530:
			return "This server needs a username and password."
		case strings.Contains(err.Error(), "sender refused"):
			return "The server won't send from that address. Use one that belongs to the account you sign in with, or that you have verified with your provider."
		}
		return "The mail server refused the message: " + reply.Error()
	case errors.Is(err, context.DeadlineExceeded) || os.IsTimeout(err):
		return "The mail server didn't answer. Check the name and port, and that this machine's network allows outgoing mail; many cloud providers block port 25."
	case errors.Is(err, syscall.ECONNREFUSED):
		return "Nothing answered on that port. Most providers use 587 or 465."
	}
	return "Sending failed: " + err.Error()
}

// FriendlySlackError turns Slack's error codes into an instruction.
func FriendlySlackError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for code, text := range map[string]string{
		"invalid_auth":      "Slack rejected this token. Copy the Bot User OAuth Token (it starts with xoxb-) from your Slack app.",
		"not_authed":        "Slack rejected this token. Copy the Bot User OAuth Token (it starts with xoxb-) from your Slack app.",
		"account_inactive":  "This Slack token belongs to a deactivated account.",
		"token_revoked":     "This Slack token was revoked. Create a new one.",
		"channel_not_found": "Slack can't find that channel. Use its exact name, for example #cloud-costs, or its channel ID.",
		"not_in_channel":    "The costblame bot isn't in that channel. In Slack, open the channel and run /invite @your-bot, then test again.",
		"is_archived":       "That channel is archived.",
		"missing_scope":     "The Slack app is missing the chat:write permission. Add it under OAuth & Permissions and reinstall the app.",
	} {
		if strings.Contains(msg, code) {
			return text
		}
	}
	return "Slack returned an error: " + msg
}
