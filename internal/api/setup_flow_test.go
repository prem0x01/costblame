package api_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/api"
	"github.com/prem0x01/costblame/internal/api/handlers"
	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/collect"
	"github.com/prem0x01/costblame/internal/config"
	"github.com/prem0x01/costblame/internal/demo"
	"github.com/prem0x01/costblame/internal/live"
	"github.com/prem0x01/costblame/internal/settings"
	"github.com/prem0x01/costblame/internal/store/sqlite"
	"github.com/prem0x01/costblame/internal/web"
	"github.com/prem0x01/costblame/pkg/models"
)

type okCost struct{ err *atomic.Pointer[error] }

func (okCost) Name() string { return "aws" }
func (c okCost) Collect(context.Context, time.Time, time.Time) ([]models.CostSnapshot, error) {
	if e := c.err.Load(); e != nil && *e != nil {
		return nil, *e
	}
	return nil, nil
}

type setupStack struct {
	*stack
	mgr     *live.Manager
	set     *settings.Service
	costErr *atomic.Pointer[error]
	mailErr *atomic.Pointer[error]
}

func newSetupStack(t *testing.T, base *config.Config) *setupStack {
	t.Helper()
	f, _ := os.CreateTemp("", "costblame-setup-*.db")
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })
	store, err := sqlite.New(f.Name())
	must(t, err)
	must(t, store.Migrate(context.Background()))
	box, _ := settings.LoadBox("")
	set := settings.NewService(store, box)
	svc := auth.NewService(store, auth.Config{BootstrapToken: setupToken})
	_, err = svc.InitBootstrap(context.Background())
	must(t, err)

	if base == nil {
		base = &config.Config{Notify: config.NotifyConfig{Rules: config.AlertRules{Unexplained: true, MinExtraUSD: 25, SpikeOver: true, CheckFailed: true}}}
	}
	base.Cost.PollInterval = time.Hour
	mgr, err := live.New(base, store, set)
	must(t, err)
	costErr := &atomic.Pointer[error]{}
	mgr.SetCostSourceFactory(func(context.Context, config.CostConfig) (collect.CostSource, error) {
		return okCost{err: costErr}, nil
	})
	mgr.SetVerifyInterval(50 * time.Millisecond)
	// A fresh install with no AWS access: the first collection fails.
	e := errors.New("get credentials: failed to refresh cached credentials, no EC2 IMDS role found")
	costErr.Store(&e)
	mgr.SetTokenTester(func(_ context.Context, _, _, token string) error {
		if token == "revoked" {
			return errors.New("401")
		}
		return nil
	})
	mgr.SetSlackTester(func(context.Context, config.SlackConfig) error { return nil })
	mailErr := &atomic.Pointer[error]{}
	mgr.SetEmailTester(func(context.Context, config.EmailConfig) error {
		if e := mailErr.Load(); e != nil {
			return *e
		}
		return nil
	})
	mgr.SetSlackReviewer(handlers.SlackReviewer(store, svc))
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	must(t, mgr.Start(ctx))

	ui := web.New(store, web.SystemStatus{}, web.WithAuth(svc, false), web.WithSetup(mgr, set), web.WithDemo(demo.New()))
	s := api.New("", apiToken, store, nil, ui, api.WithAuth(svc, false), api.WithWebhooks(mgr.Webhooks()))
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	return &setupStack{stack: &stack{t: t, srv: srv, store: store, svc: svc}, mgr: mgr, set: set, costErr: costErr, mailErr: mailErr}
}

func (s *setupStack) fail(msg string) {
	e := errors.New(msg)
	s.costErr.Store(&e)
}

func (s *setupStack) saveAWS(admin *http.Client) (*http.Response, string) {
	return s.do(admin, "POST", "/admin/setup/cost", url.Values{"mode": {"server"}, "region": {"eu-west-1"}}, nil)
}

// post sends a raw, unauthenticated-by-cookie webhook request.
func (s *setupStack) webhook(source, event, secret string, body []byte) int {
	req, _ := http.NewRequest("POST", s.srv.URL+"/webhooks/"+source, bytes.NewReader(body))
	if secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(body)
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	}
	req.Header.Set("X-GitHub-Event", event)
	resp, err := http.DefaultClient.Do(req)
	must(s.t, err)
	resp.Body.Close()
	return resp.StatusCode
}

var secretRE = regexp.MustCompile(`id="sec-github" value="([0-9a-f]+)"`)

func (s *setupStack) githubSecret(admin *http.Client) string {
	_, body := s.do(admin, "GET", "/setup/deploys/github", nil, nil)
	m := secretRE.FindStringSubmatch(body)
	if m == nil {
		s.t.Fatalf("no webhook secret on the page:\n%s", body)
	}
	return m[1]
}

