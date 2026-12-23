-- Alerts that were raised, and their delivery to each destination.
--
-- Delivery is tracked per destination: before this, one failing destination made
-- every other one receive the same alert again on each retry.

CREATE TABLE alerts (
    id         TEXT PRIMARY KEY,
    kind       TEXT NOT NULL,
    data       TEXT NOT NULL,      -- models.Alert as JSON
    created_at DATETIME NOT NULL
);

CREATE INDEX idx_alerts_created ON alerts (created_at);

CREATE TABLE alert_deliveries (
    alert_id        TEXT NOT NULL REFERENCES alerts(id) ON DELETE CASCADE,
    destination     TEXT NOT NULL,             -- slack, email, webhook
    state           TEXT NOT NULL DEFAULT 'pending',
    attempts        INTEGER NOT NULL DEFAULT 0,
    next_attempt_at DATETIME NOT NULL,
    updated_at      DATETIME NOT NULL,
    last_error      TEXT NOT NULL DEFAULT '',
    PRIMARY KEY (alert_id, destination)
);

CREATE INDEX idx_alert_deliveries_due ON alert_deliveries (state, next_attempt_at);
