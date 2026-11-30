package cli

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

func cmdCache(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: nixpm cache <push|pull|status> <cache-uri> [--include-toolchains]")
	}
	sub := args[0]
	cacheURI := args[1]
	includeToolchains := false
	for _, a := range args[2:] {
		if a == "--include-toolchains" {
			includeToolchains = true
		}
	}

	// Normalize local directory path into file:// binary cache URI
	if !strings.Contains(cacheURI, "://") {
		abs, err := filepath.Abs(cacheURI)
		if err != nil {
			return err
		}
		cacheURI = "file://" + abs
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	lf, err := manifest.LoadLockfile(dir)
	if err != nil {
		return fmt.Errorf("loading %s (run 'nixpm install' first): %w", manifest.LockfileFilename, err)
	}

	paths := collectLockedStorePaths(lf, includeToolchains)
	runner := nix.NewRunner(nil, nil)

	switch sub {
	case "push":
		start := time.Now()
		fmt.Printf("Pushing %d pre-compiled Nix store paths (+ closures) to %s...\n", len(paths), cacheURI)
		if err := runner.CopyToCache(cacheURI, paths); err != nil {
			return err
		}
		fmt.Printf("Pushed %d store roots to shared binary cache %s in %s\n",
			len(paths), cacheURI, time.Since(start).Round(time.Millisecond))
		return nil

	case "pull":
		start := time.Now()
		fmt.Printf("Pulling %d pre-compiled Nix store paths from %s...\n", len(paths), cacheURI)
		if err := runner.CopyFromCache(cacheURI, paths); err != nil {
			return err
		}
		fmt.Printf("Pulled %d store roots from %s in %s\n",
			len(paths), cacheURI, time.Since(start).Round(time.Millisecond))
		return nil

	case "status":
		hits := 0
		for _, pkg := range lf.Packages {
			ok := runner.ExistsInCache(cacheURI, pkg.StorePath)
			state := "MISS"
			if ok {
				state = "HIT "
				hits++
			}
			fmt.Printf("  [%s] %-28s %s\n", state, pkg.ID, shortStorePath(pkg.StorePath))
		}
		total := len(lf.Packages)
		pct := 0.0
		if total > 0 {
			pct = float64(hits) * 100.0 / float64(total)
		}
		fmt.Printf("\nBinary cache hit rate at %s: %d/%d (%.1f%%)\n", cacheURI, hits, total, pct)
		return nil

	default:
		return fmt.Errorf("unknown cache subcommand %q (expected push, pull, or status)", sub)
	}
}

func collectLockedStorePaths(lf *manifest.Lockfile, includeToolchains bool) []string {
	seen := make(map[string]bool)
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		root := storeRootOf(p)
		if !seen[root] {
			seen[root] = true
			out = append(out, root)
		}
	}
	for _, pkg := range lf.Packages {
		add(pkg.StorePath)
	}
	if includeToolchains {
		add(lf.Toolchains.NodeJS)
		add(lf.Toolchains.TypeScript)
		add(lf.Toolchains.Go)
		add(lf.Toolchains.GoStdlibCache)
		add(lf.Toolchains.Rustc)
		add(lf.Toolchains.LinkerCC)
	}
	return out
}
