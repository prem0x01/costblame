package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/pkg/models"
)

// QueueAlert stores an alert with one pending delivery per destination. It
// returns false, and changes nothing, if an alert with this ID already exists.
func (s *Store) QueueAlert(ctx context.Context, a models.Alert, destinations []string, now time.Time) (bool, error) {
	data, err := json.Marshal(a)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }() // a no-op (sql.ErrTxDone) after a successful Commit
	now = now.UTC()
	res, err := tx.ExecContext(ctx, `INSERT INTO alerts (id, kind, data, created_at) VALUES (?,?,?,?) ON CONFLICT(id) DO NOTHING`,
		a.ID, string(a.Kind), string(data), now)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	for _, d := range destinations {
		if _, err := tx.ExecContext(ctx, `INSERT INTO alert_deliveries (alert_id, destination, next_attempt_at, updated_at) VALUES (?,?,?,?)`,
			a.ID, d, now, now); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// AlertsSince returns the alerts raised at or after since, oldest first.
func (s *Store) AlertsSince(ctx context.Context, since time.Time) ([]models.Alert, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT data FROM alerts WHERE created_at >= ? ORDER BY created_at, id`, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.Alert
	for rows.Next() {
		var data string
		var a models.Alert
		if err := rows.Scan(&data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &a); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

const deliverySelect = `
	SELECT a.data, a.created_at, d.destination, d.state, d.attempts, d.updated_at, d.last_error
	FROM alert_deliveries d JOIN alerts a ON a.id = d.alert_id `

func scanDeliveries(rows *sql.Rows) ([]models.AlertDelivery, error) {
	defer rows.Close()
	var out []models.AlertDelivery
	for rows.Next() {
		var d models.AlertDelivery
		var data string
		if err := rows.Scan(&data, &d.CreatedAt, &d.Destination, &d.State, &d.Attempts, &d.UpdatedAt, &d.LastError); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(data), &d.Alert); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// DueDeliveries returns the pending deliveries whose next try is due, oldest
// alert first.
func (s *Store) DueDeliveries(ctx context.Context, now time.Time) ([]models.AlertDelivery, error) {
	rows, err := s.db.QueryContext(ctx, deliverySelect+`
		WHERE d.state = 'pending' AND d.next_attempt_at <= ? ORDER BY a.created_at, a.id LIMIT 200`, now.UTC())
	if err != nil {
		return nil, err
	}
	return scanDeliveries(rows)
}

// UpdateDelivery records the outcome of a try. next matters only while the
// delivery is still pending.
func (s *Store) UpdateDelivery(ctx context.Context, d models.AlertDelivery, next time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE alert_deliveries SET state = ?, attempts = ?, next_attempt_at = ?, updated_at = ?, last_error = ?
		WHERE alert_id = ? AND destination = ?`,
		string(d.State), d.Attempts, next.UTC(), d.UpdatedAt.UTC(), d.LastError, d.Alert.ID, d.Destination)
	return err
}

// RetryDeliveriesNow makes every pending delivery due at once.
func (s *Store) RetryDeliveriesNow(ctx context.Context, now time.Time) error {
	_, err := s.db.ExecContext(ctx, `UPDATE alert_deliveries SET next_attempt_at = ? WHERE state = 'pending'`, now.UTC())
	return err
}

// RecentAlerts returns the newest alerts with their deliveries, up to limit.
func (s *Store) RecentAlerts(ctx context.Context, limit int) ([]models.AlertRecord, error) {
	rows, err := s.db.QueryContext(ctx, deliverySelect+`
		WHERE a.id IN (SELECT id FROM alerts ORDER BY created_at DESC, id DESC LIMIT ?)
		ORDER BY a.created_at DESC, a.id DESC, d.destination`, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	ds, err := scanDeliveries(rows)
	if err != nil {
		return nil, err
	}
	var out []models.AlertRecord
	for _, d := range ds {
		if n := len(out); n == 0 || out[n-1].Alert.ID != d.Alert.ID {
			out = append(out, models.AlertRecord{Alert: d.Alert, CreatedAt: d.CreatedAt})
		}
		r := &out[len(out)-1]
		r.Deliveries = append(r.Deliveries, d)
	}
	return out, nil
}

// FlaggedDays returns the days flagged as spikes from since on, oldest first.
func (s *Store) FlaggedDays(ctx context.Context, since time.Time) ([]models.FlaggedDay, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT cs.id, cs.period_start, cs.period_end, cs.source, cs.service, cs.region,
		       cs.amount_usd, cs.prev_amount_usd, cs.delta_usd, cs.delta_pct, cs.anomaly_score, cs.granularity, cs.scored_at,
		       (SELECT COUNT(*) FROM blame_edges be WHERE be.cost_snapshot_id = cs.id),
		       (SELECT COUNT(*) FROM blame_edges be WHERE be.cost_snapshot_id = cs.id AND be.status <> 'pending'),
		       EXISTS (SELECT 1 FROM spike_closures sc WHERE sc.snapshot_id = cs.id)
		FROM cost_snapshots cs
		WHERE cs.is_anomaly = 1 AND cs.period_start >= ?
		ORDER BY cs.period_start, cs.service`, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.FlaggedDay
	for rows.Next() {
		var d models.FlaggedDay
		var id, gran string
		var scored sql.NullTime
		if err := rows.Scan(&id, &d.PeriodStart, &d.PeriodEnd, &d.Source, &d.Service, &d.Region,
			&d.AmountUSD, &d.PrevAmountUSD, &d.DeltaUSD, &d.DeltaPct, &d.AnomalyScore, &gran, &scored,
			&d.Suspects, &d.Decided, &d.Closed); err != nil {
			return nil, err
		}
		if d.ID, err = uuid.Parse(id); err != nil {
			return nil, err
		}
		d.IsAnomaly, d.Granularity = true, models.Granularity(gran)
		if scored.Valid {
			d.ScoredAt = scored.Time
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// LatestCostDay returns the newest billing day on record and when it was last
// read; ok is false when there is none.
func (s *Store) LatestCostDay(ctx context.Context) (day, readAt time.Time, ok bool, err error) {
	err = s.db.QueryRowContext(ctx, `
		SELECT period_start, collected_at FROM cost_snapshots
		ORDER BY period_start DESC, collected_at DESC LIMIT 1`).Scan(&day, &readAt)
	if errors.Is(err, sql.ErrNoRows) {
		return day, readAt, false, nil
	}
	return day.UTC(), readAt.UTC(), err == nil, err
}
