package web

import (
	"log/slog"
	"net/http"

	"github.com/prem0x01/costblame/internal/demo"
)

const demoBase = "/demo"

// WithDemo adds the Demo section: the same pages under /demo, reading only from
// space. The real pages keep reading only the real store.
func WithDemo(space *demo.Space) Option {
	return func(h *Handler) { h.demo = space }
}

// registerDemo mounts a second Handler over the demo's own store. It gets no
// setup, settings, user service or auditor, so nothing done in the demo can
// change this install or be recorded as if it had happened.
func (h *Handler) registerDemo(mux *http.ServeMux) {
	d := newHandler(h.demo, SystemStatus{CostProvider: "aws", DeploySources: []string{"github"}, NarrativeEngine: "template"}, demoBase)
	d.isDemo = true

	pages := http.NewServeMux()
	d.registerPages(pages)
	pinned := h.demo.Handler(pages)
	// Each route is mounted by its own pattern rather than as one /demo/ subtree:
	// the sign-in gate decides by pattern, and unknown paths stay 404s.
	for _, p := range d.pagePatterns() {
		mux.Handle(p, pinned)
	}

	mux.HandleFunc("POST /demo/reset", func(w http.ResponseWriter, r *http.Request) {
		if err := h.demo.Reset(); err != nil {
			slog.Error("demo: reset", "err", err)
			http.Error(w, "the demo could not be reset", http.StatusInternalServerError)
			return
		}
		http.Redirect(w, r, demoBase, http.StatusSeeOther)
	})
}
