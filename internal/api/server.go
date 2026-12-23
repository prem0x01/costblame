// Package api wires all HTTP handlers into a single http.Server.
// It uses the Go 1.22 stdlib mux (pattern-based routing with {param} support)
// so there are no third-party router dependencies.
package api

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/prem0x01/costblame/internal/api/handlers"
	"github.com/prem0x01/costblame/internal/auth"
)

// Server is the HTTP server for the REST API, webhook receiver, and web UI.
type Server struct {
	httpServer *http.Server
}

// Option configures New.
type Option func(*options)

type options struct {
	auth          *auth.Service
	secureCookies bool
	audit         handlers.Auditor
	webhooks      http.Handler
}

// WithWebhooks mounts one handler at POST /webhooks/{source}. It decides per
// request which receiver (if any) is connected, so sources can be connected and
// disconnected while the server runs.
func WithWebhooks(h http.Handler) Option { return func(o *options) { o.webhooks = h } }

// WithAuth turns on user accounts and sessions: browsers sign in at /login, the
// API token keeps working for /api only, and admin routes need an administrator.
// Without it the single API token protects everything.
func WithAuth(svc *auth.Service, secureCookies bool) Option {
	return func(o *options) { o.auth, o.secureCookies, o.audit = svc, secureCookies, svc }
}

// webUI is the subset of the web package Server needs — a Register method
// that mounts UI routes and static assets on the mux. Kept as an interface
// here so this package doesn't import internal/web directly.
type webUI interface {
	Register(mux *http.ServeMux)
}

// New creates a Server with all routes registered. webhooks maps a source name
// to its receiver; each is mounted at POST /webhooks/<name>, so any configured
// deploy source adapter gets an endpoint without the server knowing about it.
// The JSON REST API lives under /api; ui (if non-nil) gets the clean paths
// ("/", "/blame", "/anomalies") for the browser UI.
//
// Everything except /webhooks/*, /static/*, /healthz and the sign-in and
// first-run setup pages requires a signed-in user (session cookie); /api also
// accepts apiToken as a bearer token or Basic password. State-changing methods
// additionally need a same-origin request — see newGuard. Without WithAuth the
// single apiToken protects everything and an empty one locks those routes.
func New(
	addr string,
	apiToken string,
	store handlers.BlameStore,
	webhooks map[string]http.Handler,
	ui webUI,
	opts ...Option,
) *Server {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	mux := http.NewServeMux()

	blame := handlers.NewBlameHandler(store)
	if o.audit != nil {
		blame.WithAuditor(o.audit)
	}

	// JSON REST API, namespaced under /api so it doesn't collide with the
	// HTML UI's routes on the same paths (e.g. GET /blame vs GET /api/blame).
	mux.HandleFunc("GET /api/blame", blame.ListBlame)
	mux.HandleFunc("GET /api/blame/{id}", blame.GetBlame)
	mux.HandleFunc("POST /api/blame/{id}/confirm", blame.ConfirmBlame)
	mux.HandleFunc("POST /api/blame/{id}/dismiss", blame.DismissBlame)
	mux.HandleFunc("GET /api/anomalies", blame.ListAnomalies)
	mux.HandleFunc("GET /api/anomalies/{id}/blame", blame.ListBlameForAnomaly)

	// Browser UI — clean paths, server-rendered HTML enhanced with htmx.
	if ui != nil {
		ui.Register(mux)
	}

	// Webhook receivers — one route per configured deploy source.
	for name, h := range webhooks {
		mux.Handle("POST /webhooks/"+name, h)
		slog.Info("webhook receiver mounted", "path", "/webhooks/"+name)
	}

	if o.webhooks != nil {
		mux.Handle("POST /webhooks/{source}", o.webhooks)
	}

	// Health check
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, "ok")
	})

	return &Server{
		httpServer: &http.Server{
			Addr:         addr,
			Handler:      loggingMiddleware(securityHeaders(newGuard(apiToken, o.auth, o.secureCookies, mux))),
			ReadTimeout:  10 * time.Second,
			WriteTimeout: 30 * time.Second,
			IdleTimeout:  120 * time.Second,
		},
	}
}

// Handler returns the fully wrapped handler, for tests that drive the server
// in-process.
func (s *Server) Handler() http.Handler { return s.httpServer.Handler }

// Start begins listening and blocks until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	errCh := make(chan error, 1)
	go func() {
		slog.Info("HTTP server listening", "addr", s.httpServer.Addr)
		if err := s.httpServer.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return s.httpServer.Shutdown(shutCtx)
	}
}

func loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rw, r)
		slog.Info("http",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rw.status,
			"duration", time.Since(start).String(),
		)
	})
}

type responseWriter struct {
	http.ResponseWriter
	status int
}

// Unwrap lets http.ResponseController reach the connection, for pages that need
// longer than the write timeout.
func (rw *responseWriter) Unwrap() http.ResponseWriter { return rw.ResponseWriter }

func (rw *responseWriter) WriteHeader(code int) {
	rw.status = code
	rw.ResponseWriter.WriteHeader(code)
}
