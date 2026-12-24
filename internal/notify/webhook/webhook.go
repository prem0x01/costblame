// Package webhook implements a generic outbound webhook notifier.
// It POSTs every alert as JSON to a configured URL.
package webhook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/prem0x01/costblame/internal/notify"
	"github.com/prem0x01/costblame/pkg/models"
)

// Notifier posts alerts as JSON to an outbound HTTP endpoint.
type Notifier struct {
	url      string
	minScore float64
	client   *http.Client
}

// New creates a Notifier that POSTs to url. A likely cause below minScore is
// not announced.
func New(url string, minScore float64) *Notifier {
	return &Notifier{
		url:      url,
		minScore: minScore,
		client:   &http.Client{Timeout: 10 * time.Second},
	}
}

type payload struct {
	Event      models.AlertKind `json:"event"`
	Title      string           `json:"title"`
	EdgeID     string           `json:"edge_id"`
	Service    string           `json:"service"`
	DeltaPct   float64          `json:"delta_pct"`
	AmountUSD  float64          `json:"amount_usd"`
	PRNumber   int              `json:"pr_number"`
	PRAuthor   string           `json:"pr_author"`
	ChangeURL  string           `json:"change_url"` // the pull request or commit; "" when unknown
	Score      float64          `json:"confidence_score"`
	Narrative  string           `json:"narrative"`
	DetectedAt string           `json:"detected_at"`
	NormalUSD  float64          `json:"normal_usd,omitempty"`
	ExtraUSD   float64          `json:"extra_usd,omitempty"`
	Days       int              `json:"days,omitempty"`
	Settled    bool             `json:"settled,omitempty"`
	Reason     string           `json:"reason,omitempty"`
	URL        string           `json:"url,omitempty"`

	Week *models.WeekSummary `json:"week,omitempty"` // weekly_summary only

	Breakdown []models.CostPart `json:"breakdown,omitempty"` // what rose inside the service, biggest first
}

// Name implements notify.Notifier.
func (n *Notifier) Name() string { return "webhook" }

// Send posts one alert as JSON.
func (n *Notifier) Send(ctx context.Context, a models.Alert) error {
	m := notify.Describe(a)
	p := payload{
		Event: a.Kind, Title: m.Title, Narrative: m.Text, Service: a.Service, ChangeURL: a.ChangeURL,
		DetectedAt: a.At.UTC().Format(time.RFC3339), NormalUSD: a.NormalUSD, ExtraUSD: a.ExtraUSD,
		Days: a.Days, Settled: a.Settled, Reason: a.Reason, URL: a.URL, Week: a.Week,
	}
	if a.Spike != nil {
		p.DeltaPct, p.AmountUSD = a.Spike.DeltaPct, a.Spike.AmountUSD
		p.Breakdown = a.Spike.Parts
	}
	if e := a.Edge; e != nil {
		if e.ConfidenceScore < n.minScore {
			return notify.ErrSkipped
		}
		p.EdgeID, p.Score, p.Narrative = e.ID.String(), e.ConfidenceScore, e.Narrative
		p.DetectedAt = e.CreatedAt.UTC().Format(time.RFC3339)
		if d := e.DeployEvent; d != nil {
			p.PRNumber, p.PRAuthor = d.PRNumber, d.PRAuthor
		}
	}

	body, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("webhook: marshal: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(body))
	if err != nil {
		return errors.New("webhook: notify.webhook.url is not a valid URL")
	}
	req.Header.Set("Content-Type", "application/json")

	// Errors name only the host: the rest of such a URL is often the credential,
	// and errors are logged and shown in the UI.
	resp, err := n.client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return fmt.Errorf("webhook: calling %s: %w", req.URL.Host, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return fmt.Errorf("webhook: %s answered %d", req.URL.Host, resp.StatusCode)
	}
	return nil
}
