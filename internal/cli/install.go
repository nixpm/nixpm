package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
	"nixpm.dev/nixpm/internal/shim"
)

type InstallOptions struct {
	Frozen  bool
	Offline bool
	Cache   string
}

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	frozen := fs.Bool("frozen", false, "Use exact store paths from nixpm.lock without re-evaluating the registry")
	offline := fs.Bool("offline", false, "Do not access network (use local Nix store & configured file:// caches only)")
	cache := fs.String("cache", "", "Additional binary cache substituter URI (e.g. file:///tmp/nixpm-cache)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	return runInstall(dir, InstallOptions{
		Frozen:  *frozen,
		Offline: *offline,
		Cache:   *cache,
	})
}

func runInstall(projectDir string, opts InstallOptions) error {
	start := time.Now()

	m, err := manifest.Load(projectDir)
	if err != nil {
		return err
	}

	substituters := append([]string{}, m.Cache.Substituters...)
	if opts.Cache != "" {
		substituters = append([]string{opts.Cache}, substituters...)
	}
	runner := nix.NewRunner(substituters, m.Cache.TrustedPublicKeys)
	runner.Offline = opts.Offline

	// Fast-path: --frozen uses exact store paths pinned in nixpm.lock!
	if opts.Frozen {
		return runFrozenInstall(projectDir, m, runner, opts, start)
	}

	regRef, err := m.ResolveRegistryRef(projectDir)
	if err != nil {
		return err
	}

	system, err := runner.CurrentSystem()
	if err != nil {
		return fmt.Errorf("detecting Nix system: %w", err)
	}

	flakeMeta, err := runner.FlakeMetadata(regRef)
	if err != nil {
		return fmt.Errorf("reading registry flake metadata (%s): %w", regRef, err)
	}

	activeEcos := m.ActiveEcosystems()

	// Collect ALL installables to realize in ONE single parallel `nix build` call:
	//   1. Required language toolchains (matching binary cache ABI!)
	//   2. All direct JS, Go, and Rust package dependencies
	type directReq struct {
		eco  string
		spec manifest.DepSpec
	}
	var directReqs []directReq
	var installables []string

	// Track toolchain installables by slot name
	tcSlots := []string{}
	addTC := func(slot string) {
		for _, s := range tcSlots {
			if s == slot {
				return
			}
		}
		tcSlots = append(tcSlots, slot)
	}

	for _, eco := range activeEcos {
		switch eco {
		case "js":
			addTC("nodejs")
			addTC("typescript")
		case "go":
			addTC("go")
			addTC("go-stdlib-cache")
		case "rust":
			addTC("rustc")
			addTC("cc")
		}
	}

	for _, slot := range tcSlots {
		installables = append(installables, fmt.Sprintf("%s#packages.%s.\"toolchain/%s\"", regRef, system, slot))
	}

	for _, eco := range []string{"js", "go", "rust"} {
		for _, dep := range m.Deps[eco] {
			directReqs = append(directReqs, directReq{eco: eco, spec: dep})
			installables = append(installables, fmt.Sprintf("%s#packages.%s.\"%s/%s\"", regRef, system, eco, dep.Package))
		}
	}

	outPaths, err := runner.BuildInstallables(installables)
	if err != nil {
		return fmt.Errorf("realizing packages via Nix: %w", err)
	}

	if len(outPaths) != len(installables) {
		return fmt.Errorf("nix build returned %d paths for %d installables", len(outPaths), len(installables))
	}

	// Extract realized toolchain paths
	var lockedTC manifest.LockedToolchains
	for i, slot := range tcSlots {
		p := outPaths[i]
		switch slot {
		case "nodejs":
			lockedTC.NodeJS = filepath.Join(p, "bin", "node")
		case "typescript":
			lockedTC.TypeScript = filepath.Join(p, "bin", "tsc")
		case "go":
			lockedTC.Go = filepath.Join(p, "bin", "go")
		case "go-stdlib-cache":
			lockedTC.GoStdlibCache = p
		case "rustc":
			lockedTC.Rustc = filepath.Join(p, "bin", "rustc")
		case "cc":
			lockedTC.LinkerCC = filepath.Join(p, "bin", "cc")
		}
	}

	// Load Universal Package ABI v1 manifests for direct & transitive dependencies
	directStorePaths := outPaths[len(tcSlots):]
	directs := make([]nix.DirectSelection, 0, len(directReqs))
	directSet := make(map[string]string) // storePath -> alias

	for i, req := range directReqs {
		sp := directStorePaths[i]
		pm, err := nix.LoadPkgManifest(sp)
		if err != nil {
			return fmt.Errorf("loading ABI manifest for %s/%s (%s): %w", req.eco, req.spec.Package, sp, err)
		}
		directs = append(directs, nix.DirectSelection{
			Ecosystem: req.eco,
			Alias:     req.spec.Alias,
			Manifest:  pm,
		})
		directSet[sp] = req.spec.Alias
	}

	graph, err := nix.LoadGraph(directs)
	if err != nil {
		return err
	}

	// Collect NAR hashes & sizes from Nix store for cryptographic lockfile integrity
	allStorePaths := make([]string, 0, len(graph.Ordered))
	for _, pm := range graph.Ordered {
		allStorePaths = append(allStorePaths, pm.StorePath)
	}
	pathInfos, err := runner.PathInfos(allStorePaths)
	if err != nil {
		return fmt.Errorf("querying Nix store path-info: %w", err)
	}

	lf := &manifest.Lockfile{
		Schema: manifest.LockfileSchema,
		System: system,
		Registry: manifest.LockedRegistry{
			URL:          m.Registry.URL,
			LockedURL:    flakeMeta.ResolvedURL,
			Rev:          flakeMeta.Locked.Rev,
			NarHash:      flakeMeta.Locked.NarHash,
			LastModified: flakeMeta.LastModified,
		},
		Toolchains: lockedTC,
	}

	for _, pm := range graph.Ordered {
		alias, isDirect := directSet[pm.StorePath]
		depIDs := make([]string, 0, len(pm.Deps))
		for _, dep := range pm.Deps {
			depIDs = append(depIDs, dep.ID)
		}
		sort.Strings(depIDs)
		pi := pathInfos[pm.StorePath]
		lf.Packages = append(lf.Packages, manifest.LockedPackage{
			ID:        pm.ID,
			Ecosystem: pm.Ecosystem,
			Name:      pm.Name,
			Version:   pm.Version,
			StorePath: pm.StorePath,
			NarHash:   pi.NarHash,
			NarSize:   pi.NarSize,
			Direct:    isDirect,
			Alias:     alias,
			Deps:      depIDs,
		})
	}

	if err := lf.Save(projectDir); err != nil {
		return fmt.Errorf("writing %s: %w", manifest.LockfileFilename, err)
	}

	report, err := shim.AssembleAll(&shim.Context{
		ProjectDir: projectDir,
		Manifest:   m,
		Lockfile:   lf,
		Graph:      graph,
	})
	if err != nil {
		return fmt.Errorf("assembling local shims: %w", err)
	}

	elapsed := time.Since(start)
	directCount := len(directs)
	transCount := len(graph.Ordered) - directCount
	ecoStr := strings.Join(report.Ecosystems, ", ")
	if ecoStr == "" {
		ecoStr = "none"
	}
	fmt.Printf("nixpm: assembled %d packages (%d direct, %d transitive) across [%s] in %s\n",
		len(graph.Ordered), directCount, transCount, ecoStr, elapsed.Round(time.Millisecond))
	fmt.Printf("       %d zero-copy symlinks -> /nix/store (0 files copied, 0 language package managers used)\n",
		report.SymlinksCreated)
	if len(report.BinariesLinked) > 0 {
		fmt.Printf("       binaries in .nixpm/bin: %s\n", strings.Join(report.BinariesLinked, ", "))
	}
	return nil
}

