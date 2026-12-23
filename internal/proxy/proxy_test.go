package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func newTestClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	c.BackoffBase = time.Millisecond
	return c
}

func TestInfoDecodes(t *testing.T) {
	tests := []struct {
		name       string
		body       string
		wantOrigin bool
	}{
		{"with origin", `{"Version":"v1.2.3","Time":"2025-01-02T03:04:05Z","Origin":{"VCS":"git","URL":"https://example.com/r","Hash":"abc","Ref":"refs/tags/v1.2.3"}}`, true},
		{"without origin", `{"Version":"v1.2.3","Time":"2025-01-02T03:04:05Z"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				io.WriteString(w, tt.body)
			})
			info, err := c.Info(context.Background(), "example.com/m", "v1.2.3")
			if err != nil {
				t.Fatal(err)
			}
			if info.Version != "v1.2.3" || info.Time.Year() != 2025 {
				t.Errorf("got %+v", info)
			}
			if (info.Origin != nil) != tt.wantOrigin {
				t.Fatalf("Origin = %v, want present=%v", info.Origin, tt.wantOrigin)
			}
			if tt.wantOrigin && info.Origin.Hash != "abc" {
				t.Errorf("Origin.Hash = %q", info.Origin.Hash)
			}
		})
	}
}

func TestNotFound(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var n atomic.Int32
			c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
				n.Add(1)
				http.Error(w, "not found: unknown revision v9.9.9", status)
			})
			_, err := c.Info(context.Background(), "example.com/m", "v9.9.9")
			if !errors.Is(err, ErrNotFound) {
				t.Fatalf("err = %v, want ErrNotFound", err)
			}
			var nf *NotFoundError
			if !errors.As(err, &nf) || nf.Status != status || !strings.Contains(nf.Msg, "unknown revision") {
				t.Errorf("NotFoundError = %+v", nf)
			}
			if n.Load() != 1 {
				t.Errorf("requests = %d, want 1 (no retry)", n.Load())
			}
		})
	}
}

func TestRetriesThenSucceeds(t *testing.T) {
	var n atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) < 3 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		io.WriteString(w, `{"Version":"v1.0.0"}`)
	})
	if _, err := c.Info(context.Background(), "example.com/m", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if n.Load() != 3 {
		t.Errorf("requests = %d, want 3", n.Load())
	}
}

func TestRetriesExhausted(t *testing.T) {
	var n atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		http.Error(w, "slow down", http.StatusTooManyRequests)
	})
	_, err := c.Info(context.Background(), "example.com/m", "v1.0.0")
	if err == nil || !strings.Contains(err.Error(), "gave up") {
		t.Fatalf("err = %v", err)
	}
	if got, want := n.Load(), int32(c.MaxRetries+1); got != want {
		t.Errorf("requests = %d, want %d", got, want)
	}
}

func TestBadRequestNoRetry(t *testing.T) {
	var n atomic.Int32
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		http.Error(w, "bad", http.StatusBadRequest)
	})
	_, err := c.Info(context.Background(), "example.com/m", "v1.0.0")
	if err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("err = %v", err)
	}
	if n.Load() != 1 {
		t.Errorf("requests = %d, want 1", n.Load())
	}
}

func TestCancelDuringBackoff(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "down", http.StatusBadGateway)
	})
	c.BackoffBase = time.Hour // force the first backoff to be long
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	start := time.Now()
	_, err := c.Info(ctx, "example.com/m", "v1.0.0")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("took %v after cancel", d)
	}
}

func TestEscapingAndUserAgent(t *testing.T) {
	var gotPath, gotUA string
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotUA = r.URL.Path, r.UserAgent()
		io.WriteString(w, `{"Version":"v1.0.0"}`)
	})
	if _, err := c.Info(context.Background(), "github.com/Azure/x", "v1.0.0"); err != nil {
		t.Fatal(err)
	}
	if want := "/github.com/!azure/x/@v/v1.0.0.info"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if !strings.HasPrefix(gotUA, "goverity/") {
		t.Errorf("User-Agent = %q", gotUA)
	}
}

func TestListSortsAndFilters(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/example.com/m/@v/list" {
			http.NotFound(w, r)
			return
		}
		io.WriteString(w, "v1.10.0\nv1.2.0\n\nnot-a-version\nv1.9.0-rc.1 extra\n")
	})
	got, err := c.List(context.Background(), "example.com/m")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"v1.2.0", "v1.9.0-rc.1", "v1.10.0"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestLatestAndMod(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/example.com/m/@latest":
			io.WriteString(w, `{"Version":"v2.0.0"}`)
		case "/example.com/m/@v/v2.0.0.mod":
			io.WriteString(w, "module example.com/m\n")
		default:
			http.NotFound(w, r)
		}
	})
	ctx := context.Background()
	info, err := c.Latest(ctx, "example.com/m")
	if err != nil || info.Version != "v2.0.0" {
		t.Fatalf("Latest = %v, %v", info, err)
	}
	mod, err := c.Mod(ctx, "example.com/m", "v2.0.0")
	if err != nil || string(mod) != "module example.com/m\n" {
		t.Fatalf("Mod = %q, %v", mod, err)
	}
}

func TestZipStreams(t *testing.T) {
	c := newTestClient(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "PK-fake-zip-bytes")
	})
	rc, err := c.Zip(context.Background(), "example.com/m", "v1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil || string(b) != "PK-fake-zip-bytes" {
		t.Fatalf("got %q, %v", b, err)
	}
}

func TestLimitedBody(t *testing.T) {
	lb := &limitedBody{rc: io.NopCloser(strings.NewReader("0123456789")), left: 5}
	if _, err := io.ReadAll(lb); err == nil {
		t.Fatal("want error past limit")
	}
	lb = &limitedBody{rc: io.NopCloser(strings.NewReader("01234")), left: 5}
	if b, err := io.ReadAll(lb); err != nil || string(b) != "01234" {
		t.Fatalf("exact-size read: %q, %v", b, err)
	}
}
