package auth

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Config tunes the service. Zero values take the defaults noted.
type Config struct {
	SessionTTL     time.Duration // absolute session lifetime (default 7 days)
	IdleTimeout    time.Duration // a session unused this long expires (default 12h)
	TouchEvery     time.Duration // how often last-seen is written (default 5m)
	BootstrapToken string        // fixed first-run setup token; empty = generate one
	MaxHashes      int           // concurrent argon2 hashes (default 4)
	Now            func() time.Time
}

func (c *Config) defaults() {
	if c.SessionTTL <= 0 {
		c.SessionTTL = 7 * 24 * time.Hour
	}
	if c.IdleTimeout <= 0 {
		c.IdleTimeout = 12 * time.Hour
	}
	if c.TouchEvery <= 0 {
		c.TouchEvery = 5 * time.Minute
	}
	if c.MaxHashes <= 0 {
		c.MaxHashes = 4
	}
	if c.Now == nil {
		c.Now = time.Now
	}
}

// Actor is who did something: a signed-in user or the API token.
type Actor struct {
	ID   string
	Name string
}

// Identity is an authenticated request: a user with a session, or the API token.
type Identity struct {
	User      *User
	SessionID string
	APIToken  bool
}

// Actor returns who the identity acts as.
func (i *Identity) Actor() Actor {
	if i == nil {
		return Actor{}
	}
	if i.APIToken {
		return Actor{Name: APITokenActor}
	}
	return Actor{ID: i.User.ID, Name: i.User.Username}
}

// IsAdmin reports whether the identity may manage users and read the audit log.
// The API token is a machine credential for the JSON API and is not an admin.
func (i *Identity) IsAdmin() bool { return i != nil && i.User != nil && i.User.Role == RoleAdmin }

type ctxKey struct{}

// WithIdentity stores id in ctx.
func WithIdentity(ctx context.Context, id *Identity) context.Context {
	return context.WithValue(ctx, ctxKey{}, id)
}

// FromContext returns the request's identity, or nil.
func FromContext(ctx context.Context) *Identity {
	id, _ := ctx.Value(ctxKey{}).(*Identity)
	return id
}

// ValidationError is a problem with user-supplied input, safe to show.
type ValidationError struct{ Msg string }

func (e *ValidationError) Error() string { return e.Msg }

func invalid(format string, a ...any) error { return &ValidationError{Msg: fmt.Sprintf(format, a...)} }

// Service is the account, session and audit logic.
type Service struct {
	store Store
	cfg   Config

	userThrottle      *Throttle // per username + address
	ipThrottle        *Throttle // per address, against password spraying
	bootstrapThrottle *Throttle
	hashSem           chan struct{}

	mu             sync.Mutex
	bootstrapToken string
}

// NewService creates a Service.
func NewService(store Store, cfg Config) *Service {
	cfg.defaults()
	return &Service{
		store:             store,
		cfg:               cfg,
		userThrottle:      NewThrottle(5, 15*time.Minute, 15*time.Minute, 10000),
		ipThrottle:        NewThrottle(30, 15*time.Minute, 15*time.Minute, 10000),
		bootstrapThrottle: NewThrottle(5, 15*time.Minute, 15*time.Minute, 1000),
		hashSem:           make(chan struct{}, cfg.MaxHashes),
		bootstrapToken:    cfg.BootstrapToken,
	}
}

func (s *Service) now() time.Time { return s.cfg.Now().UTC() }

