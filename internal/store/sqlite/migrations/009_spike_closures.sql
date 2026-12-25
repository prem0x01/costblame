-- A spike someone closed because no deploy was to blame, or because it doesn't
-- matter, with their reason. Without this a spike with no suspect stayed open
-- for ever.

CREATE TABLE IF NOT EXISTS spike_closures (
    snapshot_id  TEXT PRIMARY KEY REFERENCES cost_snapshots(id) ON DELETE CASCADE,
    reason       TEXT NOT NULL,                 -- models.ClosureReason
    note         TEXT NOT NULL DEFAULT '',
    closed_by    TEXT NOT NULL DEFAULT '',
    closed_at    DATETIME NOT NULL
);
