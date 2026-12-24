package index

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeIndex serves a fixed list of entries with index.golang.org's paging
// semantics: entries with Timestamp >= since, oldest first, up to limit.
type fakeIndex struct {
	entries []Entry
	fail    int // fail this many requests with 503 first
	mu      sync.Mutex
}

func (f *fakeIndex) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	if f.fail > 0 {
		f.fail--
		f.mu.Unlock()
		http.Error(w, "busy", http.StatusServiceUnavailable)
		return
	}
	entries := f.entries
	f.mu.Unlock()

	var since time.Time
	if s := r.URL.Query().Get("since"); s != "" {
		var err error
		if since, err = time.Parse(time.RFC3339Nano, s); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	n := 0
	for _, e := range entries {
		if e.Timestamp.Before(since) {
			continue
		}
		if n == limit {
			break
		}
		fmt.Fprintf(w, `{"Path":%q,"Version":%q,"Timestamp":%q}`+"\n", e.Path, e.Version, e.Timestamp.Format(time.RFC3339Nano))
		n++
	}
}

func makeEntries(n int) []Entry {
	base := time.Date(2019, 4, 10, 0, 0, 0, 0, time.UTC)
	out := make([]Entry, n)
	for i := range out {
		out[i] = Entry{
			Path:      fmt.Sprintf("example.com/m%d", i%37),
			Version:   fmt.Sprintf("v1.0.%d", i),
			Timestamp: base.Add(time.Duration(i) * time.Millisecond),
		}
	}
	return out
}

func testClient(url string) *Client {
	c := NewClient()
	c.URL = url
	c.BackoffBase = time.Millisecond
	c.MaxBackoff = 5 * time.Millisecond
	return c
}

func TestPageRetries(t *testing.T) {
	f := &fakeIndex{entries: makeEntries(5), fail: 2}
	srv := httptest.NewServer(f)
	defer srv.Close()
	got, err := testClient(srv.URL).Page(context.Background(), time.Time{}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got[0].Version != "v1.0.0" {
		t.Errorf("got %+v", got)
	}
}

func TestPageRetriesForever(t *testing.T) {
	f := &fakeIndex{entries: makeEntries(5), fail: 15}
	srv := httptest.NewServer(f)
	defer srv.Close()
	c := testClient(srv.URL)
	c.MaxRetries = -1
	retries := 0
	c.OnRetry = func(int, error) { retries++ }
	if _, err := c.Page(context.Background(), time.Time{}, 3); err != nil {
		t.Fatal(err)
	}
	if retries != 15 {
		t.Errorf("OnRetry called %d times, want 15", retries)
	}

	// Still stops promptly when cancelled.
	f2 := &fakeIndex{entries: makeEntries(5), fail: 1 << 30}
	srv2 := httptest.NewServer(f2)
	defer srv2.Close()
	c2 := testClient(srv2.URL)
	c2.MaxRetries = -1
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := c2.Page(ctx, time.Time{}, 3); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want deadline exceeded", err)
	}
}

func TestPageRetriesTruncatedBody(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		io.WriteString(w, `{"Path":"example.com/a","Version":"v1.0.0","Timestamp":"2020-01-01T00:00:00Z"}`+"\n")
		if calls == 1 {
			io.WriteString(w, `{"Path":"example.com/b","Version":"v1.0.0","Timest`) // connection cut
			return
		}
		io.WriteString(w, `{"Path":"example.com/b","Version":"v1.0.0","Timestamp":"2020-01-02T00:00:00Z"}`+"\n")
	}))
	defer srv.Close()
	got, err := testClient(srv.URL).Page(context.Background(), time.Time{}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || calls != 2 {
		t.Errorf("got %d entries after %d calls, want 2 after 2", len(got), calls)
	}
}

// memSink is an in-memory Sink with the same idempotency as the store.
type memSink struct {
	mu       sync.Mutex
	versions map[string]time.Time
	cursors  map[string]time.Time
	cursor   time.Time // cursor of the last Apply, for single-feed tests
	ok       bool
	applies  int
	failAt   int // return an error on this Apply call (1-based); 0 = never
}

