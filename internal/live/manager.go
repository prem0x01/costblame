package live

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/alert"
	"github.com/prem0x01/costblame/internal/collect"
	"github.com/prem0x01/costblame/internal/collect/aws"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/correlate"
	"github.com/prem0x01/costblame/internal/narrative"
	slacknotify "github.com/prem0x01/costblame/internal/notify/slack"
	"github.com/prem0x01/costblame/internal/settings"
	"github.com/prem0x01/costblame/pkg/models"
)

// Store is what the running parts persist to.
type Store interface {
	SaveCostSnapshots(ctx context.Context, snaps []models.CostSnapshot) error
	SaveCostHistory(ctx context.Context, snaps []models.CostSnapshot) error
	CheckedThrough(ctx context.Context, source string) (time.Time, error)
	SetCheckedThrough(ctx context.Context, source string, day time.Time) error
	DeploysBetween(ctx context.Context, from, to time.Time) ([]models.DeployEvent, error)
	CloseSpike(ctx context.Context, c models.Closure) error
	UpsertDeployEvent(ctx context.Context, e models.DeployEvent) error
	RecordDelivery(ctx context.Context, source string, at time.Time) error
	LastDelivery(ctx context.Context, source string) (time.Time, bool, error)
	SpikesWithoutDetails(ctx context.Context, since time.Time, limit int) ([]models.CostSnapshot, error)
	SaveCostDetails(ctx context.Context, snap models.CostSnapshot, parts []models.CostPart, now time.Time) error
	SetSpikeNarrative(ctx context.Context, id uuid.UUID, n models.Narrative) error
	alert.Store
}

// SourceNames are the deploy sources, in display order. They are also the
// webhook route names (POST /webhooks/<name>).
var SourceNames = []string{"github", "gitlab", "argocd"}

// Manager owns the cost poller, the deploy webhook receivers, the narrative
// generator and the alert notifier. Reload rebuilds the parts whose settings
// changed and leaves the rest running.
type Manager struct {
	base  *config.Config // file + environment; never modified
	store Store
	set   *settings.Service
	sm    *correlate.ServiceMap

	gen   atomic.Pointer[narrative.Writer]
	out   *alert.Outbox
	hooks atomic.Pointer[map[string]http.Handler]

	mu      sync.Mutex // serialises Reload and Verify*
	ctx     context.Context
	cur     *config.Config // the effective config in force
	costSrc collect.CostSource
	poll    *poller
	cons    map[string]*consumer

	collectMu sync.Mutex // one cost collection at a time (they cost money)
	detailMu  sync.Mutex // one round of spike details at a time
	aiMu      sync.Mutex // one explanation asked for by a person at a time

	// Replaceable for tests and for custom cost providers; see the Set* methods.
	newCostSource func(context.Context, config.CostConfig) (collect.CostSource, error)
	slackTest     func(context.Context, config.SlackConfig) error
	tokenTest     func(ctx context.Context, source, baseURL, token string) error
	emailTest     func(context.Context, config.EmailConfig) error
	slackReview   slacknotify.Reviewer
	verifyEvery   time.Duration

	stMu      sync.RWMutex
	cost      CostStatus
	narrative string
	aiErr     error // why the latest request to the AI provider failed
	slackOn   bool
	costFails int       // failed checks in a row
	costKnown time.Time // last success, by this or an earlier run; zero if it never worked
	failSince time.Time // first of the failures in a row
	rules     alert.Rules
	emailOn   bool
	webhookOn bool

	slackButtons bool // alerts carry working Confirm and Dismiss buttons
	problems     map[string]string
	unreadable   map[string][]string
	lastVerify   time.Time
}

// New builds a Manager. set may be nil, in which case only file and environment
// configuration applies.
func New(base *config.Config, store Store, set *settings.Service) (*Manager, error) {
	sm, err := NewServiceMap(base.Correlation)
	if err != nil {
		return nil, err
	}
	m := &Manager{
		base: base, store: store, set: set, sm: sm,
		out:  alert.NewOutbox(store),
		cons: map[string]*consumer{}, problems: map[string]string{}, unreadable: map[string][]string{},
		newCostSource: buildCostSource, slackTest: testSlack, tokenTest: testToken, emailTest: testEmail, verifyEvery: defaultVerifyEvery,
	}
	empty := map[string]http.Handler{}
	m.hooks.Store(&empty)
	m.gen.Store(&narrative.Writer{})
	return m, nil
}