func runFrozenInstall(projectDir string, m *manifest.Manifest, runner *nix.Runner, opts InstallOptions, start time.Time) error {
	lf, err := manifest.LoadLockfile(projectDir)
	if err != nil {
		return fmt.Errorf("--frozen requires an existing %s: %w", manifest.LockfileFilename, err)
	}

	// Verify all locked store paths exist locally; if any are missing, pull from configured binary cache!
	var missing []string
	checkPath := func(p string) {
		if p == "" {
			return
		}
		// If it's a bin path like /nix/store/xxx/bin/go, check the path itself
		if _, err := os.Stat(p); err != nil {
			missing = append(missing, storeRootOf(p))
		}
	}
	checkPath(lf.Toolchains.NodeJS)
	checkPath(lf.Toolchains.TypeScript)
	checkPath(lf.Toolchains.Go)
	checkPath(lf.Toolchains.GoStdlibCache)
	checkPath(lf.Toolchains.Rustc)
	checkPath(lf.Toolchains.LinkerCC)
	for _, pkg := range lf.Packages {
		checkPath(pkg.StorePath)
	}

	if len(missing) > 0 {
		pulled := false
		for _, sub := range runner.Substituters {
			if err := runner.CopyFromCache(sub, missing); err == nil {
				pulled = true
				break
			}
		}
		if !pulled {
			return fmt.Errorf("--frozen: %d locked store paths are missing locally and could not be substituted from binary caches: %v", len(missing), missing)
		}
	}

	var directs []nix.DirectSelection
	for _, pkg := range lf.Packages {
		if !pkg.Direct {
			continue
		}
		pm, err := nix.LoadPkgManifest(pkg.StorePath)
		if err != nil {
			return err
		}
		directs = append(directs, nix.DirectSelection{
			Ecosystem: pkg.Ecosystem,
			Alias:     pkg.Alias,
			Manifest:  pm,
		})
	}
	graph, err := nix.LoadGraph(directs)
	if err != nil {
		return err
	}

	report, err := shim.AssembleAll(&shim.Context{
		ProjectDir: projectDir,
		Manifest:   m,
		Lockfile:   lf,
		Graph:      graph,
	})
	if err != nil {
		return err
	}

	fmt.Printf("nixpm: [frozen] assembled %d locked packages across [%s] in %s (%d symlinks, 0 evals, 0 builds)\n",
		len(graph.Ordered), strings.Join(report.Ecosystems, ", "), time.Since(start).Round(time.Millisecond), report.SymlinksCreated)
	return nil
}

func storeRootOf(p string) string {
	// Extract /nix/store/<hash>-<name> from /nix/store/<hash>-<name>/bin/...
	const prefix = "/nix/store/"
	if !strings.HasPrefix(p, prefix) {
		return p
	}
	rest := strings.TrimPrefix(p, prefix)
	if idx := strings.IndexByte(rest, '/'); idx > 0 {
		return prefix + rest[:idx]
	}
	return p
}
