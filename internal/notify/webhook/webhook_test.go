package webhook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/prem0x01/costblame/pkg/models"
)

func TestSend_IncludesTheChangeURL(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer srv.Close()
	edge := &models.BlameEdge{ConfidenceScore: 0.8, DeployEvent: &models.DeployEvent{
		Source: models.DeploySourceGitLabCI, PRNumber: 5, RawPayload: []byte(`{"project":{"web_url":"https://gitlab.com/acme/api"}}`)}}
	if err := New(srv.URL, 0.5).Send(context.Background(), models.Alert{Kind: models.AlertCause, Edge: edge, ChangeURL: edge.DeployEvent.ChangeURL(),
		Spike: &models.CostSnapshot{Parts: []models.CostPart{{Usage: "NatGateway-Bytes", USD: 9}}}}); err != nil {
		t.Fatal(err)
	}
	if got["change_url"] != "https://gitlab.com/acme/api/-/merge_requests/5" {
		t.Errorf("change_url = %v", got["change_url"])
	}
	if b, _ := json.Marshal(got["breakdown"]); string(b) != `[{"amount_usd":9,"normal_usd":0,"usage":"NatGateway-Bytes"}]` {
		t.Errorf("breakdown = %s", b)
	}
}
