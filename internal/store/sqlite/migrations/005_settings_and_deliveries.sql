-- Settings managed from the setup UI, and proof that deploy sources really work.
--
-- settings.data is a JSON object of strings per section. Secret values inside it
-- are stored encrypted (AES-GCM; see internal/settings), never in plain text.

CREATE TABLE settings (
    section    TEXT PRIMARY KEY,
    data       TEXT NOT NULL,
    updated_by TEXT NOT NULL DEFAULT '',
    updated_at DATETIME NOT NULL
);

-- The last delivery a deploy source received that passed its signature or token
-- check. A source counts as connected only once one has arrived.
CREATE TABLE source_deliveries (
    source           TEXT PRIMARY KEY,
    last_verified_at DATETIME NOT NULL,
    total            INTEGER NOT NULL DEFAULT 0
);
