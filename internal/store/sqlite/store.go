// Package sqlite implements the store.Store interface using SQLite via
// the mattn/go-sqlite3 driver. It embeds the migration SQL files so the
// binary is fully self-contained.
package sqlite

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	_ "github.com/mattn/go-sqlite3"

	"github.com/prem0x01/costblame/pkg/models"
)

//go:embed migrations/*.sql
var migrationsFS embed.FS

// Store is the SQLite-backed implementation of store.Store.
type Store struct {
	db *sql.DB
}

// New opens a SQLite database at the given DSN and applies pending migrations.
func New(dsn string) (*Store, error) {
	db, err := sql.Open("sqlite3", dsn+"?_journal_mode=WAL&_foreign_keys=on")
	if err != nil {
		return nil, fmt.Errorf("opening sqlite: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite WAL supports one writer
	s := &Store{db: db}
	return s, nil
}

func (s *Store) Migrate(ctx context.Context) error {
	entries, err := migrationsFS.ReadDir("migrations")
	if err != nil {
		return err
	}

	// Ensure the migrations tracking table exists before anything else.
	if _, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    TEXT PRIMARY KEY,
			applied_at DATETIME NOT NULL
		)`); err != nil {
		return fmt.Errorf("creating migrations table: %w", err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		version := entry.Name()

		var existing string
		err := s.db.QueryRowContext(ctx, `SELECT version FROM schema_migrations WHERE version = ?`, version).Scan(&existing)
		if err == nil {
			continue // already applied
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("checking migration %s: %w", version, err)
		}

		body, err := migrationsFS.ReadFile("migrations/" + version)
		if err != nil {
			return err
		}

		// Apply the migration and record it in one transaction, so a failure
		// leaves the schema exactly as it was and the migration can be retried.
		if err := s.applyMigration(ctx, version, string(body)); err != nil {
			return err
		}
	}
	return nil
}

// applyMigration runs one migration file and records it atomically. SQLite DDL
// is transactional, so a failing statement rolls back the whole file. Migration
// files must not contain their own BEGIN/COMMIT.
func (s *Store) applyMigration(ctx context.Context, version, body string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("applying migration %s: %w", version, err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op (sql.ErrTxDone) after a successful Commit

	if _, err := tx.ExecContext(ctx, body); err != nil {
		return fmt.Errorf("applying migration %s: %w", version, err)
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
		version, time.Now().UTC()); err != nil {
		return fmt.Errorf("recording migration %s: %w", version, err)
	}
	return tx.Commit()
}

func (s *Store) Close() error { return s.db.Close() }

// --- CostSnapshot ---

func (s *Store) SaveCostSnapshot(ctx context.Context, snap models.CostSnapshot) error {
	return s.SaveCostSnapshots(ctx, []models.CostSnapshot{snap})
}

func (s *Store) SaveCostSnapshots(ctx context.Context, snaps []models.CostSnapshot) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op (sql.ErrTxDone) after a successful Commit

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO cost_snapshots
			(id, collected_at, period_start, period_end, source, service, region,
			 tags, amount_usd, prev_amount_usd, delta_usd, delta_pct,
			 is_anomaly, anomaly_score, granularity)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			collected_at    = excluded.collected_at,
			tags            = excluded.tags,
			amount_usd      = excluded.amount_usd,
			prev_amount_usd = excluded.prev_amount_usd,
			delta_usd       = excluded.delta_usd,
			delta_pct       = excluded.delta_pct,
			is_anomaly      = excluded.is_anomaly,
			anomaly_score   = excluded.anomaly_score`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, snap := range snaps {
		tags, err := json.Marshal(snap.Tags)
		if err != nil {
			return err
		}
		_, err = stmt.ExecContext(ctx,
			snap.ID.String(), snap.CollectedAt, snap.PeriodStart, snap.PeriodEnd,
			snap.Source, snap.Service, snap.Region, string(tags),
			snap.AmountUSD, snap.PrevAmountUSD, snap.DeltaUSD, snap.DeltaPct,
			boolToInt(snap.IsAnomaly), snap.AnomalyScore, string(snap.Granularity),
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SaveCostHistory stores the days before the one being checked, so a new
// connection has a trend to show at once. It can add a spike but never take one
// away: a row that was already judged a spike keeps its verdict and figures. Other
// existing rows get the refreshed amounts, since a billing API keeps settling
// recent days for a while.
func (s *Store) SaveCostHistory(ctx context.Context, snaps []models.CostSnapshot) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op (sql.ErrTxDone) after a successful Commit

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO cost_snapshots
			(id, collected_at, period_start, period_end, source, service, region,
			 tags, amount_usd, prev_amount_usd, delta_usd, delta_pct,
			 is_anomaly, anomaly_score, granularity)
		VALUES (?,?,?,?,?,?,?,'{}',?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			amount_usd      = excluded.amount_usd,
			prev_amount_usd = excluded.prev_amount_usd,
			delta_usd       = excluded.delta_usd,
			delta_pct       = excluded.delta_pct,
			is_anomaly      = excluded.is_anomaly,
			anomaly_score   = excluded.anomaly_score
		WHERE cost_snapshots.is_anomaly = 0`)
	if err != nil {
		return err
	}
	defer stmt.Close()
	for _, snap := range snaps {
		if _, err := stmt.ExecContext(ctx,
			snap.ID.String(), snap.CollectedAt, snap.PeriodStart, snap.PeriodEnd,
			snap.Source, snap.Service, snap.Region,
			snap.AmountUSD, snap.PrevAmountUSD, snap.DeltaUSD, snap.DeltaPct,
			boolToInt(snap.IsAnomaly), snap.AnomalyScore, string(snap.Granularity),
		); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// SpendSince returns every service's spend per billing period starting at or
// after from, oldest first.
func (s *Store) SpendSince(ctx context.Context, from time.Time) ([]models.ServiceDay, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT period_start, service, amount_usd, is_anomaly
		FROM cost_snapshots WHERE period_start >= ?
		ORDER BY period_start, service`, from.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []models.ServiceDay
	for rows.Next() {
		var d models.ServiceDay
		var spike int
		if err := rows.Scan(&d.Day, &d.Service, &d.USD, &spike); err != nil {
			return nil, err
		}
		d.Day, d.Spike = d.Day.UTC(), spike == 1
		out = append(out, d)
	}
	return out, rows.Err()
}

func (s *Store) UnblamedAnomalies(ctx context.Context) ([]models.CostSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT cs.id, cs.collected_at, cs.period_start, cs.period_end,
		       cs.source, cs.service, cs.region, cs.tags,
		       cs.amount_usd, cs.prev_amount_usd, cs.delta_usd, cs.delta_pct,
		       cs.is_anomaly, cs.anomaly_score, cs.granularity
		FROM cost_snapshots cs
		LEFT JOIN blame_edges be ON be.cost_snapshot_id = cs.id
		WHERE cs.is_anomaly = 1 AND be.id IS NULL
		ORDER BY cs.period_start DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSnapshots(rows)
}

// Default and maximum page sizes for the list queries.
const (
	defaultListLimit = 100
	maxListLimit     = 500
)

func clampLimit(n int) int {
	switch {
	case n <= 0:
		return defaultListLimit
	case n > maxListLimit:
		return maxListLimit
	}
	return n
}

// placeholders returns "?,?,?" for n values.
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

// anomalyStateQuery selects every anomaly with its edge counts and derived
// state. The CASE mirrors models.StateOf (a test keeps them in agreement), but
// lives in SQL so filtering by state and paging stay in the database instead
// of loading every anomaly into memory.
const anomalyStateQuery = `
	SELECT id, collected_at, period_start, period_end, source, service, region, tags,
	       amount_usd, prev_amount_usd, delta_usd, delta_pct, is_anomaly, anomaly_score, granularity,
	       pending, resolved, confirmed, dismissed, top_score,
	       CASE WHEN confirmed > 0 THEN 'confirmed'
	            WHEN closed        THEN 'closed'
	            WHEN resolved  > 0 THEN 'resolved'
	            WHEN pending   > 0 THEN 'candidates'
	            WHEN dismissed > 0 THEN 'dismissed'
	            ELSE 'unblamed' END AS state
	FROM (
		SELECT cs.id, cs.collected_at, cs.period_start, cs.period_end, cs.source, cs.service,
		       cs.region, cs.tags, cs.amount_usd, cs.prev_amount_usd, cs.delta_usd, cs.delta_pct,
		       cs.is_anomaly, cs.anomaly_score, cs.granularity,
		       COALESCE(SUM(be.status = 'pending'), 0)   AS pending,
		       COALESCE(SUM(be.status = 'resolved'), 0)  AS resolved,
		       COALESCE(SUM(be.status = 'confirmed'), 0) AS confirmed,
		       COALESCE(SUM(be.status = 'dismissed'), 0) AS dismissed,
		       COALESCE(MAX(CASE WHEN be.status <> 'dismissed' THEN be.confidence_score END),
		                MAX(be.confidence_score), 0) AS top_score,
		       EXISTS (SELECT 1 FROM spike_closures sc WHERE sc.snapshot_id = cs.id) AS closed
		FROM cost_snapshots cs
		LEFT JOIN blame_edges be ON be.cost_snapshot_id = cs.id
		WHERE cs.is_anomaly = 1
		GROUP BY cs.id
	)`

// ListAnomalies returns anomalies with their state and candidate counts,
// newest first, optionally filtered by state. Unlike UnblamedAnomalies it also
// returns anomalies that have candidates (most of them), so none vanish once
// they have been scored.
func (s *Store) ListAnomalies(ctx context.Context, f models.AnomalyFilter) ([]models.AnomalySummary, error) {
	q := "SELECT * FROM (" + anomalyStateQuery + ")"
	var args []any
	var where []string
	if len(f.States) > 0 {
		where = append(where, "state IN ("+placeholders(len(f.States))+")")
		for _, st := range f.States {
			args = append(args, string(st))
		}
	}
	if f.Service != "" {
		where, args = append(where, "service = ?"), append(args, f.Service)
	}
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	q += " ORDER BY period_start DESC, id LIMIT ? OFFSET ?"
	args = append(args, clampLimit(f.Limit), max(f.Offset, 0))

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []models.AnomalySummary
	for rows.Next() {
		var a models.AnomalySummary
		var id, gran, tagsJSON, state string
		var isAnomaly int
		if err := rows.Scan(&id, &a.CollectedAt, &a.PeriodStart, &a.PeriodEnd,
			&a.Source, &a.Service, &a.Region, &tagsJSON,
			&a.AmountUSD, &a.PrevAmountUSD, &a.DeltaUSD, &a.DeltaPct,
			&isAnomaly, &a.AnomalyScore, &gran,
			&a.Edges.Pending, &a.Edges.Resolved, &a.Edges.Confirmed, &a.Edges.Dismissed, &a.TopScore,
			&state); err != nil {
			return nil, err
		}
		a.ID, _ = uuid.Parse(id)
		a.IsAnomaly = isAnomaly == 1
		a.Granularity = models.Granularity(gran)
		a.State = models.AnomalyState(state)
		_ = json.Unmarshal([]byte(tagsJSON), &a.Tags)
		out = append(out, a)
	}
	return out, rows.Err()
}

// AnomalyStateCounts returns how many anomalies are in each state, computed in
// the database so the figures are exact however many there are.
func (s *Store) AnomalyStateCounts(ctx context.Context) (map[models.AnomalyState]int, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT state, COUNT(*) FROM ("+anomalyStateQuery+") GROUP BY state")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[models.AnomalyState]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[models.AnomalyState(st)] = n
	}
	return out, rows.Err()
}

// CostSnapshotByID returns one snapshot, or sql.ErrNoRows.
func (s *Store) CostSnapshotByID(ctx context.Context, id uuid.UUID) (*models.CostSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, collected_at, period_start, period_end,
		       source, service, region, tags,
		       amount_usd, prev_amount_usd, delta_usd, delta_pct,
		       is_anomaly, anomaly_score, granularity
		FROM cost_snapshots WHERE id = ?`, id.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	snaps, err := scanSnapshots(rows)
	if err != nil {
		return nil, err
	}
	if len(snaps) == 0 {
		return nil, sql.ErrNoRows
	}
	return &snaps[0], nil
}

func (s *Store) UnscoredAnomalies(ctx context.Context) ([]models.CostSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, collected_at, period_start, period_end,
		       source, service, region, tags,
		       amount_usd, prev_amount_usd, delta_usd, delta_pct,
		       is_anomaly, anomaly_score, granularity
		FROM cost_snapshots
		WHERE is_anomaly = 1 AND scored_at IS NULL
		  AND id NOT IN (SELECT snapshot_id FROM spike_closures)
		ORDER BY period_start DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSnapshots(rows)
}

// RecentlyScoredAnomalies returns anomalies the engine first scored at or after
// since. The engine re-scores these so a deploy or enrichment that arrives after
// the first pass is still considered.
func (s *Store) RecentlyScoredAnomalies(ctx context.Context, since time.Time) ([]models.CostSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, collected_at, period_start, period_end,
		       source, service, region, tags,
		       amount_usd, prev_amount_usd, delta_usd, delta_pct,
		       is_anomaly, anomaly_score, granularity
		FROM cost_snapshots
		WHERE is_anomaly = 1 AND scored_at IS NOT NULL AND scored_at >= ?
		  AND id NOT IN (SELECT snapshot_id FROM spike_closures)
		ORDER BY period_start DESC`, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSnapshots(rows)
}

func (s *Store) MarkAnomalyScored(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE cost_snapshots SET scored_at = ? WHERE id = ?`,
		time.Now().UTC(), id.String())
	return err
}

func (s *Store) CostSnapshotsByService(ctx context.Context, service string, from, to time.Time) ([]models.CostSnapshot, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, collected_at, period_start, period_end,
		       source, service, region, tags,
		       amount_usd, prev_amount_usd, delta_usd, delta_pct,
		       is_anomaly, anomaly_score, granularity
		FROM cost_snapshots
		WHERE service = ? AND period_start >= ? AND period_start < ?
		ORDER BY period_start ASC`, service, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanSnapshots(rows)
}

// --- DeployEvent ---

// UpsertDeployEvent inserts a deploy event, or merges it into the existing row
// with the same ID. Merging only ever fills blanks (and unions the inferred
// services): a value already stored is never overwritten, so enrichment is additive and the order events arrive in
// (raw before enriched, or two workflows for one commit) does not matter. The
// one exception is occurred_at, which keeps the EARLIEST time — the first
// moment the code landed. Moving it forward would let a nightly scheduled run
// on an old commit make a days-old change look like a fresh deploy.
func (s *Store) UpsertDeployEvent(ctx context.Context, e models.DeployEvent) error {
	labels := jsonStrings(e.PRLabels)
	files := jsonStrings(e.ChangedFiles)
	services := jsonStrings(e.InferredServices)
	raw := e.RawPayload
	if raw == nil {
		raw = []byte("{}")
	}

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO deploy_events
			(id, occurred_at, source, repository, branch, commit_sha,
			 pr_number, pr_title, pr_author, pr_team, pr_labels,
			 changed_files, inferred_services, environment, status, raw_payload)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET
			occurred_at       = MIN(deploy_events.occurred_at, excluded.occurred_at),
			repository        = COALESCE(NULLIF(deploy_events.repository, ''), excluded.repository),
			branch            = COALESCE(NULLIF(deploy_events.branch, ''), excluded.branch),
			commit_sha        = COALESCE(NULLIF(deploy_events.commit_sha, ''), excluded.commit_sha),
			pr_number         = CASE WHEN deploy_events.pr_number = 0 THEN excluded.pr_number ELSE deploy_events.pr_number END,
			pr_title          = COALESCE(NULLIF(deploy_events.pr_title, ''), excluded.pr_title),
			pr_author         = COALESCE(NULLIF(deploy_events.pr_author, ''), excluded.pr_author),
			pr_team           = COALESCE(NULLIF(deploy_events.pr_team, ''), excluded.pr_team),
			pr_labels         = CASE WHEN deploy_events.pr_labels IN ('', '[]', 'null') THEN excluded.pr_labels ELSE deploy_events.pr_labels END,
			changed_files     = CASE WHEN deploy_events.changed_files IN ('', '[]', 'null') THEN excluded.changed_files ELSE deploy_events.changed_files END,
			-- Services are evidence, and different sources add different evidence (a
			-- repository rule at ingestion, files after enrichment), so they are
			-- merged as a union rather than first-writer-wins.
			inferred_services = CASE
				WHEN deploy_events.inferred_services IN ('', '[]', 'null') THEN excluded.inferred_services
				WHEN excluded.inferred_services IN ('', '[]', 'null') THEN deploy_events.inferred_services
				ELSE (SELECT json_group_array(value) FROM (
					SELECT value FROM json_each(deploy_events.inferred_services)
					UNION
					SELECT value FROM json_each(excluded.inferred_services)
					ORDER BY value))
			END,
			environment       = CASE WHEN deploy_events.environment IN ('', 'unknown') THEN excluded.environment ELSE deploy_events.environment END,
			raw_payload       = CASE WHEN deploy_events.raw_payload IN ('', '{}') THEN excluded.raw_payload ELSE deploy_events.raw_payload END`,
		// UTC so the text comparison behind MIN() and DeploysBetween() is
		// consistent no matter which offset a source reported.
		e.ID.String(), e.OccurredAt.UTC(), string(e.Source), e.Repository, e.Branch, e.CommitSHA,
		e.PRNumber, e.PRTitle, e.PRAuthor, e.PRTeam, string(labels),
		string(files), string(services), e.Environment, string(e.Status), string(raw),
	)
	return err
}

func (s *Store) DeploysBetween(ctx context.Context, from, to time.Time) ([]models.DeployEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, occurred_at, source, repository, branch, commit_sha,
		       pr_number, pr_title, pr_author, pr_team, pr_labels,
		       changed_files, inferred_services, environment, status, raw_payload
		FROM deploy_events
		WHERE occurred_at >= ? AND occurred_at <= ?
		ORDER BY occurred_at DESC`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDeployEvents(rows)
}

// RecentDeploys returns the newest deploy events, up to limit.
func (s *Store) RecentDeploys(ctx context.Context, limit int) ([]models.DeployEvent, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, occurred_at, source, repository, branch, commit_sha,
		       pr_number, pr_title, pr_author, pr_team, pr_labels,
		       changed_files, inferred_services, environment, status, raw_payload
		FROM deploy_events
		ORDER BY occurred_at DESC, id LIMIT ?`, clampLimit(limit))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDeployEvents(rows)
}

// DeployCount returns how many deploys have been received.
func (s *Store) DeployCount(ctx context.Context) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM deploy_events`).Scan(&n)
	return n, err
}

// --- BlameEdge ---

// SaveBlameEdges writes edges in one transaction and is idempotent: an edge is
// identified by its (cost snapshot, deploy) pair. A pair that already exists is
// left alone if a human or the alert path has moved it past "pending"; a
// still-pending edge is refreshed with the new score, factors and (if it is
// being promoted) status and narrative. That lets a later scoring pass improve a
// stale candidate (say, after PR enrichment arrives) without ever overwriting a
// reviewed or already-alerted edge, or creating a duplicate.
func (s *Store) SaveBlameEdges(ctx context.Context, edges []models.BlameEdge) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }() // a no-op (sql.ErrTxDone) after a successful Commit

	stmt, err := tx.PrepareContext(ctx, `
		INSERT INTO blame_edges
			(id, cost_snapshot_id, deploy_event_id, confidence_score,
			 confidence_factors, narrative, narrative_by, status, created_at)
		VALUES (?,?,?,?,?,?,?,?,?)
		ON CONFLICT(cost_snapshot_id, deploy_event_id) DO UPDATE SET
			confidence_score   = excluded.confidence_score,
			confidence_factors = excluded.confidence_factors,
			narrative          = CASE WHEN excluded.narrative != '' THEN excluded.narrative ELSE blame_edges.narrative END,
			narrative_by       = CASE WHEN excluded.narrative != '' THEN excluded.narrative_by ELSE blame_edges.narrative_by END,
			status             = excluded.status
		WHERE blame_edges.status = 'pending'`)
	if err != nil {
		return err
	}
	defer stmt.Close()

	for _, e := range edges {
		factors, err := json.Marshal(e.ConfidenceFactors)
		if err != nil {
			return err
		}
		_, err = stmt.ExecContext(ctx,
			e.ID.String(), e.CostSnapshotID.String(), e.DeployEventID.String(),
			e.ConfidenceScore, string(factors), e.Narrative, e.NarrativeBy, string(e.Status), e.CreatedAt.UTC(),
		)
		if err != nil {
			return err
		}
	}
	return tx.Commit()
}