func TestSetup_FreshAdminLandsOnStepOne(t *testing.T) {
	s := newSetupStack(t, nil)
	c := s.client()
	resp, _ := s.do(c, "POST", "/setup-admin", url.Values{"setup_token": {setupToken}, "username": {"admin"},
		"password": {adminPass}, "confirm": {adminPass}}, nil)
	if loc := resp.Header.Get("Location"); resp.StatusCode != 303 || loc != "/setup" {
		t.Fatalf("after creating the admin: %d -> %q, want 303 -> /setup", resp.StatusCode, loc)
	}
	resp, _ = s.do(c, "GET", "/setup", nil, nil)
	if loc := resp.Header.Get("Location"); loc != "/setup/cost" {
		t.Errorf("/setup -> %q, want /setup/cost", loc)
	}
	resp, body := s.do(c, "GET", "/setup/cost", nil, nil)
	wantStatus(t, "step 1", resp, 200)
	for _, want := range []string{"Connect your cloud bill", "Save &amp; test connection", `action="/admin/setup/cost"`} {
		if !strings.Contains(body, want) {
			t.Errorf("step 1 is missing %q", want)
		}
	}
	if strings.Contains(body, `href="/setup/deploys">Next`) {
		t.Error("the Next link is offered before the connection works")
	}
}

func TestSetup_TheWholeJourney(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()

	// Home shows where we are instead of redirecting.
	resp, body := s.do(admin, "GET", "/", nil, nil)
	wantStatus(t, "dashboard", resp, 200)
	if !strings.Contains(body, "0 of 2 done") || !strings.Contains(body, "Connect your cloud bill") {
		t.Error("the home guide does not point at step 1")
	}

	// Step 1: a failing connection explains itself and blocks Next.
	s.fail("get credentials: failed to refresh cached credentials, no EC2 IMDS role found")
	resp, _ = s.saveAWS(admin)
	wantStatus(t, "save aws", resp, 303)
	_, body = s.do(admin, "GET", "/setup/cost", nil, nil)
	if !strings.Contains(body, "can&#39;t find AWS credentials") && !strings.Contains(body, "can't find AWS credentials") {
		t.Errorf("the failure is not explained in plain language:\n%s", body)
	}
	if strings.Contains(body, "Next: connect deploys") {
		t.Error("Next is offered while the connection is failing")
	}

	// Fixing it and checking again turns it green.
	s.costErr.Store(nil)
	time.Sleep(100 * time.Millisecond) // the check is rate limited (each one is a billed AWS call)
	s.do(admin, "POST", "/admin/setup/cost/verify", url.Values{}, nil)
	_, body = s.do(admin, "GET", "/setup/cost", nil, nil)
	if !strings.Contains(body, "Connected.") || !strings.Contains(body, "Next: connect deploys") {
		t.Errorf("a working connection is not shown as connected:\n%s", body)
	}
	_, body = s.do(admin, "GET", "/", nil, nil)
	if !strings.Contains(body, "1 of 2 done") || !strings.Contains(body, "Connect where you deploy") {
		t.Error("the banner did not advance to step 2")
	}
	resp, _ = s.do(admin, "GET", "/setup", nil, nil)
	if loc := resp.Header.Get("Location"); loc != "/setup/deploys" {
		t.Errorf("/setup -> %q, want /setup/deploys", loc)
	}

	// Step 2: connecting GitHub shows what to paste, and waits.
	resp, _ = s.do(admin, "POST", "/admin/setup/deploys/github/connect", url.Values{}, nil)
	wantStatus(t, "connect github", resp, 303)
	secret := s.githubSecret(admin)
	_, body = s.do(admin, "GET", "/setup/deploys/github", nil, nil)
	for _, want := range []string{"/webhooks/github", "Waiting for the first event", "Workflow runs"} {
		if !strings.Contains(body, want) {
			t.Errorf("the GitHub card is missing %q", want)
		}
	}
	if !strings.Contains(body, "Create a fine-grained token") || strings.Contains(body, "sources.github") || strings.Contains(body, "service_map rule") {
		t.Error("the GitHub hint is missing or is written for the log instead of for a person")
	}
	if !strings.Contains(body, "only works on your own machine") && !strings.Contains(body, "private address") {
		// httptest listens on 127.0.0.1, so the reachability warning must appear.
		t.Error("no warning that github.com cannot reach a loopback address")
	}

	// A forged delivery changes nothing; a signed one connects the source.
	ping := []byte(`{"zen":"Keep it logically awesome."}`)
	if got := s.webhook("github", "ping", "not-the-secret", ping); got != 401 {
		t.Errorf("forged ping answered %d, want 401", got)
	}
	if got := s.webhook("github", "ping", "", ping); got != 401 {
		t.Errorf("unsigned ping answered %d, want 401", got)
	}
	resp, body = s.do(admin, "GET", "/setup/deploys/github/status", nil, nil)
	if !strings.Contains(body, "Waiting") || resp.Header.Get("HX-Refresh") != "" {
		t.Error("an unverified request made GitHub look connected")
	}
	if got := s.webhook("github", "ping", secret, ping); got != 200 {
		t.Fatalf("signed ping answered %d, want 200", got)
	}
	resp, body = s.do(admin, "GET", "/setup/deploys/github/status", nil, nil)
	if resp.Header.Get("HX-Refresh") != "true" {
		t.Error("the page is not told to reload when the first event arrives, so Next would stay locked")
	}
	if !strings.Contains(body, "Connected.") || strings.Contains(body, "hx-trigger") {
		t.Errorf("the status did not turn green and stop polling:\n%s", body)
	}

	// Done.
	resp, _ = s.do(admin, "GET", "/setup", nil, nil)
	if loc := resp.Header.Get("Location"); loc != "/setup/done" {
		t.Errorf("/setup -> %q, want /setup/done", loc)
	}
	_, body = s.do(admin, "GET", "/setup/done", nil, nil)
	if !strings.Contains(body, "You&#39;re all set") && !strings.Contains(body, "You're all set") {
		t.Error("no completion page")
	}
	_, body = s.do(admin, "GET", "/", nil, nil)
	if strings.Contains(body, "Finish setup") {
		t.Error("the banner is still shown after setup is complete")
	}
}

