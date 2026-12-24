// Command goverityd is Goverity's long-running service: it ingests the
// module index into PostgreSQL (and, later, runs verification workers
// and the API).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/YO-WHATS-UP2/goverity/internal/ingest/index"
	"github.com/YO-WHATS-UP2/goverity/internal/store"
)

// devDSN matches the local Docker database described in docs/dev.md.
const devDSN = "postgres://goverity:goverity@127.0.0.1:5433/goverity?sslmode=disable"

const indexFeed = "index.golang.org"

const usage = `usage: goverityd <command> [flags]

commands:
  migrate   apply database migrations
  ingest    copy index.golang.org into the database
            (-backfill to load history in parallel first, -once to stop when caught up)
  stats     print row counts, table sizes and the ingest cursor

The database URL comes from -db or $GOVERITY_DB.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(run(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) < 1 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd := args[0]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	dsn := fs.String("db", envOr("GOVERITY_DB", devDSN), "PostgreSQL URL")
	once := fs.Bool("once", false, "ingest: stop once caught up")
	batch := fs.Int("batch-pages", 10, "ingest: index pages (of 2000) per transaction")
	poll := fs.Duration("poll", time.Minute, "ingest: wait between polls once caught up")
	backfill := fs.Bool("backfill", false, "ingest: first copy history in parallel monthly shards")
	workers := fs.Int("workers", 6, "ingest: concurrent shards during -backfill")
	verbose := fs.Bool("v", false, "debug logging")
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	level := slog.LevelInfo
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	var err error
	switch cmd {
	case "migrate", "ingest", "stats":
		err = withStore(ctx, *dsn, logger, func(s *store.Store) error {
			switch cmd {
			case "migrate":
				return migrate(ctx, s, logger)
			case "ingest":
				if err := migrate(ctx, s, logger); err != nil {
					return err
				}
				client := index.NewClient()
				// A daemon outlives index outages: retry until stopped,
				// and say so in the log.
				client.MaxRetries = -1
				client.OnRetry = func(attempt int, err error) {
					logger.Warn("index: retrying", "attempt", attempt, "err", err)
				}
				if *backfill {
					// Up to the start of today; the normal tailer only
					// has to catch up the last few hours.
					now := time.Now().UTC()
					to := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
					if err := index.Backfill(ctx, client, s, indexFeed, index.IndexStart, to, *workers, *batch, logger); err != nil {
						return err
					}
				}
				t := &index.Tailer{
					Client:     client,
					Sink:       s,
					Feed:       indexFeed,
					BatchPages: *batch,
					Poll:       *poll,
					Once:       *once,
					Logger:     logger,
				}
				return t.Run(ctx)
			default:
				return printStats(ctx, s, stdout)
			}
		})
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	default:
		fmt.Fprintf(stderr, "goverityd: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err != nil {
		if errors.Is(err, context.Canceled) {
			logger.Info("stopped")
			return 0
		}
		fmt.Fprintf(stderr, "goverityd: %v\n", err)
		return 1
	}
	return 0
}

func withStore(ctx context.Context, dsn string, logger *slog.Logger, f func(*store.Store) error) error {
	s, err := store.Open(ctx, dsn)
	if err != nil {
		return err
	}
	defer s.Close()
	return f(s)
}

func migrate(ctx context.Context, s *store.Store, logger *slog.Logger) error {
	ran, err := s.Migrate(ctx)
	for _, name := range ran {
		logger.Info("applied migration", "name", name)
	}
	return err
}

func printStats(ctx context.Context, s *store.Store, w io.Writer) error {
	st, err := s.Stats(ctx, indexFeed)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "modules          %d\n", st.Modules)
	fmt.Fprintf(w, "module versions  %d\n", st.Versions)
	fmt.Fprintf(w, "index cursor     %s\n", st.Cursor.Format(time.RFC3339Nano))
	names := make([]string, 0, len(st.TableBytes))
	for n := range st.TableBytes {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(w, "table %-18s %8.1f MiB\n", n, float64(st.TableBytes[n])/(1<<20))
	}
	return nil
}

func envOr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