// UnalertedEdges returns resolved edges whose alert has not been delivered yet
// and that were created at or after since. It is the alert outbox: the engine
// delivers these and calls MarkEdgeAlerted on success, so a failed delivery is
// retried on the next cycle instead of being lost.
func (s *Store) UnalertedEdges(ctx context.Context, since time.Time) ([]models.BlameEdge, error) {
	rows, err := s.db.QueryContext(ctx, blameEdgeSelectJoined+`
		WHERE be.status = 'resolved' AND be.alerted_at IS NULL AND be.created_at >= ?
		ORDER BY be.created_at ASC`, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBlameEdgesWithJoins(rows)
}

// MarkEdgeAlerted records that an edge's alert was delivered.
func (s *Store) MarkEdgeAlerted(ctx context.Context, id uuid.UUID) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE blame_edges SET alerted_at = ? WHERE id = ?`, time.Now().UTC(), id.String())
	return err
}

func (s *Store) BlameEdgeByID(ctx context.Context, id uuid.UUID) (*models.BlameEdge, error) {
	rows, err := s.db.QueryContext(ctx, blameEdgeSelectJoined+`
		WHERE be.id = ?`, id.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	edges, err := scanBlameEdgesWithJoins(rows)
	if err != nil {
		return nil, err
	}
	if len(edges) == 0 {
		return nil, sql.ErrNoRows
	}
	return &edges[0], nil
}

func (s *Store) UpdateBlameStatus(ctx context.Context, id uuid.UUID, status models.BlameStatus) error {
	res, err := s.db.ExecContext(ctx,
		`UPDATE blame_edges SET status = ? WHERE id = ?`,
		string(status), id.String())
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

func (s *Store) BlameEdgesBySnapshot(ctx context.Context, snapshotID uuid.UUID) ([]models.BlameEdge, error) {
	rows, err := s.db.QueryContext(ctx, blameEdgeSelectJoined+`
		WHERE be.cost_snapshot_id = ?
		ORDER BY be.confidence_score DESC`, snapshotID.String())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBlameEdgesWithJoins(rows)
}

func (s *Store) RecentBlameEdges(ctx context.Context, limit int) ([]models.BlameEdge, error) {
	rows, err := s.db.QueryContext(ctx, blameEdgeSelectJoined+`
		WHERE be.status IN ('resolved','confirmed')
		ORDER BY be.created_at DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBlameEdgesWithJoins(rows)
}