// Connecting deploys before the cloud bill must not offer "Finish setup": the
// done page would only bounce back to the cost step.
func TestSetup_DeploysFirstPointsBackToCloudBill(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	resp, _ := s.do(admin, "POST", "/admin/setup/deploys/github/connect", url.Values{}, nil)
	wantStatus(t, "connect github", resp, 303)
	ping := []byte(`{"zen":"Keep it logically awesome."}`)
	if got := s.webhook("github", "ping", s.githubSecret(admin), ping); got != 200 {
		t.Fatalf("signed ping answered %d, want 200", got)
	}
	_, body := s.do(admin, "GET", "/setup/deploys", nil, nil)
	if strings.Contains(body, `href="/setup/done">Finish setup`) || !strings.Contains(body, `href="/setup/cost">Next: connect your cloud bill`) {
		t.Errorf("deploys connected without a cloud bill should lead to /setup/cost:\n%s", body)
	}
}

func TestSetup_ValidationRejectsBadInputAndSavesNothing(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	for name, form := range map[string]url.Values{
		"region":   {"mode": {"server"}, "region": {"mars-1"}},
		"no keys":  {"mode": {"keys"}, "region": {"us-east-1"}},
		"bad keys": {"mode": {"keys"}, "region": {"us-east-1"}, "access_key_id": {"x"}, "secret_access_key": {"y"}},
	} {
		resp, body := s.do(admin, "POST", "/admin/setup/cost", form, nil)
		if resp.StatusCode != 400 || !strings.Contains(body, "form-error") {
			t.Errorf("%s: status %d, want 400 with an error message", name, resp.StatusCode)
		}
	}
	if _, found, _ := s.store.GetSettings(context.Background(), config.SecAWS); found {
		t.Error("invalid input was saved")
	}
	resp, _ := s.do(admin, "POST", "/admin/setup/deploys/bitbucket/connect", url.Values{}, nil)
	wantStatus(t, "unknown source", resp, 404)
}

func TestSetup_OnlyAdministratorsCanChangeAnything(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	s.addMember(admin)
	member, _ := s.login("mia", memberPass)

	for _, p := range []string{"/setup/cost", "/setup/deploys", "/setup/extras"} {
		resp, body := s.do(member, "GET", p, nil, nil)
		wantStatus(t, "member GET "+p, resp, 200)
		if strings.Contains(body, `action="/admin/setup/`) {
			t.Errorf("%s shows edit forms to a member", p)
		}
	}
	for _, p := range []string{"/admin/setup/cost", "/admin/setup/cost/verify", "/admin/setup/cost/disconnect",
		"/admin/setup/deploys/github/connect", "/admin/setup/deploys/github/regenerate", "/admin/setup/deploys/github/options",
		"/admin/setup/deploys/github/disconnect", "/admin/setup/slack", "/admin/setup/llm",
		"/admin/setup/email", "/admin/setup/email/disconnect", "/admin/setup/alerts"} {
		resp, _ := s.do(member, "POST", p, url.Values{"region": {"eu-west-1"}}, nil)
		wantStatus(t, "member POST "+p, resp, 403)
	}
	for _, sec := range []string{config.SecAWS, config.SecGitHub, config.SecSlack, config.SecLLM, config.SecEmail, config.SecAlerts} {
		if _, found, _ := s.store.GetSettings(context.Background(), sec); found {
			t.Errorf("a member managed to save %s", sec)
		}
	}
	// Anonymous requests are turned away before reaching a handler.
	resp, _ := s.do(s.client(), "POST", "/admin/setup/cost", url.Values{}, nil)
	wantStatus(t, "anonymous POST", resp, 401)
	resp, _ = s.do(s.client(), "GET", "/setup/cost", nil, nil)
	wantStatus(t, "anonymous GET", resp, 303)
}

