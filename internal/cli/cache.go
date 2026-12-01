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
		return fmt.Errorf("usage: nixpm cache <push|pull|status> <cache-uri> [--app <name[,name2]>] [--include-toolchains]")
	}
	sub := args[0]
	cacheURI := ""
	includeToolchains := false
	appFlag := ""
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--include-toolchains":
			includeToolchains = true
		case a == "--app" && i+1 < len(args):
			i++
			appFlag = args[i]
		case strings.HasPrefix(a, "--app="):
			appFlag = strings.TrimPrefix(a, "--app=")
		case cacheURI == "":
			cacheURI = a
		}
	}
	if cacheURI == "" {
		return fmt.Errorf("usage: nixpm cache <push|pull|status> <cache-uri> [--app <name[,name2]>] [--include-toolchains]")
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

	pkgs, ecos, err := selectLockedScope(lf, appFlag)
	if err != nil {
		return err
	}
	paths := collectScopedStorePaths(lf, pkgs, ecos, includeToolchains)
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
		for _, pkg := range pkgs {
			ok := runner.ExistsInCache(cacheURI, pkg.StorePath)
			state := "MISS"
			if ok {
				state = "HIT "
				hits++
			}
			fmt.Printf("  [%s] %-28s %s\n", state, pkg.ID, shortStorePath(pkg.StorePath))
		}
		total := len(pkgs)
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

func selectLockedScope(lf *manifest.Lockfile, appFlag string) ([]manifest.LockedPackage, map[string]bool, error) {
	reqApps := splitCSV(appFlag)
	if len(reqApps) == 0 {
		return lf.Packages, map[string]bool{"js": true, "go": true, "rust": true}, nil
	}
	wantedIDs := make(map[string]bool)
	ecos := make(map[string]bool)
	for _, name := range reqApps {
		la, ok := lf.Apps[name]
		if !ok {
			return nil, nil, fmt.Errorf("app %q not found in %s", name, manifest.LockfileFilename)
		}
		for _, id := range la.PackageIDs {
			wantedIDs[id] = true
		}
		for _, eco := range la.Ecosystems {
			ecos[eco] = true
		}
	}
	var out []manifest.LockedPackage
	for _, pkg := range lf.Packages {
		if wantedIDs[pkg.ID] {
			out = append(out, pkg)
		}
	}
	return out, ecos, nil
}

func collectScopedStorePaths(lf *manifest.Lockfile, pkgs []manifest.LockedPackage, ecos map[string]bool, includeToolchains bool) []string {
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
	for _, pkg := range pkgs {
		add(pkg.StorePath)
	}
	if includeToolchains {
		if ecos["js"] {
			add(lf.Toolchains.NodeJS)
			add(lf.Toolchains.TypeScript)
		}
		if ecos["go"] {
			add(lf.Toolchains.Go)
			add(lf.Toolchains.GoStdlibCache)
			add(lf.Toolchains.GoCompile)
		}
		if ecos["rust"] {
			add(lf.Toolchains.Rustc)
			add(lf.Toolchains.LinkerCC)
		}
	}
	return out
}