// SetCostSourceFactory replaces how the cost source is built. Call it before
// Start. Tests use it to avoid real AWS calls.
func (m *Manager) SetCostSourceFactory(f func(context.Context, config.CostConfig) (collect.CostSource, error)) {
	m.newCostSource = f
}

// SetTokenTester replaces the check of a deploy tool's access token. Call it
// before Start.
func (m *Manager) SetTokenTester(f func(ctx context.Context, source, baseURL, token string) error) {
	m.tokenTest = f
}

// SetSlackTester replaces the Slack test call. Call it before Start.
func (m *Manager) SetSlackTester(f func(context.Context, config.SlackConfig) error) { m.slackTest = f }

// SetEmailTester replaces the test email. Call it before Start.
func (m *Manager) SetEmailTester(f func(context.Context, config.EmailConfig) error) { m.emailTest = f }

// SetSlackReviewer sets what a click on an alert's button does. Call it before
// Start; without it alerts have no working buttons and Slack gets a 404.
func (m *Manager) SetSlackReviewer(f slacknotify.Reviewer) { m.slackReview = f }

// Narrator and Notifier return stable handles for the correlation engine; what
// they delegate to changes on Reload.
func (m *Manager) Narrator() correlate.Narrator { return narrator{m} }
func (m *Manager) Notifier() correlate.Notifier { return m.out }

type narrator struct{ m *Manager }

func (n narrator) Write(ctx context.Context, e models.BlameEdge) models.Narrative {
	return n.m.gen.Load().Write(ctx, n.m.withParts(ctx, e))
}

// Start applies the configuration for the first time and begins collecting. The
// parts run until ctx ends.
func (m *Manager) Start(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ctx = ctx
	// A bill that was read recently and fails from the first check on is news; one
	// that was never read is just not set up yet.
	if _, readAt, ok, err := m.store.LatestCostDay(ctx); err != nil {
		return fmt.Errorf("reading the last bill check: %w", err)
	} else if ok && time.Since(readAt) < 7*24*time.Hour {
		m.costKnown = readAt
	}
	if err := m.reload(ctx, true); err != nil {
		return err
	}
	w := alert.NewWatcher(m.store, m.out, m.alertRules, m.billHealth)
	w.Explain = m.explainForAlert
	go w.Run(ctx)
	return nil
}

// Reload re-reads settings and applies whatever changed.
func (m *Manager) Reload(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reload(ctx, false)
}

func (m *Manager) effective(ctx context.Context) (*config.Config, map[string][]string, error) {
	eff := *m.base
	var unread map[string][]string
	if m.set != nil {
		var err error
		if unread, err = m.set.Overlay(ctx, &eff); err != nil {
			return nil, nil, err
		}
	}
	return &eff, unread, nil
}

func (m *Manager) reload(ctx context.Context, first bool) error {
	eff, unread, err := m.effective(ctx)
	if err != nil {
		return fmt.Errorf("reading settings: %w", err)
	}
	old := m.cur
	changed := func(get func(*config.Config) any) bool {
		return first || old == nil || !reflect.DeepEqual(get(old), get(eff))
	}
	problems := map[string]string{}

	if changed(func(c *config.Config) any { return c.LLM }) {
		p, mode, err := buildNarrator(eff.LLM)
		if err != nil {
			problems[config.SecLLM] = err.Error()
			p, mode = nil, "template"
		}
		w := &narrative.Writer{Provider: p, Name: mode}
		w.Report = func(err error) { m.noteAI(w, err) }
		m.stMu.Lock()
		m.gen.Store(w)
		m.narrative, m.aiErr = mode, nil
		m.stMu.Unlock()
	}
	if changed(func(c *config.Config) any { return []any{c.Notify, c.Server.PublicURL} }) {
		nc := eff.Notify
		if m.slackReview == nil {
			nc.Slack.SigningSecret = "" // nothing would answer a click
		}
		dests, bad := buildDestinations(nc)
		for sec, why := range bad {
			problems[sec] = why
		}
		m.out.Configure(ctx, dests, strings.TrimRight(eff.Server.PublicURL, "/"))
		buttons := nc.Slack.BotToken != "" && nc.Slack.SigningSecret != ""
		if s := nc.Slack; buttons {
			m.setHook("slack", slacknotify.NewInteractions(s.SigningSecret, m.slackReview))
		} else {
			m.setHook("slack", nil)
		}
		m.stMu.Lock()
		m.slackOn, m.slackButtons = eff.Notify.Slack.BotToken != "", buttons
		m.emailOn = eff.Notify.Email.Enabled() && bad[config.SecEmail] == ""
		m.webhookOn = eff.Notify.Webhook.URL != ""
		r := eff.Notify.Rules
		m.rules = alert.Rules{Unexplained: r.Unexplained, MinExtraUSD: r.MinExtraUSD, Over: r.SpikeOver, CheckFailed: r.CheckFailed, Weekly: r.Weekly}
		m.stMu.Unlock()
	}
	m.applySources(eff, first)
	if changed(func(c *config.Config) any { return c.Cost }) {
		if err := m.applyCost(eff, first); err != nil {
			problems[config.SecAWS] = err.Error()
		}
	}

	m.cur = eff
	m.stMu.Lock()
	m.problems, m.unreadable = problems, unread
	m.stMu.Unlock()
	return nil
}

