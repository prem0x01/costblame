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

// explainView is the written explanation of one suspect, or of a spike that has
// none, on the spike's page and on the suspect's own. It also holds the button
// that asks the AI for one.
type explainView struct {
	Edge      *models.BlameEdge    // the suspect it is about
	Spike     *models.CostSnapshot // the spike it is about, when there is no suspect
	Narrative models.Narrative
	AI        bool // an AI provider is set up
	Offer     bool // tell an administrator that one can be
	Error     string
	OOB       bool // swapped in along with something else
	Single    bool // on the suspect's own page, which already names it
}

// About says whether there is anything to explain.
func (v explainView) About() bool { return v.Edge != nil || v.Spike != nil }

// Path is where the AI is asked.
func (v explainView) Path() string {
	if v.Edge != nil {
		return "/blame/" + v.Edge.ID.String() + "/explain"
	}
	return "/anomalies/" + v.Spike.ID.String() + "/explain"
}

// aiNames are the providers' names as people know them.
var aiNames = map[string]string{"anthropic": "Anthropic", "openai": "OpenAI", "ollama": "Ollama"}

// By says who wrote the explanation; empty for costblame's own wording.
func (v explainView) By() string {
	if n := aiNames[v.Narrative.By]; n != "" {
		return n
	}
	return v.Narrative.By
}

// explain is the explanation of e.
func (h *Handler) explain(b pageBase, e *models.BlameEdge) explainView {
	ai := h.setup != nil && b.Status.UsingLLM()
	v := explainView{Edge: e, AI: ai, Offer: h.setup != nil && !ai && b.IsAdmin}
	if e != nil {
		v.Narrative = models.Narrative{Text: e.Narrative, By: e.NarrativeBy}
	}
	return v
}

// explainSpike is the explanation of a spike: of its main suspect, or of the
// spike itself when what rose inside the service is known and there is no
// suspect, or only a weak one that nobody explained.
func (h *Handler) explainSpike(b pageBase, snap *models.CostSnapshot, d models.CostDetails, edges []models.BlameEdge) explainView {
	v := h.explain(b, mainSuspect(edges))
	if len(d.Parts) > 0 && (v.Edge == nil || v.Narrative.Text == "" && d.Narrative.Text != "") {
		v.Edge, v.Spike, v.Narrative = nil, snap, d.Narrative
	}
	return v
}

// details reads what is known about a spike. Pages work without it.
func (h *Handler) details(r *http.Request, id uuid.UUID) models.CostDetails {
	d, err := h.store.CostDetails(r.Context(), id)
	if err != nil {
		slog.Warn("web: reading what rose", "spike", id, "err", err)
	}
	return d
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
	v := h.explain(h.base(r, "anomalies"), edge)
	v.Single = r.FormValue("view") == "single"
	h.askAI(w, r, &v, *edge, func(n models.Narrative) error { return h.store.SetNarrative(r.Context(), id, n) })
}

// ExplainSpike handles POST /anomalies/{id}/explain, the same for a spike that
// has no suspect.
func (h *Handler) ExplainSpike(w http.ResponseWriter, r *http.Request) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid anomaly ID", http.StatusBadRequest)
		return
	}
	snap, err := h.store.CostSnapshotByID(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	} else if err != nil {
		http.Error(w, "fetching anomaly", http.StatusInternalServerError)
		return
	}
	d := h.details(r, id)
	if len(d.Parts) == 0 {
		http.Error(w, "nothing is known about this spike yet", http.StatusConflict)
		return
	}
	v := h.explain(h.base(r, "anomalies"), nil)
	v.Spike, v.Narrative = snap, d.Narrative
	h.askAI(w, r, &v, models.BlameEdge{CostSnapshot: snap}, func(n models.Narrative) error { return h.store.SetSpikeNarrative(r.Context(), id, n) })
}

// askAI gets a new explanation of edge into v, saves it, and shows v.
func (h *Handler) askAI(w http.ResponseWriter, r *http.Request, v *explainView, edge models.BlameEdge, save func(models.Narrative) error) {
	if v.AI {
		allowSlowReply(w)
		n, err := h.setup.Explain(r.Context(), edge)
		if err == nil {
			if err = save(n); err == nil {
				v.Narrative = n
			}
		}
		if err != nil {
			slog.Warn("web: AI explanation failed", "path", v.Path(), "err", err)
			v.Error = "The AI couldn't write this one. An administrator can check it under Alerts."
			if h.base(r, "").IsAdmin || errors.Is(err, live.ErrAIBusy) {
				v.Error = live.FriendlyAIError(err)
			}
		}
	}
	h.templates.renderPartial(w, "explain.html", *v)
}
