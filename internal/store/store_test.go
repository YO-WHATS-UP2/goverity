package store

import (
	"context"
	"fmt"
	"golang.org/x/sync/errgroup"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/YO-WHATS-UP2/goverity/internal/ingest/index"
)

// testStore returns a migrated Store in a fresh schema of the database
// named by GOVERITY_TEST_DB, dropped when the test ends. Tests skip if
// the variable is unset.
func testStore(t *testing.T) *Store {
	t.Helper()
	dsn := os.Getenv("GOVERITY_TEST_DB")
	if dsn == "" {
		t.Skip("GOVERITY_TEST_DB not set")
	}
	ctx := context.Background()
	admin, err := Open(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("test_%d_%d", time.Now().UnixNano(), rand.IntN(1e6))
	if _, err := admin.Pool.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		admin.Pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})

	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	s, err := OpenConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	if _, err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestMigrateIsIdempotent(t *testing.T) {
	s := testStore(t)
	ran, err := s.Migrate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ran) != 0 {
		t.Errorf("second Migrate ran %v", ran)
	}
}

func ts(sec int) time.Time { return time.Date(2020, 1, 1, 0, 0, sec, 0, time.UTC) }

func TestApplyIdempotentAndCursor(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	const feed = "test"

	if _, ok, err := s.Cursor(ctx, feed); err != nil || ok {
		t.Fatalf("fresh cursor: ok=%v err=%v", ok, err)
	}
	batch := []index.Entry{
		{Path: "example.com/a", Version: "v1.0.0", Timestamp: ts(1)},
		{Path: "example.com/a", Version: "v1.1.0", Timestamp: ts(2)},
		{Path: "example.com/b", Version: "v0.1.0", Timestamp: ts(3)},
		{Path: "example.com/b", Version: "v0.1.0", Timestamp: ts(3)}, // duplicate in one batch
	}
	added, err := s.Apply(ctx, feed, batch, ts(3))
	if err != nil {
		t.Fatal(err)
	}
	if added != 3 {
		t.Errorf("added = %d, want 3", added)
	}
	// The next page overlaps at the boundary (since is inclusive).
	added, err = s.Apply(ctx, feed, []index.Entry{
		{Path: "example.com/b", Version: "v0.1.0", Timestamp: ts(3)},
		{Path: "example.com/c", Version: "v2.0.0", Timestamp: ts(4)},
	}, ts(4))
	if err != nil {
		t.Fatal(err)
	}
	if added != 1 {
		t.Errorf("overlap added = %d, want 1", added)
	}
	cur, ok, err := s.Cursor(ctx, feed)
	if err != nil || !ok || !cur.Equal(ts(4)) {
		t.Errorf("cursor = %v, %v, %v", cur, ok, err)
	}
	st, err := s.Stats(ctx, feed)
	if err != nil {
		t.Fatal(err)
	}
	if st.Modules != 3 || st.Versions != 4 {
		t.Errorf("stats = %+v", st)
	}
	if st.TableBytes["module_versions"] == 0 {
		t.Errorf("no size for module_versions: %v", st.TableBytes)
	}

	var firstSeen time.Time
	if err := s.Pool.QueryRow(ctx, "SELECT first_seen FROM modules WHERE path = 'example.com/a'").Scan(&firstSeen); err != nil || !firstSeen.Equal(ts(1)) {
		t.Errorf("first_seen = %v, %v", firstSeen, err)
	}
}

func TestApplyEmptyBatchMovesCursor(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	if _, err := s.Apply(ctx, "f", nil, ts(9)); err != nil {
		t.Fatal(err)
	}
	if cur, ok, _ := s.Cursor(ctx, "f"); !ok || !cur.Equal(ts(9)) {
		t.Errorf("cursor = %v %v", cur, ok)
	}
}

func TestApplyConcurrentOverlap(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	base := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	// Every worker inserts the same n new modules, in a different order.
	// (A guard, not a reproducer: the production deadlock needs the
	// HashAggregate plan Postgres only picks on large tables.)
	const n = 2000
	const workers = 8
	var g errgroup.Group
	for w := 0; w < workers; w++ {
		var batch []index.Entry
		for i := 0; i < n; i++ {
			j := (i*7 + w*3137) % n
			batch = append(batch, index.Entry{Path: fmt.Sprintf("example.com/m%03d", j), Version: fmt.Sprintf("v1.0.%d", w), Timestamp: base.Add(time.Duration(j) * time.Second)})
		}
		if w%2 == 1 {
			slices.Reverse(batch)
		}
		feed := fmt.Sprintf("shard%d", w)
		g.Go(func() error {
			_, err := s.Apply(ctx, feed, batch, base)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		t.Fatal(err)
	}
	st, err := s.Stats(ctx, "shard0")
	if err != nil {
		t.Fatal(err)
	}
	if st.Modules != n || st.Versions != n*workers {
		t.Errorf("modules=%d versions=%d, want %d and %d", st.Modules, st.Versions, n, n*workers)
	}
}