// ListBlameEdges returns edges newest first, optionally filtered by status. It
// is what the UI and API use so that pending (medium-confidence) edges, the
// common case, are reachable; RecentBlameEdges keeps its resolved/confirmed
// meaning for the report command and the TUI.
func (s *Store) ListBlameEdges(ctx context.Context, f models.BlameEdgeFilter) ([]models.BlameEdge, error) {
	q := blameEdgeSelectJoined
	var args []any
	if len(f.Statuses) > 0 {
		q += " WHERE be.status IN (" + placeholders(len(f.Statuses)) + ")"
		for _, st := range f.Statuses {
			args = append(args, string(st))
		}
	}
	q += " ORDER BY be.created_at DESC, be.confidence_score DESC, be.id LIMIT ? OFFSET ?"
	args = append(args, clampLimit(f.Limit), max(f.Offset, 0))

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBlameEdgesWithJoins(rows)
}

// BlameStatusCounts returns the number of edges in each status.
func (s *Store) BlameStatusCounts(ctx context.Context) (map[models.BlameStatus]int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM blame_edges GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[models.BlameStatus]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[models.BlameStatus(st)] = n
	}
	return out, rows.Err()
}

func (s *Store) ConfirmedBlameCount(ctx context.Context, author, service string) (int, error) {
	var count int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM blame_edges be
		JOIN deploy_events de ON de.id = be.deploy_event_id
		JOIN cost_snapshots cs ON cs.id = be.cost_snapshot_id
		WHERE de.pr_author = ? AND cs.service = ? AND be.status = 'confirmed'`,
		author, service,
	).Scan(&count)
	return count, err
}

// --- scan helpers ---

func scanSnapshots(rows *sql.Rows) ([]models.CostSnapshot, error) {
	var snaps []models.CostSnapshot
	for rows.Next() {
		var s models.CostSnapshot
		var id, gran, tagsJSON string
		var isAnomaly int
		if err := rows.Scan(&id, &s.CollectedAt, &s.PeriodStart, &s.PeriodEnd,
			&s.Source, &s.Service, &s.Region, &tagsJSON,
			&s.AmountUSD, &s.PrevAmountUSD, &s.DeltaUSD, &s.DeltaPct,
			&isAnomaly, &s.AnomalyScore, &gran); err != nil {
			return nil, err
		}
		s.ID, _ = uuid.Parse(id)
		s.IsAnomaly = isAnomaly == 1
		s.Granularity = models.Granularity(gran)
		_ = json.Unmarshal([]byte(tagsJSON), &s.Tags)
		snaps = append(snaps, s)
	}
	return snaps, rows.Err()
}

func scanDeployEvents(rows *sql.Rows) ([]models.DeployEvent, error) {
	var events []models.DeployEvent
	for rows.Next() {
		var e models.DeployEvent
		var id, src, labelsJSON, filesJSON, servicesJSON, status string
		var rawPayload []byte
		if err := rows.Scan(&id, &e.OccurredAt, &src, &e.Repository, &e.Branch, &e.CommitSHA,
			&e.PRNumber, &e.PRTitle, &e.PRAuthor, &e.PRTeam, &labelsJSON,
			&filesJSON, &servicesJSON, &e.Environment, &status, &rawPayload); err != nil {
			return nil, err
		}
		e.ID, _ = uuid.Parse(id)
		e.Source = models.DeploySource(src)
		e.Status = models.DeployStatus(status)
		e.RawPayload = rawPayload
		_ = json.Unmarshal([]byte(labelsJSON), &e.PRLabels)
		_ = json.Unmarshal([]byte(filesJSON), &e.ChangedFiles)
		_ = json.Unmarshal([]byte(servicesJSON), &e.InferredServices)
		events = append(events, e)
	}
	return events, rows.Err()
}

// SetNarrative replaces an edge's explanation, whatever its status.
func (s *Store) SetNarrative(ctx context.Context, id uuid.UUID, n models.Narrative) error {
	res, err := s.db.ExecContext(ctx, `UPDATE blame_edges SET narrative = ?, narrative_by = ? WHERE id = ?`, n.Text, n.By, id.String())
	if err != nil {
		return err
	}
	if c, err := res.RowsAffected(); err == nil && c == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// blameEdgeSelectJoined selects a blame edge alongside its cost snapshot and
// deploy event rows, so callers get the denormalized BlameEdge.CostSnapshot /
// BlameEdge.DeployEvent fields populated on read (see models.BlameEdge).
// Callers append a WHERE/ORDER/LIMIT clause.
const blameEdgeSelectJoined = `
	SELECT be.id, be.cost_snapshot_id, be.deploy_event_id, be.confidence_score,
	       be.confidence_factors, be.narrative, be.narrative_by, be.status, be.created_at,
	       be.reviewed_by, be.reviewed_at,
	       cs.collected_at, cs.period_start, cs.period_end, cs.source, cs.service,
	       cs.region, cs.tags, cs.amount_usd, cs.prev_amount_usd, cs.delta_usd,
	       cs.delta_pct, cs.is_anomaly, cs.anomaly_score, cs.granularity,
	       de.occurred_at, de.source, de.repository, de.branch, de.commit_sha,
	       de.pr_number, de.pr_title, de.pr_author, de.pr_team, de.pr_labels,
	       de.changed_files, de.inferred_services, de.environment, de.status, de.raw_payload
	FROM blame_edges be
	JOIN cost_snapshots cs ON cs.id = be.cost_snapshot_id
	JOIN deploy_events de ON de.id = be.deploy_event_id`

func scanBlameEdgesWithJoins(rows *sql.Rows) ([]models.BlameEdge, error) {
	var edges []models.BlameEdge
	for rows.Next() {
		var e models.BlameEdge
		var id, snapshotID, deployID, factorsJSON, status string
		var reviewedAt sql.NullTime

		var snap models.CostSnapshot
		var snapGran, snapTagsJSON string
		var snapIsAnomaly int

		var deploy models.DeployEvent
		var deploySource, deployLabelsJSON, deployFilesJSON, deployServicesJSON, deployStatus string
		var deployRaw []byte

		if err := rows.Scan(
			&id, &snapshotID, &deployID, &e.ConfidenceScore,
			&factorsJSON, &e.Narrative, &e.NarrativeBy, &status, &e.CreatedAt,
			&e.ReviewedBy, &reviewedAt,
			&snap.CollectedAt, &snap.PeriodStart, &snap.PeriodEnd, &snap.Source, &snap.Service,
			&snap.Region, &snapTagsJSON, &snap.AmountUSD, &snap.PrevAmountUSD, &snap.DeltaUSD,
			&snap.DeltaPct, &snapIsAnomaly, &snap.AnomalyScore, &snapGran,
			&deploy.OccurredAt, &deploySource, &deploy.Repository, &deploy.Branch, &deploy.CommitSHA,
			&deploy.PRNumber, &deploy.PRTitle, &deploy.PRAuthor, &deploy.PRTeam, &deployLabelsJSON,
			&deployFilesJSON, &deployServicesJSON, &deploy.Environment, &deployStatus, &deployRaw,
		); err != nil {
			return nil, err
		}

		e.ID, _ = uuid.Parse(id)
		e.CostSnapshotID, _ = uuid.Parse(snapshotID)
		e.DeployEventID, _ = uuid.Parse(deployID)
		e.Status = models.BlameStatus(status)
		if reviewedAt.Valid {
			t := reviewedAt.Time
			e.ReviewedAt = &t
		}
		_ = json.Unmarshal([]byte(factorsJSON), &e.ConfidenceFactors)

		snap.ID = e.CostSnapshotID
		snap.IsAnomaly = snapIsAnomaly == 1
		snap.Granularity = models.Granularity(snapGran)
		_ = json.Unmarshal([]byte(snapTagsJSON), &snap.Tags)
		e.CostSnapshot = &snap

		deploy.ID = e.DeployEventID
		deploy.Source = models.DeploySource(deploySource)
		deploy.Status = models.DeployStatus(deployStatus)
		deploy.RawPayload = deployRaw
		_ = json.Unmarshal([]byte(deployLabelsJSON), &deploy.PRLabels)
		_ = json.Unmarshal([]byte(deployFilesJSON), &deploy.ChangedFiles)
		_ = json.Unmarshal([]byte(deployServicesJSON), &deploy.InferredServices)
		e.DeployEvent = &deploy

		edges = append(edges, e)
	}
	return edges, rows.Err()
}

// jsonStrings encodes a string slice as a JSON array, writing "[]" for nil
// (json.Marshal would produce "null", which the merge logic would then have to
// special-case).
func jsonStrings(v []string) string {
	if v == nil {
		return "[]"
	}
	b, _ := json.Marshal(v)
	return string(b)
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