// The webhook secret is what makes a deploy event trustworthy: whoever holds it
// can forge deploys, invent suspects and set off alerts. Members can review
// blame but not manage integrations, so they must never be sent it.
func TestSetup_MembersNeverSeeWebhookSecrets(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	resp, _ := s.do(admin, "POST", "/admin/setup/deploys/github/connect", url.Values{}, nil)
	wantStatus(t, "connect github", resp, 303)
	secret := s.githubSecret(admin)
	// The ArgoCD page also embeds its token in a command to copy.
	resp, _ = s.do(admin, "POST", "/admin/setup/deploys/argocd/connect", url.Values{}, nil)
	wantStatus(t, "connect argocd", resp, 303)
	argo, err := s.set.Get(context.Background(), config.SecArgoCD)
	must(t, err)
	if _, body := s.do(admin, "GET", "/setup/deploys/argocd", nil, nil); argo.Values["token"] == "" || strings.Count(body, argo.Values["token"]) < 2 {
		t.Error("the administrator is not shown the ArgoCD token and the command that stores it")
	}

	s.addMember(admin)
	member, _ := s.login("mia", memberPass)
	if _, body := s.do(member, "GET", "/setup/deploys/argocd", nil, nil); strings.Contains(body, argo.Values["token"]) {
		t.Error("a member is sent the ArgoCD token")
	}
	for _, p := range []string{"/setup/deploys", "/setup/deploys/github", "/setup/deploys/github/status"} {
		resp, body := s.do(member, "GET", p, nil, nil)
		wantStatus(t, "member GET "+p, resp, 200)
		if strings.Contains(body, secret) {
			t.Errorf("member GET %s contains the webhook secret", p)
		}
	}
	_, body := s.do(member, "GET", "/setup/deploys/github", nil, nil)
	if !strings.Contains(body, "only administrators can see it") {
		t.Errorf("member page does not say where the secret went:\n%s", body)
	}
}

func TestSetup_ConfigFileWinsAndLocksTheSection(t *testing.T) {
	s := newSetupStack(t, &config.Config{External: map[string]bool{config.SecAWS: true}})
	admin := s.setup()
	resp, _ := s.saveAWS(admin)
	wantStatus(t, "save a locked section", resp, 409)
	_, body := s.do(admin, "GET", "/setup/cost", nil, nil)
	if !strings.Contains(body, "set by your config file or environment") || strings.Contains(body, `action="/admin/setup/cost"`) {
		t.Error("a locked section still offers its form")
	}
	if _, found, _ := s.store.GetSettings(context.Background(), config.SecAWS); found {
		t.Error("a locked section was saved")
	}
}

