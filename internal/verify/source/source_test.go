package source

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb/dirhash"

	"github.com/YO-WHATS-UP2/goverity/internal/diagnose"
	"github.com/YO-WHATS-UP2/goverity/internal/proxy"
	"github.com/YO-WHATS-UP2/goverity/internal/sumdb"
	"github.com/YO-WHATS-UP2/goverity/internal/vcs"
)

const modPath = "example.com/lib"

// fixture is an upstream git repo plus fakes for the proxy, checksum
// database and resolver, frozen at the moment the "proxy" first fetched.
type fixture struct {
	t       *testing.T
	dir     string
	checker *Checker
	proxy   *fakeProxy
	sums    fakeSumDB
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	f := &fixture{t: t, dir: t.TempDir(), proxy: &fakeProxy{}, sums: fakeSumDB{}}
	f.git("init", "--quiet", "--initial-branch=main")
	cache := &vcs.Cache{Dir: t.TempDir(), AllowProtocols: "file"}
	f.checker = &Checker{
		Proxy:    f.proxy,
		SumDB:    f.sums,
		Resolver: fakeResolver{vcs.RepoRoot{Root: modPath, VCS: "git", URL: "file://" + f.dir}},
		Mirrors:  cache,
		Now:      func() time.Time { return time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC) },
	}
	return f
}

