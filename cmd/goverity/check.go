package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/YO-WHATS-UP2/goverity/internal/diagnose"
	"github.com/YO-WHATS-UP2/goverity/internal/proxy"
	"github.com/YO-WHATS-UP2/goverity/internal/sumdb"
	"github.com/YO-WHATS-UP2/goverity/internal/vcs"
	"github.com/YO-WHATS-UP2/goverity/internal/verify/source"
)

// exitError carries a specific exit status without an error message.
type exitError struct{ code int }

func (e exitError) Error() string { return fmt.Sprintf("exit %d", e.code) }

// Exit codes for check, so scripts and CI can act on the verdict.
const (
	exitMismatch     = 3 // tag_moved or source_mismatch
	exitInconclusive = 4
)

func defaultCacheDir() string {
	if d, err := os.UserCacheDir(); err == nil {
		return filepath.Join(d, "goverity")
	}
	return filepath.Join(os.TempDir(), "goverity")
}

func runCheck(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var cf commonFlags
	cf.register(fs)
	cacheDir := fs.String("cache", defaultCacheDir(), "directory for repository mirrors and checksum-database state")
	asJSON := fs.Bool("json", false, "print the full result as JSON")
	verbose := fs.Bool("v", false, "log progress to stderr")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("%w: %v", errUsage, err)
	}
	if fs.NArg() != 1 {
		return fmt.Errorf("%w: check takes exactly one argument", errUsage)
	}
	mod, ver, ok := strings.Cut(fs.Arg(0), "@")
	if !ok || mod == "" || ver == "" {
		return fmt.Errorf("%w: want <module>@<version>, got %q", errUsage, fs.Arg(0))
	}
	if cf.timeout == 60*time.Second {
		cf.timeout = 10 * time.Minute // cloning can take a while
	}
	ctx, cancel := context.WithTimeout(ctx, cf.timeout)
	defer cancel()

	level := slog.LevelWarn
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	db, err := sumdb.New(sumdb.Options{StateDir: filepath.Join(*cacheDir, "sumdb"), Logger: logger})
	if err != nil {
		return err
	}
	pc := proxy.New(cf.proxyURL)
	checker := &source.Checker{
		Proxy:    pc,
		SumDB:    db,
		Resolver: &vcs.Resolver{HTTP: &http.Client{Timeout: 30 * time.Second}, UserAgent: pc.UserAgent},
		Mirrors:  &vcs.Cache{Dir: filepath.Join(*cacheDir, "vcs")},
	}
	res, err := checker.Check(ctx, mod, ver)
	if err != nil {
		return err
	}

	if *asJSON {
		if err := printJSON(stdout, res); err != nil {
			return err
		}
	} else {
		printResult(stdout, res)
	}
	switch res.Verdict {
	case diagnose.Match, diagnose.TagMovedSameContent:
		return nil
	case diagnose.Inconclusive:
		return exitError{exitInconclusive}
	default:
		return exitError{exitMismatch}
	}
}

func printResult(w io.Writer, r *source.Result) {
	fmt.Fprintf(w, "%s@%s: %s\n", r.Module, r.Version, r.Verdict)
	if r.Repo != nil {
		fmt.Fprintf(w, "  repository  %s\n", r.Repo.URL)
	}
	if r.Tag != "" {
		fmt.Fprintf(w, "  tag         %s\n", r.Tag)
	}
	if r.Dir != "" {
		fmt.Fprintf(w, "  directory   %s\n", r.Dir)
	}
	if r.Origin != nil && r.Origin.Hash != "" {
		fmt.Fprintf(w, "  proxy saw   %s\n", r.Origin.Hash)
	}
	if r.Commit != "" {
		fmt.Fprintf(w, "  now at      %s\n", r.Commit)
	}
	if r.SumDBHash != "" {
		fmt.Fprintf(w, "  sumdb h1    %s\n", r.SumDBHash)
	}
	if r.RecreatedHash != "" {
		fmt.Fprintf(w, "  recreated   %s\n", r.RecreatedHash)
	}
	if r.OriginCommitHash != "" {
		fmt.Fprintf(w, "  at proxy's commit %s\n", r.OriginCommitHash)
	}
	if d := r.Diff; d != nil {
		for _, n := range d.Changed {
			fmt.Fprintf(w, "  changed       %s\n", n)
		}
		for _, n := range d.OnlyInProxy {
			fmt.Fprintf(w, "  only in proxy %s\n", n)
		}
		for _, n := range d.OnlyInRepo {
			fmt.Fprintf(w, "  only in repo  %s\n", n)
		}
	}
	for _, reason := range r.Reasons {
		fmt.Fprintf(w, "  - %s\n", reason)
	}
}
