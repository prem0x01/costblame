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

// SpikesWithoutDetails returns flagged periods since then whose breakdown is
// missing, or was read when the total was more than a tenth different. The
// biggest rise comes first.
func (s *Store) SpikesWithoutDetails(ctx context.Context, since time.Time, limit int) ([]models.CostSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT cs.id, cs.collected_at, cs.period_start, cs.period_end,
		       cs.source, cs.service, cs.region, cs.tags,
		       cs.amount_usd, cs.prev_amount_usd, cs.delta_usd, cs.delta_pct,
		       cs.is_anomaly, cs.anomaly_score, cs.granularity
		FROM cost_snapshots cs LEFT JOIN cost_details d ON d.snapshot_id = cs.id
		WHERE cs.is_anomaly = 1 AND cs.period_start >= ?
		  AND (d.snapshot_id IS NULL OR ABS(d.amount_usd - cs.amount_usd) > 0.1 * cs.amount_usd)
		ORDER BY cs.delta_usd DESC, cs.id LIMIT ?`, since.UTC(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSnapshots(rows)
}

// SaveCostDetails stores what a spike was made of. An explanation written from
// older figures is dropped.
func (s *Store) SaveCostDetails(ctx context.Context, snap models.CostSnapshot, parts []models.CostPart, now time.Time) error {
	if parts == nil {
		parts = []models.CostPart{}
	}
	data, err := json.Marshal(parts)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO cost_details (snapshot_id, amount_usd, fetched_at, parts) VALUES (?,?,?,?)
		ON CONFLICT(snapshot_id) DO UPDATE SET amount_usd = excluded.amount_usd, fetched_at = excluded.fetched_at,
			parts = excluded.parts, narrative = '', narrative_by = ''`,
		snap.ID.String(), snap.AmountUSD, now.UTC(), string(data))
	return err
}

// CostDetails returns what is known about a spike; the zero value if nothing is.
func (s *Store) CostDetails(ctx context.Context, id uuid.UUID) (models.CostDetails, error) {
	var d models.CostDetails
	var parts string
	err := s.db.QueryRowContext(ctx, `SELECT parts, narrative, narrative_by FROM cost_details WHERE snapshot_id = ?`, id.String()).
		Scan(&parts, &d.Narrative.Text, &d.Narrative.By)
	if errors.Is(err, sql.ErrNoRows) {
		return d, nil
	} else if err != nil {
		return d, err
	}
	return d, json.Unmarshal([]byte(parts), &d.Parts)
}

// SetSpikeNarrative replaces the explanation written for a spike that has details.
func (s *Store) SetSpikeNarrative(ctx context.Context, id uuid.UUID, n models.Narrative) error {
	res, err := s.db.ExecContext(ctx, `UPDATE cost_details SET narrative = ?, narrative_by = ? WHERE snapshot_id = ?`, n.Text, n.By, id.String())
	if err != nil {
		return err
	}
	if c, err := res.RowsAffected(); err == nil && c == 0 {
		return sql.ErrNoRows
	}
	return nil
}
