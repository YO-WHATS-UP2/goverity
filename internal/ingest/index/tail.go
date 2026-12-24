package index

import (
	"context"
	"log/slog"
	"time"

	"golang.org/x/sync/errgroup"
)

// Sink stores index entries and the resume cursor atomically.
type Sink interface {
	// Cursor returns the stored resume point for feed (ok=false if none).
	Cursor(ctx context.Context, feed string) (since time.Time, ok bool, err error)
	// Apply stores entries and moves the cursor to next in one transaction,
	// returning how many new versions were added. It must be idempotent:
	// pages overlap at their boundaries.
	Apply(ctx context.Context, feed string, entries []Entry, next time.Time) (int64, error)
}

// Tailer copies the index into a Sink, resuming from the stored cursor.
//
// Fetching and writing run concurrently: a fetcher goroutine reads pages
// ahead into a channel while the writer applies batches, so network and
// database latency overlap instead of adding up.
type Tailer struct {
	Client     *Client
	Sink       Sink
	Feed       string        // cursor name, e.g. "index.golang.org"
	PageSize   int           // entries per request, at most MaxPage
	BatchPages int           // pages per database transaction
	Poll       time.Duration // wait between polls once caught up
	Once       bool          // stop once caught up instead of polling
	Logger     *slog.Logger

	// Start is where to begin when the feed has no stored cursor.
	Start time.Time
	// Until, if set, makes this a bounded shard: entries at or after Until
	// are left for another tailer, and Run returns once it gets there.
	Until time.Time
}

type page struct {
	entries []Entry
	next    time.Time // cursor after this page
	last    bool      // the index had no more entries (caught up)
}

// Run tails the index until ctx is cancelled (or, with Once, until caught
// up). Cancelling is safe at any point: the cursor only moves together
// with the data it covers.
func (t *Tailer) Run(ctx context.Context) error {
	if t.PageSize <= 0 || t.PageSize > MaxPage {
		t.PageSize = MaxPage
	}
	if t.BatchPages <= 0 {
		t.BatchPages = 10
	}
	if t.Poll <= 0 {
		t.Poll = time.Minute
	}
	if t.Logger == nil {
		t.Logger = slog.Default()
	}
	since, ok, err := t.Sink.Cursor(ctx, t.Feed)
	if err != nil {
		return err
	}
	if !ok {
		since = t.Start
	}
	if !t.Until.IsZero() && !since.Before(t.Until) {
		return nil // shard already complete
	}
	t.Logger.Debug("index: starting", "feed", t.Feed, "since", since)

	g, ctx := errgroup.WithContext(ctx)
	pages := make(chan page, 2*t.BatchPages)
	g.Go(func() error {
		defer close(pages)
		return t.fetch(ctx, since, pages)
	})
	g.Go(func() error { return t.write(ctx, pages) })
	return g.Wait()
}

func (t *Tailer) fetch(ctx context.Context, since time.Time, out chan<- page) error {
	for {
		began := time.Now()
		entries, err := t.Client.Page(ctx, since, t.PageSize)
		if err != nil {
			return err
		}
		t.Logger.Debug("index: page", "feed", t.Feed, "since", since, "n", len(entries), "took", time.Since(began).Round(time.Millisecond))
		p := page{entries: entries, next: since, last: len(entries) < t.PageSize}
		if !t.Until.IsZero() {
			// Entries are in timestamp order: keep the prefix before Until.
			for i, e := range entries {
				if !e.Timestamp.Before(t.Until) {
					p.entries, p.last = entries[:i], true
					break
				}
			}
		}
		if n := len(p.entries); n > 0 {
			p.next = p.entries[n-1].Timestamp
			// The cursor is stored with microsecond precision, and "since"
			// is inclusive. If a full page didn't advance the cursor, more
			// than a page of entries share one timestamp; step past it
			// rather than loop forever. (Not seen in practice.)
			if !p.last && !p.next.Truncate(time.Microsecond).After(since.Truncate(time.Microsecond)) {
				t.Logger.Warn("index: page did not advance; skipping 1µs", "since", since)
				p.next = since.Add(time.Microsecond)
			}
		}
		if p.last && !t.Until.IsZero() {
			// The shard is complete. (A short page also means "nothing
			// before Until is left", because Until is always in the past.)
			p.next = t.Until
		}
		select {
		case out <- p:
		case <-ctx.Done():
			return ctx.Err()
		}
		if p.last {
			if t.Once || !t.Until.IsZero() {
				return nil
			}
			select {
			case <-time.After(t.Poll):
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		since = p.next
	}
}

func (t *Tailer) write(ctx context.Context, in <-chan page) error {
	var (
		batch   []Entry
		next    time.Time
		pagesIn int
		total   int64
		start   = time.Now()
		lastLog = time.Now()
	)
	flush := func() error {
		if pagesIn == 0 {
			return nil
		}
		added, err := t.Sink.Apply(ctx, t.Feed, batch, next)
		if err != nil {
			return err
		}
		total += added
		if time.Since(lastLog) > 10*time.Second {
			rate := float64(total) / time.Since(start).Seconds()
			t.Logger.Info("index: progress", "feed", t.Feed, "cursor", next, "added", total, "per_sec", int(rate))
			lastLog = time.Now()
		}
		batch, pagesIn = batch[:0], 0
		return nil
	}
	for p := range in {
		batch = append(batch, p.entries...)
		next = p.next
		pagesIn++
		if pagesIn >= t.BatchPages || p.last {
			if err := flush(); err != nil {
				return err
			}
		}
		if p.last {
			t.Logger.Info("index: caught up", "feed", t.Feed, "cursor", next, "added", total)
		}
	}
	// The fetcher stopped (Once, cancellation or error): keep what we have.
	return flush()
}
