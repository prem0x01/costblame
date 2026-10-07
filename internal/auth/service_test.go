package auth_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/internal/store/sqlite"
)

const goodPassword = "correct horse battery staple"

type env struct {
	t     *testing.T
	svc   *auth.Service
	store *sqlite.Store
	now   time.Time
	admin *auth.User
}

func newEnv(t *testing.T) *env {
	t.Helper()
	f, err := os.CreateTemp("", "costblame-auth-*.db")
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	t.Cleanup(func() { os.Remove(f.Name()) })
	st, err := sqlite.New(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := &env{t: t, store: st, now: time.Date(2026, 10, 7, 9, 0, 0, 0, time.UTC)}
	e.svc = auth.NewService(st, auth.Config{BootstrapToken: "setup-token", Now: func() time.Time { return e.now }})
	return e
}

// withAdmin completes first-run setup and returns the admin's identity.
func (e *env) withAdmin() *auth.Identity {
	e.t.Helper()
	u, err := e.svc.Bootstrap(context.Background(), "setup-token", "root", "Root", goodPassword, "10.0.0.1")
	if err != nil {
		e.t.Fatal(err)
	}
	e.admin = u
	return &auth.Identity{User: u}
}

func (e *env) login(user, pw string) (string, error) {
	e.t.Helper()
	tok, _, err := e.svc.Login(context.Background(), user, pw, "10.0.0.2", "test-agent")
	return tok, err
}

func (e *env) mustLogin(user, pw string) *auth.Identity {
	e.t.Helper()
	tok, err := e.login(user, pw)
	if err != nil {
		e.t.Fatalf("login %s: %v", user, err)
	}
	id, err := e.svc.Authenticate(context.Background(), tok)
	if err != nil {
		e.t.Fatalf("authenticate: %v", err)
	}
	return id
}

// ---- first-run setup ----

func TestBootstrap_RequiresTheTokenAndIsSingleUse(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()

	if needs, _ := e.svc.NeedsSetup(ctx); !needs {
		t.Fatal("a fresh database needs setup")
	}
	if _, err := e.svc.Bootstrap(ctx, "wrong", "root", "", goodPassword, "1.1.1.1"); !errors.Is(err, auth.ErrBadBootstrapToken) {
		t.Errorf("wrong token: %v", err)
	}
	if n, _ := e.store.CountUsers(ctx); n != 0 {
		t.Fatal("a wrong token created a user")
	}
	u, err := e.svc.Bootstrap(ctx, "setup-token", "root", "Root", goodPassword, "1.1.1.1")
	if err != nil || u.Role != auth.RoleAdmin {
		t.Fatalf("bootstrap: %+v %v", u, err)
	}
	// Single use: even the right token no longer works.
	if _, err := e.svc.Bootstrap(ctx, "setup-token", "second", "", goodPassword, "1.1.1.1"); !errors.Is(err, auth.ErrSetupDone) {
		t.Errorf("after setup: %v, want ErrSetupDone", err)
	}
	if needs, _ := e.svc.NeedsSetup(ctx); needs {
		t.Error("setup should be over")
	}
	if tok, _ := e.svc.InitBootstrap(ctx); tok != "" {
		t.Error("no setup token is issued once an admin exists")
	}
}

func TestBootstrap_ValidatesInputAndThrottlesGuessing(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	var verr *auth.ValidationError
	if _, err := e.svc.Bootstrap(ctx, "setup-token", "x", "", goodPassword, "9.9.9.9"); !errors.As(err, &verr) {
		t.Errorf("a bad username should be a ValidationError, got %v", err)
	}
	if _, err := e.svc.Bootstrap(ctx, "setup-token", "root", "", "short", "9.9.9.9"); !errors.As(err, &verr) {
		t.Errorf("a weak password should be a ValidationError, got %v", err)
	}
	if n, _ := e.store.CountUsers(ctx); n != 0 {
		t.Fatal("invalid input created a user")
	}

	for i := 0; i < 5; i++ {
		_, _ = e.svc.Bootstrap(ctx, fmt.Sprintf("guess-%d", i), "root", "", goodPassword, "6.6.6.6")
	}
	// Now even the correct token is refused from that address.
	if _, err := e.svc.Bootstrap(ctx, "setup-token", "root", "", goodPassword, "6.6.6.6"); !errors.Is(err, auth.ErrThrottled) {
		t.Errorf("guessing the setup token must be throttled, got %v", err)
	}
	if _, err := e.svc.Bootstrap(ctx, "setup-token", "root", "", goodPassword, "7.7.7.7"); err != nil {
		t.Errorf("another address is unaffected: %v", err)
	}
}

func TestBootstrap_ConcurrentRequestsCreateExactlyOneAdmin(t *testing.T) {
	e := newEnv(t)
	var ok, done atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.svc.Bootstrap(context.Background(), "setup-token", fmt.Sprintf("admin%d", i), "", goodPassword, "1.1.1.1")
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, auth.ErrSetupDone), errors.Is(err, auth.ErrThrottled):
				done.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if n, _ := e.store.CountUsers(context.Background()); n != 1 || ok.Load() != 1 {
		t.Errorf("users=%d successes=%d, want exactly one admin", n, ok.Load())
	}
}

