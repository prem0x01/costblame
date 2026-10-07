package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/internal/auth"
	"github.com/prem0x01/costblame/pkg/models"
)

// This file implements auth.Store.

var _ auth.Store = (*Store)(nil)

func isUnique(err error) bool {
	var se sqlite3.Error
	return errors.As(err, &se) && se.ExtendedCode == sqlite3.ErrConstraintUnique
}

const userCols = `id, username, display_name, password_hash, role, disabled, created_at, last_login_at`

func scanUser(sc interface{ Scan(...any) error }) (*auth.User, error) {
	var u auth.User
	var role string
	var disabled int
	var last sql.NullTime
	if err := sc.Scan(&u.ID, &u.Username, &u.DisplayName, &u.PasswordHash, &role, &disabled, &u.CreatedAt, &last); err != nil {
		return nil, err
	}
	u.Role, u.Disabled = auth.Role(role), disabled == 1
	if last.Valid {
		t := last.Time
		u.LastLoginAt = &t
	}
	return &u, nil
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

func (s *Store) CountActiveAdmins(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = 'admin' AND disabled = 0`).Scan(&n)
	return n, err
}

func (s *Store) CreateUser(ctx context.Context, u auth.User) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO users (id, username, display_name, password_hash, role, disabled, created_at)
		VALUES (?,?,?,?,?,?,?)`,
		u.ID, u.Username, u.DisplayName, u.PasswordHash, string(u.Role), boolToInt(u.Disabled), u.CreatedAt.UTC())
	if isUnique(err) {
		return auth.ErrUserExists
	}
	return err
}

// CreateFirstAdmin inserts u only if no user exists, in a single statement, so
// two concurrent setups cannot both succeed.
func (s *Store) CreateFirstAdmin(ctx context.Context, u auth.User) error {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO users (id, username, display_name, password_hash, role, disabled, created_at)
		SELECT ?,?,?,?, 'admin', 0, ?
		WHERE NOT EXISTS (SELECT 1 FROM users)`,
		u.ID, u.Username, u.DisplayName, u.PasswordHash, u.CreatedAt.UTC())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return auth.ErrSetupDone
	}
	return nil
}

func (s *Store) UserByUsername(ctx context.Context, username string) (*auth.User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE username = ?`, username))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, auth.ErrUserNotFound
	}
	return u, err
}

func (s *Store) UserByID(ctx context.Context, id string) (*auth.User, error) {
	u, err := scanUser(s.db.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, auth.ErrUserNotFound
	}
	return u, err
}

func (s *Store) ListUsers(ctx context.Context) ([]auth.User, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+userCols+` FROM users ORDER BY username COLLATE NOCASE`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []auth.User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *u)
	}
	return out, rows.Err()
}

// UpdateUser applies the non-nil fields. Taking the last active administrator
// away, by demoting or disabling them, is refused inside the same transaction
// that checks it. Disabling a user also deletes their sessions.
func (s *Store) UpdateUser(ctx context.Context, id string, upd auth.UserUpdate) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op after a successful Commit

	cur, err := scanUser(tx.QueryRowContext(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return auth.ErrUserNotFound
	}
	if err != nil {
		return err
	}

	role, disabled, display := cur.Role, cur.Disabled, cur.DisplayName
	if upd.Role != nil {
		role = *upd.Role
	}
	if upd.Disabled != nil {
		disabled = *upd.Disabled
	}
	if upd.DisplayName != nil {
		display = *upd.DisplayName
	}

	wasActiveAdmin := cur.Role == auth.RoleAdmin && !cur.Disabled
	stillActiveAdmin := role == auth.RoleAdmin && !disabled
	if wasActiveAdmin && !stillActiveAdmin {
		var others int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM users WHERE role = 'admin' AND disabled = 0 AND id != ?`, id).Scan(&others); err != nil {
			return err
		}
		if others == 0 {
			return auth.ErrLastAdmin
		}
	}

	if _, err := tx.ExecContext(ctx, `UPDATE users SET role = ?, disabled = ?, display_name = ? WHERE id = ?`,
		string(role), boolToInt(disabled), display, id); err != nil {
		return err
	}
	if disabled && !cur.Disabled {
		if _, err := tx.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) SetPasswordHash(ctx context.Context, id, hash string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return auth.ErrUserNotFound
	}
	return nil
}

func (s *Store) TouchLogin(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE users SET last_login_at = ? WHERE id = ?`, at.UTC(), id)
	return err
}

