package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"strings"

	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/internal/narrative"
	"github.com/prem0x01/costblame/internal/settings"
	"github.com/prem0x01/costblame/pkg/models"
)

// Setup is the running system the setup pages inspect and change. *live.Manager
// implements it.
type Setup interface {
	Status(ctx context.Context) live.Status
	Reload(ctx context.Context) error
	VerifyCost(ctx context.Context) (live.CostStatus, error)
	PreviewNarrative(ctx context.Context) (models.Narrative, error)
	Explain(ctx context.Context, edge models.BlameEdge) (models.Narrative, error)
	CheckToken(ctx context.Context, source, baseURL, token string) (problem string)
	TestSlack(ctx context.Context) error
	TestEmail(ctx context.Context) error
	Locked(section string) bool
}

// WithSetup turns on the guided setup pages, which save settings through set and
// apply them live through s.
func WithSetup(s Setup, set *settings.Service) Option {
	return func(h *Handler) { h.setup, h.settings = s, set }
}

// systemStatus is what the sidebar shows. With live setup it reflects verified
// connections, not mere configuration.
func (h *Handler) systemStatus(ctx context.Context) SystemStatus {
	if h.setup == nil {
		return h.status
	}
	st := h.setup.Status(ctx)
	out := SystemStatus{NarrativeEngine: st.Narrative}
	if st.Cost.Connected() {
		out.CostProvider = firstNonEmptyStr(st.Cost.Provider, "aws")
	}
	for _, s := range st.Sources {
		if s.Connected() {
			out.DeploySources = append(out.DeploySources, s.Name)
		}
	}
	return out
}

