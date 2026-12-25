package web_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/pkg/models"
)

// Every place that shows a deploy also opens its pull request, in a new tab.
func TestDeploysLinkToTheirChange(t *testing.T) {
	srv, store := newTestServer(t)
	snap := seedAnomaly(t, store, "AWS Lambda", 0)
	d := models.DeployEvent{
		ID: uuid.New(), OccurredAt: snap.PeriodStart.Add(-time.Hour), Source: models.DeploySourceGitHubActions,
		Repository: "acme/payments", CommitSHA: "0123456789abcdef", PRNumber: 7, PRTitle: "Raise memory", Status: models.DeployStatusSuccess,
		RawPayload: []byte(`{"repository":{"html_url":"https://github.com/acme/payments"}}`),
	}
	if err := store.UpsertDeployEvent(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	e := models.BlameEdge{ID: uuid.New(), CostSnapshotID: snap.ID, DeployEventID: d.ID, ConfidenceScore: 0.8, Status: models.BlameStatusPending, CreatedAt: time.Now().UTC()}
	if err := store.SaveBlameEdges(context.Background(), []models.BlameEdge{e}); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"/anomalies/" + snap.ID.String(), "/blame/" + e.ID.String(), "/deploys"} {
		_, body := get(t, srv.URL+p)
		if !strings.Contains(body, `href="https://github.com/acme/payments/pull/7" target="_blank" rel="noopener noreferrer">Open PR`) {
			t.Errorf("%s has no link to the pull request", p)
		}
	}
}

func TestDeploysWithoutAPageHaveNoLink(t *testing.T) {
	srv, store := newTestServer(t)
	snap := seedAnomaly(t, store, "AWS Lambda", 0)
	seedEdge(t, store, snap, "alice", models.BlameStatusPending, 0.4)
	for _, p := range []string{"/anomalies/" + snap.ID.String(), "/deploys"} {
		if _, body := get(t, srv.URL+p); strings.Contains(body, "change-link") || strings.Contains(body, "<kbd>O</kbd>") {
			t.Errorf("%s offers a link that goes nowhere", p)
		}
	}
}
