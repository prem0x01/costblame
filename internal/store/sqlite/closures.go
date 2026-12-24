package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"

	"github.com/prem0x01/costblame/pkg/models"
)

// CloseSpike closes a spike, replacing an earlier closure. It returns
// sql.ErrNoRows if there is no spike with that ID.
func (s *Store) CloseSpike(ctx context.Context, c models.Closure) error {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO spike_closures (snapshot_id, reason, note, closed_by, closed_at)
		SELECT id, ?, ?, ?, ? FROM cost_snapshots WHERE id = ? AND is_anomaly = 1
		ON CONFLICT(snapshot_id) DO UPDATE SET
			reason = excluded.reason, note = excluded.note, closed_by = excluded.closed_by, closed_at = excluded.closed_at`,
		string(c.Reason), c.Note, c.By, c.At.UTC(), c.SnapshotID.String())
	return oneRow(res, err)
}

// ReopenSpike undoes CloseSpike. It returns sql.ErrNoRows if the spike isn't closed.
func (s *Store) ReopenSpike(ctx context.Context, id uuid.UUID) error {
	res, err := s.db.ExecContext(ctx, `DELETE FROM spike_closures WHERE snapshot_id = ?`, id.String())
	return oneRow(res, err)
}

// SpikeClosure returns who closed a spike and why, or nil if it isn't closed.
func (s *Store) SpikeClosure(ctx context.Context, id uuid.UUID) (*models.Closure, error) {
	c := models.Closure{SnapshotID: id}
	err := s.db.QueryRowContext(ctx, `SELECT reason, note, closed_by, closed_at FROM spike_closures WHERE snapshot_id = ?`,
		id.String()).Scan(&c.Reason, &c.Note, &c.By, &c.At)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

func oneRow(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, sql.ErrNoRows)
	}
	return nil
}
