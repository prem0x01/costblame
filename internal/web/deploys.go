package web

import (
	"net/http"

	"github.com/prem0x01/costblame/pkg/models"
)

const deployListLimit = 50

type deploysData struct {
	pageBase
	Deploys []models.DeployEvent
	Total   int
	// NoServices is set when none of the listed deploys is tied to a cloud
	// service, which means none of them can become a strong suspect.
	NoServices bool
	HasLinks   bool // at least one deploy links to its pull request or commit
}

// Deploys handles GET /deploys: what costblame has actually been told about, so
// anyone can check that their deploys are arriving.
func (h *Handler) Deploys(w http.ResponseWriter, r *http.Request) {
	list, err := h.store.RecentDeploys(r.Context(), deployListLimit)
	if err != nil {
		http.Error(w, "fetching deploys", http.StatusInternalServerError)
		return
	}
	total, err := h.store.DeployCount(r.Context())
	if err != nil {
		http.Error(w, "counting deploys", http.StatusInternalServerError)
		return
	}
	none, links := len(list) > 0, false
	for _, d := range list {
		links = links || d.ChangeURL() != ""
		if len(d.InferredServices) > 0 {
			none = false
		}
	}
	h.templates.renderPage(w, "deploys.html", deploysData{pageBase: h.base(r, "deploys"), Deploys: list, Total: total, NoServices: none, HasLinks: links})
}

// Guide handles GET /guide: how costblame works and what to do with a spike.
func (h *Handler) Guide(w http.ResponseWriter, r *http.Request) {
	h.templates.renderPage(w, "guide.html", h.base(r, "guide"))
}