func (m *memSink) Cursor(ctx context.Context, feed string) (time.Time, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	c, ok := m.cursors[feed]
	return c, ok, nil
}

func (m *memSink) Apply(ctx context.Context, feed string, entries []Entry, next time.Time) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.applies++
	if m.applies == m.failAt {
		return 0, fmt.Errorf("injected failure")
	}
	if m.versions == nil {
		m.versions = map[string]time.Time{}
	}
	var added int64
	for _, e := range entries {
		k := e.Path + "@" + e.Version
		if _, ok := m.versions[k]; !ok {
			m.versions[k] = e.Timestamp
			added++
		}
	}
	if m.cursors == nil {
		m.cursors = map[string]time.Time{}
	}
	m.cursors[feed] = next
	m.cursor, m.ok = next, true
	return added, nil
}

func quietLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestTailerCopiesEverythingAndResumes(t *testing.T) {
	all := makeEntries(1234)
	srv := httptest.NewServer(&fakeIndex{entries: all})
	defer srv.Close()

	sink := &memSink{failAt: 4} // crash partway through
	tl := &Tailer{Client: testClient(srv.URL), Sink: sink, Feed: "t", PageSize: 50, BatchPages: 3, Once: true, Logger: quietLogger()}
	if err := tl.Run(context.Background()); err == nil {
		t.Fatal("want injected failure")
	}
	partial := len(sink.versions)
	if partial == 0 || partial >= len(all) {
		t.Fatalf("after crash: %d versions stored", partial)
	}

	// Restart: resumes from the stored cursor and finishes.
	sink.failAt = 0
	if err := tl.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.versions) != len(all) {
		t.Fatalf("stored %d versions, want %d", len(sink.versions), len(all))
	}
	if !sink.cursor.Equal(all[len(all)-1].Timestamp) {
		t.Errorf("cursor = %v, want last timestamp", sink.cursor)
	}
}

func TestTailerStopsOnCancel(t *testing.T) {
	srv := httptest.NewServer(&fakeIndex{entries: makeEntries(10)})
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	tl := &Tailer{Client: testClient(srv.URL), Sink: &memSink{}, Feed: "t", PageSize: 100, Poll: time.Hour, Logger: quietLogger()}
	done := make(chan error, 1)
	go func() { done <- tl.Run(ctx) }()
	time.Sleep(100 * time.Millisecond) // let it catch up and start polling
	cancel()
	select {
	case err := <-done:
		if err != context.Canceled {
			t.Errorf("err = %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run didn't stop after cancel")
	}
}

func TestTailerStuckTimestamp(t *testing.T) {
	// More entries share one timestamp than fit in a page.
	same := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	var entries []Entry
	for i := 0; i < 5; i++ {
		entries = append(entries, Entry{Path: "example.com/x", Version: fmt.Sprintf("v0.0.%d", i), Timestamp: same})
	}
	entries = append(entries, Entry{Path: "example.com/y", Version: "v1.0.0", Timestamp: same.Add(time.Second)})
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Timestamp.Before(entries[j].Timestamp) })
	srv := httptest.NewServer(&fakeIndex{entries: entries})
	defer srv.Close()

	sink := &memSink{}
	tl := &Tailer{Client: testClient(srv.URL), Sink: sink, Feed: "t", PageSize: 3, BatchPages: 1, Once: true, Logger: quietLogger()}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := tl.Run(ctx); err != nil {
		t.Fatalf("Run: %v (stuck?)", err)
	}
	if _, ok := sink.versions["example.com/y@v1.0.0"]; !ok {
		t.Error("never got past the shared timestamp")
	}
}

