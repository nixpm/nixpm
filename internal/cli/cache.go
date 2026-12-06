package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

func cmdCache(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: nixpm cache <setup|push|pull|status> ...")
	}
	sub := args[0]
	if sub == "setup" {
		return cmdCacheSetup(args[1:])
	}
	if len(args) < 2 {
		return fmt.Errorf("usage: nixpm cache <push|pull|status> <cache-uri> [--app <name[,name2]>] [--include-toolchains] [--sign <key-file>] [--skip-substituter <url>]")
	}
	cacheURI := ""
	includeToolchains := false
	appFlag := ""
	signKeyFile := ""
	skipSubstituter := ""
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
		case a == "--sign" && i+1 < len(args):
			i++
			signKeyFile = args[i]
		case strings.HasPrefix(a, "--sign="):
			signKeyFile = strings.TrimPrefix(a, "--sign=")
		case a == "--skip-substituter" && i+1 < len(args):
			i++
			skipSubstituter = args[i]
		case strings.HasPrefix(a, "--skip-substituter="):
			skipSubstituter = strings.TrimPrefix(a, "--skip-substituter=")
		case cacheURI == "":
			cacheURI = a
		}
	}
	if cacheURI == "" {
		return fmt.Errorf("usage: nixpm cache <push|pull|status> <cache-uri> [--app <name[,name2]>] [--include-toolchains] [--sign <key-file>] [--skip-substituter <url>]")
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
		uploadPaths := paths
		if skipSubstituter != "" {
			closure, err := runner.ClosurePaths(paths)
			if err != nil {
				return fmt.Errorf("computing closure for deduplication: %w", err)
			}
			filtered, err := runner.FilterUncachedPaths(skipSubstituter, closure)
			if err != nil {
				return fmt.Errorf("filtering cached paths against %s: %w", skipSubstituter, err)
			}
			fmt.Printf("Deduplicated against %s: %d/%d closure paths unique to push\n",
				skipSubstituter, len(filtered), len(closure))
			uploadPaths = filtered
		}
		if len(uploadPaths) == 0 {
			fmt.Printf("All paths already cached at %s — nothing to upload.\n", skipSubstituter)
			return nil
		}
		if signKeyFile != "" {
			fmt.Printf("Signing %d store paths with %s...\n", len(uploadPaths), signKeyFile)
			if err := runner.SignPaths(signKeyFile, uploadPaths); err != nil {
				return fmt.Errorf("signing store paths: %w", err)
			}
		}
		if skipSubstituter != "" {
			fmt.Printf("Pushing %d deduplicated Nix store paths (--no-recursive) to %s...\n", len(uploadPaths), cacheURI)
			if err := runner.CopyPathsNoRecursiveToCache(cacheURI, uploadPaths); err != nil {
				return err
			}
		} else {
			fmt.Printf("Pushing %d pre-compiled Nix store paths (+ closures) to %s...\n", len(uploadPaths), cacheURI)
			if err := runner.CopyToCache(cacheURI, uploadPaths); err != nil {
				return err
			}
		}
		fmt.Printf("Pushed %d store roots to shared binary cache %s in %s\n",
			len(uploadPaths), cacheURI, time.Since(start).Round(time.Millisecond))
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
		hostSys, _ := runner.CurrentSystem()
		if hostSys == "" || !lf.HasSystem(hostSys) {
			hostSys = lf.DefaultSystem()
		}
		hits := 0
		for _, pkg := range pkgs {
			sp := pkg.StorePathFor(hostSys)
			ok := sp != "" && runner.ExistsInCache(cacheURI, sp)
			state := "MISS"
			if ok {
				state = "HIT "
				hits++
			}
			fmt.Printf("  [%s] %-28s %s\n", state, pkg.ID, shortStorePath(sp))
		}
		total := len(pkgs)
		pct := 0.0
		if total > 0 {
			pct = float64(hits) * 100.0 / float64(total)
		}
		fmt.Printf("\nBinary cache hit rate at %s: %d/%d (%.1f%%)\n", cacheURI, hits, total, pct)
		return nil

	default:
		return fmt.Errorf("unknown cache subcommand %q (expected setup, push, pull, or status)", sub)
	}
}