func firstNonEmptyStr(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

func (h *Handler) registerSetup(mux *http.ServeMux) {
	mux.HandleFunc("GET /setup", h.SetupIndex)
	mux.HandleFunc("POST /blame/{id}/explain", h.ExplainBlame)
	mux.HandleFunc("POST /anomalies/{id}/explain", h.ExplainSpike)
	mux.HandleFunc("GET /setup/cost", h.SetupCost)
	mux.HandleFunc("GET /setup/deploys", h.SetupDeploys)
	mux.HandleFunc("GET /setup/deploys/{source}", h.SetupSource)
	mux.HandleFunc("GET /setup/deploys/{source}/status", h.SetupSourceStatus)
	mux.HandleFunc("GET /setup/extras", h.SetupExtras)
	mux.HandleFunc("GET /setup/done", h.SetupDone)

	mux.HandleFunc("POST /admin/setup/cost", h.CostSave)
	mux.HandleFunc("POST /admin/setup/cost/verify", h.CostVerify)
	mux.HandleFunc("POST /admin/setup/cost/disconnect", h.CostDisconnect)
	mux.HandleFunc("POST /admin/setup/deploys/{source}/connect", h.SourceConnect)
	mux.HandleFunc("POST /admin/setup/deploys/{source}/regenerate", h.SourceRegenerate)
	mux.HandleFunc("POST /admin/setup/deploys/{source}/options", h.SourceOptions)
	mux.HandleFunc("POST /admin/setup/deploys/{source}/disconnect", h.SourceDisconnect)
	mux.HandleFunc("POST /admin/setup/email", h.EmailSave)
	mux.HandleFunc("POST /admin/setup/email/disconnect", h.EmailDisconnect)
	mux.HandleFunc("POST /admin/setup/alerts", h.RulesSave)
	mux.HandleFunc("POST /admin/setup/slack", h.SlackSave)
	mux.HandleFunc("POST /admin/setup/slack/disconnect", h.SlackDisconnect)
	mux.HandleFunc("POST /admin/setup/llm", h.LLMSave)
	mux.HandleFunc("POST /admin/setup/llm/disconnect", h.LLMDisconnect)
}

// ---- page data ----

type stepNav struct {
	Num   int
	Key   string
	Label string
	URL   string
	State string // done, current, todo
	Done  bool   // finished, even when it is also the current page

	Optional bool
}

type awsView struct {
	Locked     bool
	View       settings.View
	Saved      bool // someone has chosen a way in; before that, a failure is no one's mistake
	UseKeys    bool // an access key is stored
	PreferKeys bool // preselect the access key option
	Region     string
	Status     live.CostStatus
	Problem    string
}

type sourceCard struct {
	Name       string
	Title      string
	Section    string
	Status     live.SourceStatus
	Locked     bool
	Blurb      string
	BaseAddr   string // this server as the browser sees it
	Port       string
	WebhookURL string
	Secret     string // the shared secret or token the user pastes into the other system; admins only
	// SecretHidden is set for members: the secret lets anyone forge deploy
	// events, so only someone who could replace it gets to read it.
	SecretHidden bool
	View         settings.View
	Workflows    string
	BaseURL      string
	Warnings     []string
	URLWarning   string
	Unreachable  bool // the address only works on this machine
	NeedsDetail  bool // connected, but its deploys cannot trigger an alert yet
	Problem      string
}

type simpleView struct {
	Locked     bool
	Configured bool
	View       settings.View
	Provider   string
	Channel    string
	Model      string
	BaseURL    string
	Problem    string
	Buttons    bool   // Slack alerts can be answered in Slack
	ClickURL   string // where Slack should send button clicks
	URLWarning string // why Slack may not reach ClickURL
	Failing    string // why the latest AI explanation failed
}

type setupData struct {
	pageBase
	Step    string
	Nav     []stepNav
	Live    live.Status
	CanEdit bool
	Notice  string
	Error   string

	AWS     awsView
	Spend   *spendView // what was read from the bill, as proof the connection works
	Found   *foundView
	Cards   []sourceCard
	Card    sourceCard // the one source on its own page
	Slack   simpleView
	LLM     simpleView
	Preview string // a sample narrative, after saving the AI settings

	AIDefaults string // the models used when none is entered
	TestOK     string // "Test message sent", after saving Slack or email
	Email      emailView
	Rules      rulesView
	Recent     []recentAlert
	Open       string // the section of the alerts page to show open
}

var setupNotices = map[string]string{
	"saved":        "Saved.",
	"disconnected": "Disconnected.",
	"checked":      "Checked.",
	"regenerated":  "New secret created. Update it in the other system, or deliveries will be rejected.",
}

// nextStep is the first required step that is not done yet.
func nextStep(st live.Status) string {
	switch {
	case !st.Cost.Connected():
		return "cost"
	case !st.AnySourceConnected():
		return "deploys"
	}
	return "done"
}

func (h *Handler) canEdit(r *http.Request) bool {
	if h.auth == nil {
		return true
	}
	return auth.FromContext(r.Context()).IsAdmin()
}

func (h *Handler) setupBase(r *http.Request, step string) setupData {
	st := h.setup.Status(r.Context())
	state := func(key string, done bool) string {
		switch {
		case step == key:
			return "current"
		case done:
			return "done"
		}
		return "todo"
	}
	d := setupData{
		pageBase: h.base(r, "setup"),
		Step:     step,
		Live:     st,
		CanEdit:  h.canEdit(r),
		Notice:   setupNotices[r.URL.Query().Get("ok")],
		Nav: []stepNav{
			{Num: 1, Key: "cost", Label: "Cloud bill", URL: "/setup/cost", State: state("cost", st.Cost.Connected()), Done: st.Cost.Connected()},
			{Num: 2, Key: "deploys", Label: "Deploys", URL: "/setup/deploys", State: state("deploys", st.AnySourceConnected()), Done: st.AnySourceConnected()},
			{Num: 3, Key: "extras", Label: "Alerts", URL: alertsPagePath, State: state("extras", st.AlertsOn()), Done: st.AlertsOn(), Optional: true},
		},
	}
	return d
}

// SetupIndex sends the user to the step they should do next.
func (h *Handler) SetupIndex(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, "/setup/"+nextStep(h.setup.Status(r.Context())), http.StatusSeeOther)
}

