package web

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/pkg/models"
)

// explainView is the written explanation of one suspect, on the spike's page and
// on its own. It also holds the button that asks the AI for one.
type explainView struct {
	Edge   *models.BlameEdge // nil: there is nothing to explain
	AI     bool              // an AI provider is set up
	Offer  bool              // tell an administrator that one can be
	Error  string
	OOB    bool // swapped in along with something else
	Single bool // on the suspect's own page, which already names it
}

// aiNames are the providers' names as people know them.
var aiNames = map[string]string{"anthropic": "Anthropic", "openai": "OpenAI", "ollama": "Ollama"}

// By says who wrote the explanation; empty for costblame's own wording.
func (v explainView) By() string {
	if v.Edge == nil || v.Edge.NarrativeBy == "" {
		return ""
	}
	if n := aiNames[v.Edge.NarrativeBy]; n != "" {
		return n
	}
	return v.Edge.NarrativeBy
}

func (h *Handler) explain(b pageBase, e *models.BlameEdge) explainView {
	ai := h.setup != nil && b.Status.UsingLLM()
	return explainView{Edge: e, AI: ai, Offer: h.setup != nil && !ai && b.IsAdmin}
}

// mainSuspect is the suspect a spike's explanation is about: the confirmed one,
// or else the best that nobody ruled out. edges are sorted best first.
func mainSuspect(edges []models.BlameEdge) *models.BlameEdge {
	var best *models.BlameEdge
	for i := range edges {
		switch {
		case edges[i].Status == models.BlameStatusConfirmed:
			return &edges[i]
		case best == nil && edges[i].Status != models.BlameStatusDismissed:
			best = &edges[i]
		}
	}
	return best
}

// allowSlowReply lets a response outlast the server's write timeout, since an AI
// can take longer than that to answer.
func allowSlowReply(w http.ResponseWriter) {
	if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(live.AIWait + 15*time.Second)); err != nil {
		slog.Debug("web: extending the write deadline", "err", err)
	}
}

// ExplainBlame handles POST /blame/{id}/explain: ask the AI about one suspect,
// save what it says and show it. Failures are shown in place, and leave the
// explanation that was there before.
func (h *Handler) ExplainBlame(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid blame edge ID", http.StatusBadRequest)
		return
	}
	edge, err := h.store.BlameEdgeByID(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	} else if err != nil {
		http.Error(w, "fetching blame edge", http.StatusInternalServerError)
		return
	}
	b := h.base(r, "anomalies")
	v := h.explain(b, edge)
	v.Single = r.FormValue("view") == "single"
	if v.AI {
		allowSlowReply(w)
		n, err := h.setup.Explain(r.Context(), *edge)
		if err == nil {
			if err = h.store.SetNarrative(r.Context(), id, n); err == nil {
				edge.Narrative, edge.NarrativeBy = n.Text, n.By
			}
		}
		if err != nil {
			slog.Warn("web: AI explanation failed", "edge_id", id, "err", err)
			v.Error = "The AI couldn't write this one. An administrator can check it under Alerts."
			if b.IsAdmin || errors.Is(err, live.ErrAIBusy) {
				v.Error = live.FriendlyAIError(err)
			}
		}
	}
	h.templates.renderPartial(w, "explain.html", v)
}
