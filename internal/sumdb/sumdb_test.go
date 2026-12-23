package sumdb

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"golang.org/x/mod/sumdb"
	"golang.org/x/mod/sumdb/note"
)

// newTestDB starts an in-process checksum database (x/mod's TestServer)
// and returns options pointing a client at it.
func newTestDB(t *testing.T, gosum func(path, vers string) ([]byte, error)) Options {
	t.Helper()
	skey, vkey, err := note.GenerateKey(rand.Reader, "test.example")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(sumdb.NewServer(sumdb.NewTestServer(skey, gosum)))
	t.Cleanup(srv.Close)
	return Options{
		Name:     "test.example",
		Key:      vkey,
		URL:      srv.URL,
		StateDir: t.TempDir(),
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
}

func fakeSums(path, vers string) ([]byte, error) {
	if path == "missing.example/m" {
		return nil, errors.New("not found")
	}
	return []byte(fmt.Sprintf("%s %s h1:zip-%s=\n%s %s/go.mod h1:mod-%s=\n", path, vers, vers, path, vers, vers)), nil
}

func TestLookupVerified(t *testing.T) {
	c, err := New(newTestDB(t, fakeSums))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, v := range []string{"v1.0.0", "v1.1.0", "v1.0.0"} { // repeat hits the cache
		h, err := c.Lookup(ctx, "example.com/m", v)
		if err != nil {
			t.Fatal(err)
		}
		if h.Zip != "h1:zip-"+v+"=" || h.GoMod != "h1:mod-"+v+"=" {
			t.Errorf("%s: got %+v", v, h)
		}
	}
}

func TestLookupMissing(t *testing.T) {
	c, err := New(newTestDB(t, fakeSums))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Lookup(context.Background(), "missing.example/m", "v1.0.0"); err == nil {
		t.Fatal("want error for missing module")
	}
}

func TestWrongKeyIsRejected(t *testing.T) {
	o := newTestDB(t, fakeSums)
	_, otherKey, err := note.GenerateKey(rand.Reader, "test.example")
	if err != nil {
		t.Fatal(err)
	}
	o.Key = otherKey
	c, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Lookup(context.Background(), "example.com/m", "v1.0.0"); err == nil {
		t.Fatal("lookup succeeded with the wrong verifier key")
	}
}

func TestWriteConfigConflict(t *testing.T) {
	p := &ops{o: Options{StateDir: t.TempDir()}}
	if err := p.WriteConfig("x/latest", []byte{}, []byte("a")); err == nil {
		t.Fatal("missing config dir should fail")
	}
	o := newTestDB(t, fakeSums)
	c, _ := New(o)
	if err := c.ops.WriteConfig("x/latest", []byte{}, []byte("a")); err != nil {
		t.Fatal(err)
	}
	if err := c.ops.WriteConfig("x/latest", []byte("stale"), []byte("b")); !errors.Is(err, sumdb.ErrWriteConflict) {
		t.Fatalf("err = %v, want ErrWriteConflict", err)
	}
}

func TestCachePathCannotEscape(t *testing.T) {
	p := &ops{o: Options{StateDir: t.TempDir()}}
	if _, ok := p.cachePath("../../etc/passwd"); ok {
		t.Error("escaping path accepted")
	}
	if full, ok := p.cachePath("test.example/lookup/m@v1"); !ok || !strings.Contains(full, "cache") {
		t.Errorf("normal path rejected: %q", full)
	}
}

func TestParseLines(t *testing.T) {
	lines := []string{
		"example.com/m v1.0.0 h1:a=",
		"example.com/m v1.0.0/go.mod h1:b=",
		"other.com/x v1.0.0 h1:c=",
	}
	h, err := parseLines(lines, "example.com/m", "v1.0.0")
	if err != nil || h.Zip != "h1:a=" || h.GoMod != "h1:b=" {
		t.Errorf("got %+v, %v", h, err)
	}
}