func TestSetup_SecretsAreNeverShownAgain(t *testing.T) {
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"Cost for AWS Lambda rose after PR 1423."}}]}`)
	}))
	defer llm.Close()

	s := newSetupStack(t, nil)
	admin := s.setup()
	const (
		slackTok  = "xoxb-SECRET-slack-token-0001"
		mailPass  = "SECRET-mail-password-0006"
		slackSign = "feedfacefeedfacefeedfacefeedface"
		llmKey    = "sk-SECRET-llm-key-0002"
		ghTok     = "ghp_SECRETgithubtoken0003"
		awsKey    = "AKIASECRETKEYID00004"
		awsSec    = "SECRETAWSACCESSKEYVALUE0005xx"
	)
	post := func(path string, v url.Values) string {
		resp, body := s.do(admin, "POST", path, v, nil)
		if resp.StatusCode >= 400 {
			t.Fatalf("POST %s: %d\n%s", path, resp.StatusCode, body)
		}
		return body
	}
	post("/admin/setup/cost", url.Values{"mode": {"keys"}, "region": {"us-east-1"},
		"access_key_id": {awsKey}, "secret_access_key": {awsSec}})
	post("/admin/setup/deploys/github/connect", url.Values{})
	post("/admin/setup/deploys/github/options", url.Values{"token": {ghTok}, "deploy_workflows": {"Deploy"}})
	resp, page := s.do(admin, "POST", "/admin/setup/deploys/github/options", url.Values{"token": {"revoked"}}, nil)
	if wantStatus(t, "a token GitHub rejects", resp, 400); !strings.Contains(page, "wasn&#39;t saved") {
		t.Error("the page doesn't say the token was refused")
	}
	post("/admin/setup/slack", url.Values{"bot_token": {slackTok}, "channel": {"#costs"}, "signing_secret": {slackSign}})
	post("/admin/setup/email", url.Values{"host": {"smtp.example.com"}, "port": {"587"}, "username": {"bot@example.com"}, "password": {mailPass}, "to": {"a@example.com"}})
	body := post("/admin/setup/llm", url.Values{"provider": {"ollama"}, "api_key": {llmKey}, "base_url": {llm.URL + "/v1"}, "model": {"m"}})
	if !strings.Contains(body, "Cost for AWS Lambda rose after PR 1423.") {
		t.Errorf("the sample narrative is not shown after saving the AI settings:\n%s", body)
	}

	secrets := []string{slackTok, slackSign, mailPass, llmKey, ghTok, awsKey, awsSec}
	for _, p := range []string{"/setup/cost", "/setup/deploys", "/setup/deploys/github", "/setup/extras", "/setup/done", "/admin/audit", "/admin/users", "/"} {
		_, page := s.do(admin, "GET", p, nil, nil)
		for _, sec := range secrets {
			if strings.Contains(page, sec) {
				t.Errorf("%s shows a saved secret (%s…)", p, sec[:8])
			}
		}
	}
	// ...nor is any of them stored in plain text.
	for _, sec := range []string{config.SecAWS, config.SecGitHub, config.SecSlack, config.SecLLM, config.SecEmail} {
		raw, found, _ := s.store.GetSettings(context.Background(), sec)
		if !found {
			t.Fatalf("%s was not saved", sec)
		}
		for _, secret := range secrets {
			if strings.Contains(raw, secret) {
				t.Errorf("%s is stored in plain text in %s", secret[:8], sec)
			}
		}
	}

	// Leaving a secret box blank keeps what is stored.
	post("/admin/setup/slack", url.Values{"bot_token": {""}, "channel": {"#renamed"}})
	got, _ := s.set.Get(context.Background(), config.SecSlack)
	if got.Values["bot_token"] != slackTok || got.Values["channel"] != "#renamed" {
		t.Errorf("a blank secret box replaced the stored token: %v", got.Values)
	}
}

// A click in Slack, through the real gate: it needs Slack's signature and
// nothing else, names who clicked, and never overturns a decision.
func TestSetup_SlackButtons(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	s.seedEdge()
	id := s.edge
	const signing = "0123456789abcdef0123456789abcdef"
	click := func(key, action, user string) int {
		p := fmt.Sprintf(`{"type":"block_actions","user":{"id":"U0AAAAAA","name":%q},"actions":[{"type":"button","block_id":"blame_actions","action_id":%q,"value":%q}]}`, user, action, id)
		body := url.Values{"payload": {p}}.Encode()
		ts := fmt.Sprint(time.Now().Unix())
		mac := hmac.New(sha256.New, []byte(key))
		mac.Write([]byte("v0:" + ts + ":" + body))
		req, _ := http.NewRequest("POST", s.srv.URL+"/webhooks/slack", strings.NewReader(body))
		req.Header.Set("X-Slack-Request-Timestamp", ts)
		req.Header.Set("X-Slack-Signature", "v0="+hex.EncodeToString(mac.Sum(nil)))
		resp, err := http.DefaultClient.Do(req)
		must(t, err)
		resp.Body.Close()
		return resp.StatusCode
	}
	edge := func() *models.BlameEdge {
		e, err := s.store.BlameEdgeByID(context.Background(), id)
		must(t, err)
		return e
	}

	save := url.Values{"bot_token": {"xoxb-1"}, "channel": {"#costs"}}
	s.do(admin, "POST", "/admin/setup/slack", save, nil)
	if got := click(signing, "confirm_blame", "alice"); got != 404 {
		t.Errorf("without a signing secret the endpoint answered %d, want 404", got)
	}
	save.Set("signing_secret", "short")
	resp, _ := s.do(admin, "POST", "/admin/setup/slack", save, nil)
	wantStatus(t, "bad signing secret", resp, 400)
	save.Set("signing_secret", signing)
	resp, body := s.do(admin, "POST", "/admin/setup/slack", save, nil)
	wantStatus(t, "saving the signing secret", resp, 200)
	if !strings.Contains(body, "/webhooks/slack") {
		t.Error("the page does not show the Request URL")
	}

	if got := click("ffffffffffffffffffffffffffffffff", "confirm_blame", "mallory"); got != 401 || edge().Status != models.BlameStatusPending {
		t.Errorf("a forged click answered %d and left the suspect %s", got, edge().Status)
	}
	if got := click(signing, "confirm_blame", "alice"); got != 200 {
		t.Fatalf("a signed click answered %d", got)
	}
	if e := edge(); e.Status != models.BlameStatusConfirmed || e.ReviewedBy != "alice (Slack)" {
		t.Errorf("after the click: %s by %q", e.Status, e.ReviewedBy)
	}
	click(signing, "dismiss_blame", "bob")
	if e := edge(); e.Status != models.BlameStatusConfirmed || e.ReviewedBy != "alice (Slack)" {
		t.Errorf("a late click overturned the decision: %s by %q", e.Status, e.ReviewedBy)
	}
	if _, log := s.do(admin, "GET", "/admin/audit", nil, nil); !strings.Contains(log, "alice (Slack)") || !strings.Contains(log, "U0AAAAAA") {
		t.Error("the audit log does not name who clicked")
	}
}

func TestSetup_Email(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	form := func(change ...string) url.Values {
		v := url.Values{"host": {"smtp.example.com"}, "port": {"587"}, "username": {"bot@example.com"}, "password": {"hunter22"}, "from": {""}, "to": {"a@example.com; Bob <b@example.com>"}}
		for i := 0; i < len(change); i += 2 {
			v.Set(change[i], change[i+1])
		}
		return v
	}
	for name, bad := range map[string]url.Values{
		"no server":          form("host", ""),
		"server is a URL":    form("host", "https://smtp.example.com"),
		"line break in host": form("host", "smtp.example.com\r\nX: y"),
		"port":               form("port", "99999"),
		"nobody to write to": form("to", " , "),
		"bad recipient":      form("to", "a@example.com, nobody"),
		"header injection":   form("from", "a@example.com\r\nBcc: v@example.com"),
		"no password":        form("password", ""),
	} {
		resp, body := s.do(admin, "POST", "/admin/setup/email", bad, nil)
		if resp.StatusCode != 400 || !strings.Contains(body, "form-error") {
			t.Errorf("%s: status %d, want 400 with an explanation", name, resp.StatusCode)
		}
	}
	if _, found, _ := s.store.GetSettings(context.Background(), config.SecEmail); found {
		t.Fatal("invalid input was saved")
	}

	resp, body := s.do(admin, "POST", "/admin/setup/email", form("host", "smtp.example.com:2525"), nil)
	wantStatus(t, "saving", resp, 200)
	if !strings.Contains(body, "Test email sent to a@example.com, b@example.com") {
		t.Error("the page does not say the test was sent")
	}
	got, _ := s.set.Get(context.Background(), config.SecEmail)
	if got.Values["from"] != "bot@example.com" || got.Values["port"] != "2525" || got.Values["host"] != "smtp.example.com" {
		t.Errorf("saved %v", got.Values)
	}

	// The saved password goes only to the server it was entered for.
	resp, _ = s.do(admin, "POST", "/admin/setup/email", form("password", "", "port", "2525"), nil)
	wantStatus(t, "keeping the password", resp, 200)
	for name, v := range map[string]url.Values{
		"other server":  form("password", "", "host", "smtp.evil.example"),
		"other user":    form("password", "", "username", "eve@example.com"),
		"no encryption": form("password", "", "no_tls", "on"),
	} {
		resp, _ = s.do(admin, "POST", "/admin/setup/email", v, nil)
		wantStatus(t, "reusing the password: "+name, resp, 400)
	}
	if got, _ := s.set.Get(context.Background(), config.SecEmail); got.Values["host"] != "smtp.example.com" || got.Values["password"] != "hunter22" {
		t.Errorf("a refused change was saved: %v", got.Values["host"])
	}

	err := error(&textproto.Error{Code: 535, Msg: "5.7.8 Username and Password not accepted"})
	s.mailErr.Store(&err)
	resp, body = s.do(admin, "POST", "/admin/setup/email", form(), nil)
	if resp.StatusCode != 502 || !strings.Contains(body, "app password") {
		t.Errorf("a rejected password: status %d without a hint about app passwords", resp.StatusCode)
	}
	s.do(admin, "POST", "/admin/setup/email/disconnect", url.Values{}, nil)
	if s.mgr.Status(context.Background()).EmailConfigured {
		t.Error("email is still on after turning it off")
	}
}

// AI is optional: nothing asks for it, and once on, any suspect can be explained.
func TestSetup_AIExplanations(t *testing.T) {
	type call struct{ auth, body string }
	var mu sync.Mutex
	var calls []call
	reply, status := "Lambda rose after the worker change.", 200
	llm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		calls = append(calls, call{r.Header.Get("Authorization"), string(b)})
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": reply}}}})
	}))
	defer llm.Close()
	set := func(r string, code int) { mu.Lock(); reply, status = r, code; mu.Unlock() }
	last := func() (int, call) { mu.Lock(); defer mu.Unlock(); return len(calls), calls[len(calls)-1] }

	s := newSetupStack(t, nil)
	admin := s.setup()
	s.seedEdge()
	e, err := s.store.BlameEdgeByID(context.Background(), s.edge)
	must(t, err)
	spike, suspect, ask := "/anomalies/"+e.CostSnapshotID.String(), "/blame/"+s.edge.String(), "/blame/"+s.edge.String()+"/explain"
	s.addMember(admin)
	member, _ := s.login("mia", memberPass)

	// Off: no button, a quiet offer for whoever can turn it on, and no requests.
	if _, body := s.do(admin, "GET", spike, nil, nil); strings.Contains(body, "Explain with AI") || !strings.Contains(body, "Turn on AI explanations") {
		t.Error("with AI off the spike page should only offer to turn it on")
	}
	if _, body := s.do(member, "GET", spike, nil, nil); strings.Contains(body, "Turn on AI") {
		t.Error("a member is offered something they can't do")
	}
	if _, body := s.do(admin, "POST", ask, url.Values{}, nil); strings.Contains(body, "Written by AI") {
		t.Error("an explanation was written with AI off")
	}

	save := func(v url.Values, want int) string {
		t.Helper()
		resp, body := s.do(admin, "POST", "/admin/setup/llm", v, nil)
		wantStatus(t, "saving AI settings", resp, want)
		return body
	}
	on := url.Values{"provider": {"openai"}, "api_key": {"sk-first"}, "base_url": {llm.URL + "/v1"}, "model": {"m"}}
	save(on, 200)
	for _, p := range []string{spike, suspect} {
		if _, body := s.do(member, "GET", p, nil, nil); !strings.Contains(body, "Explain with AI") {
			t.Errorf("%s has no button with AI on", p)
		}
	}
	if resp, body := s.do(member, "POST", ask, url.Values{}, nil); resp.StatusCode != 200 || !strings.Contains(body, reply) || !strings.Contains(body, "Written by AI (OpenAI)") {
		t.Errorf("explaining: %d\n%s", resp.StatusCode, body)
	}
	if _, body := s.do(member, "GET", spike, nil, nil); !strings.Contains(body, reply) || !strings.Contains(body, "Write it again") {
		t.Error("the explanation is not on the spike page afterwards")
	}

	// A bad reply or a failing provider keeps what was there.
	for _, bad := range []struct {
		text string
		code int
	}{{"Go to https://evil.example now.", 200}, {"no", 401}} {
		set(bad.text, bad.code)
		if _, body := s.do(member, "POST", ask, url.Values{}, nil); strings.Contains(body, "evil") || !strings.Contains(body, "Lambda rose after") || !strings.Contains(body, "couldn&#39;t write this one") {
			t.Errorf("after %+v:\n%s", bad, body)
		}
	}
	if _, body := s.do(admin, "GET", "/setup/extras?open=ai", nil, nil); !strings.Contains(body, "Not working") || !strings.Contains(body, "rejected the API key") {
		t.Error("the setup page doesn't say that the AI stopped working")
	}
	set("Lambda rose.", 200)

	// A spike without a suspect is explained from what rose, once that is known.
	alone := *e.CostSnapshot
	alone.ID, alone.Service = uuid.New(), "Amazon EC2"
	must(t, s.store.SaveCostSnapshots(context.Background(), []models.CostSnapshot{alone}))
	page := "/anomalies/" + alone.ID.String()
	if _, body := s.do(member, "GET", page, nil, nil); strings.Contains(body, "Explain with AI") {
		t.Error("offers to explain a spike nothing is known about")
	}
	if resp, _ := s.do(member, "POST", page+"/explain", url.Values{}, nil); resp.StatusCode != http.StatusConflict {
		t.Errorf("explaining it anyway: %d", resp.StatusCode)
	}
	must(t, s.store.SaveCostDetails(context.Background(), alone, []models.CostPart{{Usage: "NatGateway-Bytes", USD: 90}}, time.Now()))
	if _, body := s.do(member, "GET", page, nil, nil); !strings.Contains(body, page+"/explain") {
		t.Error("no button on a spike without suspects")
	}
	if _, body := s.do(member, "POST", page+"/explain", url.Values{}, nil); !strings.Contains(body, "Lambda rose.") || !strings.Contains(body, "Written by AI") {
		t.Errorf("explaining a spike:\n%s", body)
	}
	if _, body := s.do(member, "GET", page, nil, nil); !strings.Contains(body, "Lambda rose.") {
		t.Error("the spike's explanation was not kept")
	}
	resp, err := http.Post(s.srv.URL+page+"/explain", "application/x-www-form-urlencoded", nil)
	must(t, err)
	resp.Body.Close()
	if resp.StatusCode == 200 && !strings.Contains(resp.Request.URL.Path, "login") {
		t.Error("someone signed out could use the AI")
	}

	// The saved key only goes where it was entered for.
	on.Set("api_key", "")
	save(on, 200)
	if _, c := last(); c.auth != "Bearer sk-first" {
		t.Errorf("a blank key box lost the saved key: %q", c.auth)
	}
	before, _ := last()
	other := url.Values{"provider": {"openai"}, "api_key": {""}, "base_url": {llm.URL + "/other"}, "model": {"m"}}
	if body := save(other, 400); !strings.Contains(body, "Enter the API key again") {
		t.Error("no explanation for refusing the saved key")
	}
	if n, _ := last(); n != before {
		t.Error("something was sent to the new address")
	}
	other.Set("provider", "ollama")
	save(other, 200)
	if _, c := last(); c.auth != "" {
		t.Errorf("Ollama was sent the other provider's key: %q", c.auth)
	}
	if v, _ := s.set.Get(context.Background(), config.SecLLM); v.Values["api_key"] != "" {
		t.Error("the old key is still stored")
	}

	// Ruling the suspect out takes its explanation off the page.
	if _, body := s.do(member, "POST", suspect+"/dismiss", url.Values{"view": {"card"}}, nil); !strings.Contains(body, `hx-swap-oob="true"`) || strings.Contains(body, "Written by AI") {
		t.Errorf("after ruling it out:\n%s", body)
	}
}

// Alerts must be findable from the start, not only once everything is connected.
func TestSetup_AlertsAreLinkedBeforeAnythingIsConnected(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	for _, p := range []string{"/", "/setup/cost", "/setup/deploys", "/setup/deploys/github", "/setup/extras"} {
		_, body := s.do(admin, "GET", p, nil, nil)
		want := 2 // the side menu and the setup steps
		if p == "/" {
			want = 1
		}
		if n := strings.Count(body, `href="/setup/extras"`); n < want {
			t.Errorf("%s links to the alerts page %d times, want at least %d", p, n, want)
		}
	}
	if _, body := s.do(admin, "GET", "/demo", nil, nil); strings.Contains(body, `href="/setup/extras"`) {
		t.Error("the demo links to the real alerts page")
	}
}

func TestSetup_AlertRules(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	ctx := context.Background()
	if r := s.mgr.Status(ctx).AlertRules; !r.Unexplained || !r.Over || !r.CheckFailed || r.MinExtraUSD != 25 {
		t.Errorf("defaults = %+v", r)
	}
	for _, v := range []url.Values{
		{"min_extra_usd": {"lots"}}, {"min_extra_usd": {"-1"}}, {"min_extra_usd": {"NaN"}},
		{"min_extra_usd": {"25"}, "public_url": {"javascript:alert(1)"}}, {"min_extra_usd": {"25"}, "public_url": {"https://user:pw@example.com"}},
	} {
		resp, _ := s.do(admin, "POST", "/admin/setup/alerts", v, nil)
		wantStatus(t, fmt.Sprint(v), resp, 400)
	}
	resp, _ := s.do(admin, "POST", "/admin/setup/alerts", url.Values{"unexplained": {"on"}, "weekly": {"on"}, "min_extra_usd": {"$100"}, "public_url": {"https://cb.example.com/"}}, nil)
	wantStatus(t, "saving rules", resp, 303)
	st := s.mgr.Status(ctx)
	if r := st.AlertRules; !r.Unexplained || !r.Weekly || r.Over || r.CheckFailed || r.MinExtraUSD != 100 || st.PublicURL != "https://cb.example.com" {
		t.Errorf("rules = %+v, address %q", r, st.PublicURL)
	}
	// The address comes from an administrator, never from a request.
	if _, body := s.do(admin, "GET", "/setup/extras", nil, map[string]string{"Host": "evil.example"}); strings.Contains(body, `name="public_url" value="http://evil`) {
		t.Error("the page took the address from the request although one is saved")
	}
}