func (h *Handler) render(w http.ResponseWriter, status int, page string, d setupData) {
	h.templates.renderPageStatus(w, status, page, d)
}

// ---- step 1: cloud bill ----

var (
	regionRE    = regexp.MustCompile(`^[a-z]{2}(-[a-z]+)+-[0-9]$`)
	accessKeyRE = regexp.MustCompile(`^[A-Za-z0-9/+=_-]{16,128}$`)
	secretKeyRE = regexp.MustCompile(`^[A-Za-z0-9/+=_-]{16,256}$`)
)

func (h *Handler) awsView(ctx context.Context, d setupData) awsView {
	v, _ := h.settings.View(ctx, config.SecAWS)
	a := awsView{
		Locked: h.setup.Locked(config.SecAWS), View: v, Status: d.Live.Cost,
		Region: firstNonEmptyStr(v.Values["region"], "us-east-1"),
		Saved:  v.Values["region"] != "", UseKeys: v.SecretSet["access_key_id"], Problem: d.Live.Problems[config.SecAWS],
	}
	a.PreferKeys = a.UseKeys || !a.Saved && a.Status.LastError != ""
	return a
}

// SetupCost handles GET /setup/cost.
func (h *Handler) SetupCost(w http.ResponseWriter, r *http.Request) {
	d := h.setupBase(r, "cost")
	d.AWS = h.awsView(r.Context(), d)
	d.Spend, _ = h.recentSpend(r) // only decoration here: the page works without it
	d.Found = h.foundSpikes(r)
	h.render(w, http.StatusOK, "setup_cost.html", d)
}

func (h *Handler) auditSetup(r *http.Request, action, target string) {
	if h.audit == nil {
		return
	}
	h.audit.Audit(r.Context(), auth.FromContext(r.Context()).Actor(), action, target, "", auth.ClientIP(r))
}

// guardEdit stops anything but an unlocked, administrator-made change.
func (h *Handler) guardEdit(w http.ResponseWriter, r *http.Request, section string) bool {
	if !h.canEdit(r) {
		http.Error(w, "administrators only", http.StatusForbidden)
		return false
	}
	if section != "" && h.setup.Locked(section) {
		http.Error(w, "this is set by the config file or environment and cannot be changed here", http.StatusConflict)
		return false
	}
	return true
}

// CostSave handles POST /admin/setup/cost: save, apply, and check the connection.
func (h *Handler) CostSave(w http.ResponseWriter, r *http.Request) {
	if !h.guardEdit(w, r, config.SecAWS) || !h.formValues(w, r) {
		return
	}
	fail := func(msg string) {
		d := h.setupBase(r, "cost")
		d.AWS = h.awsView(r.Context(), d)
		d.Error = msg
		h.render(w, http.StatusBadRequest, "setup_cost.html", d)
	}
	region := strings.TrimSpace(r.PostFormValue("region"))
	if !regionRE.MatchString(region) {
		fail("That doesn't look like an AWS region. Use a name like us-east-1.")
		return
	}
	in := map[string]string{"region": region}

	ctx := r.Context()
	if r.PostFormValue("mode") == "keys" {
		id, secret := strings.TrimSpace(r.PostFormValue("access_key_id")), strings.TrimSpace(r.PostFormValue("secret_access_key"))
		cur, _ := h.settings.Get(ctx, config.SecAWS)
		if id == "" && cur.Values["access_key_id"] == "" || secret == "" && cur.Values["secret_access_key"] == "" {
			fail("Enter both the access key ID and the secret access key.")
			return
		}
		if id != "" && !accessKeyRE.MatchString(id) || secret != "" && !secretKeyRE.MatchString(secret) {
			fail("That doesn't look like an AWS access key. Copy both values again from the AWS console.")
			return
		}
		in["access_key_id"], in["secret_access_key"] = id, secret
	} else if err := h.settings.Delete(ctx, config.SecAWS); err != nil { // "this server's credentials": drop any keys
		slog.Error("setup: clearing aws keys", "err", err)
		fail("Something went wrong. Try again.")
		return
	}
	if err := h.settings.Save(ctx, config.SecAWS, in, auth.FromContext(ctx).Actor().Name); err != nil {
		slog.Error("setup: saving aws", "err", err)
		fail("Something went wrong. Try again.")
		return
	}
	h.auditSetup(r, auth.ActionSetupSaved, config.SecAWS)
	if err := h.setup.Reload(ctx); err != nil {
		slog.Error("setup: applying aws", "err", err)
	}
	if _, err := h.setup.VerifyCost(ctx); err != nil && !errors.Is(err, live.ErrTooSoon) {
		slog.Warn("setup: aws check failed", "err", err) // the page shows the friendly reason
	}
	http.Redirect(w, r, "/setup/cost", http.StatusSeeOther)
}

