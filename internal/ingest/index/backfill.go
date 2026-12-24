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
// by tailing shards concurrently. Each month is split into four shards
// starting on the 1st, 8th, 15th and 22nd, and each shard keeps its own
// cursor ("<feed>@2020-06-08"), so an interrupted backfill resumes where
// each shard stopped. When every shard is done, the main feed's cursor is
// moved up to to, so a normal Tailer continues from there.
//
// Why: each index page depends on the previous page's last timestamp, so a
// single tailer is strictly sequential, and uncached history pages take
// seconds each on the server. Shards turn that into parallel work. Whole
// months proved too coarse: at the end, one busy month kept one worker
// running for an hour while the others sat idle.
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
	for _, r := range shardRanges(from, to) {
		begin := r.start
		// Older runs used one shard per month ("<feed>@2020-06"); skip
		// whatever such a cursor says is already loaded.
		if mc, ok, err := sink.Cursor(ctx, feed+"@"+r.start.Format("2006-01")); err != nil {
			return err
		} else if ok && mc.After(begin) {
			if !mc.Before(r.end) {
				continue
			}
			begin = mc
		}
		shard := &Tailer{
			Client:     c,
			Sink:       sink,
			Feed:       feed + "@" + r.start.Format("2006-01-02"),
			BatchPages: batchPages,
			Start:      begin,
			Until:      r.end,
			Logger:     logger,
		}
		shards++
		if err := gctx.Err(); err != nil {
			break
		}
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

type timeRange struct{ start, end time.Time }

// shardRanges splits [from, to) at the 1st, 8th, 15th and 22nd of each
// month, so no shard spans two months.
func shardRanges(from, to time.Time) []timeRange {
	var out []timeRange
	for start := from; start.Before(to); {
		var end time.Time
		if d := start.Day(); d < 22 {
			end = time.Date(start.Year(), start.Month(), (d-1)/7*7+8, 0, 0, 0, 0, time.UTC)
		} else {
			end = time.Date(start.Year(), start.Month()+1, 1, 0, 0, 0, 0, time.UTC)
		}
		if end.After(to) {
			end = to
		}
		out = append(out, timeRange{start, end})
		start = end
	}
	return out
}
