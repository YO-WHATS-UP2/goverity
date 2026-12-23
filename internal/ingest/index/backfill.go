package index

import (
	"context"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"
)

// IndexStart is just before the first entry in index.golang.org.
var IndexStart = time.Date(2019, 4, 1, 0, 0, 0, 0, time.UTC)

// Backfill copies the index between from and to (to must be in the past)
// by tailing monthly shards concurrently. Each shard keeps its own cursor
// ("<feed>@2020-06"), so an interrupted backfill resumes where each shard
// stopped. When every shard is done, the main feed's cursor is moved up to
// to, so a normal Tailer continues from there.
//
// Why: each index page depends on the previous page's last timestamp, so a
// single tailer is strictly sequential, and uncached history pages take
// seconds each on the server. Shards turn that into parallel work.
func Backfill(ctx context.Context, c *Client, sink Sink, feed string, from, to time.Time, workers, batchPages int, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	if cur, ok, err := sink.Cursor(ctx, feed); err != nil {
		return err
	} else if ok && !cur.Before(to) {
		logger.Info("index: backfill not needed", "cursor", cur)
		return nil
	}

	logger.Info("index: backfill starting", "workers", workers, "from", from, "to", to)
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers) // g.Go blocks while `workers` shards are running
	shards := 0
	for start := from; start.Before(to); start = start.AddDate(0, 1, 0) {
		end := start.AddDate(0, 1, 0)
		if end.After(to) {
			end = to
		}
		shard := &Tailer{
			Client:     c,
			Sink:       sink,
			Feed:       feed + "@" + start.Format("2006-01"),
			BatchPages: batchPages,
			Start:      start,
			Until:      end,
			Logger:     logger,
		}
		shards++
		g.Go(func() error { return shard.Run(gctx) })
	}
	if err := g.Wait(); err != nil {
		return err
	}
	// Move the main cursor forward to the end of the backfill, unless it
	// is already past it.
	if cur, ok, err := sink.Cursor(ctx, feed); err != nil {
		return err
	} else if !ok || cur.Before(to) {
		if _, err := sink.Apply(ctx, feed, nil, to); err != nil {
			return err
		}
	}
	logger.Info("index: backfill complete", "shards", shards, "to", to)
	return nil
}
