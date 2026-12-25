package web

import (
	"log/slog"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/internal/notify"
	"github.com/prem0x01/costblame/internal/notify/email"
	"github.com/prem0x01/costblame/pkg/models"
)

const (
	maxRecipients  = 20
	alertsOnPage   = 10
	alertsPagePath = "/setup/extras"
)

// emailView is the email form. After a rejected save it holds what was typed,
// apart from the password.
type emailView struct {
	Locked      bool
	Configured  bool
	PasswordSet bool
	Problem     string
	Host        string
	Port        string
	Username    string
	From        string
	To          string
	NoTLS       bool
}

type rulesView struct {
	Locked      bool
	Unexplained bool
	MinExtra    string
	Over        bool
	CheckFailed bool
	Weekly      bool
	PublicURL   string
	URLLocked   bool // set by the config file
}

type recentAlert struct {
	Title string
	At    time.Time
	URL   string // the page on this server
	To    []alertTo
}

type alertTo struct {
	Name, Text, Error string
	State             models.DeliveryState
}

var destinationTitles = map[string]string{"slack": "Slack", "email": "Email", "webhook": "Webhook"}

func (h *Handler) alertsData(r *http.Request, d *setupData) {
	ctx := r.Context()
	ev, _ := h.settings.View(ctx, config.SecEmail)
	d.Email = emailView{Locked: h.setup.Locked(config.SecEmail), Configured: d.Live.EmailConfigured, PasswordSet: ev.SecretSet["password"],
		Host: ev.Values["host"], Port: firstNonEmptyStr(ev.Values["port"], "587"), Username: ev.Values["username"],
		From: ev.Values["from"], To: ev.Values["to"], NoTLS: ev.Values["security"] == email.SecurityNone,
		Problem: d.Live.Problems[config.SecEmail]}

	av, _ := h.settings.View(ctx, config.SecAlerts)
	base, _, loopback := publicURL(r)
	rules := d.Live.AlertRules
	d.Rules = rulesView{Locked: h.setup.Locked(config.SecAlerts), Unexplained: rules.Unexplained, Over: rules.Over, CheckFailed: rules.CheckFailed, Weekly: rules.Weekly,
		MinExtra: strconv.FormatFloat(rules.MinExtraUSD, 'f', -1, 64), PublicURL: d.Live.PublicURL,
		URLLocked: d.Live.PublicURL != "" && d.Live.PublicURL != av.Values["public_url"]}
	if d.Rules.PublicURL == "" && !loopback {
		d.Rules.PublicURL = base // a suggestion: it counts only once an administrator saves it
	}

	recent, err := h.store.RecentAlerts(ctx, alertsOnPage)
	if err != nil {
		slog.Error("setup: reading recent alerts", "err", err)
	}
	for _, rec := range recent {
		v := recentAlert{Title: notify.Describe(rec.Alert).Title, At: rec.CreatedAt}
		if s := rec.Alert.Spike; s != nil {
			v.URL = "/anomalies/" + s.ID.String()
		}
		for _, del := range rec.Deliveries {
			to := alertTo{Name: firstNonEmptyStr(destinationTitles[del.Destination], del.Destination), State: del.State}
			switch del.State {
			case models.DeliverySent:
				to.Text = "sent"
			case models.DeliveryFailed:
				to.Text = "not delivered"
			case models.DeliverySkipped:
				to.Text = "not sent"
			default:
				to.Text = "sending"
				if del.Attempts > 0 {
					to.Text = "failed, trying again"
				}
			}
			if d.CanEdit { // a server's answer can name accounts and hosts
				to.Error = del.LastError
			}
			v.To = append(v.To, to)
		}
		d.Recent = append(d.Recent, v)
	}
}