func cmdCacheSetup(args []string) error {
	cacheURL := nix.DefaultPublicCacheURL
	pubKey := nix.DefaultPublicCacheKey
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--url" && i+1 < len(args):
			i++
			cacheURL = args[i]
		case strings.HasPrefix(args[i], "--url="):
			cacheURL = strings.TrimPrefix(args[i], "--url=")
		case args[i] == "--key" && i+1 < len(args):
			i++
			pubKey = args[i]
		case strings.HasPrefix(args[i], "--key="):
			pubKey = strings.TrimPrefix(args[i], "--key=")
		}
	}

	runner := nix.NewRunner(nil, nil)
	cfg, err := runner.NixShowConfig()
	subConfigured := false
	keyConfigured := pubKey == ""
	if err == nil {
		if strings.Contains(cfg["substituters"], cacheURL) || strings.Contains(cfg["extra-substituters"], cacheURL) {
			subConfigured = true
		}
		if pubKey != "" && (strings.Contains(cfg["trusted-public-keys"], pubKey) || strings.Contains(cfg["extra-trusted-public-keys"], pubKey)) {
			keyConfigured = true
		}
	}

	fmt.Printf("nixpm public binary cache setup (%s)\n\n", cacheURL)
	if subConfigured && keyConfigured {
		fmt.Printf("  [OK]   %s is already trusted by your Nix daemon.\n", cacheURL)
		return nil
	}
	if !subConfigured {
		fmt.Printf("  [INFO] %s is not yet listed in your system nix.conf substituters.\n", cacheURL)
	}
	if !keyConfigured {
		fmt.Printf("  [INFO] Public key %s is not yet in trusted-public-keys.\n", pubKey)
	}

	isNixOS := false
	if _, statErr := os.Stat("/etc/NIXOS"); statErr == nil {
		isNixOS = true
	}

	fmt.Println("\nTo enable zero-compile pre-built installs on multi-user Nix:")
	if isNixOS {
		fmt.Println("\n# NixOS (configuration.nix or flake module):")
		fmt.Println("nix.settings = {")
		fmt.Printf("  extra-substituters = [ %q ];\n", cacheURL)
		if pubKey != "" {
			fmt.Printf("  extra-trusted-public-keys = [ %q ];\n", pubKey)
		}
		fmt.Println("};")
	} else {
		confPath := "/etc/nix/nix.custom.conf"
		if _, statErr := os.Stat(confPath); statErr != nil {
			confPath = "/etc/nix/nix.conf"
		}
		fmt.Printf("\n# Add to %s:\n", confPath)
		fmt.Printf("extra-substituters = %s\n", cacheURL)
		if pubKey != "" {
			fmt.Printf("extra-trusted-public-keys = %s\n", pubKey)
		}
		if runtime.GOOS == "darwin" {
			fmt.Println("\n# Then restart nix-daemon (macOS):")
			fmt.Println("sudo launchctl kickstart -k system/org.nixos.nix-daemon")
		} else {
			fmt.Println("\n# Then restart nix-daemon (Linux):")
			fmt.Println("sudo systemctl restart nix-daemon")
		}
	}
	fmt.Println("\nOpt out anytime with NIXPM_NO_PUBLIC_CACHE=1 or `[cache] use_public_cache = false` in nixpm.toml.")
	return nil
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
	hostSys, _ := nix.NewRunner(nil, nil).CurrentSystem()
	if hostSys == "" || !lf.HasSystem(hostSys) {
		hostSys = lf.DefaultSystem()
	}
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
		add(pkg.StorePathFor(hostSys))
	}
	if includeToolchains {
		tc := lf.ToolchainsFor(hostSys)
		if ecos["js"] {
			add(tc.NodeJS)
			add(tc.TypeScript)
		}
		if ecos["go"] {
			add(tc.Go)
			add(tc.GoStdlibCache)
			add(tc.GoStdlibCacheCgo)
			add(tc.GoCompile)
			add(tc.GoCC)
		}
		if ecos["rust"] {
			add(tc.Rustc)
			add(tc.LinkerCC)
		}
	}
	return out
}
