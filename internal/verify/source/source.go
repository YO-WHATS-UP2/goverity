package source

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb/dirhash"

	"github.com/YO-WHATS-UP2/goverity/internal/diagnose"
	"github.com/YO-WHATS-UP2/goverity/internal/proxy"
	"github.com/YO-WHATS-UP2/goverity/internal/sumdb"
	"github.com/YO-WHATS-UP2/goverity/internal/vcs"
)

// Proxy is the subset of the GOPROXY client the checker needs.
type Proxy interface {
	Info(ctx context.Context, mod, ver string) (*proxy.Info, error)
	Zip(ctx context.Context, mod, ver string) (io.ReadCloser, error)
}

// SumDB looks up verified checksum-database hashes.
type SumDB interface {
	Lookup(ctx context.Context, mod, ver string) (sumdb.Hashes, error)
}

// Resolver maps a module path to its repository.
type Resolver interface {
	Resolve(ctx context.Context, modPath string) (vcs.RepoRoot, error)
}

// Mirrors keeps local copies of repositories up to date.
type Mirrors interface {
	Sync(ctx context.Context, url string) (*vcs.Repo, error)
}

// Checker runs source-correspondence checks.
type Checker struct {
	Proxy    Proxy
	SumDB    SumDB
	Resolver Resolver
	Mirrors  Mirrors
	Now      func() time.Time // for tests; defaults to time.Now
}

// Result is the outcome of one check, with the evidence behind it.
type Result struct {
	Module    string
	Version   string
	Verdict   diagnose.Verdict
	Reasons   []string
	CheckedAt time.Time

	Repo   *vcs.RepoRoot `json:",omitempty"`
	Origin *proxy.Origin `json:",omitempty"` // what the proxy recorded
	Tag    string        `json:",omitempty"` // git tag checked ("" for pseudo-versions)
	Dir    string        `json:",omitempty"` // module directory in the repository
	Commit string        `json:",omitempty"` // where the version resolves today

	SumDBHash        string    `json:",omitempty"`
	RecreatedHash    string    `json:",omitempty"` // recreated at Commit
	OriginCommitHash string    `json:",omitempty"` // recreated at Origin.Hash, if the tag moved
	ProxyZipHash     string    `json:",omitempty"` // only computed on mismatch
	Diff             *FileDiff `json:",omitempty"`
}

// FileDiff lists how the proxy's zip differs from the recreated one.
type FileDiff struct {
	OnlyInProxy []string `json:",omitempty"`
	OnlyInRepo  []string `json:",omitempty"`
	Changed     []string `json:",omitempty"`
}

func (r *Result) reason(format string, args ...any) {
	r.Reasons = append(r.Reasons, fmt.Sprintf(format, args...))
}

func (r *Result) inconclusive(format string, args ...any) *Result {
	r.Verdict = diagnose.Inconclusive
	r.reason(format, args...)
	return r
}

// Check verifies mod@ver. Failures to gather evidence produce an
// Inconclusive result; an error is returned only if ctx is done.
func (c *Checker) Check(ctx context.Context, mod, ver string) (*Result, error) {
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	r := &Result{Module: mod, Version: ver, CheckedAt: now().UTC()}
	res, err := c.check(ctx, r)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return res, err
}

