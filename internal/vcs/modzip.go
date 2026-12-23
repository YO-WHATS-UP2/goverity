package vcs

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"time"

	"golang.org/x/mod/modfile"
	"golang.org/x/mod/module"
	modzip "golang.org/x/mod/zip"
)

// Limits copied from cmd/go/internal/modfetch/codehost.
const (
	MaxGoMod   = 16 << 20
	MaxLICENSE = 16 << 20
	MaxZipFile = 500 << 20
)

// ModuleDir decides which directory of the repository holds module
// modPath at rev, following cmd/go's findDir: for a /vN path, a vN/
// subdirectory with a go.mod claiming /vN wins over the code directory.
// It also returns the tag prefix for the module's versions.
func (r *Repo) ModuleDir(ctx context.Context, rr RepoRoot, modPath, rev string) (dir, tagPrefix string, err error) {
	pathPrefix, pathMajor, ok := module.SplitPathVersion(modPath)
	if !ok {
		return "", "", fmt.Errorf("invalid module path %q", modPath)
	}
	codeDir, tagPrefix, err := rr.CodeDir(pathPrefix)
	if err != nil {
		return "", "", err
	}
	if rev == "" || pathMajor == "" || strings.HasPrefix(pathMajor, ".") || rr.Root == modPath {
		return codeDir, tagPrefix, nil
	}
	dir2 := path.Join(codeDir, pathMajor[1:])
	gomod, err := r.ReadFile(ctx, rev, path.Join(dir2, "go.mod"), MaxGoMod)
	if err == nil {
		if _, major, ok := module.SplitPathVersion(modfile.ModulePath(gomod)); ok && major == pathMajor {
			return dir2, tagPrefix, nil
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", err
	}
	return codeDir, tagPrefix, nil
}

// ModuleZip writes the module zip for m at commit rev, taking files from
// subdir, the way cmd/go's codeRepo.Zip does: git archive with export
// attributes disabled, files filtered to subdir, the repository-root
// LICENSE added for subdirectory modules that lack one, then
// x/mod/zip.Create applies the module zip rules.
func (r *Repo) ModuleZip(ctx context.Context, m module.Version, rev, subdir string, dst io.Writer) error {
	f, err := os.CreateTemp("", "goverity-archive-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()

	if err := r.Archive(ctx, rev, subdir, f, MaxZipFile); err != nil {
		return err
	}
	size, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	zr, err := zip.NewReader(f, size)
	if err != nil {
		return fmt.Errorf("read git archive: %w", err)
	}

	subdir = strings.Trim(subdir, "/")
	if subdir != "" {
		subdir += "/"
	}
	var files []modzip.File
	haveLICENSE := false
	for _, zf := range zr.File {
		name, ok := strings.CutPrefix(zf.Name, "prefix/")
		if !ok {
			return fmt.Errorf("git archive entry %q lacks prefix", zf.Name)
		}
		if name, ok = strings.CutPrefix(name, subdir); !ok {
			continue
		}
		if name == "" || strings.HasSuffix(name, "/") {
			continue
		}
		files = append(files, zipEntry{name: name, f: zf})
		if name == "LICENSE" {
			haveLICENSE = true
		}
	}
	if !haveLICENSE && subdir != "" {
		data, err := r.ReadFile(ctx, rev, "LICENSE", MaxLICENSE)
		if err == nil {
			files = append(files, dataEntry{name: "LICENSE", data: data})
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return modzip.Create(dst, m, files)
}

// zipEntry adapts a file in the git archive to modzip.File.
type zipEntry struct {
	name string
	f    *zip.File
}

func (e zipEntry) Path() string                 { return e.name }
func (e zipEntry) Lstat() (os.FileInfo, error)  { return e.f.FileInfo(), nil }
func (e zipEntry) Open() (io.ReadCloser, error) { return e.f.Open() }

// dataEntry is an in-memory modzip.File.
type dataEntry struct {
	name string
	data []byte
}

func (e dataEntry) Path() string                { return e.name }
func (e dataEntry) Lstat() (os.FileInfo, error) { return dataInfo(e), nil }
func (e dataEntry) Open() (io.ReadCloser, error) {
	return io.NopCloser(bytes.NewReader(e.data)), nil
}

type dataInfo dataEntry

func (i dataInfo) Name() string           { return path.Base(i.name) }
func (i dataInfo) Size() int64            { return int64(len(i.data)) }
func (i dataInfo) Mode() os.FileMode      { return 0o644 }
func (i dataInfo) ModTime() (t time.Time) { return t }
func (i dataInfo) IsDir() bool            { return false }
func (i dataInfo) Sys() any               { return nil }
