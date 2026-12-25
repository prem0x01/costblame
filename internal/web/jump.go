package web

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/prem0x01/costblame/internal/spend"
	"github.com/prem0x01/costblame/pkg/models"
)

const jumpLimit = 60 // of each kind

// jumpItem is one thing the command menu can open.
type jumpItem struct {
	Group string `json:"group"`
	Title string `json:"title"`
	Sub   string `json:"sub"`
	URL   string `json:"url"`
}

// Jump handles GET /jump: the services, recent spikes and suspects the command
// menu searches. The menu filters them in the browser, so opening it costs one
// request and typing costs none. Pages are already in the sidebar's markup.
func (h *Handler) Jump(w http.ResponseWriter, r *http.Request) {
	spikes, err := h.store.ListAnomalies(r.Context(), models.AnomalyFilter{Limit: jumpLimit})
	if err != nil {
		http.Error(w, "listing spikes", http.StatusInternalServerError)
		return
	}
	edges, err := h.store.ListBlameEdges(r.Context(), models.BlameEdgeFilter{Limit: jumpLimit})
	if err != nil {
		http.Error(w, "listing suspects", http.StatusInternalServerError)
		return
	}
	rows, err := h.store.SpendSince(r.Context(), spend.Day(time.Now()).AddDate(0, 0, -servicesDays))
	if err != nil {
		http.Error(w, "reading spend", http.StatusInternalServerError)
		return
	}
	items := []jumpItem{}
	for _, a := range spikes {
		items = append(items, jumpItem{"Spikes", a.Service, signedMoney(a.DeltaUSD) + per(a.Granularity) + ", " + day(a.PeriodStart, a.Granularity) + ", " + stateLabel(a.State), h.link("/anomalies/" + a.ID.String())})
	}
	for _, e := range edges {
		if e.DeployEvent == nil {
			continue
		}
		sub := deployRef(e.DeployEvent)
		if a := e.DeployEvent.PRAuthor; a != "" {
			sub = "@" + a + ", " + sub
		}
		if e.CostSnapshot != nil {
			sub += ", suspected in " + shortService(e.CostSnapshot.Service)
		}
		items = append(items, jumpItem{"Suspects", deployTitle(e.DeployEvent), sub, h.link("/blame/" + e.ID.String())})
	}
	for _, v := range spend.NewSeries(rows).Services() {
		items = append(items, jumpItem{"Services", shortService(v.Name), money(v.Week) + " in the last 7 days", h.link(servicePath(v.Name))})
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(items); err != nil {
		slog.Warn("web: writing the jump list", "err", err)
	}
}