func (c *Checker) check(ctx context.Context, r *Result) (*Result, error) {
	mod := r.Module

	info, err := c.Proxy.Info(ctx, mod, r.Version)
	if err != nil {
		return r.inconclusive("proxy: %v", err), nil
	}
	if info.Version != r.Version {
		r.reason("proxy resolved %s to %s", r.Version, info.Version)
		r.Version = info.Version
	}
	ver := r.Version
	r.Origin = info.Origin
	if info.Origin == nil || info.Origin.Hash == "" {
		r.reason("proxy has no Origin record for this version; tag movement can't be detected")
	}

	sums, err := c.SumDB.Lookup(ctx, mod, ver)
	if err != nil {
		return r.inconclusive("checksum database: %v", err), nil
	}
	r.SumDBHash = sums.Zip

	rr, err := c.Resolver.Resolve(ctx, mod)
	if err != nil {
		return r.inconclusive("resolve repository: %v", err), nil
	}
	r.Repo = &rr
	if o := info.Origin; o != nil && o.URL != "" && !sameRepo(o.URL, rr.URL) {
		r.reason("proxy fetched from %s, but the module path now resolves to %s", o.URL, rr.URL)
	}

	repo, err := c.Mirrors.Sync(ctx, rr.URL)
	if err != nil {
		return r.inconclusive("fetch repository: %v", err), nil
	}

	commit, err := c.resolveVersion(ctx, r, repo, rr)
	if err != nil {
		if errors.Is(err, vcs.ErrRevNotFound) {
			c.explainMissing(ctx, r, repo, rr)
			return r.inconclusive("%s no longer exists in the repository", describeRev(r)), nil
		}
		return r.inconclusive("resolve version: %v", err), nil
	}
	r.Commit = commit

	recreated, cleanup, err := c.recreate(ctx, repo, rr, mod, ver, commit, &r.Dir)
	if err != nil {
		return r.inconclusive("recreate module zip: %v", err), nil
	}
	defer cleanup()
	r.RecreatedHash = recreated.h1

	moved := info.Origin != nil && info.Origin.Hash != "" && info.Origin.Hash != commit
	if moved {
		r.reason("%s now points at %s; the proxy recorded %s", describeRev(r), short(commit), short(info.Origin.Hash))
	}

	if recreated.h1 == r.SumDBHash {
		if moved {
			r.Verdict = diagnose.TagMovedSameContent
			r.reason("module content at the new commit is identical to what the proxy serves")
		} else {
			r.Verdict = diagnose.Match
		}
		return r, nil
	}

	// Content differs. Gather evidence: which files, and is the proxy at
	// least consistent with the checksum database?
	r.reason("recreated h1 %s differs from checksum database h1 %s", recreated.h1, r.SumDBHash)
	if err := c.diffAgainstProxy(ctx, r, recreated.path); err != nil {
		r.reason("could not diff against the proxy zip: %v", err)
	} else if r.ProxyZipHash != r.SumDBHash {
		r.reason("the proxy's zip (h1 %s) does not match the checksum database", r.ProxyZipHash)
		r.Verdict = diagnose.SourceMismatch
		return r, nil
	}

	if moved {
		if err := repo.FetchCommit(ctx, info.Origin.Hash); err != nil {
			r.reason("could not fetch the originally recorded commit %s: %v", short(info.Origin.Hash), err)
		} else {
			var oldDir string
			old, oldCleanup, err := c.recreate(ctx, repo, rr, mod, ver, info.Origin.Hash, &oldDir)
			if err != nil {
				r.reason("could not recreate at the originally recorded commit: %v", err)
			} else {
				defer oldCleanup()
				r.OriginCommitHash = old.h1
				if old.h1 == r.SumDBHash {
					r.Verdict = diagnose.TagMoved
					r.reason("the proxy's content matches commit %s, where the tag pointed when the proxy fetched it", short(info.Origin.Hash))
					return r, nil
				}
				r.reason("recreation at the originally recorded commit doesn't match either (h1 %s)", old.h1)
			}
		}
	}

	r.Verdict = diagnose.SourceMismatch
	return r, nil
}

// resolveVersion finds the commit for r.Version: by tag for releases, by
// the embedded hash prefix for pseudo-versions.
func (c *Checker) resolveVersion(ctx context.Context, r *Result, repo *vcs.Repo, rr vcs.RepoRoot) (string, error) {
	if module.IsPseudoVersion(r.Version) {
		rev, err := module.PseudoVersionRev(r.Version)
		if err != nil {
			return "", err
		}
		return repo.ResolveCommit(ctx, rev)
	}
	_, tagPrefix, err := repo.ModuleDir(ctx, rr, r.Module, "")
	if err != nil {
		return "", err
	}
	r.Tag = tagPrefix + strings.TrimSuffix(r.Version, "+incompatible")
	return repo.ResolveTag(ctx, r.Tag)
}