// CostVerify handles POST /admin/setup/cost/verify ("Check again").
func (h *Handler) CostVerify(w http.ResponseWriter, r *http.Request) {
	if !h.guardEdit(w, r, "") {
		return
	}
	if _, err := h.setup.VerifyCost(r.Context()); err != nil && !errors.Is(err, live.ErrTooSoon) {
		slog.Warn("setup: aws check failed", "err", err)
	}
	http.Redirect(w, r, "/setup/cost", http.StatusSeeOther)
}

// CostDisconnect handles POST /admin/setup/cost/disconnect: forget stored keys and
// go back to this server's own credentials.
func (h *Handler) CostDisconnect(w http.ResponseWriter, r *http.Request) {
	if !h.guardEdit(w, r, config.SecAWS) {
		return
	}
	h.disconnect(w, r, config.SecAWS, "/setup/cost")
}

func (h *Handler) disconnect(w http.ResponseWriter, r *http.Request, section, back string) {
	if err := h.settings.Delete(r.Context(), section); err != nil {
		slog.Error("setup: disconnect", "section", section, "err", err)
		http.Error(w, "could not disconnect", http.StatusInternalServerError)
		return
	}
	h.auditSetup(r, auth.ActionSetupDisconnected, section)
	if err := h.setup.Reload(r.Context()); err != nil {
		slog.Error("setup: applying", "err", err)
	}
	http.Redirect(w, r, back+"?ok=disconnected", http.StatusSeeOther)
}

// ---- step 2: deploys ----

type sourceInfo struct{ Name, Title, Section, SecretField, Blurb string }

var sources = []sourceInfo{
	{"github", "GitHub Actions", config.SecGitHub, "webhook_secret", "You deploy with GitHub workflows."},
	{"gitlab", "GitLab CI", config.SecGitLab, "webhook_secret", "You deploy with GitLab pipelines, on gitlab.com or your own server."},
	{"argocd", "ArgoCD", config.SecArgoCD, "token", "ArgoCD syncs your Kubernetes apps from Git."},
}

func sourceByName(name string) (sourceInfo, bool) {
	for _, s := range sources {
		if s.Name == name {
			return s, true
		}
	}
	return sourceInfo{}, false
}

// publicURL is this server's address as the browser sees it, for the webhook URL
// the user pastes elsewhere. It is for display only, so the forwarded scheme
// header is acceptable here although nothing security-relevant trusts it.
func publicURL(r *http.Request) (base, warning string, loopback bool) {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Host
	hostname := host
	if hh, _, err := net.SplitHostPort(host); err == nil {
		hostname = hh
	}
	if hostname == "localhost" || strings.HasSuffix(hostname, ".local") {
		loopback = true
	} else if ip := net.ParseIP(hostname); ip != nil && ip.IsLoopback() {
		loopback = true
	} else if ip != nil && (ip.IsPrivate() || ip.IsLinkLocalUnicast()) {
		warning = "This is a private address. Make sure the system sending events can reach it; GitHub.com and GitLab.com cannot."
	}
	if loopback {
		warning = "You opened costblame at an address that only works on your own machine, so other systems can't send events to it yet."
	}
	return scheme + "://" + host, warning, loopback
}

