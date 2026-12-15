// Package web renders the costblame browser UI: server-rendered HTML pages
// progressively enhanced with htmx. It reads through the same BlameStore
// interface as the JSON API (internal/api/handlers) and mounts on the clean
// paths ("/", "/blame", "/anomalies"), leaving the JSON API under "/api".
package web

import (
	"net/http"

	"github.com/prem0x01/costblame/internal/api/handlers"
	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/settings"
	"github.com/prem0x01/costblame/pkg/models"
)

// Handler serves the costblame HTML UI.
type Handler struct {
	store     handlers.BlameStore
	status    SystemStatus
	templates *templateSet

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
func New(store handlers.BlameStore, status SystemStatus, opts ...Option) *Handler {
	ts, err := loadTemplates()
	if err != nil {
		panic("web: loading templates: " + err.Error())
	}
	h := &Handler{store: store, status: status, templates: ts}
	for _, opt := range opts {
		opt(h)
	}
	return h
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
}

// base builds the fields every page needs, including who is signed in so the
// sidebar can show them and the admin links.
func (h *Handler) base(r *http.Request, active string) pageBase {
	b := pageBase{Active: active, Status: h.systemStatus(r.Context())}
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
	mux.HandleFunc("GET /{$}", h.Dashboard)
	if h.setup != nil {
		h.registerSetup(mux)
	} else {
		mux.HandleFunc("GET /setup", h.Setup)
	}
	mux.HandleFunc("GET /blame", h.BlameList)
	mux.HandleFunc("GET /blame/{id}", h.BlameDetail)
	mux.HandleFunc("POST /blame/{id}/confirm", h.ConfirmBlame)
	mux.HandleFunc("POST /blame/{id}/dismiss", h.DismissBlame)
	mux.HandleFunc("GET /anomalies", h.AnomalyList)
	mux.HandleFunc("GET /anomalies/{id}", h.AnomalyDetail)

	if h.auth != nil {
		h.registerAuth(mux)
	}

	staticFS, err := staticFileSystem()
	if err != nil {
		panic("web: mounting static assets: " + err.Error())
	}
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(staticFS)))
}
