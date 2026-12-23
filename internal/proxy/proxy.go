// Package proxy is a client for the GOPROXY protocol
// (https://go.dev/ref/mod#goproxy-protocol).
package proxy

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"strings"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/semver"
)

// DefaultURL is the public Go module mirror.
const DefaultURL = "https://proxy.golang.org"

// Size limits, matching the go command's own limits for module files.
const (
	MaxModSize  = 16 << 20  // go.mod files
	MaxInfoSize = 1 << 20   // .info JSON
	MaxZipSize  = 500 << 20 // module zips
)

// ErrNotFound is matched (via errors.Is) by any 404 or 410 response.
var ErrNotFound = errors.New("not found on proxy")

// NotFoundError reports a 404 or 410 response from the proxy.
type NotFoundError struct {
	Path   string
	Status int
	Msg    string // first bytes of the body; the proxy explains why here
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("%s: %d %s", e.Path, e.Status, strings.TrimSpace(e.Msg))
}

// Is makes errors.Is(err, ErrNotFound) report true.
func (e *NotFoundError) Is(target error) bool { return target == ErrNotFound }

// Origin mirrors cmd/go's codehost.Origin as served in .info files.
type Origin struct {
	VCS       string `json:",omitempty"`
	URL       string `json:",omitempty"`
	Subdir    string `json:",omitempty"`
	Hash      string `json:",omitempty"`
	Ref       string `json:",omitempty"`
	TagPrefix string `json:",omitempty"`
	TagSum    string `json:",omitempty"`
	RepoSum   string `json:",omitempty"`
}

// Info is the content of a .info file.
type Info struct {
	Version string
	Time    time.Time
	Origin  *Origin `json:",omitempty"` // nil for many older cached versions
}

// Client talks to one GOPROXY base URL.
type Client struct {
	BaseURL     string // no trailing slash
	UserAgent   string
	HTTP        *http.Client
	MaxRetries  int
	BackoffBase time.Duration
}

// New returns a Client with production-ready transport settings.
//
// The http.Client deliberately has no Timeout: that would cap the whole
// request including the body, and cut off large zip downloads. Callers
// bound each call with a context instead.
func New(baseURL string) *Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		MaxIdleConnsPerHost:   32,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &Client{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		UserAgent:   "goverity/dev (+https://github.com/YO-WHATS-UP2/goverity)",
		HTTP:        &http.Client{Transport: tr},
		MaxRetries:  3,
		BackoffBase: 250 * time.Millisecond,
	}
}

// versionPath builds "<escaped module>/@v/<escaped version><suffix>".
func versionPath(mod, ver, suffix string) (string, error) {
	ep, err := module.EscapePath(mod)
	if err != nil {
		return "", fmt.Errorf("escape module path %q: %w", mod, err)
	}
	ev, err := module.EscapeVersion(ver)
	if err != nil {
		return "", fmt.Errorf("escape version %q: %w", ver, err)
	}
	return ep + "/@v/" + ev + suffix, nil
}

