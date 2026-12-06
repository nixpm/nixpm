package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
	"nixpm.dev/nixpm/internal/shim"
)

func cmdDoctor(args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	appFlag := fs.String("app", "", "Audit ONLY the specified monorepo app(s), comma-separated")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}
	lf, err := manifest.LoadLockfile(dir)
	if err != nil {
		return fmt.Errorf("missing %s — run 'nixpm install' first: %w", manifest.LockfileFilename, err)
	}
	if curSys, sysErr := nix.NewRunner(nil, nil).CurrentSystem(); sysErr == nil && !lf.HasSystem(curSys) {
		manifest.HydrateStorePathsFromIndex(dir, lf, curSys)
	}

	effectiveAppFlag := *appFlag
	if effectiveAppFlag == "" && m.HasApps() {
		if cwd, err := os.Getwd(); err == nil {
			if det := m.DetectAppForDir(dir, cwd); det != "" {
				effectiveAppFlag = det
			}
		}
	}
	pkgsToCheck, ecosToCheck, err := selectLockedScope(lf, effectiveAppFlag)
	if err != nil {
		return err
	}

	hostSys, _ := nix.NewRunner(nil, nil).CurrentSystem()
	if hostSys == "" || !lf.HasSystem(hostSys) {
		hostSys = lf.DefaultSystem()
	}
	issues := 0
	var totalNarBytes int64
	scopeNote := ""
	if effectiveAppFlag != "" {
		scopeNote = fmt.Sprintf(" [app: %s]", effectiveAppFlag)
	}
	fmt.Printf("nixpm doctor — %s@%s%s (%s; locked systems: %s)\n", m.Project.Name, m.Project.Version, scopeNote, hostSys, strings.Join(lf.Systems(), ", "))
	if len(lf.Registries) > 1 {
		fmt.Printf("Registries (%d pinned snapshots):\n", len(lf.Registries))
		for name, r := range lf.Registries {
			fmt.Printf("  - %-10s %s\n", name, r.URL)
		}
	} else {
		fmt.Printf("Registry: %s\n", lf.Registry.URL)
	}
	if len(lf.Overrides) > 0 {
		fmt.Printf("Surgical overrides (%d active):\n", len(lf.Overrides))
		for _, ov := range lf.Overrides {
			src := ov.SourceRegistry
			if ov.SourcePath != "" {
				src = "path:" + ov.SourcePath
			}
			if len(ov.Features) > 0 {
				src = "features:[" + strings.Join(ov.Features, ",") + "]"
			}
			fmt.Printf("  - %s/%s -> %s\n", ov.Ecosystem, ov.Target, src)
		}
	}

	// 1. Verify every locked package in scope exists in /nix/store & passes ABI v1 validation
	advisories := 0
	var loadedManifests []*nix.PkgManifest
	for _, pkg := range pkgsToCheck {
		art, ok := pkg.ArtifactFor(hostSys)
		if !ok {
			fmt.Printf("  [FAIL] %s: missing locked platform entry for %s\n", pkg.ID, hostSys)
			issues++
			continue
		}
		totalNarBytes += art.NarSize
		pm, err := nix.LoadPkgManifest(art.StorePath)
		if err != nil {
			fmt.Printf("  [FAIL] %s: %v\n", pkg.ID, err)
			issues++
			continue
		}
		loadedManifests = append(loadedManifests, pm)
		artPath := filepath.Join(art.StorePath, pm.Artifacts.Lib)
		if _, err := os.Stat(artPath); err != nil {
			fmt.Printf("  [FAIL] %s: missing artifact %s\n", pkg.ID, artPath)
			issues++
		}
		if pm.Meta.Deprecated != "" {
			fmt.Printf("  [WARN] %s is deprecated: %s\n", pkg.ID, pm.Meta.Deprecated)
			advisories++
		}
		if len(pm.Meta.Insecure) > 0 {
			fmt.Printf("  [WARN] %s security advisory: %s\n", pkg.ID, strings.Join(pm.Meta.Insecure, "; "))
			advisories++
		}
	}
	if issues == 0 {
		fmt.Printf("  [OK]   All %d locked packages verified in /nix/store (ABI %s)\n", len(pkgsToCheck), nix.PkgABISchema)
	}
	if advisories == 0 {
		fmt.Printf("  [OK]   Zero deprecation or security advisories\n")
	} else {
		fmt.Printf("  [WARN] %d deprecation/security advisory warning(s) reported above\n", advisories)
	}
	if minAge, label, err := m.Security.EffectiveMinReleaseAge("", false); err != nil {
		fmt.Printf("  [FAIL] invalid [security].min_release_age: %v\n", err)
		issues++
	} else if minAge > 0 {
		ageViolations := findMinReleaseAgeViolations(loadedManifests, m.Security, minAge, time.Now())
		if len(ageViolations) == 0 {
			fmt.Printf("  [OK]   Minimum release age policy (%s) satisfied\n", label)
		} else {
			for _, v := range ageViolations {
				fmt.Printf("  [WARN] %s published %s ago (< min_release_age %s)\n", v.ID, formatHumanAge(v.Age), label)
			}
		}
	}

	// 2. Verify pinned toolchains for active ecosystems in scope
	tc := lf.ToolchainsFor(hostSys)
	tcChecks := map[string]string{}
	if ecosToCheck["js"] {
		tcChecks["node"] = tc.NodeJS
		tcChecks["tsc"] = tc.TypeScript
	}
	if ecosToCheck["go"] {
		tcChecks["go"] = tc.Go
		tcChecks["go-stdlib-cache"] = tc.GoStdlibCache
		if tc.GoStdlibCacheCgo != "" {
			tcChecks["go-stdlib-cache-cgo"] = tc.GoStdlibCacheCgo
		}
		if tc.GoCC != "" {
			tcChecks["go-cc"] = tc.GoCC
		}
	}
	if ecosToCheck["rust"] {
		tcChecks["rustc"] = tc.Rustc
		tcChecks["cc"] = tc.LinkerCC
	}
	tcOK := 0
	for name, p := range tcChecks {
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err != nil {
			fmt.Printf("  [FAIL] toolchain %s missing at %s\n", name, p)
			issues++
		} else {
			tcOK++
		}
	}
	fmt.Printf("  [OK]   %d pinned toolchain components verified (ABI-locked to binary cache)\n", tcOK)

	// 3. Measure local .nixpm/ footprint vs deduplicated Nix store payload
	localBytes := dirRegularFileBytes(filepath.Join(dir, shim.NixpmDir))
	fmt.Printf("  [OK]   Deduplicated /nix/store payload: %s | Local .nixpm/ shim footprint: %s\n",
		formatBytes(totalNarBytes), formatBytes(localBytes))

	// 4. Verify zero legacy language package manager lockfiles required
	legacy := []string{"package-lock.json", "yarn.lock", "pnpm-lock.yaml", "Cargo.lock", "go.sum"}
	foundLegacy := 0
	for _, f := range legacy {
		if _, err := os.Stat(filepath.Join(dir, f)); err == nil {
			fmt.Printf("  [WARN] Legacy lockfile present: %s (not needed by nixpm)\n", f)
			foundLegacy++
		}
	}
	if foundLegacy == 0 {
		fmt.Printf("  [OK]   Zero legacy package manager lockfiles (no npm/Cargo/go.sum)\n")
	}

	// 5. Audit binary cache configuration & nix-daemon trust
	cacheRunner := nix.NewRunner(m.Cache.Substituters, m.Cache.TrustedPublicKeys)
	cacheRunner.UsePublicCache = m.Cache.UsePublicCacheEnabled()
	effSubs := cacheRunner.EffectiveSubstituters()
	if len(effSubs) == 0 {
		fmt.Printf("  [INFO] Public binary cache disabled (use_public_cache=false or NIXPM_NO_PUBLIC_CACHE=1)\n")
	} else {
		fmt.Printf("  [OK]   Binary cache substituters configured: %s\n", strings.Join(effSubs, ", "))
		if allDaemonSubs, ok := readNixSubstitutersFast(); ok {
			if m.Cache.UsePublicCacheEnabled() && nix.DefaultPublicCacheURL != "" && !strings.Contains(allDaemonSubs, nix.DefaultPublicCacheURL) {
				fmt.Printf("  [INFO] %s is not yet in system nix.conf (run 'nixpm cache setup' for multi-user nix-daemon trust)\n", nix.DefaultPublicCacheURL)
			}
		} else if cfg, cfgErr := cacheRunner.NixShowConfig(); cfgErr == nil {
			allDaemonSubs := cfg["substituters"] + " " + cfg["extra-substituters"]
			if m.Cache.UsePublicCacheEnabled() && nix.DefaultPublicCacheURL != "" && !strings.Contains(allDaemonSubs, nix.DefaultPublicCacheURL) {
				fmt.Printf("  [INFO] %s is not yet in system nix.conf (run 'nixpm cache setup' for multi-user nix-daemon trust)\n", nix.DefaultPublicCacheURL)
			}
		}
	}

	if issues > 0 {
		return fmt.Errorf("doctor found %d issue(s)", issues)
	}
	fmt.Println("\nStatus: HEALTHY")
	return nil
}

