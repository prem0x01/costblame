package api_test

import (
	"context"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/api"
	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/store/sqlite"
	"github.com/prem0x01/costblame/internal/web"
	"github.com/prem0x01/costblame/pkg/models"
)

const (
	setupToken = "setup-token-for-tests"
	apiToken   = "api-token-for-tests"
	adminPass  = "correct horse battery"
	memberPass = "another long passphrase"
)

type stack struct {
	t     *testing.T
	srv   *httptest.Server
	store *sqlite.Store
	svc   *auth.Service
	edge  uuid.UUID
}

// newStack runs the real server: real router, guard, web UI and SQLite store.
func newStack(t *testing.T, secure bool) *stack {
	t.Helper()
	f, err := os.CreateTemp("", "costblame-flow-*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })
	store, err := sqlite.New(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	must(t, store.Migrate(context.Background()))
	svc := auth.NewService(store, auth.Config{BootstrapToken: setupToken})
	if _, err := svc.InitBootstrap(context.Background()); err != nil {
		t.Fatal(err)
	}
	ui := web.New(store, web.SystemStatus{}, web.WithAuth(svc, secure))
	s := api.New("", apiToken, store, nil, ui, api.WithAuth(svc, secure))
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	st := &stack{t: t, srv: srv, store: store, svc: svc}
	st.seedEdge()
	return st
}

func (s *stack) seedEdge() {
	ctx := context.Background()
	now := time.Now().UTC()
	snap := models.CostSnapshot{ID: uuid.New(), CollectedAt: now, PeriodStart: now.Add(-time.Hour), PeriodEnd: now,
		Source: "aws", Service: "AWSLambda", IsAnomaly: true, Granularity: models.GranularityHourly}
	dep := models.DeployEvent{ID: uuid.New(), OccurredAt: now.Add(-2 * time.Hour), Source: models.DeploySourceGitHubActions,
		Repository: "o/r", PRAuthor: "bob", Status: models.DeployStatusSuccess}
	must(s.t, s.store.SaveCostSnapshots(ctx, []models.CostSnapshot{snap}))
	must(s.t, s.store.UpsertDeployEvent(ctx, dep))
	s.edge = uuid.New()
	must(s.t, s.store.SaveBlameEdges(ctx, []models.BlameEdge{{ID: s.edge, CostSnapshotID: snap.ID, DeployEventID: dep.ID,
		ConfidenceScore: 0.8, Status: models.BlameStatusPending, CreatedAt: now}}))
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// client is a browser stand-in: it keeps cookies and never follows redirects.
func (s *stack) client() *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

func (s *stack) do(c *http.Client, method, path string, form url.Values, hdr map[string]string) (*http.Response, string) {
	s.t.Helper()
	var body io.Reader
	if form != nil {
		body = strings.NewReader(form.Encode())
	}
	req, _ := http.NewRequest(method, s.srv.URL+path, body)
	if form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	must(s.t, err)
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func (s *stack) setup() *http.Client {
	s.t.Helper()
	c := s.client()
	resp, _ := s.do(c, "POST", "/setup-admin", url.Values{"setup_token": {setupToken}, "username": {"admin"},
		"password": {adminPass}, "confirm": {adminPass}}, nil)
	if resp.StatusCode != 303 {
		s.t.Fatalf("first-run setup: status %d", resp.StatusCode)
	}
	return c
}

func (s *stack) login(user, pass string) (*http.Client, *http.Response) {
	c := s.client()
	resp, _ := s.do(c, "POST", "/login", url.Values{"username": {user}, "password": {pass}}, nil)
	return c, resp
}

func (s *stack) addMember(admin *http.Client) {
	s.t.Helper()
	resp, body := s.do(admin, "POST", "/admin/users", url.Values{"username": {"mia"}, "role": {"member"},
		"password": {memberPass}, "confirm": {memberPass}}, nil)
	if resp.StatusCode != 303 {
		s.t.Fatalf("create member: %d %s", resp.StatusCode, body)
	}
}

func wantStatus(t *testing.T, what string, resp *http.Response, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Errorf("%s: status %d, want %d", what, resp.StatusCode, want)
	}
}

var privatePages = []string{"/", "/blame", "/anomalies", "/setup", "/account", "/admin/users", "/admin/audit"}

func TestFlow_BeforeSetupEverythingRedirectsToSetup(t *testing.T) {
	s := newStack(t, false)
	c := s.client()
	for _, p := range privatePages {
		resp, body := s.do(c, "GET", p, nil, nil)
		wantStatus(t, p, resp, 303)
		if loc := resp.Header.Get("Location"); loc != "/setup-admin" {
			t.Errorf("%s: redirected to %q, want /setup-admin", p, loc)
		}
		if strings.Contains(body, "costblame") && resp.StatusCode == 200 {
			t.Errorf("%s leaked a page", p)
		}
	}
	resp, _ := s.do(c, "GET", "/setup-admin", nil, nil)
	wantStatus(t, "GET /setup-admin", resp, 200)
}

func TestFlow_SetupCreatesOneAdminAndCloses(t *testing.T) {
	s := newStack(t, false)
	c := s.client()
	resp, _ := s.do(c, "POST", "/setup-admin", url.Values{"setup_token": {"wrong"}, "username": {"admin"},
		"password": {adminPass}, "confirm": {adminPass}}, nil)
	wantStatus(t, "wrong setup token", resp, 403)
	resp, _ = s.do(c, "POST", "/setup-admin", url.Values{"setup_token": {setupToken}, "username": {"admin"},
		"password": {"short"}, "confirm": {"short"}}, nil)
	wantStatus(t, "weak password", resp, 400)

	admin := s.setup()
	resp, _ = s.do(admin, "GET", "/admin/users", nil, nil)
	wantStatus(t, "setup signs the admin in", resp, 200)

	resp, _ = s.do(s.client(), "GET", "/setup-admin", nil, nil)
	wantStatus(t, "GET /setup-admin after setup", resp, 404)
	resp, _ = s.do(s.client(), "POST", "/setup-admin", url.Values{"setup_token": {setupToken}, "username": {"evil"},
		"password": {adminPass}, "confirm": {adminPass}}, nil)
	wantStatus(t, "POST /setup-admin after setup", resp, 404)
	if n, _ := s.store.CountUsers(context.Background()); n != 1 {
		t.Errorf("users = %d, want 1", n)
	}
}

func TestFlow_AnonymousIsGatedEverywhere(t *testing.T) {
	s := newStack(t, false)
	s.setup()
	c := s.client()
	for _, p := range privatePages {
		resp, _ := s.do(c, "GET", p, nil, nil)
		wantStatus(t, p, resp, 303)
		if loc := resp.Header.Get("Location"); !strings.HasPrefix(loc, "/login") {
			t.Errorf("%s: redirected to %q", p, loc)
		}
	}
	resp, _ := s.do(c, "GET", "/blame?status=pending", nil, nil)
	if loc := resp.Header.Get("Location"); loc != "/login?next=%2Fblame%3Fstatus%3Dpending" {
		t.Errorf("next is not preserved: %q", loc)
	}
	resp, body := s.do(c, "GET", "/api/blame", nil, nil)
	wantStatus(t, "/api/blame", resp, 401)
	if !strings.Contains(body, "unauthorized") {
		t.Errorf("api body: %q", body)
	}
	resp, _ = s.do(c, "GET", "/", nil, map[string]string{"HX-Request": "true"})
	wantStatus(t, "htmx poll", resp, 401)
	if resp.Header.Get("HX-Redirect") != "/login" {
		t.Errorf("HX-Redirect = %q", resp.Header.Get("HX-Redirect"))
	}
	resp, _ = s.do(c, "POST", "/blame/"+s.edge.String()+"/confirm", url.Values{}, nil)
	wantStatus(t, "anonymous confirm", resp, 401)
	// public routes stay public
	for _, p := range []string{"/healthz", "/login", "/static/style.css"} {
		resp, _ = s.do(c, "GET", p, nil, nil)
		wantStatus(t, p, resp, 200)
	}
}

func TestFlow_LoginRules(t *testing.T) {
	s := newStack(t, false)
	s.setup()

	_, resp := s.login("admin", adminPass)
	wantStatus(t, "good login", resp, 303)

	// A cross-site form post must not be able to sign a victim in.
	c := s.client()
	resp, _ = s.do(c, "POST", "/login", url.Values{"username": {"admin"}, "password": {adminPass}},
		map[string]string{"Origin": "http://evil.example"})
	wantStatus(t, "login CSRF", resp, 403)
	if len(resp.Cookies()) != 0 {
		t.Error("a blocked login set a cookie")
	}

	// next may not leave the site.
	for _, next := range []string{"//evil.example", "https://evil.example", `/\evil.example`} {
		c := s.client()
		resp, _ := s.do(c, "POST", "/login", url.Values{"username": {"admin"}, "password": {adminPass}, "next": {next}}, nil)
		if loc := resp.Header.Get("Location"); loc != "/" {
			t.Errorf("next=%q redirected to %q", next, loc)
		}
	}

	// Unknown user and wrong password are indistinguishable.
	_, r1 := s.login("admin", "wrong password here")
	_, r2 := s.login("ghost", "wrong password here")
	wantStatus(t, "wrong password", r1, 401)
	wantStatus(t, "unknown user", r2, 401)

	// Repeated failures lock the account out, even for the right password.
	for i := 0; i < 6; i++ {
		s.login("admin", "wrong password here")
	}
	_, resp = s.login("admin", adminPass)
	wantStatus(t, "throttled", resp, 429)
}

func TestFlow_RolesAndAdminGate(t *testing.T) {
	s := newStack(t, false)
	admin := s.setup()
	s.addMember(admin)
	member, resp := s.login("mia", memberPass)
	wantStatus(t, "member login", resp, 303)

	for _, p := range []string{"/admin/users", "/admin/audit"} {
		resp, _ := s.do(member, "GET", p, nil, nil)
		wantStatus(t, "member GET "+p, resp, 403)
	}
	resp, _ = s.do(member, "POST", "/admin/users", url.Values{"username": {"sneaky"}, "role": {"admin"},
		"password": {memberPass}, "confirm": {memberPass}}, nil)
	wantStatus(t, "member creating a user", resp, 403)
	if _, err := s.store.UserByUsername(context.Background(), "sneaky"); err == nil {
		t.Error("a member created a user")
	}
	// A member can use the product and manage their own account.
	for _, p := range []string{"/blame", "/anomalies", "/account"} {
		resp, _ := s.do(member, "GET", p, nil, nil)
		wantStatus(t, "member GET "+p, resp, 200)
	}
	// The sidebar shows admin links only to admins.
	_, body := s.do(member, "GET", "/blame", nil, nil)
	if strings.Contains(body, "/admin/users") {
		t.Error("member sees the admin links")
	}
	_, body = s.do(admin, "GET", "/blame", nil, nil)
	if !strings.Contains(body, "/admin/users") || !strings.Contains(body, "Sign out") {
		t.Error("admin does not see the admin links / sign out")
	}
}

func TestFlow_ReviewRecordsWhoAndAudits(t *testing.T) {
	s := newStack(t, false)
	admin := s.setup()
	s.addMember(admin)
	member, _ := s.login("mia", memberPass)

	resp, _ := s.do(member, "POST", "/blame/"+s.edge.String()+"/confirm", url.Values{}, nil)
	if resp.StatusCode >= 400 {
		t.Fatalf("confirm: status %d", resp.StatusCode)
	}
	e, err := s.store.BlameEdgeByID(context.Background(), s.edge)
	must(t, err)
	if e.Status != models.BlameStatusConfirmed || e.ReviewedBy != "mia" || e.ReviewedAt == nil {
		t.Errorf("edge = %s by %q at %v", e.Status, e.ReviewedBy, e.ReviewedAt)
	}
	_, body := s.do(admin, "GET", "/admin/audit", nil, nil)
	if !strings.Contains(body, auth.ActionBlameConfirm) || !strings.Contains(body, "mia") {
		t.Error("the audit page does not show who confirmed")
	}
	if strings.Contains(body, memberPass) || strings.Contains(body, adminPass) {
		t.Error("a password reached the audit page")
	}
}

func TestFlow_APITokenIsForAPIOnly(t *testing.T) {
	s := newStack(t, false)
	s.setup()
	c := s.client()
	bearer := map[string]string{"Authorization": "Bearer " + apiToken}

	resp, _ := s.do(c, "GET", "/api/blame", nil, bearer)
	wantStatus(t, "token on /api", resp, 200)
	for _, p := range []string{"/", "/blame", "/admin/users", "/admin/audit"} {
		resp, _ := s.do(c, "GET", p, nil, bearer)
		wantStatus(t, "token on "+p, resp, 303) // sent to /login, not served
	}
	resp, _ = s.do(c, "GET", "/", nil, map[string]string{"Authorization": "Basic YWRtaW46" + "YXBpLXRva2VuLWZvci10ZXN0cw=="})
	wantStatus(t, "token as Basic password on the UI", resp, 303)

	resp, _ = s.do(c, "POST", "/api/blame/"+s.edge.String()+"/confirm", nil, bearer)
	if resp.StatusCode >= 400 {
		t.Fatalf("api confirm: %d", resp.StatusCode)
	}
	e, _ := s.store.BlameEdgeByID(context.Background(), s.edge)
	if e.ReviewedBy != auth.APITokenActor {
		t.Errorf("reviewed_by = %q, want %q", e.ReviewedBy, auth.APITokenActor)
	}
}

func TestFlow_SessionsEndWhenTheyShould(t *testing.T) {
	s := newStack(t, false)
	admin := s.setup()
	s.addMember(admin)
	alive := func(c *http.Client) bool {
		resp, _ := s.do(c, "GET", "/account", nil, nil)
		return resp.StatusCode == 200
	}

	// logout
	m1, _ := s.login("mia", memberPass)
	old := m1.Jar.Cookies(mustURL(s.srv.URL))
	resp, _ := s.do(m1, "POST", "/logout", url.Values{}, nil)
	wantStatus(t, "logout", resp, 303)
	replay := s.client()
	replay.Jar.SetCookies(mustURL(s.srv.URL), old)
	if alive(m1) || alive(replay) {
		t.Error("a session still works after logout (even replaying the old cookie)")
	}

	// password change signs out the other sessions, keeps this one
	a, _ := s.login("mia", memberPass)
	b, _ := s.login("mia", memberPass)
	resp, _ = s.do(a, "POST", "/account/password", url.Values{"current_password": {memberPass},
		"new_password": {"a brand new passphrase"}, "confirm": {"a brand new passphrase"}}, nil)
	wantStatus(t, "change password", resp, 303)
	if !alive(a) || alive(b) {
		t.Error("password change must keep the current session and end the others")
	}
	resp, _ = s.do(a, "POST", "/account/password", url.Values{"current_password": {"wrong wrong wrong"},
		"new_password": {"yet another passphrase"}, "confirm": {"yet another passphrase"}}, nil)
	wantStatus(t, "wrong current password", resp, 400)

	// disabling a user ends their sessions at once
	mia, _ := s.login("mia", "a brand new passphrase")
	u, err := s.store.UserByUsername(context.Background(), "mia")
	must(t, err)
	resp, _ = s.do(admin, "POST", "/admin/users/"+u.ID+"/status", url.Values{"disabled": {"1"}}, nil)
	wantStatus(t, "disable", resp, 303)
	if alive(mia) {
		t.Error("a disabled user's session still works")
	}
	_, resp = s.login("mia", "a brand new passphrase")
	wantStatus(t, "disabled user login", resp, 401)
}

func TestFlow_CannotRevokeSomeoneElsesSession(t *testing.T) {
	s := newStack(t, false)
	admin := s.setup()
	s.addMember(admin)
	member, _ := s.login("mia", memberPass)

	adminUser, err := s.store.UserByUsername(context.Background(), "admin")
	must(t, err)
	sessions, err := s.store.ListUserSessions(context.Background(), adminUser.ID)
	must(t, err)
	if len(sessions) != 1 {
		t.Fatalf("admin sessions = %d", len(sessions))
	}
	s.do(member, "POST", "/account/sessions/"+sessions[0].ID+"/revoke", url.Values{}, nil)
	resp, _ := s.do(admin, "GET", "/account", nil, nil)
	wantStatus(t, "admin session after a member tried to revoke it", resp, 200)
}

func TestFlow_LastAdminCannotBeRemoved(t *testing.T) {
	s := newStack(t, false)
	admin := s.setup()
	u, _ := s.store.UserByUsername(context.Background(), "admin")
	for _, tc := range []struct{ path, key, val string }{
		{"/admin/users/" + u.ID + "/status", "disabled", "1"},
		{"/admin/users/" + u.ID + "/role", "role", "member"},
	} {
		resp, _ := s.do(admin, "POST", tc.path, url.Values{tc.key: {tc.val}}, nil)
		if resp.StatusCode < 400 {
			t.Errorf("%s was allowed on the last admin (status %d)", tc.path, resp.StatusCode)
		}
	}
	resp, _ := s.do(admin, "GET", "/admin/users", nil, nil)
	wantStatus(t, "admin still signed in", resp, 200)
}

func TestFlow_CookieAttributes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secure bool
		hdr    map[string]string
		want   bool
	}{
		{"plain http", false, nil, false},
		{"forced secure", true, nil, true},
		{"forwarded proto is not trusted", false, map[string]string{"X-Forwarded-Proto": "https"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newStack(t, tc.secure)
			s.setup()
			resp, _ := s.do(s.client(), "POST", "/login", url.Values{"username": {"admin"}, "password": {adminPass}}, tc.hdr)
			var c *http.Cookie
			for _, k := range resp.Cookies() {
				if k.Name == auth.SessionCookieName {
					c = k
				}
			}
			if c == nil {
				t.Fatal("no session cookie")
			}
			if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || c.Secure != tc.want {
				t.Errorf("cookie = httponly %v samesite %v path %q secure %v (want secure %v)", c.HttpOnly, c.SameSite, c.Path, c.Secure, tc.want)
			}
		})
	}
}

func TestFlow_PagesRenderWithoutTemplateErrors(t *testing.T) {
	s := newStack(t, false)
	admin := s.setup()
	s.addMember(admin)
	for _, p := range []string{"/account", "/admin/users", "/admin/audit", "/admin/audit?page=9", "/account?ok=password", "/account?ok=<script>"} {
		resp, body := s.do(admin, "GET", p, nil, nil)
		wantStatus(t, p, resp, 200)
		if !strings.Contains(body, "</html>") {
			t.Errorf("%s: truncated page (a template error?)", p)
		}
		if strings.Contains(body, "<script>") {
			t.Errorf("%s: reflected a query value", p)
		}
		if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("%s: content type %q", p, ct)
		}
		if resp.Header.Get("Cache-Control") != "no-store" {
			t.Errorf("%s: cache-control %q", p, resp.Header.Get("Cache-Control"))
		}
	}
}

func mustURL(s string) *url.URL { u, _ := url.Parse(s); return u }