// card describes one deploy source for the setup pages.
func (h *Handler) card(r *http.Request, d setupData, s sourceInfo) sourceCard {
	base, warn, loopback := publicURL(r)
	v, _ := h.settings.View(r.Context(), s.Section)
	st := d.Live.Source(s.Name)
	c := sourceCard{
		Name: s.Name, Title: s.Title, Section: s.Section, Blurb: s.Blurb, Status: st,
		Locked: h.setup.Locked(s.Section), View: v, BaseAddr: base, WebhookURL: base + "/webhooks/" + s.Name,
		Secret: v.Values[s.SecretField], Workflows: v.Values["deploy_workflows"], BaseURL: v.Values["base_url"],
		Warnings: st.Warnings, NeedsDetail: st.Enabled && len(st.Warnings) > 0,
		URLWarning: warn, Unreachable: loopback, Port: "80",
	}
	if _, port, err := net.SplitHostPort(r.Host); err == nil {
		c.Port = port
	}
	if !d.CanEdit {
		c.Secret, c.SecretHidden = "", true
	}
	if v.Unreadable[s.SecretField] {
		c.Problem = "The stored secret can't be read (the encryption key changed). Create a new one."
	} else {
		c.Problem = st.Problem
	}
	return c
}

// SetupDeploys handles GET /setup/deploys: choose a deploy tool.
func (h *Handler) SetupDeploys(w http.ResponseWriter, r *http.Request) {
	d := h.setupBase(r, "deploys")
	for _, s := range sources {
		d.Cards = append(d.Cards, h.card(r, d, s))
	}
	h.render(w, http.StatusOK, "setup_deploys.html", d)
}

// SetupSource handles GET /setup/deploys/{source}: connect one tool, step by step.
func (h *Handler) SetupSource(w http.ResponseWriter, r *http.Request) {
	s, ok := sourceByName(r.PathValue("source"))
	if !ok {
		http.NotFound(w, r)
		return
	}
	d := h.setupBase(r, "deploys")
	d.Card = h.card(r, d, s)
	h.render(w, http.StatusOK, "setup_source.html", d)
}

// SetupSourceStatus handles GET /setup/deploys/{source}/status, polled by the page
// until the first delivery arrives.
func (h *Handler) SetupSourceStatus(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("source")
	if _, ok := sourceByName(name); !ok {
		http.NotFound(w, r)
		return
	}
	src := h.setup.Status(r.Context()).Source(name)
	if src.Connected() {
		// This endpoint is only polled while waiting, so reaching here means the
		// first event just arrived. Reload so the Next button unlocks too.
		w.Header().Set("HX-Refresh", "true")
	}
	h.templates.renderPartial(w, "setup_source_status.html", struct{ Source live.SourceStatus }{src})
}

