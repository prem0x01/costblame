-- The newest day each cost source has been checked for spikes. The next check
-- carries on from there, so days that passed while costblame was off are judged
-- too, and a new connection gets its recent past judged.

CREATE TABLE IF NOT EXISTS cost_checks (
    source          TEXT PRIMARY KEY,
    checked_through DATETIME NOT NULL
);

-- What is already here was judged as it came in.
INSERT OR IGNORE INTO cost_checks (source, checked_through)
    SELECT source, MAX(period_start) FROM cost_snapshots GROUP BY source;