// get performs a GET with retries. On success the caller owns resp.Body.
//
// It retries on network errors, 429 and 5xx with exponential backoff and
// full jitter. 404 and 410 become a *NotFoundError. Other statuses fail
// immediately.
func (c *Client) get(ctx context.Context, path string) (*http.Response, error) {
	u := c.BaseURL + "/" + path
	var lastErr error
	for attempt := 0; attempt <= c.MaxRetries; attempt++ {
		if attempt > 0 {
			if err := c.sleep(ctx, attempt); err != nil {
				return nil, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", c.UserAgent)

		resp, err := c.HTTP.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			lastErr = err
			continue
		}
		switch s := resp.StatusCode; {
		case s == http.StatusOK:
			return resp, nil
		case s == http.StatusNotFound || s == http.StatusGone:
			return nil, &NotFoundError{Path: path, Status: s, Msg: drain(resp)}
		case s == http.StatusTooManyRequests || s >= 500:
			lastErr = fmt.Errorf("GET %s: %s: %s", u, resp.Status, drain(resp))
		default:
			return nil, fmt.Errorf("GET %s: %s: %s", u, resp.Status, drain(resp))
		}
	}
	return nil, fmt.Errorf("GET %s: gave up after %d attempts: %w", u, c.MaxRetries+1, lastErr)
}

// sleep waits a random time in [0, base*2^attempt) (full jitter), or
// returns early with the context's error.
func (c *Client) sleep(ctx context.Context, attempt int) error {
	max := c.BackoffBase << attempt
	if max <= 0 {
		max = 1
	}
	t := time.NewTimer(time.Duration(rand.Int64N(int64(max))))
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// drain reads a short message, discards up to 4 KiB more so the
// connection can be reused, and closes the body.
func drain(resp *http.Response) string {
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	return string(b)
}

// readAll reads the whole body, failing if it is larger than limit.
func readAll(resp *http.Response, limit int64) ([]byte, error) {
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, fmt.Errorf("%s: response larger than %d bytes", resp.Request.URL, limit)
	}
	return b, nil
}

func decodeInfo(resp *http.Response, path string) (*Info, error) {
	b, err := readAll(resp, MaxInfoSize)
	if err != nil {
		return nil, err
	}
	var info Info
	if err := json.Unmarshal(b, &info); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return &info, nil
}

// Info fetches $base/$module/@v/$version.info.
func (c *Client) Info(ctx context.Context, mod, ver string) (*Info, error) {
	p, err := versionPath(mod, ver, ".info")
	if err != nil {
		return nil, err
	}
	resp, err := c.get(ctx, p)
	if err != nil {
		return nil, err
	}
	return decodeInfo(resp, p)
}

// Latest fetches $base/$module/@latest.
func (c *Client) Latest(ctx context.Context, mod string) (*Info, error) {
	ep, err := module.EscapePath(mod)
	if err != nil {
		return nil, fmt.Errorf("escape module path %q: %w", mod, err)
	}
	p := ep + "/@latest"
	resp, err := c.get(ctx, p)
	if err != nil {
		return nil, err
	}
	return decodeInfo(resp, p)
}

// Mod fetches $base/$module/@v/$version.mod.
func (c *Client) Mod(ctx context.Context, mod, ver string) ([]byte, error) {
	p, err := versionPath(mod, ver, ".mod")
	if err != nil {
		return nil, err
	}
	resp, err := c.get(ctx, p)
	if err != nil {
		return nil, err
	}
	return readAll(resp, MaxModSize)
}

// List fetches $base/$module/@v/list and returns the versions in
// semver order. Invalid lines are dropped.
func (c *Client) List(ctx context.Context, mod string) ([]string, error) {
	ep, err := module.EscapePath(mod)
	if err != nil {
		return nil, fmt.Errorf("escape module path %q: %w", mod, err)
	}
	resp, err := c.get(ctx, ep+"/@v/list")
	if err != nil {
		return nil, err
	}
	b, err := readAll(resp, MaxInfoSize*8)
	if err != nil {
		return nil, err
	}
	var vs []string
	sc := bufio.NewScanner(strings.NewReader(string(b)))
	for sc.Scan() {
		// Lines may carry extra fields after the version; only the first counts.
		f := strings.Fields(sc.Text())
		if len(f) > 0 && semver.IsValid(f[0]) {
			vs = append(vs, f[0])
		}
	}
	semver.Sort(vs)
	return vs, nil
}

// Zip opens $base/$module/@v/$version.zip as a stream. The reader fails
// with an error once more than MaxZipSize bytes have been read. The
// caller must close it.
func (c *Client) Zip(ctx context.Context, mod, ver string) (io.ReadCloser, error) {
	p, err := versionPath(mod, ver, ".zip")
	if err != nil {
		return nil, err
	}
	resp, err := c.get(ctx, p)
	if err != nil {
		return nil, err
	}
	if resp.ContentLength > MaxZipSize {
		drain(resp)
		return nil, fmt.Errorf("%s: zip is %d bytes, over the %d limit", p, resp.ContentLength, MaxZipSize)
	}
	return &limitedBody{rc: resp.Body, left: MaxZipSize}, nil
}

// limitedBody is an io.ReadCloser that errors (rather than silently
// truncating, like io.LimitReader) once its limit is exceeded.
type limitedBody struct {
	rc   io.ReadCloser
	left int64
}

func (l *limitedBody) Read(p []byte) (int, error) {
	if l.left < 0 {
		return 0, errors.New("module zip exceeds size limit")
	}
	if int64(len(p)) > l.left+1 {
		p = p[:l.left+1]
	}
	n, err := l.rc.Read(p)
	l.left -= int64(n)
	if l.left < 0 {
		return n, errors.New("module zip exceeds size limit")
	}
	return n, err
}

func (l *limitedBody) Close() error { return l.rc.Close() }