func (m *Manager) alertRules() alert.Rules {
	m.stMu.RLock()
	defer m.stMu.RUnlock()
	return m.rules
}

// billHealth is what the alert watcher needs to notice that checks stopped working.
func (m *Manager) billHealth() alert.Health {
	m.stMu.RLock()
	defer m.stMu.RUnlock()
	return alert.Health{Worked: !m.costKnown.IsZero(), LastSuccess: m.costKnown, FailingSince: m.failSince, Reason: m.cost.LastError}
}

// ---- deploy sources ----

func sourceConfig(c *config.Config, name string) any {
	switch name {
	case "github":
		return c.Sources.GitHub
	case "gitlab":
		return c.Sources.GitLab
	default:
		return c.Sources.ArgoCD
	}
}

func (m *Manager) applySources(eff *config.Config, first bool) {
	built := buildDeploySources(eff.Sources, m.sm)
	for _, name := range SourceNames {
		same := !first && m.cur != nil && reflect.DeepEqual(sourceConfig(m.cur, name), sourceConfig(eff, name))
		if same {
			continue
		}
		if c := m.cons[name]; c != nil {
			c.retire()
			delete(m.cons, name)
		}
		if src, ok := built[name]; ok {
			m.cons[name] = m.startConsumer(src)
			m.setHook(name, &recorder{name: name, next: src, store: m.store})
		} else {
			m.setHook(name, nil)
		}
	}
}

func (m *Manager) setHook(name string, h http.Handler) {
	next := map[string]http.Handler{}
	for k, v := range *m.hooks.Load() {
		next[k] = v
	}
	if h == nil {
		delete(next, name)
	} else {
		next[name] = h
	}
	m.hooks.Store(&next)
}

