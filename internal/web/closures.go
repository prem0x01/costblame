package web

import (
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/pkg/models"
)

const maxClosureNote = 200 // characters

// CloseSpike handles POST /anomalies/{id}/close: someone knows why it happened
// and no deploy is to blame, or it isn't worth chasing.
func (h *Handler) CloseSpike(w http.ResponseWriter, r *http.Request) {
	h.setClosed(w, r, auth.ActionSpikeClosed, func(id uuid.UUID, by string) (string, error) {
		c := models.Closure{SnapshotID: id, Reason: models.ClosureReason(r.PostFormValue("reason")), Note: cleanNote(r.PostFormValue("note")), By: by, At: time.Now()}
		if !slices.Contains(models.ClosureReasons, c.Reason) {
			return "", errBadReason
		}
		return string(c.Reason), h.store.CloseSpike(r.Context(), c)
	})
}

// ReopenSpike handles POST /anomalies/{id}/reopen.
func (h *Handler) ReopenSpike(w http.ResponseWriter, r *http.Request) {
	h.setClosed(w, r, auth.ActionSpikeReopened, func(id uuid.UUID, _ string) (string, error) {
		err := h.store.ReopenSpike(r.Context(), id)
		if errors.Is(err, sql.ErrNoRows) {
			if _, err = h.store.CostSnapshotByID(r.Context(), id); err == nil {
				return "", errNothingToDo // someone else was first
			}
		}
		return "", err
	})
}

var (
	errBadReason   = errors.New("choose why you're closing this spike")
	errNothingToDo = errors.New("already so")
)

func (h *Handler) setClosed(w http.ResponseWriter, r *http.Request, action string, change func(id uuid.UUID, by string) (detail string, err error)) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.Error(w, "invalid anomaly ID", http.StatusBadRequest)
		return
	}
	who := auth.FromContext(r.Context())
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	detail, err := change(id, who.Actor().Name)
	switch {
	case errors.Is(err, errBadReason):
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "not found", http.StatusNotFound)
		return
	case err != nil && !errors.Is(err, errNothingToDo):
		slog.Error("web: closing or reopening a spike", "spike", id, "err", err)
		http.Error(w, "updating the spike", http.StatusInternalServerError)
		return
	case err == nil && h.audit != nil && who != nil:
		h.audit.Audit(r.Context(), who.Actor(), action, id.String(), detail, auth.ClientIP(r))
	}
	http.Redirect(w, r, h.link("/anomalies/"+id.String()), http.StatusSeeOther)
}

// cleanNote keeps a note to one line of printable text.
func cleanNote(s string) string {
	s = strings.Join(strings.Fields(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, s)), " ")
	if r := []rune(s); len(r) > maxClosureNote {
		s = string(r[:maxClosureNote])
	}
	return s
}
