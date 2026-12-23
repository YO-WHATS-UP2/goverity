// Package vcs finds the repository behind a module path and reads module
// content out of git exactly the way the go command does.
package vcs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/html"
)

// RepoRoot describes where a module path's code lives.
type RepoRoot struct {
	Root   string // import path prefix that corresponds to the repository root
	VCS    string // "git", "hg", ...
	URL    string // repository URL
	Subdir string // optional 4th go-import field: directory within the repo for Root
}

// ErrUnsupported is returned for repositories Goverity cannot check yet
// (non-git VCS, non-HTTPS URLs, "mod" proxy redirects).
var ErrUnsupported = errors.New("unsupported repository")

// Resolver turns module paths into repository roots.
type Resolver struct {
	HTTP      *http.Client
	UserAgent string
}

// Resolve finds the repository for a module path. Well-known hosts are
// mapped without a network request; everything else uses the go-import
// meta tag served at https://<path>?go-get=1.
func (r *Resolver) Resolve(ctx context.Context, modPath string) (RepoRoot, error) {
	if rr, ok := knownHost(modPath); ok {
		return rr, nil
	}
	imports, err := r.fetchGoImports(ctx, modPath)
	if err != nil {
		return RepoRoot{}, err
	}
	return matchGoImport(imports, modPath)
}

// knownHost handles hosts whose repository layout follows from the path.
func knownHost(modPath string) (RepoRoot, bool) {
	elems := strings.Split(modPath, "/")
	switch elems[0] {
	case "github.com", "bitbucket.org":
		if len(elems) < 3 || elems[1] == "" || elems[2] == "" {
			return RepoRoot{}, false
		}
		root := strings.Join(elems[:3], "/")
		return RepoRoot{Root: root, VCS: "git", URL: "https://" + root}, true
	}
	return RepoRoot{}, false
}

func (r *Resolver) fetchGoImports(ctx context.Context, modPath string) ([]RepoRoot, error) {
	u := "https://" + modPath + "?go-get=1"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if r.UserAgent != "" {
		req.Header.Set("User-Agent", r.UserAgent)
	}
	hc := r.HTTP
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("go-get %s: %w", modPath, err)
	}
	defer resp.Body.Close()
	// Like cmd/go, parse the body even on non-200 responses: some servers
	// serve the meta tag with a 404.
	imports, err := ParseGoImports(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("go-get %s: %w", modPath, err)
	}
	return imports, nil
}

// ParseGoImports extracts <meta name="go-import" content="root vcs url [subdir]">
// tags from an HTML document. It stops at </head> or <body>, like cmd/go.
func ParseGoImports(r io.Reader) ([]RepoRoot, error) {
	z := html.NewTokenizer(r)
	var out []RepoRoot
	for {
		switch z.Next() {
		case html.ErrorToken:
			if errors.Is(z.Err(), io.EOF) {
				return out, nil
			}
			return out, z.Err()
		case html.EndTagToken:
			if name, _ := z.TagName(); string(name) == "head" {
				return out, nil
			}
		case html.StartTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			switch string(name) {
			case "body":
				return out, nil
			case "meta":
				if !hasAttr {
					continue
				}
				var metaName, content string
				for {
					k, v, more := z.TagAttr()
					switch strings.ToLower(string(k)) {
					case "name":
						metaName = string(v)
					case "content":
						content = string(v)
					}
					if !more {
						break
					}
				}
				if metaName != "go-import" {
					continue
				}
				f := strings.Fields(content)
				if len(f) != 3 && len(f) != 4 {
					continue
				}
				rr := RepoRoot{Root: f[0], VCS: f[1], URL: f[2]}
				if len(f) == 4 {
					rr.Subdir = f[3]
				}
				out = append(out, rr)
			}
		}
	}
}

// matchGoImport picks the go-import entry whose root is a path prefix of
// modPath. Entries with VCS "mod" (proxy redirects) are ignored when a real
// VCS entry also matches.
func matchGoImport(imports []RepoRoot, modPath string) (RepoRoot, error) {
	var matches []RepoRoot
	for _, im := range imports {
		if modPath == im.Root || strings.HasPrefix(modPath, im.Root+"/") {
			matches = append(matches, im)
		}
	}
	var real []RepoRoot
	for _, m := range matches {
		if m.VCS != "mod" {
			real = append(real, m)
		}
	}
	switch {
	case len(matches) == 0:
		return RepoRoot{}, fmt.Errorf("no go-import meta tag matches %s", modPath)
	case len(real) == 0:
		return RepoRoot{}, fmt.Errorf("%w: %s only offers a module proxy (vcs \"mod\")", ErrUnsupported, modPath)
	case len(real) > 1:
		return RepoRoot{}, fmt.Errorf("%s: %d conflicting go-import meta tags", modPath, len(real))
	}
	rr := real[0]
	if rr.VCS != "git" {
		return RepoRoot{}, fmt.Errorf("%w: %s uses %s", ErrUnsupported, modPath, rr.VCS)
	}
	if u, err := url.Parse(rr.URL); err != nil || u.Scheme != "https" || u.Host == "" {
		return RepoRoot{}, fmt.Errorf("%w: %s has non-HTTPS repository URL %q", ErrUnsupported, modPath, rr.URL)
	}
	return rr, nil
}

// CodeDir returns the directory inside the repository that corresponds to
// pathPrefix (a module path without any /vN suffix), and the tag prefix
// for its versions.
func (rr RepoRoot) CodeDir(pathPrefix string) (dir, tagPrefix string, err error) {
	if pathPrefix != rr.Root && !strings.HasPrefix(pathPrefix, rr.Root+"/") {
		return "", "", fmt.Errorf("module path %s is not under repository root %s", pathPrefix, rr.Root)
	}
	rel := strings.TrimPrefix(strings.TrimPrefix(pathPrefix, rr.Root), "/")
	dir = rel
	if rr.Subdir != "" {
		dir = strings.Trim(rr.Subdir+"/"+rel, "/")
	}
	if dir != "" {
		tagPrefix = dir + "/"
	}
	return dir, tagPrefix, nil
}