func TestSetup_DisconnectStopsTheWebhook(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	s.do(admin, "POST", "/admin/setup/deploys/github/connect", url.Values{}, nil)
	secret := s.githubSecret(admin)
	ping := []byte(`{}`)
	if got := s.webhook("github", "ping", secret, ping); got != 200 {
		t.Fatalf("ping answered %d", got)
	}
	s.do(admin, "POST", "/admin/setup/deploys/github/disconnect", url.Values{}, nil)
	if got := s.webhook("github", "ping", secret, ping); got != 404 {
		t.Errorf("a disconnected source answered %d, want 404", got)
	}
	// Regenerating invalidates the old secret.
	s.do(admin, "POST", "/admin/setup/deploys/github/connect", url.Values{}, nil)
	fresh := s.githubSecret(admin)
	s.do(admin, "POST", "/admin/setup/deploys/github/regenerate", url.Values{}, nil)
	if got := s.webhook("github", "ping", fresh, ping); got != 401 {
		t.Errorf("the replaced secret answered %d, want 401", got)
	}
}

func TestSetup_ChangesAreAudited(t *testing.T) {
	s := newSetupStack(t, nil)
	admin := s.setup()
	s.saveAWS(admin)
	s.do(admin, "POST", "/admin/setup/deploys/github/connect", url.Values{}, nil)
	s.do(admin, "POST", "/admin/setup/deploys/github/disconnect", url.Values{}, nil)
	_, body := s.do(admin, "GET", "/admin/audit", nil, nil)
	for _, want := range []string{auth.ActionSetupSaved, auth.ActionSetupDisconnected, ">aws<", ">github<"} {
		if !strings.Contains(body, want) {
			t.Errorf("the audit log is missing %q", want)
		}
	}
}

func TestSetup_WebhookRouteIsNotAReadableURL(t *testing.T) {
	s := newSetupStack(t, nil)
	s.setup()
	resp, _ := s.do(s.client(), "GET", "/webhooks/github", nil, nil)
	wantStatus(t, "GET /webhooks/github", resp, 303) // not public: only POST is
	if got := s.webhook("gitlab", "ping", "", []byte(`{}`)); got != 404 {
		t.Errorf("an unconnected source answered %d, want 404", got)
	}
}