var hostRE = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]{0,251}[A-Za-z0-9])?$`)

// emailForm reads and checks the email form; problem is what to tell the user.
func emailForm(r *http.Request) (v emailView, in map[string]string, problem string) {
	val := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	v = emailView{Host: val("host"), Port: val("port"), Username: val("username"), From: val("from"), To: val("to"), NoTLS: val("no_tls") == "on"}
	if host, port, err := net.SplitHostPort(v.Host); err == nil { // pasted as smtp.example.com:587
		v.Host, v.Port = host, port
	}
	if v.Port == "" {
		v.Port = "587"
	}
	if !hostRE.MatchString(v.Host) && net.ParseIP(v.Host) == nil {
		return v, nil, "Enter the mail server's name, for example smtp.gmail.com."
	}
	if p, err := strconv.Atoi(v.Port); err != nil || p < 1 || p > 65535 {
		return v, nil, "The port must be a number. Most providers use 587."
	}
	if v.From == "" && strings.Contains(v.Username, "@") {
		v.From = v.Username
	}
	if _, err := mail.ParseAddress(v.From); err != nil {
		return v, nil, "Enter the address alerts should come from, for example costblame@example.com."
	}
	var to []string
	for _, a := range strings.FieldsFunc(v.To, func(r rune) bool { return r == ',' || r == ';' || r == '\n' || r == '\r' }) {
		if a = strings.TrimSpace(a); a == "" {
			continue
		}
		addr, err := mail.ParseAddress(a)
		if err != nil {
			return v, nil, a + " is not an email address."
		}
		to = append(to, addr.Address)
	}
	if len(to) == 0 {
		return v, nil, "Enter at least one address to send alerts to."
	}
	if len(to) > maxRecipients {
		return v, nil, "That is a lot of people. Use a mailing list for more than " + strconv.Itoa(maxRecipients) + "."
	}
	v.To = strings.Join(to, ", ")
	security := email.SecurityAuto
	if v.NoTLS {
		security = email.SecurityNone
	}
	return v, map[string]string{"host": v.Host, "port": v.Port, "security": security, "username": v.Username,
		"from": v.From, "to": v.To, "password": r.PostFormValue("password")}, ""
}

// EmailSave handles POST /admin/setup/email: save, apply, send a test message.
func (h *Handler) EmailSave(w http.ResponseWriter, r *http.Request) {
	if !h.guardEdit(w, r, config.SecEmail) || !h.formValues(w, r) {
		return
	}
	ctx := r.Context()
	v, in, problem := emailForm(r)
	fail := func(status int, msg string) {
		d := h.extrasData(r)
		v.Configured, v.PasswordSet = d.Email.Configured, d.Email.PasswordSet
		d.Email, d.Error, d.Open = v, msg, "email"
		h.render(w, status, "setup_extras.html", d)
	}
	if problem != "" {
		fail(http.StatusBadRequest, problem)
		return
	}
	cur, _ := h.settings.Get(ctx, config.SecEmail)
	if v.Username != "" && in["password"] == "" {
		if cur.Values["password"] == "" {
			fail(http.StatusBadRequest, "Enter the password for "+v.Username+".")
			return
		}
		// A saved password is never shown, so it must not be sent somewhere new
		// just because the address next to it was edited.
		if cur.Values["host"] != v.Host || cur.Values["username"] != v.Username || v.NoTLS && cur.Values["security"] != email.SecurityNone {
			fail(http.StatusBadRequest, "Enter the password again, because the server or username changed.")
			return
		}
	}
	if err := h.settings.Save(ctx, config.SecEmail, in, auth.FromContext(ctx).Actor().Name); err != nil {
		slog.Error("setup: saving email", "err", err)
		fail(http.StatusInternalServerError, "Something went wrong. Try again.")
		return
	}
	h.auditSetup(r, auth.ActionSetupSaved, config.SecEmail)
	if err := h.setup.Reload(ctx); err != nil {
		slog.Error("setup: applying", "err", err)
	}
	if err := h.setup.TestEmail(ctx); err != nil {
		slog.Warn("setup: test email", "err", err)
		fail(http.StatusBadGateway, "Saved, but the test email failed. "+live.FriendlyEmailError(err))
		return
	}
	d := h.extrasData(r)
	d.TestOK, d.Open = "Test email sent to "+v.To+". If it isn't there in a minute, check the spam folder.", "email"
	h.render(w, http.StatusOK, "setup_extras.html", d)
}

// EmailDisconnect handles POST /admin/setup/email/disconnect.
func (h *Handler) EmailDisconnect(w http.ResponseWriter, r *http.Request) {
	if h.guardEdit(w, r, config.SecEmail) {
		h.disconnect(w, r, config.SecEmail, alertsPagePath)
	}
}

// RulesSave handles POST /admin/setup/alerts: which alerts to send.
func (h *Handler) RulesSave(w http.ResponseWriter, r *http.Request) {
	if !h.guardEdit(w, r, config.SecAlerts) || !h.formValues(w, r) {
		return
	}
	ctx := r.Context()
	onOff := func(name string) string {
		if r.PostFormValue(name) == "on" {
			return "on"
		}
		return "off"
	}
	minExtra := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(r.PostFormValue("min_extra_usd")), "$"))
	address := strings.TrimRight(strings.TrimSpace(r.PostFormValue("public_url")), "/")
	fail := func(status int, msg string) {
		d := h.extrasData(r)
		d.Rules.Unexplained, d.Rules.Over, d.Rules.CheckFailed = onOff("unexplained") == "on", onOff("spike_over") == "on", onOff("check_failed") == "on"
		d.Rules.Weekly = onOff("weekly") == "on"
		d.Rules.MinExtra, d.Rules.PublicURL = minExtra, address
		d.Error, d.Open = msg, "rules"
		h.render(w, status, "setup_extras.html", d)
	}
	if f, err := strconv.ParseFloat(minExtra, 64); err != nil || !(f >= 0 && f <= 1e9) {
		fail(http.StatusBadRequest, "The amount must be a number of dollars, for example 25.")
		return
	}
	if address != "" {
		u, err := url.Parse(address)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			fail(http.StatusBadRequest, "The address must look like https://costblame.example.com.")
			return
		}
	}
	in := map[string]string{"unexplained": onOff("unexplained"), "min_extra_usd": minExtra, "spike_over": onOff("spike_over"),
		"check_failed": onOff("check_failed"), "weekly": onOff("weekly"), "public_url": address}
	if err := h.settings.Save(ctx, config.SecAlerts, in, auth.FromContext(ctx).Actor().Name); err != nil {
		slog.Error("setup: saving alert rules", "err", err)
		fail(http.StatusInternalServerError, "Something went wrong. Try again.")
		return
	}
	h.auditSetup(r, auth.ActionSetupSaved, config.SecAlerts)
	if err := h.setup.Reload(ctx); err != nil {
		slog.Error("setup: applying", "err", err)
	}
	http.Redirect(w, r, alertsPagePath+"?ok=saved", http.StatusSeeOther)
}
