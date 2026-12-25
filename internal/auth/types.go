// Package auth implements local user accounts, password hashing, sessions,
// login throttling and the audit log. It depends on a small Store interface, so
// the logic here is tested without a database and the SQLite store is tested
// without the logic.
package auth

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Role is what a user may do. Admins manage users and read the audit log;
// members view blames and confirm or dismiss them.
type Role string

const (
	RoleAdmin  Role = "admin"
	RoleMember Role = "member"
)

// Valid reports whether r is a known role.
func (r Role) Valid() bool { return r == RoleAdmin || r == RoleMember }

// User is an account. PasswordHash is never serialised or logged.
type User struct {
	ID           string
	Username     string
	DisplayName  string
	Role         Role
	PasswordHash string
	Disabled     bool
	CreatedAt    time.Time
	LastLoginAt  *time.Time
}

// Name is what the UI and the audit log show for the user.
func (u User) Name() string {
	if u.DisplayName != "" {
		return u.DisplayName
	}
	return u.Username
}

// Session is a signed-in browser. Only a hash of its token is stored.
type Session struct {
	ID         string // SHA-256 of the token, hex
	UserID     string
	CreatedAt  time.Time
	ExpiresAt  time.Time // absolute limit
	LastSeenAt time.Time
	IP         string
	UserAgent  string
}

// AuditEvent is one entry of the audit log.
type AuditEvent struct {
	ID        int64
	At        time.Time
	ActorID   string // empty for the API token or an unauthenticated attempt
	ActorName string
	Action    string
	Target    string
	Detail    string
	IP        string
}

// Audit actions.
const (
	ActionLogin             = "login"
	ActionLoginFailed       = "login_failed"
	ActionLoginThrottled    = "login_throttled"
	ActionLogout            = "logout"
	ActionBootstrap         = "bootstrap_admin"
	ActionUserCreated       = "user_created"
	ActionUserUpdated       = "user_updated"
	ActionPasswordChange    = "password_changed"
	ActionPasswordReset     = "password_reset"
	ActionSessionRevoked    = "session_revoked"
	ActionSetupSaved        = "setup_saved"
	ActionSetupDisconnected = "setup_disconnected"
	ActionBlameConfirm      = "blame_confirmed"
	ActionBlameDismiss      = "blame_dismissed"
	ActionSpikeClosed       = "spike_closed"
	ActionSpikeReopened     = "spike_reopened"
)

// APITokenActor names requests authenticated with server.api_token in the audit
// log and in reviewed_by.
const APITokenActor = "api-token"

// Errors returned by the service.
var (
	ErrInvalidCredentials = errors.New("invalid username or password")
	ErrThrottled          = errors.New("too many failed attempts, try again later")
	ErrUserExists         = errors.New("a user with that username already exists")
	ErrUserNotFound       = errors.New("user not found")
	ErrLastAdmin          = errors.New("this would leave no active administrator")
	ErrSetupDone          = errors.New("setup is already complete")
	ErrBadBootstrapToken  = errors.New("invalid setup token")
	ErrNotAuthenticated   = errors.New("not authenticated")
	ErrSessionNotFound    = errors.New("session not found")
)

var usernameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._@+-]{2,63}$`)

// NormalizeUsername trims and validates a username: 3 to 64 characters, letters,
// digits and . _ @ + -, starting with a letter or digit.
func NormalizeUsername(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !usernameRE.MatchString(s) {
		return "", fmt.Errorf("username must be 3-64 characters: letters, digits and . _ @ + - (starting with a letter or digit)")
	}
	return s, nil
}

// UserUpdate holds the fields to change; nil fields are left alone.
type UserUpdate struct {
	Role        *Role
	Disabled    *bool
	DisplayName *string
}

// Store is the persistence the service needs.
type Store interface {
	CountUsers(ctx context.Context) (int, error)
	CountActiveAdmins(ctx context.Context) (int, error)
	CreateUser(ctx context.Context, u User) error
	// CreateFirstAdmin inserts u as an admin only if no user exists, atomically,
	// returning ErrSetupDone otherwise.
	CreateFirstAdmin(ctx context.Context, u User) error
	UserByUsername(ctx context.Context, username string) (*User, error)
	UserByID(ctx context.Context, id string) (*User, error)
	ListUsers(ctx context.Context) ([]User, error)
	// UpdateUser refuses, with ErrLastAdmin, to demote or disable the last
	// active administrator, and deletes a newly disabled user's sessions.
	UpdateUser(ctx context.Context, id string, upd UserUpdate) error
	SetPasswordHash(ctx context.Context, id, hash string) error
	TouchLogin(ctx context.Context, id string, at time.Time) error

	CreateSession(ctx context.Context, s Session) error
	SessionWithUser(ctx context.Context, sessionID string) (*Session, *User, error)
	TouchSession(ctx context.Context, id string, at time.Time) error
	DeleteSession(ctx context.Context, id string) error
	DeleteUserSessions(ctx context.Context, userID, exceptID string) (int, error)
	DeleteExpiredSessions(ctx context.Context, before time.Time) (int, error)
	ListUserSessions(ctx context.Context, userID string) ([]Session, error)

	AppendAudit(ctx context.Context, e AuditEvent) error
	ListAudit(ctx context.Context, limit, offset int) ([]AuditEvent, int, error)
}