func (f *fixture) git(args ...string) string {
	f.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	cmd.Dir = f.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		f.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *fixture) commit(files map[string]string, msg string) string {
	f.t.Helper()
	for name, content := range files {
		p := filepath.Join(f.dir, name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git("add", "-A")
	f.git("commit", "--quiet", "--allow-empty", "-m", msg)
	return f.git("rev-parse", "HEAD")
}

// publish simulates the proxy fetching ver at commit: it records Origin,
// caches the zip and logs its h1 in the checksum database.
func (f *fixture) publish(ver, commit string) {
	f.t.Helper()
	cache := &vcs.Cache{Dir: f.t.TempDir(), AllowProtocols: "file"}
	ctx := context.Background()
	repo, err := cache.Sync(ctx, "file://"+f.dir)
	if err != nil {
		f.t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := repo.ModuleZip(ctx, module.Version{Path: modPath, Version: ver}, commit, "", &buf); err != nil {
		f.t.Fatal(err)
	}
	f.proxy.info = &proxy.Info{Version: ver, Origin: &proxy.Origin{VCS: "git", URL: "file://" + f.dir, Hash: commit, Ref: "refs/tags/" + ver}}
	f.proxy.zip = buf.Bytes()
	f.sums[modPath+"@"+ver] = h1Of(f.t, buf.Bytes())
}

func h1Of(t *testing.T, zipBytes []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "z.zip")
	os.WriteFile(p, zipBytes, 0o644)
	h, err := dirhash.HashZip(p, dirhash.DefaultHash)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (f *fixture) check(ver string) *Result {
	f.t.Helper()
	r, err := f.checker.Check(context.Background(), modPath, ver)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

type fakeProxy struct {
	info *proxy.Info
	zip  []byte
}

func (p *fakeProxy) Info(ctx context.Context, mod, ver string) (*proxy.Info, error) {
	if p.info == nil || p.info.Version != ver {
		return nil, &proxy.NotFoundError{Path: mod + "@" + ver, Status: 404}
	}
	return p.info, nil
}

func (p *fakeProxy) Zip(ctx context.Context, mod, ver string) (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(p.zip)), nil
}

type fakeSumDB map[string]string

func (s fakeSumDB) Lookup(ctx context.Context, mod, ver string) (sumdb.Hashes, error) {
	h, ok := s[mod+"@"+ver]
	if !ok {
		return sumdb.Hashes{}, os.ErrNotExist
	}
	return sumdb.Hashes{Zip: h}, nil
}

type fakeResolver struct{ rr vcs.RepoRoot }

func (r fakeResolver) Resolve(ctx context.Context, mod string) (vcs.RepoRoot, error) {
	return r.rr, nil
}

var base = map[string]string{"go.mod": "module example.com/lib\n", "lib.go": "package lib\n", "LICENSE": "MIT\n"}

func assertVerdict(t *testing.T, r *Result, want diagnose.Verdict) {
	t.Helper()
	if r.Verdict != want {
		t.Fatalf("verdict = %s, want %s\nreasons:\n  %s", r.Verdict, want, strings.Join(r.Reasons, "\n  "))
	}
}

func TestMatch(t *testing.T) {
	f := newFixture(t)
	c1 := f.commit(base, "v1")
	f.git("tag", "v1.0.0")
	f.publish("v1.0.0", c1)

	r := f.check("v1.0.0")
	assertVerdict(t, r, diagnose.Match)
	if r.Commit != c1 || r.RecreatedHash != r.SumDBHash || r.Tag != "v1.0.0" {
		t.Errorf("result %+v", r)
	}
}

func TestTagMovedSameContent(t *testing.T) {
	f := newFixture(t)
	c1 := f.commit(base, "v1")
	f.git("tag", "v1.0.0")
	f.publish("v1.0.0", c1)
	c2 := f.commit(nil, "empty commit, same tree")
	f.git("tag", "-f", "v1.0.0", c2)

	r := f.check("v1.0.0")
	assertVerdict(t, r, diagnose.TagMovedSameContent)
	if r.Commit != c2 {
		t.Errorf("Commit = %s, want %s", r.Commit, c2)
	}
}

// TestTagMovedToCleanCode is the boltdb-go pattern: the proxy cached
// malicious code, then the tag was moved to clean code.
func TestTagMovedToCleanCode(t *testing.T) {
	f := newFixture(t)
	f.commit(base, "base")
	evil := f.commit(map[string]string{"lib.go": "package lib\n\nimport _ \"evil.example/backdoor\"\n"}, "evil")
	f.git("tag", "v1.0.0")
	f.publish("v1.0.0", evil)
	clean := f.commit(map[string]string{"lib.go": "package lib\n"}, "clean")
	f.git("tag", "-f", "v1.0.0", clean)

	r := f.check("v1.0.0")
	assertVerdict(t, r, diagnose.TagMoved)
	if r.OriginCommitHash != r.SumDBHash {
		t.Errorf("OriginCommitHash %s != SumDBHash %s", r.OriginCommitHash, r.SumDBHash)
	}
	if r.Diff == nil || len(r.Diff.Changed) != 1 || !strings.HasSuffix(r.Diff.Changed[0], "/lib.go") {
		t.Errorf("Diff = %+v", r.Diff)
	}
}

func TestSourceMismatch(t *testing.T) {
	f := newFixture(t)
	c1 := f.commit(base, "v1")
	f.git("tag", "v1.0.0")
	f.publish("v1.0.0", c1)
	// The proxy serves (and the database logged) content that never
	// existed at the tag: simulate by publishing from a side commit,
	// then restoring Origin to claim the tagged commit.
	side := f.commit(map[string]string{"extra.go": "package lib\n"}, "side")
	f.publish("v1.0.0", side)
	f.proxy.info.Origin.Hash = c1

	r := f.check("v1.0.0")
	assertVerdict(t, r, diagnose.SourceMismatch)
	if r.Diff == nil || len(r.Diff.OnlyInProxy) != 1 || !strings.HasSuffix(r.Diff.OnlyInProxy[0], "/extra.go") {
		t.Errorf("Diff = %+v", r.Diff)
	}
}

func TestTagDeleted(t *testing.T) {
	f := newFixture(t)
	c1 := f.commit(base, "v1")
	f.git("tag", "v1.0.0")
	f.publish("v1.0.0", c1)
	f.git("tag", "-d", "v1.0.0")

	r := f.check("v1.0.0")
	assertVerdict(t, r, diagnose.Inconclusive)
	if r.OriginCommitHash != r.SumDBHash {
		t.Errorf("should still verify the recorded commit: %+v", r)
	}
}

func TestPseudoVersion(t *testing.T) {
	f := newFixture(t)
	c1 := f.commit(base, "untagged")
	ts, err := time.Parse(time.RFC3339, f.git("log", "-1", "--format=%cI"))
	if err != nil {
		t.Fatal(err)
	}
	ver := module.PseudoVersion("v0", "", ts, c1[:12])
	f.publish(ver, c1)

	r := f.check(ver)
	assertVerdict(t, r, diagnose.Match)
	if r.Tag != "" || r.Commit != c1 {
		t.Errorf("result %+v", r)
	}
}

func TestNotOnProxy(t *testing.T) {
	f := newFixture(t)
	f.commit(base, "v1")
	r := f.check("v9.9.9")
	assertVerdict(t, r, diagnose.Inconclusive)
}

func TestSameRepo(t *testing.T) {
	if !sameRepo("https://GitHub.com/a/b.git", "https://github.com/a/b/") {
		t.Error("should match")
	}
	if sameRepo("https://github.com/a/b", "https://github.com/a/c") {
		t.Error("should differ")
	}
}
