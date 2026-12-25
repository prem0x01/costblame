package web

import (
	"embed"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

//go:embed templates static
var assets embed.FS

// funcMap provides the small set of formatting helpers templates need.
// Arithmetic/formatting is done here rather than in templates so page and
// partial templates share identical output.
var funcMap = template.FuncMap{
	"pct":             func(f float64) string { return fmt.Sprintf("%.0f%%", f*100) },
	"signedPct":       func(f float64) string { return fmt.Sprintf("%+.0f%%", f) },
	"money":           money,
	"signedMoney":     signedMoney,
	"moneyShort":      moneyShort,
	"per":             per,
	"monthly":         monthly,
	"confidence":      confidence,
	"confidenceLabel": confidenceLabel,
	"statusLabel":     statusLabel,
	"stateLabel":      stateLabel,
	"factorLabel":     factorLabel,
	"evidence":        evidence,
	"deployTitle":     deployTitle,
	"deployRef":       deployRef,
	"lead":            lead,
	"ago":             ago,
	"day":             day,
	"scoreWidth":      scoreWidth,
	"share":           func(part, whole float64) string { return scoreWidth(part / whole) },
	"sparkline":       sparkline,
	"courseLabel":     courseLabel,
	"courseSentence":  courseSentence,
	"days":            days,
	"servicePath":     servicePath,
	"serviceChart":    serviceChart,
	"costChart":       costChart,
	"spendChart":      spendChart,
	"thermalField":    thermalField,
	"scoreRing":       scoreRing,
	"scorePoints":     scorePoints,
	"shortService":    shortService,
	"pageTitle":       pageTitle,
	"join":            strings.Join,
	"until":           until,
	"shortSHA":        shortSHA,
	"add":             func(a, b int) int { return a + b },
	"minus":           func(a, b int) int { return a - b },
	"times30":         func(f float64) float64 { return f * 30 },
	"versus":          versus,
	"lower":           strings.ToLower,
	// slice1 wraps one edge in a slice, for charts that take a list of suspects.
	"slice1": func(e *models.BlameEdge) []models.BlameEdge {
		if e == nil {
			return nil
		}
		return []models.BlameEdge{*e}
	},
	// dict builds a map for passing several values to a sub-template.
	"dict": func(kv ...any) map[string]any {
		m := make(map[string]any, len(kv)/2)
		for i := 0; i+1 < len(kv); i += 2 {
			if k, ok := kv[i].(string); ok {
				m[k] = kv[i+1]
			}
		}
		return m
	},
	// when formats a time for display; the zero value and nil show a dash.
	"when": func(t time.Time) string {
		if t.IsZero() {
			return "—"
		}
		return t.UTC().Format("Jan 2 15:04 UTC")
	},
	"whenPtr": func(t *time.Time) string {
		if t == nil || t.IsZero() {
			return "never"
		}
		return t.UTC().Format("Jan 2 15:04 UTC")
	},
}

// templateSet holds one combined (layout+partials+page) template per page,
// plus a standalone partials set for htmx fragment responses.
type templateSet struct {
	pages    map[string]*template.Template
	partials *template.Template
}

// loadTemplates parses every page. link turns a page's path into its address in
// the workspace these templates belong to (see Handler.link).
func loadTemplates(link func(string) string) (*templateSet, error) {
	funcs := template.FuncMap{"link": link}
	for k, v := range funcMap {
		funcs[k] = v
	}

	pageFiles, err := fs.Glob(assets, "templates/pages/*.html")
	if err != nil {
		return nil, err
	}

	ts := &templateSet{pages: make(map[string]*template.Template, len(pageFiles))}
	for _, pf := range pageFiles {
		layout := "templates/layout.html"
		if strings.HasPrefix(filepath.Base(pf), "auth_") {
			layout = "templates/auth_layout.html" // no sidebar: the user is not signed in yet
		}
		t, err := template.New(filepath.Base(pf)).Funcs(funcs).ParseFS(
			assets, layout, "templates/partials/*.html", pf,
		)
		if err != nil {
			return nil, fmt.Errorf("parsing page %s: %w", pf, err)
		}
		ts.pages[filepath.Base(pf)] = t
	}

	partials, err := template.New("partials").Funcs(funcs).ParseFS(assets, "templates/partials/*.html")
	if err != nil {
		return nil, fmt.Errorf("parsing partials: %w", err)
	}
	ts.partials = partials

	return ts, nil
}

// renderPageStatus is renderPage with an explicit HTTP status, used to re-show a
// form with an error (401, 429, 400) instead of a plain 200.
func (ts *templateSet) renderPageStatus(w http.ResponseWriter, status int, pageName string, data any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8") // before WriteHeader, or it is sniffed
	w.WriteHeader(status)
	ts.renderPage(w, pageName, data)
}

// renderPage renders pageName (e.g. "dashboard.html") through layout.html.
func (ts *templateSet) renderPage(w http.ResponseWriter, pageName string, data any) {
	t, ok := ts.pages[pageName]
	if !ok {
		http.Error(w, "page not found: "+pageName, http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	layout := "layout.html"
	if strings.HasPrefix(pageName, "auth_") {
		layout = "auth_layout.html"
	}
	if err := t.ExecuteTemplate(w, layout, data); err != nil {
		slog.Error("web: render page", "page", pageName, "err", err)
	}
}

// renderPartial renders a single named partial (e.g. "blame_row.html") with
// no layout — used for htmx fragment swaps.
func (ts *templateSet) renderPartial(w http.ResponseWriter, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := ts.partials.ExecuteTemplate(w, name, data); err != nil {
		slog.Error("web: render partial", "partial", name, "err", err)
	}
}

// staticFileSystem returns the embedded "static" subtree rooted at itself,
// so it can be served directly at /static/ without leaking the "static/" prefix.
func staticFileSystem() (fs.FS, error) {
	return fs.Sub(assets, "static")
}
