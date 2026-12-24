package narrative

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/prem0x01/costblame/pkg/models"
)

// Provider asks an LLM to explain an edge, or only its spike when the edge has no
// deploy (BuildPrompt covers both). Implement it to add another one; the
// Writer around it checks the reply and handles failures.
type Provider interface {
	Generate(ctx context.Context, edge models.BlameEdge) (string, error)
}

// ErrOff is returned by Ask when no provider is set up.
var ErrOff = errors.New("narrative: no AI provider is set up")

// StatusError is an HTTP error answer from a provider.
type StatusError struct {
	Code int
	Msg  string
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("the AI provider answered %d: %s", e.Code, e.Msg)
}

// writeTimeout bounds one alert's explanation: an alert is worth more on time
// than well worded.
const writeTimeout = 45 * time.Second

// Writer explains blame edges, with AI when a provider is set and with a fixed
// sentence otherwise. The zero value uses the fixed sentence.
type Writer struct {
	Provider Provider
	Name     string // recorded with what the provider writes, e.g. "anthropic"
	// Report, if set, hears how each request to the provider went.
	Report func(error)
}

// Write explains an edge for an alert. It always returns something: if the
// provider fails or its reply is not fit to send, the fixed sentence.
func (w *Writer) Write(ctx context.Context, edge models.BlameEdge) models.Narrative {
	if w.Provider != nil {
		actx, cancel := context.WithTimeout(ctx, writeTimeout)
		defer cancel()
		n, err := w.Ask(actx, edge)
		if err == nil {
			return n
		}
		slog.Warn("AI explanation failed, using the fixed one", "edge_id", edge.ID, "provider", w.Name, "err", err)
	}
	return models.Narrative{Text: Template(edge)}
}

// Ask gets an explanation from the provider, or says why there is none.
func (w *Writer) Ask(ctx context.Context, edge models.BlameEdge) (models.Narrative, error) {
	if w.Provider == nil {
		return models.Narrative{}, ErrOff
	}
	if edge.CostSnapshot == nil || edge.DeployEvent == nil && len(edge.CostSnapshot.Parts) == 0 {
		return models.Narrative{}, errors.New("there is nothing to explain it from yet")
	}
	raw, err := w.Provider.Generate(ctx, edge)
	var text string
	if err == nil {
		author := ""
		if edge.DeployEvent != nil {
			author = edge.DeployEvent.PRAuthor
		}
		text, err = clean(raw, author)
	}
	if w.Report != nil && !errors.Is(err, context.Canceled) {
		w.Report(err)
	}
	if err != nil {
		return models.Narrative{}, err
	}
	return models.Narrative{Text: text, By: w.Name}, nil
}