func TestInitBootstrap_GeneratesATokenWhileNoUserExists(t *testing.T) {
	e := newEnv(t)
	svc := auth.NewService(e.store, auth.Config{}) // no configured token
	tok, err := svc.InitBootstrap(context.Background())
	if err != nil || len(tok) < 30 {
		t.Fatalf("token = %q, %v", tok, err)
	}
	if again, _ := svc.InitBootstrap(context.Background()); again != tok {
		t.Error("the token is stable within a run")
	}
	if _, err := svc.Bootstrap(context.Background(), tok, "root", "", goodPassword, "1.1.1.1"); err != nil {
		t.Errorf("the generated token should work: %v", err)
	}
}

// ---- login and sessions ----

func TestLogin_SessionLifecycle(t *testing.T) {
	e := newEnv(t)
	e.withAdmin()
	ctx := context.Background()

	tok, u, err := e.svc.Login(ctx, " ROOT ", goodPassword, "10.0.0.2", "agent")
	if err != nil || u.Username != "root" {
		t.Fatalf("login (case and spaces are forgiven): %v %v", u, err)
	}
	id, err := e.svc.Authenticate(ctx, tok)
	if err != nil || id.User.Username != "root" || !id.IsAdmin() {
		t.Fatalf("authenticate: %+v %v", id, err)
	}
	if id.Actor().Name != "root" || id.Actor().ID == "" {
		t.Errorf("actor = %+v", id.Actor())
	}

	e.svc.Logout(ctx, id, "10.0.0.2")
	if _, err := e.svc.Authenticate(ctx, tok); !errors.Is(err, auth.ErrNotAuthenticated) {
		t.Errorf("a logged-out token still works: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, ""); !errors.Is(err, auth.ErrNotAuthenticated) {
		t.Errorf("an empty token: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, "garbage"); !errors.Is(err, auth.ErrNotAuthenticated) {
		t.Errorf("an unknown token: %v", err)
	}
}

func TestLogin_EveryLoginGetsANewSession(t *testing.T) {
	e := newEnv(t)
	e.withAdmin()
	a, _ := e.login("root", goodPassword)
	b, _ := e.login("root", goodPassword)
	if a == "" || a == b {
		t.Error("each login must issue a fresh token (no session fixation)")
	}
	for _, tok := range []string{a, b} {
		if _, err := e.svc.Authenticate(context.Background(), tok); err != nil {
			t.Errorf("both sessions are valid: %v", err)
		}
	}
	if sessions, _ := e.svc.Sessions(context.Background(), e.admin.ID); len(sessions) != 2 {
		t.Errorf("sessions = %d, want 2", len(sessions))
	}
}

// Every failure looks the same, so the response never says which usernames exist
// or which accounts are disabled.
func TestLogin_AllFailuresAreIndistinguishable(t *testing.T) {
	e := newEnv(t)
	admin := e.withAdmin()
	ctx := context.Background()
	if _, err := e.svc.CreateUser(ctx, admin, "dora", "", auth.RoleMember, goodPassword, "ip"); err != nil {
		t.Fatal(err)
	}
	u, _ := e.store.UserByUsername(ctx, "dora")
	yes := true
	_ = e.store.UpdateUser(ctx, u.ID, auth.UserUpdate{Disabled: &yes})

	for name, c := range map[string][2]string{
		"wrong password":       {"root", "not the password at all"},
		"unknown user":         {"nobody", goodPassword},
		"disabled, right pass": {"dora", goodPassword},
		"empty":                {"", ""},
		"over-long password":   {"root", strings.Repeat("x", 500)},
	} {
		if _, err := e.login(c[0], c[1]); !errors.Is(err, auth.ErrInvalidCredentials) {
			t.Errorf("%s: %v, want ErrInvalidCredentials", name, err)
		}
	}
}

// An unknown user must cost about as much as a wrong password; otherwise the
// response time reveals which usernames exist.
func TestLogin_UnknownUserCostsAboutTheSameAsAWrongPassword(t *testing.T) {
	e := newEnv(t)
	e.withAdmin()
	measure := func(user string) time.Duration {
		best := time.Hour
		for i := 0; i < 4; i++ {
			// distinct addresses so the throttle never interferes
			start := time.Now()
			_, _, _ = e.svc.Login(context.Background(), user, "wrong password here", fmt.Sprintf("10.9.%d.%d", i, len(user)), "")
			if d := time.Since(start); d < best {
				best = d
			}
		}
		return best
	}
	known, unknown := measure("root"), measure("ghost-user")
	if unknown < known/3 {
		t.Errorf("an unknown user took %v against %v for a wrong password: the difference reveals usernames", unknown, known)
	}
}

func TestLogin_ThrottlesPerUserAndPerAddress(t *testing.T) {
	e := newEnv(t)
	e.withAdmin()
	ctx := context.Background()

	// Five bad guesses at one user from one address lock that pair, even for the right password.
	for i := 0; i < 5; i++ {
		_, _, _ = e.svc.Login(ctx, "root", "bad password number "+fmt.Sprint(i), "5.5.5.5", "")
	}
	if _, _, err := e.svc.Login(ctx, "root", goodPassword, "5.5.5.5", ""); !errors.Is(err, auth.ErrThrottled) {
		t.Errorf("the right password during a lockout: %v, want ErrThrottled", err)
	}
	// The real user, elsewhere, is not locked out by someone else's guessing.
	if _, _, err := e.svc.Login(ctx, "root", goodPassword, "8.8.8.8", ""); err != nil {
		t.Errorf("another address: %v", err)
	}

	// Spraying many usernames from one address trips the address-level limit.
	for i := 0; i < 30; i++ {
		_, _, _ = e.svc.Login(ctx, fmt.Sprintf("user%d", i), "spray password 123", "4.4.4.4", "")
	}
	if _, _, err := e.svc.Login(ctx, "root", goodPassword, "4.4.4.4", ""); !errors.Is(err, auth.ErrThrottled) {
		t.Errorf("a sprayed address must be throttled: %v", err)
	}
}

func TestSessions_ExpireAbsolutelyAndWhenIdle(t *testing.T) {
	ctx := context.Background()

	// Absolute: a session in constant use still ends at the 7 day limit.
	e := newEnv(t)
	e.withAdmin()
	start := e.now
	tok, _ := e.login("root", goodPassword)
	for h := 1; h <= 7*24+3; h++ {
		e.now = start.Add(time.Duration(h) * time.Hour)
		_, err := e.svc.Authenticate(ctx, tok)
		withinLimit := e.now.Sub(start) <= 7*24*time.Hour
		switch {
		case withinLimit && err != nil:
			t.Fatalf("a busy session ended after %dh, before its 7 day limit: %v", h, err)
		case !withinLimit && !errors.Is(err, auth.ErrNotAuthenticated):
			t.Fatalf("after %dh the session is past its absolute limit but still works: %v", h, err)
		}
	}

	// Idle: unused for longer than 12 hours.
	e2 := newEnv(t)
	e2.withAdmin()
	tok2, _ := e2.login("root", goodPassword)
	e2.now = e2.now.Add(11 * time.Hour)
	if _, err := e2.svc.Authenticate(ctx, tok2); err != nil {
		t.Fatalf("11h idle is fine: %v", err)
	}
	e2.now = e2.now.Add(13 * time.Hour)
	if _, err := e2.svc.Authenticate(ctx, tok2); !errors.Is(err, auth.ErrNotAuthenticated) {
		t.Errorf("a session idle for 13h must end: %v", err)
	}
}

// last-seen is written only when stale, not on every page view and dashboard poll.
func TestAuthenticate_DoesNotWriteOnEveryRequest(t *testing.T) {
	e := newEnv(t)
	e.withAdmin()
	ctx := context.Background()
	tok, _ := e.login("root", goodPassword)
	seen := func() time.Time {
		s, _ := e.svc.Sessions(ctx, e.admin.ID)
		return s[0].LastSeenAt
	}
	start := seen()

	e.now = e.now.Add(2 * time.Minute)
	_, _ = e.svc.Authenticate(ctx, tok)
	if !seen().Equal(start) {
		t.Error("last-seen was written after 2 minutes; it should wait for the 5 minute interval")
	}
	e.now = e.now.Add(4 * time.Minute)
	_, _ = e.svc.Authenticate(ctx, tok)
	if !seen().After(start) {
		t.Error("last-seen should be refreshed once it is stale")
	}
}

func TestDisablingAUserEndsTheirSessionsImmediately(t *testing.T) {
	e := newEnv(t)
	admin := e.withAdmin()
	ctx := context.Background()
	if _, err := e.svc.CreateUser(ctx, admin, "mia", "Mia", auth.RoleMember, goodPassword, "ip"); err != nil {
		t.Fatal(err)
	}
	tok, _ := e.login("mia", goodPassword)
	if _, err := e.svc.Authenticate(ctx, tok); err != nil {
		t.Fatal(err)
	}
	mia, _ := e.store.UserByUsername(ctx, "mia")
	yes := true
	if err := e.svc.UpdateUser(ctx, admin, mia.ID, auth.UserUpdate{Disabled: &yes}, "ip"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, tok); !errors.Is(err, auth.ErrNotAuthenticated) {
		t.Errorf("a disabled user's session still works: %v", err)
	}
	if _, err := e.login("mia", goodPassword); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Errorf("a disabled user can log in: %v", err)
	}
}

func TestLogin_UpgradesAnOutdatedPasswordHash(t *testing.T) {
	e := newEnv(t)
	e.withAdmin()
	ctx := context.Background()
	weak := weakHash(t, goodPassword)
	if err := e.store.SetPasswordHash(ctx, e.admin.ID, weak); err != nil {
		t.Fatal(err)
	}
	if _, err := e.login("root", goodPassword); err != nil {
		t.Fatal(err)
	}
	u, _ := e.store.UserByID(ctx, e.admin.ID)
	if u.PasswordHash == weak || !strings.Contains(u.PasswordHash, "m=19456,t=2,p=1") {
		t.Errorf("the hash was not upgraded: %s", u.PasswordHash)
	}
	if _, err := e.login("root", goodPassword); err != nil {
		t.Errorf("login after the upgrade: %v", err)
	}
}

// ---- password change ----

func TestChangePassword_EndsOtherSessionsKeepsCurrent(t *testing.T) {
	e := newEnv(t)
	e.withAdmin()
	ctx := context.Background()
	other, _ := e.login("root", goodPassword)
	current := e.mustLogin("root", goodPassword)

	var verr *auth.ValidationError
	if err := e.svc.ChangePassword(ctx, current, "not my password", "another long passphrase", "ip"); !errors.As(err, &verr) {
		t.Errorf("a wrong current password: %v", err)
	}
	if err := e.svc.ChangePassword(ctx, current, goodPassword, "short", "ip"); !errors.As(err, &verr) {
		t.Errorf("a weak new password: %v", err)
	}
	if _, err := e.svc.Authenticate(ctx, other); err != nil {
		t.Fatal("failed attempts must not end sessions")
	}

	if err := e.svc.ChangePassword(ctx, current, goodPassword, "a brand new passphrase", "ip"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, other); !errors.Is(err, auth.ErrNotAuthenticated) {
		t.Error("another session survived a password change (a stolen session would too)")
	}
	// The session that made the change stays signed in.
	if _, _, err := e.store.SessionWithUser(ctx, current.SessionID); err != nil {
		t.Error("the session that changed the password must survive it")
	}
	if _, err := e.login("root", goodPassword); !errors.Is(err, auth.ErrInvalidCredentials) {
		t.Error("the old password still works")
	}
	if _, err := e.login("root", "a brand new passphrase"); err != nil {
		t.Errorf("the new password: %v", err)
	}
}

// ---- administration ----

func TestAdminOperations_RequireAnAdmin(t *testing.T) {
	e := newEnv(t)
	admin := e.withAdmin()
	ctx := context.Background()
	_, _ = e.svc.CreateUser(ctx, admin, "mia", "", auth.RoleMember, goodPassword, "ip")
	member := e.mustLogin("mia", goodPassword)

	role := auth.RoleAdmin
	for name, err := range map[string]error{
		"create": func() error {
			_, err := e.svc.CreateUser(ctx, member, "evil", "", auth.RoleAdmin, goodPassword, "ip")
			return err
		}(),
		"list":      func() error { _, err := e.svc.ListUsers(ctx, member); return err }(),
		"update":    e.svc.UpdateUser(ctx, member, member.User.ID, auth.UserUpdate{Role: &role}, "ip"),
		"reset":     e.svc.ResetPassword(ctx, member, admin.User.ID, "some new passphrase", "ip"),
		"audit":     func() error { _, _, err := e.svc.AuditLog(ctx, member, 10, 0); return err }(),
		"anonymous": func() error { _, err := e.svc.ListUsers(ctx, nil); return err }(),
		"api token": func() error { _, err := e.svc.ListUsers(ctx, &auth.Identity{APIToken: true}); return err }(),
	} {
		if err == nil {
			t.Errorf("%s: a non-admin was allowed", name)
		}
	}
	if u, _ := e.store.UserByID(ctx, member.User.ID); u.Role != auth.RoleMember {
		t.Error("a member promoted themselves")
	}
}

func TestAdmin_CreateUpdateResetAndTheLastAdminGuard(t *testing.T) {
	e := newEnv(t)
	admin := e.withAdmin()
	ctx := context.Background()
	var verr *auth.ValidationError

	if _, err := e.svc.CreateUser(ctx, admin, "Root", "", auth.RoleMember, goodPassword, "ip"); !errors.As(err, &verr) {
		t.Errorf("a duplicate username (case-insensitive): %v", err)
	}
	if _, err := e.svc.CreateUser(ctx, admin, "mia", "", "superuser", goodPassword, "ip"); !errors.As(err, &verr) {
		t.Errorf("an unknown role: %v", err)
	}
	mia, err := e.svc.CreateUser(ctx, admin, "mia", "Mia M", auth.RoleMember, goodPassword, "ip")
	if err != nil {
		t.Fatal(err)
	}

	// The only admin can be neither demoted nor disabled.
	member, yes := auth.RoleMember, true
	if err := e.svc.UpdateUser(ctx, admin, admin.User.ID, auth.UserUpdate{Role: &member}, "ip"); !errors.As(err, &verr) {
		t.Errorf("demoting the last admin: %v", err)
	}
	if err := e.svc.UpdateUser(ctx, admin, admin.User.ID, auth.UserUpdate{Disabled: &yes}, "ip"); !errors.As(err, &verr) {
		t.Errorf("disabling the last admin: %v", err)
	}

	// Reset ends every session of the user.
	tok, _ := e.login("mia", goodPassword)
	if err := e.svc.ResetPassword(ctx, admin, mia.ID, "reset to something new", "ip"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, tok); !errors.Is(err, auth.ErrNotAuthenticated) {
		t.Error("a reset password must end the user's sessions")
	}
	if _, err := e.login("mia", "reset to something new"); err != nil {
		t.Errorf("the reset password: %v", err)
	}
}

func TestAuditLog_RecordsEventsAndNeverSecrets(t *testing.T) {
	e := newEnv(t)
	admin := e.withAdmin()
	ctx := context.Background()
	secret := "very secret passphrase 42"
	_, _ = e.svc.CreateUser(ctx, admin, "mia", "", auth.RoleMember, secret, "ip")
	tok, _ := e.login("mia", secret)
	_, _ = e.login("mia", "wrong guess here 123")
	_ = e.svc.ResetPassword(ctx, admin, mustUser(t, e, "mia").ID, "another secret passphrase 77", "ip")

	events, total, err := e.svc.AuditLog(ctx, admin, 100, 0)
	if err != nil {
		t.Fatal(err)
	}
	actions := map[string]bool{}
	var all strings.Builder
	for _, ev := range events {
		actions[ev.Action] = true
		fmt.Fprintf(&all, "%s|%s|%s|%s|%s\n", ev.ActorName, ev.Action, ev.Target, ev.Detail, ev.IP)
	}
	for _, want := range []string{auth.ActionBootstrap, auth.ActionUserCreated, auth.ActionLogin, auth.ActionLoginFailed, auth.ActionPasswordReset} {
		if !actions[want] {
			keys := make([]string, 0)
			for k := range actions {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			t.Errorf("no %q event recorded; have %v", want, keys)
		}
	}
	if total != len(events) {
		t.Errorf("total = %d, events = %d", total, len(events))
	}
	for _, leaked := range []string{secret, "wrong guess here 123", "another secret passphrase 77", goodPassword, "setup-token", tok, auth.HashToken(tok)} {
		if strings.Contains(all.String(), leaked) {
			t.Errorf("the audit log contains a secret: %q", leaked)
		}
	}
}

func mustUser(t *testing.T, e *env, name string) *auth.User {
	t.Helper()
	u, err := e.store.UserByUsername(context.Background(), name)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func TestRevokeSession_OnlyYourOwn(t *testing.T) {
	e := newEnv(t)
	admin := e.withAdmin()
	ctx := context.Background()
	_, _ = e.svc.CreateUser(ctx, admin, "mia", "", auth.RoleMember, goodPassword, "ip")
	_, _ = e.login("root", goodPassword)
	mia := e.mustLogin("mia", goodPassword)
	rootSessions, _ := e.svc.Sessions(ctx, e.admin.ID)

	if err := e.svc.RevokeSession(ctx, mia, rootSessions[0].ID, "ip"); !errors.Is(err, auth.ErrSessionNotFound) {
		t.Errorf("revoking someone else's session: %v", err)
	}
	if _, _, err := e.store.SessionWithUser(ctx, rootSessions[0].ID); err != nil {
		t.Error("someone else's session was deleted")
	}
	miaSessions, _ := e.svc.Sessions(ctx, mia.User.ID)
	if err := e.svc.RevokeSession(ctx, mia, miaSessions[0].ID, "ip"); err != nil {
		t.Errorf("revoking your own: %v", err)
	}
}

// weakHash builds a hash with older, weaker parameters, as an earlier release might have stored.
func weakHash(t *testing.T, password string) string {
	t.Helper()
	salt := []byte("0123456789abcdef")
	key := argon2.IDKey([]byte(password), salt, 1, 8*1024, 1, 32)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=1$%s$%s", argon2.Version, 8*1024, 1,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

// The store deletes a user's sessions when they are disabled, but Authenticate
// must not depend on that: a session row that exists for a disabled user (a
// race, a restored backup, a bug) is still refused.
func TestAuthenticate_RefusesASessionOfADisabledUserEvenIfOneSurvives(t *testing.T) {
	e := newEnv(t)
	e.withAdmin()
	ctx := context.Background()
	ghost := auth.User{ID: "ghost-id", Username: "ghost", PasswordHash: "x", Role: auth.RoleMember, Disabled: true, CreatedAt: e.now}
	if err := e.store.CreateUser(ctx, ghost); err != nil {
		t.Fatal(err)
	}
	tok, hash, _ := auth.NewToken()
	if err := e.store.CreateSession(ctx, auth.Session{ID: hash, UserID: ghost.ID, CreatedAt: e.now, ExpiresAt: e.now.Add(time.Hour), LastSeenAt: e.now}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.Authenticate(ctx, tok); !errors.Is(err, auth.ErrNotAuthenticated) {
		t.Errorf("a surviving session of a disabled user was accepted: %v", err)
	}
	if _, _, err := e.store.SessionWithUser(ctx, hash); !errors.Is(err, auth.ErrSessionNotFound) {
		t.Error("the refused session should also be deleted")
	}
}