// ---- sessions ----

func (s *Store) CreateSession(ctx context.Context, sess auth.Session) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO sessions (id, user_id, created_at, expires_at, last_seen_at, ip, user_agent)
		VALUES (?,?,?,?,?,?,?)`,
		sess.ID, sess.UserID, sess.CreatedAt.UTC(), sess.ExpiresAt.UTC(), sess.LastSeenAt.UTC(), sess.IP, sess.UserAgent)
	return err
}

// SessionWithUser returns a session and its user, or auth.ErrSessionNotFound.
func (s *Store) SessionWithUser(ctx context.Context, sessionID string) (*auth.Session, *auth.User, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT s.id, s.user_id, s.created_at, s.expires_at, s.last_seen_at, s.ip, s.user_agent,
		       u.id, u.username, u.display_name, u.password_hash, u.role, u.disabled, u.created_at, u.last_login_at
		FROM sessions s JOIN users u ON u.id = s.user_id WHERE s.id = ?`, sessionID)

	var sess auth.Session
	var u auth.User
	var role string
	var disabled int
	var last sql.NullTime
	if err := row.Scan(&sess.ID, &sess.UserID, &sess.CreatedAt, &sess.ExpiresAt, &sess.LastSeenAt, &sess.IP, &sess.UserAgent,
		&u.ID, &u.Username, &u.DisplayName, &u.PasswordHash, &role, &disabled, &u.CreatedAt, &last); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil, auth.ErrSessionNotFound
		}
		return nil, nil, err
	}
	u.Role, u.Disabled = auth.Role(role), disabled == 1
	if last.Valid {
		t := last.Time
		u.LastLoginAt = &t
	}
	return &sess, &u, nil
}

func (s *Store) TouchSession(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE sessions SET last_seen_at = ? WHERE id = ?`, at.UTC(), id)
	return err
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE id = ?`, id)
	return err
}

// DeleteUserSessions deletes a user's sessions, except exceptID if non-empty,
// and returns how many it removed.
func (s *Store) DeleteUserSessions(ctx context.Context, userID, exceptID string) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ? AND id != ?`, userID, exceptID)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) DeleteExpiredSessions(ctx context.Context, before time.Time) (int, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at < ?`, before.UTC())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) ListUserSessions(ctx context.Context, userID string) ([]auth.Session, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, user_id, created_at, expires_at, last_seen_at, ip, user_agent
		FROM sessions WHERE user_id = ? ORDER BY last_seen_at DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []auth.Session
	for rows.Next() {
		var sess auth.Session
		if err := rows.Scan(&sess.ID, &sess.UserID, &sess.CreatedAt, &sess.ExpiresAt, &sess.LastSeenAt, &sess.IP, &sess.UserAgent); err != nil {
			return nil, err
		}
		out = append(out, sess)
	}
	return out, rows.Err()
}

// ---- audit log ----

func (s *Store) AppendAudit(ctx context.Context, e auth.AuditEvent) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO audit_log (at, actor_id, actor_name, action, target, detail, ip) VALUES (?,?,?,?,?,?,?)`,
		e.At.UTC(), e.ActorID, e.ActorName, e.Action, e.Target, e.Detail, e.IP)
	return err
}

// ListAudit returns events newest first with the total number of events.
func (s *Store) ListAudit(ctx context.Context, limit, offset int) ([]auth.AuditEvent, int, error) {
	var total int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log`).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, at, actor_id, actor_name, action, target, detail, ip
		FROM audit_log ORDER BY at DESC, id DESC LIMIT ? OFFSET ?`, clampLimit(limit), max(offset, 0))
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var out []auth.AuditEvent
	for rows.Next() {
		var e auth.AuditEvent
		if err := rows.Scan(&e.ID, &e.At, &e.ActorID, &e.ActorName, &e.Action, &e.Target, &e.Detail, &e.IP); err != nil {
			return nil, 0, err
		}
		out = append(out, e)
	}
	return out, total, rows.Err()
}

// ReviewBlameEdge sets an edge's status and records who decided it and when.
func (s *Store) ReviewBlameEdge(ctx context.Context, id uuid.UUID, status models.BlameStatus, actor string, at time.Time) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE blame_edges SET status = ?, reviewed_by = ?, reviewed_at = ? WHERE id = ?`, string(status), actor, at.UTC(), id.String())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}