func TestBackfillShards(t *testing.T) {
	// Entries spread over about three months, one every 90 minutes.
	base := time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC)
	var all []Entry
	for i := 0; i < 1500; i++ {
		all = append(all, Entry{Path: fmt.Sprintf("example.com/m%d", i%50), Version: fmt.Sprintf("v0.0.%d", i), Timestamp: base.Add(time.Duration(i) * 90 * time.Minute)})
	}
	srv := httptest.NewServer(&fakeIndex{entries: all})
	defer srv.Close()

	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2020, 3, 20, 0, 0, 0, 0, time.UTC) // mid-month: last shard is partial
	sink := &memSink{}
	c := testClient(srv.URL)
	if err := Backfill(context.Background(), c, sink, "idx", from, to, 3, 2, quietLogger()); err != nil {
		t.Fatal(err)
	}
	want := 0
	for _, e := range all {
		if e.Timestamp.Before(to) {
			want++
			if _, ok := sink.versions[e.Path+"@"+e.Version]; !ok {
				t.Fatalf("missing %s@%s", e.Path, e.Version)
			}
		}
	}
	if len(sink.versions) != want {
		t.Errorf("stored %d, want %d (nothing at or after 'to')", len(sink.versions), want)
	}
	for _, f := range []string{"idx@2020-01-01", "idx@2020-01-15", "idx@2020-02-22", "idx@2020-03-15"} {
		if _, ok := sink.cursors[f]; !ok {
			t.Errorf("no cursor for shard %s", f)
		}
	}
	if got := sink.cursors["idx"]; !got.Equal(to) {
		t.Errorf("main cursor = %v, want %v", got, to)
	}

	// The normal tailer continues from the backfill's end.
	tl := &Tailer{Client: c, Sink: sink, Feed: "idx", PageSize: 100, Once: true, Logger: quietLogger()}
	if err := tl.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(sink.versions) != len(all) {
		t.Errorf("after tail: %d, want %d", len(sink.versions), len(all))
	}
}

func TestShardRanges(t *testing.T) {
	d := func(m time.Month, day int) time.Time { return time.Date(2020, m, day, 0, 0, 0, 0, time.UTC) }
	got := shardRanges(d(1, 1), d(2, 10))
	want := []timeRange{{d(1, 1), d(1, 8)}, {d(1, 8), d(1, 15)}, {d(1, 15), d(1, 22)}, {d(1, 22), d(2, 1)}, {d(2, 1), d(2, 8)}, {d(2, 8), d(2, 10)}}
	if !slices.Equal(got, want) {
		t.Errorf("got %v\nwant %v", got, want)
	}
}

func TestBackfillHonoursMonthlyCursors(t *testing.T) {
	base := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	var all []Entry
	for i := 0; i < 600; i++ { // one every 2h: Jan 1 .. Feb 20
		all = append(all, Entry{Path: fmt.Sprintf("example.com/m%d", i), Version: "v1.0.0", Timestamp: base.Add(time.Duration(i) * 2 * time.Hour)})
	}
	f := &fakeIndex{entries: all}
	srv := httptest.NewServer(f)
	defer srv.Close()
	jan20 := time.Date(2020, 1, 20, 0, 0, 0, 0, time.UTC)
	feb := time.Date(2020, 2, 1, 0, 0, 0, 0, time.UTC)
	// An older monthly run finished January up to the 20th.
	sink := &memSink{cursors: map[string]time.Time{"idx@2020-01": jan20}}
	if err := Backfill(context.Background(), testClient(srv.URL), sink, "idx", base, feb, 3, 2, quietLogger()); err != nil {
		t.Fatal(err)
	}
	for _, e := range all {
		_, have := sink.versions[e.Path+"@"+e.Version]
		if want := !e.Timestamp.Before(jan20) && e.Timestamp.Before(feb); have != want {
			t.Fatalf("%v: stored=%v, want %v", e.Timestamp, have, want)
		}
	}
	for _, skipped := range []string{"idx@2020-01-01", "idx@2020-01-08"} {
		if _, ok := sink.cursors[skipped]; ok {
			t.Errorf("shard %s ran although the monthly cursor covered it", skipped)
		}
	}
}
