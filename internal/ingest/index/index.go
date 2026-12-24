// Package index reads index.golang.org, the feed of every module version
// the Go module mirror has seen, in the order it first saw them.
package index

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// DefaultURL is the public module index.
const DefaultURL = "https://index.golang.org/index"

// MaxPage is the largest page the index serves.
const MaxPage = 2000

// Entry is one line of the index.
type Entry struct {
	Path      string
	Version   string
	Timestamp time.Time
}

// Client fetches pages of the index.
type Client struct {
	URL       string
	HTTP      *http.Client
	UserAgent string
	// MaxRetries is how many times a failed page is retried; negative
	// means until ctx is done, for a daemon that must outlast outages.
	MaxRetries  int
	BackoffBase time.Duration
	MaxBackoff  time.Duration // cap on one wait; zero means 30s
	// OnRetry, if set, is called before each retry with the failure.
	OnRetry func(attempt int, err error)
}

// NewClient returns a client for the public index.
func NewClient() *Client {
	return &Client{
		URL:         DefaultURL,
		HTTP:        &http.Client{Timeout: 60 * time.Second, Transport: newTransport()},
		UserAgent:   "goverity/dev (+https://github.com/YO-WHATS-UP2/goverity)",
		MaxRetries:  10, // a backfill runs for hours; ride out slow spells
		BackoffBase: 500 * time.Millisecond,
	}
}

// newTransport is http.DefaultTransport with HTTP/2 health checks.
//
// Every request to one host shares a single HTTP/2 connection. When the
// network path under it dies silently (seen on a long backfill: 5 KB
// stuck in the send queue, all six shards timing out for 11 minutes
// while curl worked), TCP takes many minutes to notice. A ping after 15s
// of silence, with 10s to answer, closes the dead connection so the next
// retry dials a fresh one.
func newTransport() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.HTTP2 = &http.HTTP2Config{
		SendPingTimeout: 15 * time.Second,
		PingTimeout:     10 * time.Second,
	}
	return t
}

// Page returns up to limit entries with Timestamp >= since. A zero since
// starts at the beginning of the index.
func (c *Client) Page(ctx context.Context, since time.Time, limit int) ([]Entry, error) {
	q := url.Values{"limit": {strconv.Itoa(limit)}}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339Nano))
	}
	u := c.URL + "?" + q.Encode()

	var lastErr error
	for attempt := 0; c.MaxRetries < 0 || attempt <= c.MaxRetries; attempt++ {
		if attempt > 0 {
			if c.OnRetry != nil {
				c.OnRetry(attempt, lastErr)
			}
			limit := c.MaxBackoff
			if limit <= 0 {
				limit = 30 * time.Second
			}
			max := c.BackoffBase << min(attempt, 30)
			if max > limit || max <= 0 {
				max = limit
			}
			d := time.Duration(rand.Int64N(int64(max)) + 1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(d):
			}
		}
		entries, retry, err := c.fetch(ctx, u)
		if err == nil {
			return entries, nil
		}
		if !retry || ctx.Err() != nil {
			return nil, err
		}
		lastErr = err
	}
	return nil, fmt.Errorf("index: gave up after %d attempts: %w", c.MaxRetries+1, lastErr)
}

func (c *Client) fetch(ctx context.Context, u string) (entries []Entry, retry bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("User-Agent", c.UserAgent)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		retry := resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		return nil, retry, fmt.Errorf("GET %s: %s: %s", u, resp.Status, msg)
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			// Usually a connection cut mid-line: the scanner hands back the
			// partial last line without an error. Retrying is cheap, and a
			// line that is really malformed still fails after MaxRetries.
			return nil, true, fmt.Errorf("index line %q: %w", sc.Text(), err)
		}
		entries = append(entries, e)
	}
	if err := sc.Err(); err != nil {
		return nil, true, err // truncated body: worth retrying
	}
	return entries, false, nil
}