// Webhooks is the handler for POST /webhooks/{source}, which includes "slack"
// for button clicks. A source that is not connected answers 404.
func (m *Manager) Webhooks() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h, ok := (*m.hooks.Load())[r.PathValue("source")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// recorder notes a delivery as verified when the receiver accepted it. Every
// receiver answers 2xx only after its signature or token check passed, so an
// unauthenticated request cannot make a source look connected.
type recorder struct {
	name  string
	next  http.Handler
	store Store
}

func (rc *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	sw := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	rc.next.ServeHTTP(sw, r)
	if sw.status >= 200 && sw.status < 300 {
		if err := rc.store.RecordDelivery(context.WithoutCancel(r.Context()), rc.name, time.Now().UTC()); err != nil {
			slog.Error("recording a verified delivery", "source", rc.name, "err", err)
		}
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (s *statusWriter) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// consumer persists a source's events until retired.
type consumer struct {
	stop chan struct{}
	done chan struct{}
}

func (m *Manager) startConsumer(src webhookSource) *consumer {
	c := &consumer{stop: make(chan struct{}), done: make(chan struct{})}
	events, err := src.Events(m.ctx)
	if err != nil {
		slog.Error("opening deploy event stream", "source", src.Name(), "err", err)
		close(c.done)
		return c
	}
	persist := func(e models.DeployEvent) {
		if err := m.store.UpsertDeployEvent(m.ctx, e); err != nil {
			slog.Error("persisting deploy event", "err", err)
		}
	}
	go func() {
		defer close(c.done)
		for {
			select {
			case <-m.ctx.Done():
				return
			case <-c.stop:
				for { // events already queued are still saved
					select {
					case e := <-events:
						persist(e)
					default:
						return
					}
				}
			case e, ok := <-events:
				if !ok {
					return
				}
				persist(e)
			}
		}
	}()
	return c
}

func (c *consumer) retire() {
	close(c.stop)
	select {
	case <-c.done:
	case <-time.After(5 * time.Second):
	}
}

// ---- cost source ----

type poller struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *poller) stopAndWait() {
	if p == nil {
		return
	}
	p.cancel()
	<-p.done
}

func (m *Manager) applyCost(eff *config.Config, first bool) error {
	m.poll.stopAndWait() // never two pollers: each Cost Explorer call is billed
	m.poll, m.costSrc = nil, nil

	m.stMu.Lock()
	m.cost, m.costFails, m.failSince = CostStatus{Provider: eff.Cost.Provider}, 0, time.Time{}
	if !first { // someone is changing this right now and sees the result on the page
		m.costKnown = time.Time{}
	}
	m.stMu.Unlock()

	src, err := m.newCostSource(m.ctx, eff.Cost)
	if err != nil {
		m.stMu.Lock()
		m.cost.LastError = err.Error()
		m.stMu.Unlock()
		slog.Error("cost source", "err", err)
		return err
	}
	m.costSrc = src

	ctx, cancel := context.WithCancel(m.ctx)
	p := &poller{cancel: cancel, done: make(chan struct{})}
	m.poll = p
	go func() {
		defer close(p.done)
		m.pollCosts(ctx, src, eff.Cost, first)
	}()
	return nil
}

func buildCostSource(ctx context.Context, cfg config.CostConfig) (collect.CostSource, error) {
	switch cfg.Provider {
	case "", "aws":
		src, err := aws.NewCESource(ctx,
			cfg.AWS.Region, cfg.AWS.Granularity, cfg.LookbackDays,
			aws.Detector{
				ZThreshold:    cfg.ZScoreThreshold,
				MinDeltaPct:   cfg.AnomalyMinDelta,
				MinHistory:    cfg.MinHistoryDays,
				SameWeekday:   cfg.SameWeekdayBaseline,
				SigmaFloorUSD: cfg.SigmaFloorUSD,
			},
			cfg.AWS.TagKeys,
			aws.WithStaticCredentials(cfg.AWS.AccessKeyID, cfg.AWS.SecretAccessKey),
			aws.WithoutChargeTypes(cfg.AWS.ExcludeChargeTypes),
		)
		if err != nil {
			return nil, fmt.Errorf("aws cost source: %w", err)
		}
		return src, nil
	default:
		return nil, fmt.Errorf("unknown cost provider %q — built-in: aws; add your own by implementing collect.CostSource", cfg.Provider)
	}
}

const (
	defaultPollEvery = 6 * time.Hour
	// firstRetry is the wait after a failed check; it doubles with each further
	// failure, up to the normal interval. One hiccup must not cost hours of data.
	firstRetry = 5 * time.Minute
)

func (m *Manager) pollCosts(ctx context.Context, src collect.CostSource, cfg config.CostConfig, collectNow bool) {
	interval := cfg.PollInterval
	if interval <= 0 {
		interval = defaultPollEvery
	}
	var wait time.Duration
	if !collectNow { // just set up: the setup page is checking right now
		wait = min(interval, firstRetry)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		// A person may have pressed "Check again" while this waited.
		if wait = m.untilNextCheck(interval); wait <= 0 {
			if m.collectCost(ctx, src) == nil && cfg.AWS.SpikeDetails {
				m.fillDetails(ctx, src)
			}
			wait = m.untilNextCheck(interval)
		}
	}
}

// untilNextCheck is how long the poller should wait, counting from the last
// check by anyone.
func (m *Manager) untilNextCheck(interval time.Duration) time.Duration {
	m.stMu.RLock()
	defer m.stMu.RUnlock()
	if m.cost.LastAttempt.IsZero() {
		return 0
	}
	return time.Until(m.cost.LastAttempt.Add(nextDelay(interval, m.costFails)))
}

func nextDelay(interval time.Duration, fails int) time.Duration {
	d := firstRetry
	for i := 1; i < fails && d < interval; i++ {
		d *= 2
	}
	if fails == 0 {
		return interval
	}
	return min(d, interval)
}

// collectCost fetches the most recent complete UTC day and records the outcome.
// Day-aligned boundaries keep a snapshot's natural key stable across polls, so
// re-polls upsert the same row (refreshing amounts as Cost Explorer data settles)
// instead of inserting duplicates that would be re-blamed and re-alerted.
func (m *Manager) collectCost(ctx context.Context, src collect.CostSource) error {
	m.collectMu.Lock()
	defer m.collectMu.Unlock()

	to := time.Now().UTC().Truncate(24 * time.Hour)
	from := to.Add(-24 * time.Hour)
	var snaps, history []models.CostSnapshot
	since := from
	through, err := m.store.CheckedThrough(ctx, src.Name())
	if err != nil {
		slog.Warn("reading how far spend was checked", "err", err)
		through = from // carry on with the newest day
	}
	if hs, ok := src.(collect.HistorySource); ok {
		since = judgeFrom(from, through)
		snaps, history, err = hs.CollectWithHistory(ctx, from, to, since)
	} else {
		snaps, err = src.Collect(ctx, from, to)
	}
	if err == nil {
		err = m.store.SaveCostSnapshots(ctx, snaps)
	}
	if err == nil && len(history) > 0 {
		// Losing this must not fail a good collection. The next one tries again.
		if herr := m.savePast(ctx, src.Name(), history, snaps, since, from); herr != nil {
			slog.Warn("saving earlier spend", "err", herr)
		}
	}
	m.stMu.Lock()
	defer m.stMu.Unlock()
	m.cost.LastAttempt = time.Now().UTC()
	if err != nil {
		if ctx.Err() == nil { // a shutdown or a swap is not a failure
			slog.Error("cost collection failed", "err", err)
			m.cost.LastError = FriendlyCostError(err)
			if m.failSince.IsZero() {
				m.failSince = m.cost.LastAttempt
			}
		}
		m.costFails++
		return err
	}
	slog.Info("cost snapshots collected", "count", len(snaps))
	m.costFails, m.failSince = 0, time.Time{}
	m.cost.LastError = ""
	m.cost.LastSuccess = m.cost.LastAttempt
	m.costKnown = m.cost.LastSuccess
	m.cost.Snapshots = len(snaps)
	return nil
}

// ErrTooSoon is returned by VerifyCost when it is called again within the
// minimum interval; each check is a billed Cost Explorer request.
var ErrTooSoon = errors.New("a check just ran; wait a few seconds")

const defaultVerifyEvery = 10 * time.Second

// SetVerifyInterval changes the minimum time between VerifyCost calls. Tests
// shorten it.
func (m *Manager) SetVerifyInterval(d time.Duration) { m.verifyEvery = d }

// VerifyCost collects once, right now, and reports the outcome. It is how the
// setup page proves the AWS connection works.
func (m *Manager) VerifyCost(ctx context.Context) (CostStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.costSrc == nil {
		return m.CostStatus(), errors.New("no cost source is set up")
	}
	m.stMu.Lock()
	if time.Since(m.lastVerify) < m.verifyEvery {
		m.stMu.Unlock()
		return m.CostStatus(), ErrTooSoon
	}
	m.lastVerify = time.Now()
	m.stMu.Unlock()

	// Missing credentials make the AWS SDK retry its instance-metadata lookup for
	// a long time; give up sooner than a person would wait.
	vctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := m.collectCost(vctx, m.costSrc)
	if err != nil && vctx.Err() != nil && ctx.Err() == nil {
		m.stMu.Lock()
		m.cost.LastError = FriendlyCostError(vctx.Err())
		m.stMu.Unlock()
	}
	if err == nil && m.cur != nil && m.cur.Cost.AWS.SpikeDetails {
		go m.fillDetails(m.ctx, m.costSrc) // nobody should wait for this
	}
	return m.CostStatus(), err
}
