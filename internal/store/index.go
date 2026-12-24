package store

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5/pgconn"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/YO-WHATS-UP2/goverity/internal/ingest/index"
)

// Cursor returns the stored resume point for an ingest feed.
func (s *Store) Cursor(ctx context.Context, feed string) (time.Time, bool, error) {
	var ts time.Time
	err := s.Pool.QueryRow(ctx, "SELECT cursor_ts FROM ingest_state WHERE feed = $1", feed).Scan(&ts)
	if errors.Is(err, pgx.ErrNoRows) {
		return time.Time{}, false, nil
	}
	return ts, err == nil, err
}

// Apply bulk-loads index entries and moves the feed cursor, all in one
// transaction, so a crash never loses or skips entries.
//
// Rows go into a temporary staging table with COPY (one round trip for
// thousands of rows), then two set-based INSERT ... SELECT statements
// add new modules and versions. ON CONFLICT DO NOTHING makes it
// idempotent: overlapping pages and re-runs are harmless.
func (s *Store) Apply(ctx context.Context, feed string, entries []index.Entry, next time.Time) (int64, error) {
	// Concurrent backfill shards can still collide on the same rows; the
	// batch is idempotent, so a deadlock victim simply runs again.
	for attempt := 1; ; attempt++ {
		added, err := s.apply(ctx, feed, entries, next)
		var pe *pgconn.PgError
		if err != nil && attempt < 5 && errors.As(err, &pe) && (pe.Code == "40P01" || pe.Code == "40001") {
			select {
			case <-ctx.Done():
				return 0, ctx.Err()
			case <-time.After(time.Duration(attempt*attempt) * 50 * time.Millisecond):
			}
			continue
		}
		return added, err
	}
}

func (s *Store) apply(ctx context.Context, feed string, entries []index.Entry, next time.Time) (int64, error) {
	var added int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if len(entries) > 0 {
			if _, err := tx.Exec(ctx, `CREATE TEMP TABLE index_stage (
				path text NOT NULL, version text NOT NULL, ts timestamptz NOT NULL
			) ON COMMIT DROP`); err != nil {
				return err
			}
			_, err := tx.CopyFrom(ctx, pgx.Identifier{"index_stage"}, []string{"path", "version", "ts"},
				pgx.CopyFromSlice(len(entries), func(i int) ([]any, error) {
					e := entries[i]
					return []any{e.Path, e.Version, e.Timestamp}, nil
				}))
			if err != nil {
				return err
			}
			// Insert only paths not already known; filtering first avoids
			// burning identity values on conflicts. ORDER BY makes every
			// transaction take unique-index locks in the same order, so
			// concurrent shards don't deadlock on shared new modules.
			if _, err := tx.Exec(ctx, `
				INSERT INTO modules (path, first_seen)
				SELECT s.path, min(s.ts) FROM index_stage s
				WHERE NOT EXISTS (SELECT 1 FROM modules m WHERE m.path = s.path)
				GROUP BY s.path
				ORDER BY s.path
				ON CONFLICT (path) DO NOTHING`); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `
				INSERT INTO module_versions (module_id, version, index_ts)
				SELECT m.id, s.version, min(s.ts)
				FROM index_stage s JOIN modules m ON m.path = s.path
				GROUP BY m.id, s.version
				ORDER BY m.id, s.version
				ON CONFLICT (module_id, version) DO NOTHING`)
			if err != nil {
				return err
			}
			added = tag.RowsAffected()
		}
		_, err := tx.Exec(ctx, `
			INSERT INTO ingest_state (feed, cursor_ts, updated_at) VALUES ($1, $2, now())
			ON CONFLICT (feed) DO UPDATE SET cursor_ts = excluded.cursor_ts, updated_at = now()`,
			feed, next)
		return err
	})
	return added, err
}

// IndexStats summarises the ingested index.
type IndexStats struct {
	Modules, Versions int64
	Cursor            time.Time
	TableBytes        map[string]int64
}

// Stats counts modules and versions and reports on-disk table sizes
// (including indexes and TOAST).
func (s *Store) Stats(ctx context.Context, feed string) (IndexStats, error) {
	st := IndexStats{TableBytes: map[string]int64{}}
	err := s.Pool.QueryRow(ctx, `SELECT
		(SELECT count(*) FROM modules), (SELECT count(*) FROM module_versions)`).Scan(&st.Modules, &st.Versions)
	if err != nil {
		return st, err
	}
	st.Cursor, _, err = s.Cursor(ctx, feed)
	if err != nil {
		return st, err
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT c.relname, pg_total_relation_size(c.oid)
		FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE c.relkind = 'r' AND n.nspname = current_schema()`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var size int64
		if err := rows.Scan(&name, &size); err != nil {
			return st, err
		}
		st.TableBytes[name] = size
	}
	return st, rows.Err()
}
