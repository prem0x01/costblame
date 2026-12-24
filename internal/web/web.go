// Package web renders the costblame browser UI: server-rendered HTML pages
// progressively enhanced with htmx. It reads through the same BlameStore
// interface as the JSON API (internal/api/handlers) and mounts on the clean
// paths ("/", "/blame", "/anomalies"), leaving the JSON API under "/api".
package web

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/api/handlers"
	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/demo"
	"github.com/prem0x01/costblame/internal/settings"
	"github.com/prem0x01/costblame/pkg/models"
)

// Store is what the pages read: everything the JSON API reads, plus spend and
// deploys.
type Store interface {
	handlers.BlameStore
	SpendSince(ctx context.Context, from time.Time) ([]models.ServiceDay, error)
	RecentDeploys(ctx context.Context, limit int) ([]models.DeployEvent, error)
	DeployCount(ctx context.Context) (int, error)
	RecentAlerts(ctx context.Context, limit int) ([]models.AlertRecord, error)
	SetNarrative(ctx context.Context, id uuid.UUID, n models.Narrative) error
	CostDetails(ctx context.Context, snapshotID uuid.UUID) (models.CostDetails, error)
	SetSpikeNarrative(ctx context.Context, snapshotID uuid.UUID, n models.Narrative) error
	SpikeClosure(ctx context.Context, snapshotID uuid.UUID) (*models.Closure, error)
	CloseSpike(ctx context.Context, c models.Closure) error
	ReopenSpike(ctx context.Context, snapshotID uuid.UUID) error
}

// Handler serves the costblame HTML UI.
type Handler struct {
	store     Store
	status    SystemStatus
	templates *templateSet

	basePath string      // prefix of every page link: "", or "/demo" for the demo
	isDemo   bool        // this handler shows sample data
	demo     *demo.Space // the Demo section; nil leaves it out

	setup    Setup             // nil: the old read-only setup page
	settings *settings.Service // where the setup pages save their values

	auth   *auth.Service // nil: no user accounts (single-token mode)
	audit  handlers.Auditor
	secure bool // force the Secure attribute on the session cookie
}

// Option configures New.
type Option func(*Handler)

// WithAuth turns on the sign-in, account and administration pages. secureCookies
// forces the Secure cookie attribute (for TLS terminated in front of costblame).
func WithAuth(svc *auth.Service, secureCookies bool) Option {
	return func(h *Handler) { h.auth, h.audit, h.secure = svc, svc, secureCookies }
}

// New creates a web Handler. status reports which real integrations this
// instance has configured (see SystemStatus) so pages can guide a new
// operator instead of just showing empty tables. It panics if the embedded
// templates fail to parse — that's a build-time defect, not a runtime
// condition to recover from.
func New(store Store, status SystemStatus, opts ...Option) *Handler {
	h := newHandler(store, status, "")
	for _, opt := range opts {
		opt(h)
	}
	return h
}

func newHandler(store Store, status SystemStatus, basePath string) *Handler {
	h := &Handler{store: store, status: status, basePath: basePath}
	ts, err := loadTemplates(h.link)
	if err != nil {
		panic("web: loading templates: " + err.Error())
	}
	h.templates = ts
	return h
}

// link is the address of a page in this handler's workspace, so the same
// templates serve the real pages and the demo.
func (h *Handler) link(path string) string {
	if h.basePath != "" && path == "/" {
		return h.basePath
	}
	return h.basePath + path
}

// pageBase carries the fields every page template needs regardless of its
// own data — which nav item is active and the real system status — via
// struct embedding, so content templates are untouched and layout.html can
// read .Active / .Status directly off any page's data.
type pageBase struct {
	Active  string
	Status  SystemStatus
	User    *auth.User // the signed-in user; nil without accounts
	IsAdmin bool
	// NeedsReview counts spikes whose suspects nobody has acted on yet, shown
	// next to Spikes in the sidebar.
	NeedsReview int

	Demo    bool // sample data: the layout says so on every page
	HasDemo bool // the Demo section exists, so pages may link to it

	HasAlerts bool // the alerts page exists (it needs live setup)
}

// base builds the fields every page needs, including who is signed in so the
// sidebar can show them and the admin links.
func (h *Handler) base(r *http.Request, active string) pageBase {
	b := pageBase{Active: active, Status: h.systemStatus(r.Context()), Demo: h.isDemo, HasDemo: h.demo != nil, HasAlerts: h.setup != nil}
	if id := auth.FromContext(r.Context()); id != nil && id.User != nil {
		b.User, b.IsAdmin = id.User, id.IsAdmin()
	}
	if counts, err := h.store.AnomalyStateCounts(r.Context()); err == nil {
		b.NeedsReview = counts[models.AnomalyStateCandidates] + counts[models.AnomalyStateResolved]
	}
	return b
}

// Register mounts every UI route and the static asset handler on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	h.registerPages(mux)
	mux.HandleFunc("GET /guide", h.Guide)
	if h.setup != nil {
		h.registerSetup(mux)
	} else {
		mux.HandleFunc("GET /setup", h.Setup)
	}
	if h.demo != nil {
		h.registerDemo(mux)
	}

	if h.auth != nil {
		h.registerAuth(mux)
	}

	staticFS, err := staticFileSystem()
	if err != nil {
		panic("web: mounting static assets: " + err.Error())
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(staticFS)))
}

type pageRoute struct {
	method, path string
	fn           http.HandlerFunc
}

// pageRoutes are the pages that show spend, spikes, suspects and deploys: the
// ones that exist both for real and in the demo.
func (h *Handler) pageRoutes() []pageRoute {
	return []pageRoute{
		{"GET", "/{$}", h.Home},
		{"GET", "/blame", h.BlameList},
		{"GET", "/blame/{id}", h.BlameDetail},
		{"POST", "/blame/{id}/confirm", h.ConfirmBlame},
		{"POST", "/blame/{id}/dismiss", h.DismissBlame},
		{"GET", "/anomalies", h.AnomalyList},
		{"GET", "/anomalies/{id}", h.AnomalyDetail},
		{"POST", "/anomalies/{id}/close", h.CloseSpike},
		{"POST", "/anomalies/{id}/reopen", h.ReopenSpike},
		{"GET", "/services", h.Services},
		{"GET", "/services/{name...}", h.Service},
		{"GET", "/deploys", h.Deploys},
		{"GET", "/jump", h.Jump},
	}
}

func (h *Handler) pattern(p pageRoute) string {
	if h.basePath != "" && p.path == "/{$}" {
		return p.method + " " + h.basePath
	}
	return p.method + " " + h.basePath + p.path
}

func (h *Handler) pagePatterns() []string {
	var out []string
	for _, p := range h.pageRoutes() {
		out = append(out, h.pattern(p))
	}
	return out
}

func (h *Handler) registerPages(mux *http.ServeMux) {
	for _, p := range h.pageRoutes() {
		mux.HandleFunc(h.pattern(p), p.fn)
	}
}
