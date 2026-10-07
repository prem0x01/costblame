-- Local user accounts, browser sessions, an audit log, and who reviewed a blame.
--
-- Passwords are stored only as argon2id hashes. Sessions are stored only as the
-- SHA-256 of their token, so a copy of this file does not give out live sessions.

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    username      TEXT NOT NULL UNIQUE COLLATE NOCASE,
    display_name  TEXT NOT NULL DEFAULT '',
    password_hash TEXT NOT NULL,
    role          TEXT NOT NULL CHECK (role IN ('admin', 'member')),
    disabled      INTEGER NOT NULL DEFAULT 0,
    created_at    DATETIME NOT NULL,
    last_login_at DATETIME
);

CREATE TABLE sessions (
    id           TEXT PRIMARY KEY,          -- SHA-256 of the token, hex
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at   DATETIME NOT NULL,
    expires_at   DATETIME NOT NULL,         -- absolute limit
    last_seen_at DATETIME NOT NULL,
    ip           TEXT NOT NULL DEFAULT '',
    user_agent   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_sessions_user    ON sessions (user_id);
CREATE INDEX idx_sessions_expires ON sessions (expires_at);

CREATE TABLE audit_log (
    id         INTEGER PRIMARY KEY AUTOINCREMENT,
    at         DATETIME NOT NULL,
    actor_id   TEXT NOT NULL DEFAULT '',
    actor_name TEXT NOT NULL DEFAULT '',
    action     TEXT NOT NULL,
    target     TEXT NOT NULL DEFAULT '',
    detail     TEXT NOT NULL DEFAULT '',
    ip         TEXT NOT NULL DEFAULT ''
);
CREATE INDEX idx_audit_at ON audit_log (at DESC, id DESC);

-- Who confirmed or dismissed a blame, and when. Empty for edges nobody reviewed.
ALTER TABLE blame_edges ADD COLUMN reviewed_by TEXT NOT NULL DEFAULT '';
ALTER TABLE blame_edges ADD COLUMN reviewed_at DATETIME;
