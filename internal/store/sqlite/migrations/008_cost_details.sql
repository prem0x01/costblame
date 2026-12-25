-- What made a spike's service cost more, and an explanation written for the
-- spike itself. amount_usd is the total it was read for: AWS keeps correcting
-- recent days, so a changed total means the parts are out of date.

CREATE TABLE IF NOT EXISTS cost_details (
    snapshot_id   TEXT PRIMARY KEY REFERENCES cost_snapshots(id) ON DELETE CASCADE,
    amount_usd    REAL NOT NULL,
    fetched_at    DATETIME NOT NULL,
    parts         TEXT NOT NULL DEFAULT '[]',   -- JSON array of models.CostPart
    narrative     TEXT NOT NULL DEFAULT '',
    narrative_by  TEXT NOT NULL DEFAULT ''
);
