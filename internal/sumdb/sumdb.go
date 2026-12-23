// Package sumdb looks up module hashes in the Go checksum database,
// verifying every answer against the signed, append-only log.
package sumdb

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/sumdb"
)

// Default database and its public verifier key (from cmd/go).
const (
	DefaultName = "sum.golang.org"
	DefaultKey  = "sum.golang.org+033de0ae+Ac4zctda0e5eza+HJyk9SxEdh+s3Ux18htTTAD8OuAn8"
	DefaultURL  = "https://sum.golang.org"
)

// Hashes are the two checksum lines for one module version.
type Hashes struct {
	Zip   string // h1 of the module zip
	GoMod string // h1 of the go.mod file
}

// Client is a verifying checksum-database client with an on-disk cache of
// tiles and the latest signed tree head.
type Client struct {
	c   *sumdb.Client
	ops *ops
}

// Options configure New.
type Options struct {
	Name     string // database name, default sum.golang.org
	Key      string // verifier key
	URL      string // base URL
	StateDir string // where to keep the latest tree head and tile cache
	HTTP     *http.Client
	Logger   *slog.Logger
}

// New creates a Client. StateDir is required: the stored tree head is
// what lets the client prove the log only ever grows.
func New(o Options) (*Client, error) {
	if o.Name == "" {
		o.Name, o.Key, o.URL = DefaultName, DefaultKey, DefaultURL
	}
	if o.StateDir == "" {
		return nil, errors.New("sumdb: StateDir is required")
	}
	if o.HTTP == nil {
		o.HTTP = &http.Client{Timeout: 30 * time.Second}
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if err := os.MkdirAll(filepath.Join(o.StateDir, "config"), 0o755); err != nil {
		return nil, err
	}
	p := &ops{o: o}
	return &Client{c: sumdb.NewClient(p), ops: p}, nil
}

// Lookup returns the verified hashes for mod@ver. The underlying library
// has no context support, so ctx only bounds how long the caller waits.
//
// x/mod's Lookup returns only the lines for the exact version string, so
// the go.mod hash needs a second lookup of "ver/go.mod" (as in cmd/go).
// Both come from the same record, which is cached after the first call.
func (c *Client) Lookup(ctx context.Context, mod, ver string) (Hashes, error) {
	type result struct {
		lines []string
		err   error
	}
	ch := make(chan result, 1)
	go func() {
		lines, err := c.c.Lookup(mod, ver)
		if err == nil {
			var more []string
			more, err = c.c.Lookup(mod, ver+"/go.mod")
			lines = append(lines, more...)
		}
		ch <- result{lines, err}
	}()
	select {
	case <-ctx.Done():
		return Hashes{}, ctx.Err()
	case r := <-ch:
		if r.err != nil {
			if c.ops.securityErr() != "" {
				return Hashes{}, fmt.Errorf("%w: %s", sumdb.ErrSecurity, c.ops.securityErr())
			}
			return Hashes{}, r.err
		}
		return parseLines(r.lines, mod, ver)
	}
}

func parseLines(lines []string, mod, ver string) (Hashes, error) {
	var h Hashes
	for _, line := range lines {
		f := strings.Fields(line)
		if len(f) != 3 || f[0] != mod {
			continue
		}
		switch f[1] {
		case ver:
			h.Zip = f[2]
		case ver + "/go.mod":
			h.GoMod = f[2]
		}
	}
	if h.Zip == "" && h.GoMod == "" {
		return h, fmt.Errorf("%s@%s: no hashes in checksum database response", mod, ver)
	}
	return h, nil
}

// ops implements sumdb.ClientOps on top of HTTP and a state directory.
type ops struct {
	o   Options
	mu  sync.Mutex
	sec string
}

func (p *ops) securityErr() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sec
}

func (p *ops) ReadRemote(path string) ([]byte, error) {
	resp, err := p.o.HTTP.Get(p.o.URL + path)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("GET %s: %s: %s", path, resp.Status, bytes.TrimSpace(msg))
	}
	return io.ReadAll(io.LimitReader(resp.Body, 16<<20))
}

func (p *ops) configPath(file string) string {
	return filepath.Join(p.o.StateDir, "config", strings.ReplaceAll(file, "/", "_"))
}

func (p *ops) ReadConfig(file string) ([]byte, error) {
	if file == "key" {
		return []byte(p.o.Key), nil
	}
	b, err := os.ReadFile(p.configPath(file))
	if errors.Is(err, os.ErrNotExist) {
		return []byte{}, nil // start from an empty tree
	}
	return b, err
}

// WriteConfig is a compare-and-swap: it fails with ErrWriteConflict if the
// stored value is not old, and replaces it atomically (write + rename).
func (p *ops) WriteConfig(file string, old, new []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	cur, err := p.ReadConfig(file)
	if err != nil {
		return err
	}
	if !bytes.Equal(cur, old) {
		return sumdb.ErrWriteConflict
	}
	return writeAtomic(p.configPath(file), new)
}

func (p *ops) cachePath(file string) (string, bool) {
	root := filepath.Join(p.o.StateDir, "cache")
	full := filepath.Join(root, filepath.FromSlash(file))
	// Refuse anything that would escape the cache directory.
	if rel, err := filepath.Rel(root, full); err != nil || strings.HasPrefix(rel, "..") {
		return "", false
	}
	return full, true
}

func (p *ops) ReadCache(file string) ([]byte, error) {
	full, ok := p.cachePath(file)
	if !ok {
		return nil, os.ErrNotExist
	}
	return os.ReadFile(full)
}

func (p *ops) WriteCache(file string, data []byte) {
	full, ok := p.cachePath(file)
	if !ok {
		return
	}
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err == nil {
		_ = writeAtomic(full, data)
	}
}

func (p *ops) Log(msg string) { p.o.Logger.Debug("sumdb", "msg", msg) }

// SecurityError means the database misbehaved (for example, a fork in the
// log). In a verifier this is a finding, not something to exit on.
func (p *ops) SecurityError(msg string) {
	p.mu.Lock()
	p.sec = msg
	p.mu.Unlock()
	p.o.Logger.Error("sumdb security error", "msg", msg)
}

func writeAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}
