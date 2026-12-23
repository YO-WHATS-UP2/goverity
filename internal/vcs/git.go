package vcs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// ErrRevNotFound means a tag, branch or commit doesn't exist in the mirror.
var ErrRevNotFound = errors.New("revision not found")

// Cache keeps bare git mirrors of upstream repositories on disk.
type Cache struct {
	Dir string // root directory for mirrors

	// AllowProtocols is passed to git as GIT_ALLOW_PROTOCOL. It defaults to
	// "https". Never allow "ext" or "file" for untrusted URLs: go-import
	// tags are attacker-controlled, and ext:: URLs run commands.
	AllowProtocols string

	// Timeout bounds each git invocation. Zero means 10 minutes.
	Timeout time.Duration

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

// Repo is a bare mirror of one upstream repository.
type Repo struct {
	URL   string
	Dir   string
	cache *Cache
}

func (c *Cache) lock(dir string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.locks == nil {
		c.locks = map[string]*sync.Mutex{}
	}
	m, ok := c.locks[dir]
	if !ok {
		m = new(sync.Mutex)
		c.locks[dir] = m
	}
	return m
}

// Sync creates or updates the mirror for url so that its branches and
// tags match the remote exactly (moved tags are overwritten, deleted ones
// pruned).
func (c *Cache) Sync(ctx context.Context, url string) (*Repo, error) {
	sum := sha256.Sum256([]byte(url))
	dir := filepath.Join(c.Dir, hex.EncodeToString(sum[:])[:24]+".git")
	m := c.lock(dir)
	m.Lock()
	defer m.Unlock()

	r := &Repo{URL: url, Dir: dir, cache: c}
	if _, err := os.Stat(filepath.Join(dir, "HEAD")); errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(c.Dir, 0o755); err != nil {
			return nil, err
		}
		tmp, err := os.MkdirTemp(c.Dir, "init-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(tmp)
		if _, err := c.git(ctx, "", "init", "--bare", "--quiet", tmp); err != nil {
			return nil, err
		}
		for _, args := range [][]string{
			{"remote", "add", "origin", "--", url},
			{"config", "gc.auto", "0"}, // keep unreferenced commits: evidence of moved tags
			{"config", "core.logAllRefUpdates", "true"},
		} {
			if _, err := c.git(ctx, tmp, args...); err != nil {
				return nil, err
			}
		}
		if err := disableExportAttributes(tmp); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, dir); err != nil {
			return nil, err
		}
	}
	_, err := c.git(ctx, dir, "fetch", "--quiet", "--prune", "--force", "--no-tags", "origin",
		"+refs/heads/*:refs/heads/*", "+refs/tags/*:refs/tags/*")
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", url, err)
	}
	return r, nil
}

// disableExportAttributes neutralises .gitattributes export-ignore and
// export-subst, exactly like cmd/go's ensureGitAttributes (golang/go#27153),
// so `git archive` output doesn't depend on them.
func disableExportAttributes(gitDir string) error {
	const attr = "\n* -export-subst -export-ignore\n"
	d := filepath.Join(gitDir, "info")
	if err := os.MkdirAll(d, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(d, "attributes"), []byte(attr), 0o644)
}

// git runs a git command. If gitDir is set, it is used as GIT_DIR (the
// mirrors are bare, and an explicit GIT_DIR works with
// safe.bareRepository=explicit).
func (c *Cache) git(ctx context.Context, gitDir string, args ...string) ([]byte, error) {
	var out bytes.Buffer
	err := c.gitTo(ctx, gitDir, &out, args...)
	return out.Bytes(), err
}

func (c *Cache) gitTo(ctx context.Context, gitDir string, stdout io.Writer, args ...string) error {
	timeout := c.Timeout
	if timeout == 0 {
		timeout = 10 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	allow := c.AllowProtocols
	if allow == "" {
		allow = "https"
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = append(os.Environ(),
		"GIT_TERMINAL_PROMPT=0", // never block waiting for credentials
		"GCM_INTERACTIVE=never",
		"GIT_ASKPASS=",
		"SSH_ASKPASS=",
		"GIT_ALLOW_PROTOCOL="+allow,
		"GIT_CONFIG_NOSYSTEM=1",
		"LC_ALL=C",
	)
	if gitDir != "" {
		cmd.Env = append(cmd.Env, "GIT_DIR="+gitDir)
	}
	var stderr bytes.Buffer
	cmd.Stdout = stdout
	cmd.Stderr = &stderr
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("git %s: %w", args[0], ctx.Err())
		}
		return &GitError{Args: args, Err: err, Stderr: strings.TrimSpace(stderr.String())}
	}
	return nil
}