// explainMissing adds evidence when the tag or commit is gone: does the
// proxy's content still match the commit it recorded?
func (c *Checker) explainMissing(ctx context.Context, r *Result, repo *vcs.Repo, rr vcs.RepoRoot) {
	o := r.Origin
	if o == nil || o.Hash == "" {
		return
	}
	if err := repo.FetchCommit(ctx, o.Hash); err != nil {
		r.reason("the recorded commit %s can't be fetched either", short(o.Hash))
		return
	}
	var dir string
	old, cleanup, err := c.recreate(ctx, repo, rr, r.Module, r.Version, o.Hash, &dir)
	if err != nil {
		r.reason("could not recreate at recorded commit %s: %v", short(o.Hash), err)
		return
	}
	defer cleanup()
	r.OriginCommitHash = old.h1
	if old.h1 == r.SumDBHash {
		r.reason("the proxy's content matches recorded commit %s, which still exists", short(o.Hash))
	} else {
		r.reason("recorded commit %s exists but doesn't match the proxy's content (h1 %s)", short(o.Hash), old.h1)
	}
}

type zipFile struct {
	path string
	h1   string
}

// recreate builds the module zip at commit into a temporary file and
// hashes it. The caller must call cleanup.
func (c *Checker) recreate(ctx context.Context, repo *vcs.Repo, rr vcs.RepoRoot, mod, ver, commit string, dirOut *string) (zipFile, func(), error) {
	dir, _, err := repo.ModuleDir(ctx, rr, mod, commit)
	if err != nil {
		return zipFile{}, func() {}, err
	}
	*dirOut = dir
	f, err := os.CreateTemp("", "goverity-recreated-*.zip")
	if err != nil {
		return zipFile{}, func() {}, err
	}
	cleanup := func() { os.Remove(f.Name()) }
	err = repo.ModuleZip(ctx, module.Version{Path: mod, Version: ver}, commit, dir, f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		cleanup()
		return zipFile{}, func() {}, err
	}
	h1, err := dirhash.HashZip(f.Name(), dirhash.DefaultHash)
	if err != nil {
		cleanup()
		return zipFile{}, func() {}, err
	}
	return zipFile{path: f.Name(), h1: h1}, cleanup, nil
}

// diffAgainstProxy downloads the proxy's zip, records its h1 and lists
// per-file differences from the recreated zip.
func (c *Checker) diffAgainstProxy(ctx context.Context, r *Result, recreatedPath string) error {
	rc, err := c.Proxy.Zip(ctx, r.Module, r.Version)
	if err != nil {
		return err
	}
	defer rc.Close()
	f, err := os.CreateTemp("", "goverity-proxy-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = io.Copy(f, rc)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if r.ProxyZipHash, err = dirhash.HashZip(f.Name(), dirhash.DefaultHash); err != nil {
		return err
	}
	theirs, err := fileHashes(f.Name())
	if err != nil {
		return err
	}
	ours, err := fileHashes(recreatedPath)
	if err != nil {
		return err
	}
	d := &FileDiff{}
	for name, h := range theirs {
		switch oh, ok := ours[name]; {
		case !ok:
			d.OnlyInProxy = append(d.OnlyInProxy, name)
		case oh != h:
			d.Changed = append(d.Changed, name)
		}
	}
	for name := range ours {
		if _, ok := theirs[name]; !ok {
			d.OnlyInRepo = append(d.OnlyInRepo, name)
		}
	}
	sort.Strings(d.OnlyInProxy)
	sort.Strings(d.OnlyInRepo)
	sort.Strings(d.Changed)
	r.Diff = d
	return nil
}

// fileHashes returns the SHA-256 of every file in a zip, keyed by name.
func fileHashes(path string) (map[string]string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	out := make(map[string]string, len(zr.File))
	for _, zf := range zr.File {
		rc, err := zf.Open()
		if err != nil {
			return nil, err
		}
		h := sha256.New()
		_, err = io.Copy(h, rc)
		rc.Close()
		if err != nil {
			return nil, err
		}
		out[zf.Name] = hex.EncodeToString(h.Sum(nil))
	}
	return out, nil
}

// sameRepo compares repository URLs, ignoring case in the host, a
// trailing slash and a .git suffix.
func sameRepo(a, b string) bool {
	norm := func(s string) string {
		u, err := url.Parse(s)
		if err != nil {
			return s
		}
		p := strings.TrimSuffix(strings.TrimSuffix(u.Path, "/"), ".git")
		return strings.ToLower(u.Host) + p
	}
	return norm(a) == norm(b)
}

func describeRev(r *Result) string {
	if r.Tag != "" {
		return "tag " + r.Tag
	}
	return "commit for " + r.Version
}

func short(hash string) string {
	if len(hash) > 12 {
		return hash[:12]
	}
	return hash
}
