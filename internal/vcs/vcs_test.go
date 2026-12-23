package vcs

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"golang.org/x/mod/module"
	"golang.org/x/mod/sumdb/dirhash"
	modzip "golang.org/x/mod/zip"
)

func TestParseGoImports(t *testing.T) {
	doc := `<!DOCTYPE html><html><head>
<meta name="go-import" content="example.com/a git https://git.example.com/a">
<meta name="go-import" content="example.com/b git https://git.example.com/mono sub/b">
<meta name="go-source" content="example.com/a x y z">
<meta name="go-import" content="bad">
</head><body>
<meta name="go-import" content="example.com/c git https://after.body/c">
</body></html>`
	got, err := ParseGoImports(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	want := []RepoRoot{
		{Root: "example.com/a", VCS: "git", URL: "https://git.example.com/a"},
		{Root: "example.com/b", VCS: "git", URL: "https://git.example.com/mono", Subdir: "sub/b"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestMatchGoImport(t *testing.T) {
	imports := []RepoRoot{
		{Root: "example.com/a", VCS: "git", URL: "https://git.example.com/a"},
		{Root: "example.com/a", VCS: "mod", URL: "https://proxy.example.com"},
		{Root: "example.com/hg", VCS: "hg", URL: "https://hg.example.com/x"},
		{Root: "example.com/ssh", VCS: "git", URL: "ssh://git@example.com/x"},
	}
	tests := []struct {
		path    string
		wantURL string
		wantErr bool
	}{
		{"example.com/a", "https://git.example.com/a", false},
		{"example.com/a/sub/v2", "https://git.example.com/a", false},
		{"example.com/ab", "", true}, // prefix must end at a path boundary
		{"example.com/hg", "", true},
		{"example.com/ssh", "", true},
		{"other.org/x", "", true},
	}
	for _, tt := range tests {
		rr, err := matchGoImport(imports, tt.path)
		if (err != nil) != tt.wantErr || rr.URL != tt.wantURL {
			t.Errorf("matchGoImport(%q) = %+v, %v", tt.path, rr, err)
		}
	}
}

func TestKnownHost(t *testing.T) {
	rr, ok := knownHost("github.com/owner/repo/sub/v3")
	if !ok || rr.Root != "github.com/owner/repo" || rr.URL != "https://github.com/owner/repo" {
		t.Errorf("got %+v, %v", rr, ok)
	}
	if _, ok := knownHost("github.com/owner"); ok {
		t.Error("short github path should not match")
	}
}

func TestCodeDir(t *testing.T) {
	tests := []struct {
		rr                  RepoRoot
		prefix, dir, tagPre string
	}{
		{RepoRoot{Root: "example.com/r"}, "example.com/r", "", ""},
		{RepoRoot{Root: "example.com/r"}, "example.com/r/tools", "tools", "tools/"},
		{RepoRoot{Root: "example.com/r", Subdir: "go"}, "example.com/r", "go", "go/"},
		{RepoRoot{Root: "example.com/r", Subdir: "go"}, "example.com/r/x", "go/x", "go/x/"},
	}
	for _, tt := range tests {
		dir, tp, err := tt.rr.CodeDir(tt.prefix)
		if err != nil || dir != tt.dir || tp != tt.tagPre {
			t.Errorf("CodeDir(%+v, %q) = %q, %q, %v", tt.rr, tt.prefix, dir, tp, err)
		}
	}
}

// --- git-backed tests ---

type testRepo struct {
	t   *testing.T
	dir string
}

func newTestRepo(t *testing.T) *testRepo {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	r := &testRepo{t: t, dir: t.TempDir()}
	r.git("init", "--quiet", "--initial-branch=main")
	return r
}

func (r *testRepo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *testRepo) write(files map[string]string) {
	r.t.Helper()
	for name, content := range files {
		p := filepath.Join(r.dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			r.t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			r.t.Fatal(err)
		}
	}
}

func (r *testRepo) commit(msg string) string {
	r.git("add", "-A")
	r.git("commit", "--quiet", "--allow-empty", "-m", msg)
	return r.git("rev-parse", "HEAD")
}

func testCache(t *testing.T) *Cache {
	return &Cache{Dir: t.TempDir(), AllowProtocols: "file"}
}

func zipH1(t *testing.T, b []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "m.zip")
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	h, err := dirhash.HashZip(p, dirhash.DefaultHash)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func zipNames(t *testing.T, b []byte) []string {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	sort.Strings(names)
	return names
}

var sampleFiles = map[string]string{
	"go.mod":                  "module example.com/lib\n\ngo 1.22\n",
	"lib.go":                  "package lib\n",
	"LICENSE":                 "root license\n",
	".gitattributes":          "ignored.txt export-ignore\nsubst.go export-subst\n",
	"ignored.txt":             "export-ignore must not apply\n",
	"subst.go":                "package lib // $Format:%H$\n",
	"vendor/modules.txt":      "# x\n",
	"vendor/x.org/y/y.go":     "package y\n",
	"tools/go.mod":            "module example.com/lib/tools\n",
	"tools/gen.go":            "package main\n",
	"internal/parse/p.go":     "package parse\n",
	".github/workflows/c.yml": "on: push\n",
}

func TestModuleZipMatchesCreateFromDir(t *testing.T) {
	src := newTestRepo(t)
	src.write(sampleFiles)
	commit := src.commit("initial")
	src.git("tag", "v1.0.0")

	ctx := context.Background()
	repo, err := testCache(t).Sync(ctx, "file://"+src.dir)
	if err != nil {
		t.Fatal(err)
	}
	m := module.Version{Path: "example.com/lib", Version: "v1.0.0"}
	var got bytes.Buffer
	if err := repo.ModuleZip(ctx, m, commit, "", &got); err != nil {
		t.Fatal(err)
	}

	// Independent reference: zip the checked-out working tree.
	var want bytes.Buffer
	if err := modzip.CreateFromDir(&want, m, src.dir); err != nil {
		t.Fatal(err)
	}
	if g, w := zipH1(t, got.Bytes()), zipH1(t, want.Bytes()); g != w {
		t.Errorf("h1 mismatch: recreated %s, CreateFromDir %s\nrecreated: %v\nfromdir:   %v",
			g, w, zipNames(t, got.Bytes()), zipNames(t, want.Bytes()))
	}
	names := strings.Join(zipNames(t, got.Bytes()), "\n")
	for _, must := range []string{"example.com/lib@v1.0.0/ignored.txt", "example.com/lib@v1.0.0/vendor/modules.txt"} {
		if !strings.Contains(names, must) {
			t.Errorf("zip lacks %s", must)
		}
	}
	for _, mustNot := range []string{"tools/gen.go", "vendor/x.org"} {
		if strings.Contains(names, mustNot) {
			t.Errorf("zip contains %s", mustNot)
		}
	}
}

// TestCreateFromVCSHonoursExportAttributes documents a difference between
// x/mod/zip.CreateFromVCS and the go command: CreateFromVCS lets
// .gitattributes export-ignore drop files, while cmd/go disables it
// (golang/go#27153). If this test starts failing, x/mod changed: check
// whether the fix landed and delete the test.
func TestCreateFromVCSHonoursExportAttributes(t *testing.T) {
	src := newTestRepo(t)
	src.write(sampleFiles)
	commit := src.commit("initial")

	m := module.Version{Path: "example.com/lib", Version: "v1.0.0"}
	var viaXMod bytes.Buffer
	if err := modzip.CreateFromVCS(&viaXMod, m, src.dir, commit, ""); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(zipNames(t, viaXMod.Bytes()), "\n"), "ignored.txt") {
		t.Fatal("CreateFromVCS now includes export-ignore'd files; the discrepancy may be fixed upstream")
	}
}

func TestModuleZipSubdirAddsRootLicense(t *testing.T) {
	src := newTestRepo(t)
	src.write(sampleFiles)
	commit := src.commit("initial")

	ctx := context.Background()
	repo, err := testCache(t).Sync(ctx, "file://"+src.dir)
	if err != nil {
		t.Fatal(err)
	}
	m := module.Version{Path: "example.com/lib/tools", Version: "v0.1.0"}
	var got bytes.Buffer
	if err := repo.ModuleZip(ctx, m, commit, "tools", &got); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"example.com/lib/tools@v0.1.0/LICENSE",
		"example.com/lib/tools@v0.1.0/gen.go",
		"example.com/lib/tools@v0.1.0/go.mod",
	}
	if g := zipNames(t, got.Bytes()); strings.Join(g, ",") != strings.Join(want, ",") {
		t.Errorf("files = %v, want %v", g, want)
	}
}

func TestSyncFollowsMovedAndAnnotatedTags(t *testing.T) {
	src := newTestRepo(t)
	src.write(map[string]string{"go.mod": "module example.com/lib\n", "a.go": "package lib\n"})
	c1 := src.commit("one")
	src.git("tag", "v1.0.0")
	src.write(map[string]string{"a.go": "package lib // changed\n"})
	c2 := src.commit("two")
	src.git("tag", "-a", "v1.1.0", "-m", "annotated")

	ctx := context.Background()
	cache := testCache(t)
	repo, err := cache.Sync(ctx, "file://"+src.dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.ResolveTag(ctx, "v1.0.0"); got != c1 {
		t.Errorf("v1.0.0 = %s, want %s", got, c1)
	}
	if got, _ := repo.ResolveTag(ctx, "v1.1.0"); got != c2 {
		t.Errorf("annotated v1.1.0 = %s, want peeled commit %s", got, c2)
	}

	// Force-move v1.0.0 and delete v1.1.0 upstream.
	src.git("tag", "-f", "v1.0.0", c2)
	src.git("tag", "-d", "v1.1.0")
	if repo, err = cache.Sync(ctx, "file://"+src.dir); err != nil {
		t.Fatal(err)
	}
	if got, _ := repo.ResolveTag(ctx, "v1.0.0"); got != c2 {
		t.Errorf("moved v1.0.0 = %s, want %s", got, c2)
	}
	if _, err := repo.ResolveTag(ctx, "v1.1.0"); err == nil {
		t.Error("deleted tag still resolves")
	}
	if got, err := repo.ResolveCommit(ctx, c1[:12]); err != nil || got != c1 {
		t.Errorf("old commit by prefix = %s, %v", got, err)
	}
}

func TestModuleDirMajorSubdirectory(t *testing.T) {
	src := newTestRepo(t)
	src.write(map[string]string{
		"go.mod":    "module example.com/lib\n",
		"v2/go.mod": "module example.com/lib/v2\n",
		"v2/a.go":   "package lib\n",
	})
	commit := src.commit("v2 subdir")
	ctx := context.Background()
	repo, err := testCache(t).Sync(ctx, "file://"+src.dir)
	if err != nil {
		t.Fatal(err)
	}
	rr := RepoRoot{Root: "example.com/lib", VCS: "git", URL: "file://" + src.dir}
	dir, tp, err := repo.ModuleDir(ctx, rr, "example.com/lib/v2", commit)
	if err != nil || dir != "v2" || tp != "" {
		t.Errorf("ModuleDir = %q, %q, %v; want v2, \"\"", dir, tp, err)
	}
	dir, _, err = repo.ModuleDir(ctx, rr, "example.com/lib", commit)
	if err != nil || dir != "" {
		t.Errorf("root ModuleDir = %q, %v", dir, err)
	}
}

func TestSyncRejectsDisallowedProtocol(t *testing.T) {
	src := newTestRepo(t)
	src.commit("empty")
	c := &Cache{Dir: t.TempDir()} // default: https only
	if _, err := c.Sync(context.Background(), "file://"+src.dir); err == nil {
		t.Fatal("file:// URL accepted with https-only policy")
	}
}