// GitError is a failed git invocation.
type GitError struct {
	Args   []string
	Err    error
	Stderr string
}

func (e *GitError) Error() string {
	msg := e.Stderr
	if len(msg) > 500 {
		msg = msg[:500] + "..."
	}
	return fmt.Sprintf("git %s: %v: %s", e.Args[0], e.Err, msg)
}

func (e *GitError) Unwrap() error { return e.Err }

// ResolveTag returns the commit a tag points to, peeling annotated tags.
func (r *Repo) ResolveTag(ctx context.Context, tag string) (string, error) {
	return r.revParse(ctx, "refs/tags/"+tag+"^{commit}")
}

// ResolveCommit expands a commit hash or unambiguous prefix (such as the
// 12 characters in a pseudo-version) to the full hash.
func (r *Repo) ResolveCommit(ctx context.Context, rev string) (string, error) {
	return r.revParse(ctx, rev+"^{commit}")
}

func (r *Repo) revParse(ctx context.Context, spec string) (string, error) {
	out, err := r.cache.git(ctx, r.Dir, "rev-parse", "--verify", "--quiet", "--end-of-options", spec)
	if err != nil {
		var ge *GitError
		if errors.As(err, &ge) {
			return "", fmt.Errorf("%s: %w", spec, ErrRevNotFound)
		}
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// FetchCommit tries to fetch a specific commit that is no longer reachable
// from any ref (for example the old target of a moved tag). Many hosts
// allow this; failure is not fatal for callers.
func (r *Repo) FetchCommit(ctx context.Context, hash string) error {
	if _, err := r.ResolveCommit(ctx, hash); err == nil {
		return nil
	}
	m := r.cache.lock(r.Dir)
	m.Lock()
	defer m.Unlock()
	_, err := r.cache.git(ctx, r.Dir, "fetch", "--quiet", "--no-tags", "origin", hash)
	return err
}

// ReadFile returns the content of path at rev, or an error wrapping
// os.ErrNotExist if it doesn't exist. Reads larger than max fail.
func (r *Repo) ReadFile(ctx context.Context, rev, path string, max int64) ([]byte, error) {
	if _, err := r.cache.git(ctx, r.Dir, "cat-file", "-e", rev+":"+path); err != nil {
		return nil, fmt.Errorf("%s:%s: %w", rev, path, os.ErrNotExist)
	}
	var buf bytes.Buffer
	lw := &limitWriter{w: &buf, left: max}
	if err := r.cache.gitTo(ctx, r.Dir, lw, "cat-file", "blob", rev+":"+path); err != nil {
		if lw.left < 0 {
			return nil, fmt.Errorf("%s:%s: larger than %d bytes", rev, path, max)
		}
		return nil, err
	}
	return buf.Bytes(), nil
}

// Archive writes `git archive --format=zip` of rev (optionally limited to
// subdir) to w, with the same flags as cmd/go. Output larger than max fails.
func (r *Repo) Archive(ctx context.Context, rev, subdir string, w io.Writer, max int64) error {
	args := []string{"-c", "core.autocrlf=input", "-c", "core.eol=lf",
		"archive", "--format=zip", "--prefix=prefix/", "--end-of-options", rev}
	if subdir != "" {
		args = append(args, subdir)
	}
	lw := &limitWriter{w: w, left: max}
	err := r.cache.gitTo(ctx, r.Dir, lw, args...)
	if lw.left < 0 {
		return fmt.Errorf("git archive %s: larger than %d bytes", rev, max)
	}
	return err
}

type limitWriter struct {
	w    io.Writer
	left int64
}

func (l *limitWriter) Write(p []byte) (int, error) {
	l.left -= int64(len(p))
	if l.left < 0 {
		return 0, errors.New("output exceeds size limit")
	}
	return l.w.Write(p)
}