// withHash runs fn holding one of the limited hash slots, so a flood of logins
// cannot run unbounded argon2 at tens of MiB each.
func (s *Service) withHash(ctx context.Context, fn func()) error {
	select {
	case s.hashSem <- struct{}{}:
		defer func() { <-s.hashSem }()
		fn()
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) hash(ctx context.Context, password string) (h string, err error) {
	if werr := s.withHash(ctx, func() { h, err = HashPassword(password) }); werr != nil {
		return "", werr
	}
	return h, err
}

func (s *Service) verify(ctx context.Context, encoded, password string) (ok, rehash bool, err error) {
	err = s.withHash(ctx, func() { ok, rehash = VerifyPassword(encoded, password) })
	return ok, rehash, err
}

// Audit appends an event. Failures are logged, never returned: an audit write
// problem must not turn a successful action into a failed one.
func (s *Service) Audit(ctx context.Context, actor Actor, action, target, detail, ip string) {
	if err := s.store.AppendAudit(ctx, AuditEvent{At: s.now(), ActorID: actor.ID, ActorName: actor.Name, Action: action, Target: target, Detail: detail, IP: ip}); err != nil {
		slog.Error("auth: writing the audit log", "action", action, "err", err)
	}
}

// ---- first-run setup ----

// NeedsSetup reports whether no user exists yet.
func (s *Service) NeedsSetup(ctx context.Context) (bool, error) {
	n, err := s.store.CountUsers(ctx)
	return n == 0, err
}

// InitBootstrap prepares the one-time setup token while no user exists, and
// returns it so the caller can print it. It returns "" once an admin exists. A
// fresh token is generated on each start unless one was configured.
func (s *Service) InitBootstrap(ctx context.Context) (string, error) {
	needs, err := s.NeedsSetup(ctx)
	if err != nil || !needs {
		return "", err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bootstrapToken == "" {
		tok, _, err := NewToken()
		if err != nil {
			return "", err
		}
		s.bootstrapToken = tok
	}
	return s.bootstrapToken, nil
}

// Bootstrap creates the first administrator. It needs the setup token from the
// server's log, is throttled per address, and creates the user only if none
// exists (decided atomically in the store).
func (s *Service) Bootstrap(ctx context.Context, token, username, displayName, password, ip string) (*User, error) {
	if ok, _ := s.bootstrapThrottle.Check(ip); !ok {
		return nil, ErrThrottled
	}
	s.mu.Lock()
	want := s.bootstrapToken
	s.mu.Unlock()
	if want == "" || !ConstantTimeEqual(token, want) {
		if needs, _ := s.NeedsSetup(ctx); !needs {
			return nil, ErrSetupDone
		}
		s.bootstrapThrottle.Fail(ip)
		return nil, ErrBadBootstrapToken
	}

	name, err := NormalizeUsername(username)
	if err != nil {
		return nil, invalid("%s", err)
	}
	if err := ValidatePassword(password, name); err != nil {
		return nil, invalid("%s", err)
	}
	h, err := s.hash(ctx, password)
	if err != nil {
		return nil, err
	}
	u := User{ID: uuid.NewString(), Username: name, DisplayName: strings.TrimSpace(displayName), PasswordHash: h, Role: RoleAdmin, CreatedAt: s.now()}
	if err := s.store.CreateFirstAdmin(ctx, u); err != nil {
		return nil, err
	}
	s.mu.Lock()
	s.bootstrapToken = "" // single use: gone as soon as an admin exists
	s.mu.Unlock()
	s.bootstrapThrottle.Reset(ip)
	s.Audit(ctx, Actor{ID: u.ID, Name: u.Username}, ActionBootstrap, u.Username, "", ip)
	return &u, nil
}

// ---- login, sessions ----

// Login checks credentials and starts a new session, returning the token to put
// in the cookie. Every failure returns ErrInvalidCredentials, whatever the
// cause, after the same amount of work, so the response does not say whether the
// username exists or the account is disabled. It is throttled per username and
// address and per address alone.
func (s *Service) Login(ctx context.Context, username, password, ip, userAgent string) (string, *User, error) {
	username = strings.TrimSpace(username)
	userKey := "user:" + strings.ToLower(username) + "|ip:" + ip
	ipKey := "ip:" + ip

	for _, th := range []*Throttle{s.userThrottle, s.ipThrottle} {
		key := userKey
		if th == s.ipThrottle {
			key = ipKey
		}
		if ok, _ := th.Check(key); !ok {
			return "", nil, ErrThrottled
		}
	}

	u, lookupErr := s.store.UserByUsername(ctx, username)
	if lookupErr != nil && !errors.Is(lookupErr, ErrUserNotFound) {
		return "", nil, lookupErr
	}
	encoded := dummyHash // an unknown user still costs one full hash
	if lookupErr == nil {
		encoded = u.PasswordHash
	}
	ok, rehash, err := s.verify(ctx, encoded, password)
	if err != nil {
		return "", nil, err
	}
	if lookupErr != nil || u.Disabled || !ok {
		lockedUser := s.userThrottle.Fail(userKey)
		lockedIP := s.ipThrottle.Fail(ipKey)
		detail := "bad credentials"
		if lookupErr == nil && u.Disabled {
			detail = "account disabled"
		}
		s.Audit(ctx, Actor{Name: username}, ActionLoginFailed, username, detail, ip)
		if lockedUser || lockedIP {
			s.Audit(ctx, Actor{Name: username}, ActionLoginThrottled, username, "locked after repeated failures", ip)
		}
		return "", nil, ErrInvalidCredentials
	}

	s.userThrottle.Reset(userKey)
	if rehash { // the stored hash used weaker parameters: upgrade it now
		if h, err := s.hash(ctx, password); err == nil {
			_ = s.store.SetPasswordHash(ctx, u.ID, h)
		}
	}

	// A new token on every login: a session id from before the login is never reused.
	token, tokenHash, err := NewToken()
	if err != nil {
		return "", nil, err
	}
	now := s.now()
	if err := s.store.CreateSession(ctx, Session{ID: tokenHash, UserID: u.ID, CreatedAt: now,
		ExpiresAt: now.Add(s.cfg.SessionTTL), LastSeenAt: now, IP: ip, UserAgent: truncate(userAgent, 200)}); err != nil {
		return "", nil, err
	}
	_ = s.store.TouchLogin(ctx, u.ID, now)
	_, _ = s.store.DeleteExpiredSessions(ctx, now) // housekeeping, cheap and indexed
	s.Audit(ctx, Actor{ID: u.ID, Name: u.Username}, ActionLogin, u.Username, "", ip)
	return token, u, nil
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

// Authenticate resolves a session token to an identity. A session ends when it
// passes its absolute expiry, has been idle too long, or its user is disabled.
func (s *Service) Authenticate(ctx context.Context, token string) (*Identity, error) {
	if token == "" {
		return nil, ErrNotAuthenticated
	}
	hash := HashToken(token)
	sess, user, err := s.store.SessionWithUser(ctx, hash)
	if err != nil {
		if errors.Is(err, ErrSessionNotFound) {
			return nil, ErrNotAuthenticated
		}
		return nil, err
	}
	now := s.now()
	if now.After(sess.ExpiresAt) || now.Sub(sess.LastSeenAt) > s.cfg.IdleTimeout || user.Disabled {
		_ = s.store.DeleteSession(ctx, sess.ID)
		return nil, ErrNotAuthenticated
	}
	// Writing last-seen on every request would be a database write per page view
	// and per 15-second dashboard poll; do it only when it is stale.
	if now.Sub(sess.LastSeenAt) > s.cfg.TouchEvery {
		_ = s.store.TouchSession(ctx, sess.ID, now)
	}
	return &Identity{User: user, SessionID: sess.ID}, nil
}

// Logout ends the identity's session.
func (s *Service) Logout(ctx context.Context, id *Identity, ip string) {
	if id == nil || id.User == nil {
		return
	}
	_ = s.store.DeleteSession(ctx, id.SessionID)
	s.Audit(ctx, id.Actor(), ActionLogout, id.User.Username, "", ip)
}

// ChangePassword sets a new password after checking the current one, and ends
// all of the user's other sessions (a stolen session should not survive it).
func (s *Service) ChangePassword(ctx context.Context, id *Identity, current, next, ip string) error {
	if id == nil || id.User == nil {
		return ErrNotAuthenticated
	}
	u, err := s.store.UserByID(ctx, id.User.ID)
	if err != nil {
		return err
	}
	key := "pw:" + u.ID
	if ok, _ := s.userThrottle.Check(key); !ok {
		return ErrThrottled
	}
	ok, _, err := s.verify(ctx, u.PasswordHash, current)
	if err != nil {
		return err
	}
	if !ok {
		s.userThrottle.Fail(key)
		return invalid("the current password is not correct")
	}
	if err := ValidatePassword(next, u.Username); err != nil {
		return invalid("%s", err)
	}
	h, err := s.hash(ctx, next)
	if err != nil {
		return err
	}
	if err := s.store.SetPasswordHash(ctx, u.ID, h); err != nil {
		return err
	}
	s.userThrottle.Reset(key)
	n, _ := s.store.DeleteUserSessions(ctx, u.ID, id.SessionID)
	s.Audit(ctx, id.Actor(), ActionPasswordChange, u.Username, fmt.Sprintf("%d other session(s) ended", n), ip)
	return nil
}

// RevokeOtherSessions ends every session of the user except the current one and
// returns how many it ended.
func (s *Service) RevokeOtherSessions(ctx context.Context, id *Identity, ip string) (int, error) {
	n, err := s.store.DeleteUserSessions(ctx, id.User.ID, id.SessionID)
	if err != nil {
		return 0, err
	}
	s.Audit(ctx, id.Actor(), ActionSessionRevoked, id.User.Username, fmt.Sprintf("%d other session(s) ended", n), ip)
	return n, nil
}

// Config returns the effective configuration (defaults applied).
func (s *Service) Config() Config { return s.cfg }

// Sessions lists a user's sessions.
func (s *Service) Sessions(ctx context.Context, userID string) ([]Session, error) {
	return s.store.ListUserSessions(ctx, userID)
}

// RevokeSession ends one of the user's own sessions.
func (s *Service) RevokeSession(ctx context.Context, id *Identity, sessionID, ip string) error {
	sessions, err := s.store.ListUserSessions(ctx, id.User.ID)
	if err != nil {
		return err
	}
	for _, sess := range sessions {
		if sess.ID == sessionID {
			if err := s.store.DeleteSession(ctx, sessionID); err != nil {
				return err
			}
			s.Audit(ctx, id.Actor(), ActionSessionRevoked, id.User.Username, "", ip)
			return nil
		}
	}
	return ErrSessionNotFound // not theirs, or already gone
}

// ---- administration ----

func requireAdmin(id *Identity) error {
	if !id.IsAdmin() {
		return ErrNotAuthenticated
	}
	return nil
}

// ListUsers returns every user. Admin only.
func (s *Service) ListUsers(ctx context.Context, id *Identity) ([]User, error) {
	if err := requireAdmin(id); err != nil {
		return nil, err
	}
	return s.store.ListUsers(ctx)
}

// CreateUser adds a user. Admin only.
func (s *Service) CreateUser(ctx context.Context, id *Identity, username, displayName string, role Role, password, ip string) (*User, error) {
	if err := requireAdmin(id); err != nil {
		return nil, err
	}
	name, err := NormalizeUsername(username)
	if err != nil {
		return nil, invalid("%s", err)
	}
	if !role.Valid() {
		return nil, invalid("unknown role")
	}
	if err := ValidatePassword(password, name); err != nil {
		return nil, invalid("%s", err)
	}
	h, err := s.hash(ctx, password)
	if err != nil {
		return nil, err
	}
	u := User{ID: uuid.NewString(), Username: name, DisplayName: strings.TrimSpace(displayName), PasswordHash: h, Role: role, CreatedAt: s.now()}
	if err := s.store.CreateUser(ctx, u); err != nil {
		if errors.Is(err, ErrUserExists) {
			return nil, invalid("%s", ErrUserExists)
		}
		return nil, err
	}
	s.Audit(ctx, id.Actor(), ActionUserCreated, name, "role "+string(role), ip)
	return &u, nil
}

// UpdateUser changes a user's role or enabled state. Admin only. The last active
// administrator cannot be demoted or disabled.
func (s *Service) UpdateUser(ctx context.Context, id *Identity, userID string, upd UserUpdate, ip string) error {
	if err := requireAdmin(id); err != nil {
		return err
	}
	if upd.Role != nil && !upd.Role.Valid() {
		return invalid("unknown role")
	}
	target, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if err := s.store.UpdateUser(ctx, userID, upd); err != nil {
		if errors.Is(err, ErrLastAdmin) {
			return invalid("%s", ErrLastAdmin)
		}
		return err
	}
	var parts []string
	if upd.Role != nil {
		parts = append(parts, "role "+string(*upd.Role))
	}
	if upd.Disabled != nil {
		parts = append(parts, fmt.Sprintf("disabled=%v", *upd.Disabled))
	}
	s.Audit(ctx, id.Actor(), ActionUserUpdated, target.Username, strings.Join(parts, ", "), ip)
	return nil
}

// ResetPassword sets a user's password and ends all of their sessions. Admin only.
func (s *Service) ResetPassword(ctx context.Context, id *Identity, userID, newPassword, ip string) error {
	if err := requireAdmin(id); err != nil {
		return err
	}
	target, err := s.store.UserByID(ctx, userID)
	if err != nil {
		return err
	}
	if err := ValidatePassword(newPassword, target.Username); err != nil {
		return invalid("%s", err)
	}
	h, err := s.hash(ctx, newPassword)
	if err != nil {
		return err
	}
	if err := s.store.SetPasswordHash(ctx, userID, h); err != nil {
		return err
	}
	n, _ := s.store.DeleteUserSessions(ctx, userID, "")
	s.Audit(ctx, id.Actor(), ActionPasswordReset, target.Username, fmt.Sprintf("%d session(s) ended", n), ip)
	return nil
}

// AuditLog returns events newest first with the total. Admin only.
func (s *Service) AuditLog(ctx context.Context, id *Identity, limit, offset int) ([]AuditEvent, int, error) {
	if err := requireAdmin(id); err != nil {
		return nil, 0, err
	}
	return s.store.ListAudit(ctx, limit, offset)
}
