package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// GetSettings returns a section's stored JSON, and whether it exists.
func (s *Store) GetSettings(ctx context.Context, section string) (string, bool, error) {
	var data string
	err := s.db.QueryRowContext(ctx, `SELECT data FROM settings WHERE section = ?`, section).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return data, err == nil, err
}

// PutSettings stores a section, replacing any previous value.
func (s *Store) PutSettings(ctx context.Context, section, data, updatedBy string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (section, data, updated_by, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(section) DO UPDATE SET data = excluded.data, updated_by = excluded.updated_by, updated_at = excluded.updated_at`,
		section, data, updatedBy, at.UTC())
	return err
}

// DeleteSettings removes a section.
func (s *Store) DeleteSettings(ctx context.Context, section string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM settings WHERE section = ?`, section)
	return err
}

// RecordDelivery notes that source received a delivery that passed its
// signature or token check.
func (s *Store) RecordDelivery(ctx context.Context, source string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO source_deliveries (source, last_verified_at, total) VALUES (?, ?, 1)
		ON CONFLICT(source) DO UPDATE SET last_verified_at = excluded.last_verified_at, total = total + 1`,
		source, at.UTC())
	return err
}

// LastDelivery returns when source last received a verified delivery.
func (s *Store) LastDelivery(ctx context.Context, source string) (time.Time, bool, error) {
	var t time.Time
	err := s.db.QueryRowContext(ctx, `SELECT last_verified_at FROM source_deliveries WHERE source = ?`, source).Scan(&t)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return t.UTC(), err == nil, err
}