// readNixSubstitutersFast reads substituters/extra-substituters directly from
// /etc/nix/nix.conf and user nix.conf without spawning `nix show-config` (~850 ENOENTs!).
func readNixSubstitutersFast() (string, bool) {
	var paths []string
	paths = append(paths, "/etc/nix/nix.conf")
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		paths = append(paths, filepath.Join(xdg, "nix", "nix.conf"))
	} else if home := os.Getenv("HOME"); home != "" {
		paths = append(paths, filepath.Join(home, ".config", "nix", "nix.conf"))
	}
	foundAny := false
	var subs strings.Builder
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		foundAny = true
		for _, line := range strings.Split(string(data), "\n") {
			if idx := strings.IndexByte(line, '#'); idx >= 0 {
				line = line[:idx]
			}
			line = strings.TrimSpace(line)
			if eq := strings.IndexByte(line, '='); eq > 0 {
				key := strings.TrimSpace(line[:eq])
				val := strings.TrimSpace(line[eq+1:])
				if key == "substituters" || key == "extra-substituters" {
					subs.WriteByte(' ')
					subs.WriteString(val)
				}
			}
		}
	}
	return subs.String(), foundAny
}

func dirRegularFileBytes(root string) int64 {
	var total int64
	_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		// Only count actual local regular files, NOT symlink targets in /nix/store
		if info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func formatBytes(b int64) string {
	const kb = 1024
	const mb = 1024 * kb
	switch {
	case b >= mb:
		return fmt.Sprintf("%.2f MiB", float64(b)/float64(mb))
	case b >= kb:
		return fmt.Sprintf("%.1f KiB", float64(b)/float64(kb))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
