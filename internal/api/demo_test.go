package api_test

import (
	"context"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/prem0x01/costblame/pkg/models"
)

var demoPending = regexp.MustCompile(`hx-post="(/demo/blame/[0-9a-f-]+/confirm)`)

// Sample data must never be mistaken for real data: it exists only under /demo,
// says so on every page, and nothing done there reaches the real install.
func TestDemo_IsSeparateFromTheRealWorkspace(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	ctx := context.Background()

	_, home := s.do(admin, "GET", "/", nil, nil)
	if strings.Contains(home, "acme/") || strings.Contains(home, "spend-chart") {
		t.Error("a fresh install shows data nobody collected")
	}
	if !strings.Contains(home, `href="/demo"`) {
		t.Error("the home page does not offer the demo")
	}

	for _, p := range []string{"/demo", "/demo/anomalies", "/demo/blame", "/demo/deploys"} {
		resp, body := s.do(admin, "GET", p, nil, nil)
		wantStatus(t, p, resp, 200)
		if !strings.Contains(body, "This is sample data") {
			t.Errorf("%s does not say its data is made up", p)
		}
		for _, l := range regexp.MustCompile(`(?:href|hx-get|hx-post)="(/(?:anomalies|blame|deploys)[^"]*)"`).FindAllStringSubmatch(body, -1) {
			t.Errorf("%s links out of the demo to %s", p, l[1])
		}
	}

	// Reviewing in the demo works there, and only there.
	_, list := s.do(admin, "GET", "/demo/blame?status=pending", nil, nil)
	m := demoPending.FindStringSubmatch(list)
	if m == nil {
		t.Fatalf("the demo has nothing to confirm:\n%s", list)
	}
	resp, _ := s.do(admin, "POST", m[1], url.Values{}, nil)
	wantStatus(t, "confirm in the demo", resp, 200)
	resp, _ = s.do(admin, "POST", strings.TrimPrefix(m[1], "/demo"), url.Values{}, nil)
	wantStatus(t, "the same suspect outside the demo", resp, 404)

	if n, err := s.store.DeployCount(ctx); err != nil || n != 0 {
		t.Errorf("the demo wrote %d deploys to the real database (%v)", n, err)
	}
	if got, err := s.store.ListAnomalies(ctx, models.AnomalyFilter{}); err != nil || len(got) != 0 {
		t.Errorf("the demo wrote %d spikes to the real database (%v)", len(got), err)
	}
	if _, audit := s.do(admin, "GET", "/admin/audit", nil, nil); strings.Contains(audit, "blame.") {
		t.Error("a review made in the demo is in the audit log")
	}

	resp, _ = s.do(admin, "POST", "/demo/reset", url.Values{}, nil)
	wantStatus(t, "reset", resp, 303)
	if loc := resp.Header.Get("Location"); loc != "/demo" {
		t.Errorf("reset leads to %q, want /demo", loc)
	}
}

func TestDemo_NeedsSignIn(t *testing.T) {
	s := newSetupStack(t, nil)
	s.setup()
	for _, p := range []string{"/demo", "/demo/anomalies", "/demo/deploys", "/demo/jump", "/guide", "/deploys", "/jump"} {
		resp, _ := s.do(s.client(), "GET", p, nil, nil)
		wantStatus(t, "anonymous GET "+p, resp, 303)
	}
	resp, _ := s.do(s.client(), "POST", "/demo/reset", url.Values{}, nil)
	wantStatus(t, "anonymous reset", resp, 401)
}