func newSecret() (string, error) {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func (h *Handler) sourceAction(w http.ResponseWriter, r *http.Request) (sourceInfo, bool) {
	s, ok := sourceByName(r.PathValue("source"))
	if !ok {
		http.NotFound(w, r)
		return s, false
	}
	return s, h.guardEdit(w, r, s.Section)
}

func (h *Handler) generateSecret(w http.ResponseWriter, r *http.Request, force bool) {
	s, ok := h.sourceAction(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	cur, _ := h.settings.Get(ctx, s.Section)
	if force || cur.Values[s.SecretField] == "" {
		secret, err := newSecret()
		if err == nil {
			err = h.settings.Save(ctx, s.Section, map[string]string{s.SecretField: secret}, auth.FromContext(ctx).Actor().Name)
		}
		if err != nil {
			slog.Error("setup: saving source", "source", s.Name, "err", err)
			http.Error(w, "could not save", http.StatusInternalServerError)
			return
		}
		h.auditSetup(r, auth.ActionSetupSaved, s.Section)
		if err := h.setup.Reload(ctx); err != nil {
			slog.Error("setup: applying", "err", err)
		}
	}
	notice := ""
	if force {
		notice = "?ok=regenerated"
	}
	http.Redirect(w, r, "/setup/deploys/"+s.Name+notice, http.StatusSeeOther)
}

// SourceConnect handles POST /admin/setup/deploys/{source}/connect.
func (h *Handler) SourceConnect(w http.ResponseWriter, r *http.Request) {
	h.generateSecret(w, r, false)
}

// SourceRegenerate handles POST /admin/setup/deploys/{source}/regenerate.
func (h *Handler) SourceRegenerate(w http.ResponseWriter, r *http.Request) {
	h.generateSecret(w, r, true)
}

// SourceOptions handles POST /admin/setup/deploys/{source}/options (token,
// workflows, GitLab URL). A blank token keeps the stored one.
func (h *Handler) SourceOptions(w http.ResponseWriter, r *http.Request) {
	s, ok := h.sourceAction(w, r)
	if !ok || !h.formValues(w, r) {
		return
	}
	in := map[string]string{}
	switch s.Name {
	case "github":
		in["token"], in["deploy_workflows"] = r.PostFormValue("token"), r.PostFormValue("deploy_workflows")
	case "gitlab":
		in["token"], in["base_url"] = r.PostFormValue("token"), strings.TrimSpace(r.PostFormValue("base_url"))
		if u := in["base_url"]; u != "" && !strings.HasPrefix(u, "https://") && !strings.HasPrefix(u, "http://") {
			http.Error(w, "the GitLab address must start with https://", http.StatusBadRequest)
			return
		}
	default:
		http.Redirect(w, r, "/setup/deploys", http.StatusSeeOther)
		return
	}
	ctx := r.Context()
	if t := strings.TrimSpace(in["token"]); t != "" {
		in["token"] = t
		if problem := h.setup.CheckToken(ctx, s.Name, in["base_url"], t); problem != "" {
			d := h.setupBase(r, "deploys")
			d.Card = h.card(r, d, s)
			d.Card.Problem = problem
			h.render(w, http.StatusBadRequest, "setup_source.html", d)
			return
		}
	}
	if err := h.settings.Save(ctx, s.Section, in, auth.FromContext(ctx).Actor().Name); err != nil {
		slog.Error("setup: saving options", "source", s.Name, "err", err)
		http.Error(w, "could not save", http.StatusInternalServerError)
		return
	}
	h.auditSetup(r, auth.ActionSetupSaved, s.Section)
	if err := h.setup.Reload(ctx); err != nil {
		slog.Error("setup: applying", "err", err)
	}
	http.Redirect(w, r, "/setup/deploys/"+s.Name+"?ok=saved", http.StatusSeeOther)
}

// SourceDisconnect handles POST /admin/setup/deploys/{source}/disconnect.
func (h *Handler) SourceDisconnect(w http.ResponseWriter, r *http.Request) {
	s, ok := h.sourceAction(w, r)
	if !ok {
		return
	}
	h.disconnect(w, r, s.Section, "/setup/deploys")
}

// ---- step 3: alerts and AI (optional) ----

func (h *Handler) extrasData(r *http.Request) setupData {
	d := h.setupBase(r, "extras")
	d.Active = "alerts"
	ctx := r.Context()
	sv, _ := h.settings.View(ctx, config.SecSlack)
	base, warn, _ := publicURL(r)
	if warn == "" && !strings.HasPrefix(base, "https://") {
		warn = "Slack only sends clicks to an https:// address."
	}
	d.Slack = simpleView{Locked: h.setup.Locked(config.SecSlack), Configured: d.Live.SlackConfigured, View: sv,
		Channel: sv.Values["channel"], Problem: d.Live.Problems[config.SecSlack],
		Buttons: d.Live.SlackButtons, ClickURL: base + "/webhooks/slack", URLWarning: warn}
	lv, _ := h.settings.View(ctx, config.SecLLM)
	d.LLM = simpleView{Locked: h.setup.Locked(config.SecLLM), Configured: d.Live.Narrative != "template", View: lv,
		Provider: lv.Values["provider"], Model: lv.Values["model"], BaseURL: lv.Values["base_url"], Problem: d.Live.Problems[config.SecLLM], Failing: d.Live.AIProblem}
	d.AIDefaults = narrative.DefaultAnthropicModel + ", " + live.DefaultOpenAIModel + " or " + live.DefaultOllamaModel
	h.alertsData(r, &d)
	return d
}

// SetupExtras handles GET /setup/extras.
func (h *Handler) SetupExtras(w http.ResponseWriter, r *http.Request) {
	d := h.extrasData(r)
	if r.URL.Query().Get("open") == "ai" {
		d.Open = "llm"
	}
	h.render(w, http.StatusOK, "setup_extras.html", d)
}

var signingSecretRE = regexp.MustCompile(`^[A-Za-z0-9]{16,128}$`)

// SlackSave handles POST /admin/setup/slack: save, apply, send a test message.
func (h *Handler) SlackSave(w http.ResponseWriter, r *http.Request) {
	if !h.guardEdit(w, r, config.SecSlack) || !h.formValues(w, r) {
		return
	}
	ctx := r.Context()
	channel := strings.TrimSpace(r.PostFormValue("channel"))
	fail := func(status int, msg string) {
		d := h.extrasData(r)
		d.Error, d.Open = msg, "slack"
		h.render(w, status, "setup_extras.html", d)
	}
	cur, _ := h.settings.Get(ctx, config.SecSlack)
	token := strings.TrimSpace(r.PostFormValue("bot_token"))
	if channel == "" {
		fail(http.StatusBadRequest, "Enter the channel alerts should go to, for example #cloud-costs.")
		return
	}
	if token == "" && cur.Values["bot_token"] == "" {
		fail(http.StatusBadRequest, "Enter the Slack bot token (it starts with xoxb-).")
		return
	}
	signing := strings.TrimSpace(r.PostFormValue("signing_secret"))
	if signing != "" && !signingSecretRE.MatchString(signing) {
		fail(http.StatusBadRequest, "That doesn't look like a signing secret. Copy it from Basic Information in your Slack app.")
		return
	}
	in := map[string]string{"bot_token": token, "channel": channel, "signing_secret": signing}
	if err := h.settings.Save(ctx, config.SecSlack, in, auth.FromContext(ctx).Actor().Name); err != nil {
		slog.Error("setup: saving slack", "err", err)
		fail(http.StatusInternalServerError, "Something went wrong. Try again.")
		return
	}
	h.auditSetup(r, auth.ActionSetupSaved, config.SecSlack)
	if err := h.setup.Reload(ctx); err != nil {
		slog.Error("setup: applying", "err", err)
	}
	d := h.extrasData(r)
	d.Open = "slack"
	if err := h.setup.TestSlack(ctx); err != nil {
		d.Error = live.FriendlySlackError(err)
		h.render(w, http.StatusBadGateway, "setup_extras.html", d)
		return
	}
	d.TestOK = "Test message sent. Check " + channel + " in Slack."
	h.render(w, http.StatusOK, "setup_extras.html", d)
}

// SlackDisconnect handles POST /admin/setup/slack/disconnect.
func (h *Handler) SlackDisconnect(w http.ResponseWriter, r *http.Request) {
	if h.guardEdit(w, r, config.SecSlack) {
		h.disconnect(w, r, config.SecSlack, "/setup/extras")
	}
}

var llmProviders = map[string]bool{"anthropic": true, "openai": true, "ollama": true}

// LLMSave handles POST /admin/setup/llm: save, apply, and show a sample narrative.
func (h *Handler) LLMSave(w http.ResponseWriter, r *http.Request) {
	if !h.guardEdit(w, r, config.SecLLM) || !h.formValues(w, r) {
		return
	}
	ctx := r.Context()
	provider := r.PostFormValue("provider")
	fail := func(status int, msg string) {
		d := h.extrasData(r)
		d.Error, d.Open = msg, "llm"
		h.render(w, status, "setup_extras.html", d)
	}
	if !llmProviders[provider] {
		fail(http.StatusBadRequest, "Choose a provider.")
		return
	}
	cur, _ := h.settings.Get(ctx, config.SecLLM)
	key := strings.TrimSpace(r.PostFormValue("api_key"))
	baseURL := strings.TrimSpace(r.PostFormValue("base_url"))
	if provider == "anthropic" && key == "" && cur.Values["api_key"] == "" {
		fail(http.StatusBadRequest, "Enter your Anthropic API key.")
		return
	}
	if provider == "openai" && key == "" && cur.Values["api_key"] == "" && baseURL == "" {
		fail(http.StatusBadRequest, "Enter your OpenAI API key, or the address of an OpenAI-compatible server.")
		return
	}
	if baseURL != "" && !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		fail(http.StatusBadRequest, "The server address must start with http:// or https://.")
		return
	}
	// A saved key is never shown, so it must not be sent to a different company or
	// server just because the settings next to it were changed.
	save := h.settings.Save
	if key == "" && cur.Values["api_key"] != "" && (provider != cur.Values["provider"] || !sameServer(baseURL, cur.Values["base_url"])) {
		if provider == "anthropic" || provider == "openai" {
			fail(http.StatusBadRequest, "Enter the API key again, because the provider or server address changed.")
			return
		}
		save = h.settings.Replace
	}
	in := map[string]string{"provider": provider, "api_key": key, "model": strings.TrimSpace(r.PostFormValue("model")), "base_url": baseURL}
	if err := save(ctx, config.SecLLM, in, auth.FromContext(ctx).Actor().Name); err != nil {
		slog.Error("setup: saving llm", "err", err)
		fail(http.StatusInternalServerError, "Something went wrong. Try again.")
		return
	}
	h.auditSetup(r, auth.ActionSetupSaved, config.SecLLM)
	if err := h.setup.Reload(ctx); err != nil {
		slog.Error("setup: applying", "err", err)
	}
	d := h.extrasData(r)
	d.Open = "llm"
	allowSlowReply(w)
	n, err := h.setup.PreviewNarrative(ctx)
	if err != nil {
		slog.Warn("setup: narrative preview failed", "err", err)
		d.LLM.Failing = "" // said once, at the top
		d.Error = "Saved, but the test failed. " + live.FriendlyAIError(err) + " Until this works, alerts use the fixed sentence."
		h.render(w, http.StatusBadGateway, "setup_extras.html", d)
		return
	}
	d.Preview, d.LLM.Failing = n.Text, ""
	h.render(w, http.StatusOK, "setup_extras.html", d)
}

// sameServer compares two server addresses, ignoring how they were typed.
func sameServer(a, b string) bool {
	norm := func(s string) string { return strings.ToLower(strings.TrimRight(strings.TrimSpace(s), "/")) }
	return norm(a) == norm(b)
}

// LLMDisconnect handles POST /admin/setup/llm/disconnect.
func (h *Handler) LLMDisconnect(w http.ResponseWriter, r *http.Request) {
	if h.guardEdit(w, r, config.SecLLM) {
		h.disconnect(w, r, config.SecLLM, "/setup/extras")
	}
}

// SetupDone handles GET /setup/done.
func (h *Handler) SetupDone(w http.ResponseWriter, r *http.Request) {
	d := h.setupBase(r, "done")
	if !d.Live.Complete() {
		http.Redirect(w, r, "/setup", http.StatusSeeOther)
		return
	}
	for _, s := range sources {
		d.Cards = append(d.Cards, h.card(r, d, s))
	}
	h.render(w, http.StatusOK, "setup_done.html", d)
}
