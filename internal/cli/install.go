package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
	"nixpm.dev/nixpm/internal/shim"
)

type InstallOptions struct {
	Frozen       bool
	Offline      bool
	WithSrc      bool
	Cache        string
	App          string   // Optional comma-separated app names (e.g. "web" or "web,api")
	Affected     bool     // Install ONLY apps affected by git diff against Base
	Base         string   // Git base ref for --affected (default HEAD)
	All          bool     // Force installing all apps even when invoked inside an app subdirectory
	MinAge               string            // Optional override for [security].min_release_age (default 5d; e.g. "0", "7d", "48h")
	IgnoreMinAge         bool              // Bypass minimum release age policy (equivalent to --min-age 0)
	Systems              []string          // Optional extra Nix systems to lock in nixpm.lock (e.g. x86_64-linux,aarch64-darwin)
	RegistryRefOverrides map[string]string // Optional per-registry pinned flake ref override (e.g. from `nixpm lock --sync-flake`)
}

func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	frozen := fs.Bool("frozen", false, "Use exact store paths from nixpm.lock without re-evaluating registries")
	offline := fs.Bool("offline", false, "Do not access network (use local Nix store & configured file:// caches only)")
	withSrc := fs.Bool("with-src", false, "Also realize separate $src outputs for IDE navigation (gopls/rust-analyzer) and vendor mirrors")
	cache := fs.String("cache", "", "Additional binary cache substituter URI (e.g. file:///tmp/nixpm-cache)")
	app := fs.String("app", "", "Install ONLY the specified monorepo app(s), comma-separated (skips unrelated apps & toolchains)")
	affected := fs.Bool("affected", false, "Install ONLY monorepo apps affected by git changes")
	base := fs.String("base", "HEAD", "Git base ref for --affected (e.g. origin/main)")
	all := fs.Bool("all", false, "Install all monorepo apps even when running inside an app subdirectory")
	minAge := fs.String("min-age", "", "Override minimum release age policy (default 5d; e.g. 0, 7d, 48h)")
	ignoreMinAge := fs.Bool("ignore-min-age", false, "Bypass minimum release age cooldown (e.g. for urgent CVE hotfixes)")
	systemsCSV := fs.String("systems", "", "Comma-separated Nix systems to lock in nixpm.lock (e.g. x86_64-linux,aarch64-darwin)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"frozen": true, "offline": true, "with-src": true, "affected": true, "all": true, "ignore-min-age": true})); err != nil {
		return err
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}
	return runInstall(dir, InstallOptions{
		Frozen:       *frozen,
		Offline:      *offline,
		WithSrc:      *withSrc,
		Cache:        *cache,
		App:          *app,
		Affected:     *affected,
		Base:         *base,
		All:          *all,
		MinAge:       *minAge,
		IgnoreMinAge: *ignoreMinAge,
		Systems:      splitCSV(*systemsCSV),
	})
}

type directReq struct {
	eco      string
	spec     manifest.DepSpec
	registry string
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
	runner.UsePublicCache = m.Cache.UsePublicCacheEnabled()
	runner.Offline = opts.Offline

	// Check if this is a multi-app monorepo (`[apps.<name>]`)
	targetApps, isScopedApps, err := resolveTargetAppsWithAffected(m, projectDir, opts.App, opts.Affected, opts.Base, opts.All)
	if err != nil {
		return err
	}
	if opts.Affected && len(targetApps) == 0 {
		fmt.Printf("nixpm install: no apps affected (base=%s) — nothing to download or assemble.\n", opts.Base)
		return nil
	}
	if len(targetApps) > 0 {
		if opts.Frozen {
			return runFrozenAppsInstall(projectDir, m, runner, targetApps, isScopedApps, opts, start)
		}
		return runAppsInstall(projectDir, m, runner, targetApps, isScopedApps, opts, start)
	}

	// Fast-path: --frozen uses exact store paths pinned in nixpm.lock!
	if opts.Frozen {
		return runFrozenInstall(projectDir, m, runner, opts, start)
	}

	system, err := runner.CurrentSystem()
	if err != nil {
		return fmt.Errorf("detecting Nix system: %w", err)
	}

	// Resolve & lock metadata for all named registries referenced in nixpm.toml
	allRegRaw := m.AllRegistries()
	if allRegRaw["default"] == "" {
		return fmt.Errorf("manifest [registry].url or [registries].default is required")
	}

	resolvedRefs := make(map[string]string, len(allRegRaw))
	lockedRegs := make(map[string]manifest.LockedRegistry, len(allRegRaw))

	regNames := make([]string, 0, len(allRegRaw))
	for name := range allRegRaw {
		regNames = append(regNames, name)
	}
	sort.Strings(regNames)

	for _, name := range regNames {
		if over, ok := opts.RegistryRefOverrides[name]; ok && over != "" {
			resolvedRefs[name] = over
			continue
		}
		ref, err := m.ResolveNamedRegistryRef(projectDir, name)
		if err != nil {
			return err
		}
		resolvedRefs[name] = ref
	}

	// Zero-nix warm install fast-path: if nixpm.toml, nixpm.lock, local registry shards,
	// overrides, and /nix/store paths are all unchanged, return in ~2ms with 0 nix calls!
	if len(opts.RegistryRefOverrides) == 0 && tryWarmInstallFastPath(projectDir, system, m, resolvedRefs, opts, start) {
		return nil
	}

	// Fetch flake metadata concurrently while Nix realizes toolchains & packages!
	regPaths := make(map[string]string, len(regNames))
	allLocalRegs := true
	for _, name := range regNames {
		if strings.HasPrefix(resolvedRefs[name], "path:") {
			regPaths[name] = strings.TrimPrefix(resolvedRefs[name], "path:")
		} else {
			allLocalRegs = false
		}
	}
	metaRegPaths := make(map[string]string, len(regNames))
	metaDone := make(chan error, 1)
	go func() {
		for _, name := range regNames {
			meta, err := runner.FlakeMetadata(resolvedRefs[name])
			if err != nil {
				metaDone <- fmt.Errorf("reading registry %q flake metadata (%s): %w", name, resolvedRefs[name], err)
				return
			}
			if meta.Path != "" {
				metaRegPaths[name] = meta.Path
			}
			lockedRegs[name] = manifest.LockedRegistry{
				URL:          allRegRaw[name],
				LockedURL:    meta.ResolvedURL,
				Rev:          meta.Locked.Rev,
				NarHash:      meta.Locked.NarHash,
				LastModified: meta.LastModified,
			}
		}
		metaDone <- nil
	}()
	metaWaited := false
	waitMeta := func() error {
		if metaWaited {
			return nil
		}
		metaWaited = true
		if err := <-metaDone; err != nil {
			return err
		}
		for k, v := range metaRegPaths {
			if regPaths[k] == "" && v != "" {
				regPaths[k] = v
			}
		}
		return nil
	}

	activeEcos := m.ActiveEcosystems()

	// Determine required toolchain slots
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
			addTC("go-compile")
			if m.Build.Go.CgoEnabled {
				addTC("go-stdlib-cache-cgo")
				addTC("go-cc")
			}
		case "rust":
			addTC("rustc")
			addTC("cc")
		}
	}

	// Collect all direct dependency requests and validate referenced registry names
	var directReqs []directReq
	for _, eco := range []string{"js", "go", "rust"} {
		for _, dep := range m.Deps[eco] {
			regName := dep.Registry
			if regName == "" {
				regName = "default"
			}
			if _, ok := resolvedRefs[regName]; !ok {
				return fmt.Errorf("[deps.%s].%s references unknown registry %q (define it under [registries])", eco, dep.Key, regName)
			}
			directReqs = append(directReqs, directReq{
				eco:      eco,
				spec:     dep,
				registry: regName,
			})
		}
	}

	// Validate overrides
	var lockedOverrides []manifest.LockedOverride
	overrideTargets := make(map[string]manifest.OverrideSpec) // "eco/target" -> spec
	for _, eco := range []string{"js", "go", "rust"} {
		for _, ov := range m.Overrides[eco] {
			if ov.Registry != "" {
				if _, ok := resolvedRefs[ov.Registry]; !ok {
					return fmt.Errorf("[overrides.%s].%s references unknown registry %q", eco, ov.Target, ov.Registry)
				}
			}
			overrideTargets[eco+"/"+ov.Target] = ov
			lockedOverrides = append(lockedOverrides, manifest.LockedOverride{
				Ecosystem:      eco,
				Target:         ov.Target,
				SourceRegistry: ov.Registry,
				SourcePackage:  ov.Package,
				SourcePath:     ov.Path,
				Features:       ov.Features,
			})
		}
	}

	// Expand optional Go subpackage clusters (`<mod>#<cluster>`) from explicit `subpkgs`
	// or fast AST import scanning of local `.go` / `*_test.go` files!
	hasGoDirect := false
	for _, r := range directReqs {
		if r.eco == "go" {
			hasGoDirect = true
			break
		}
	}
	var regClusters map[string]GoClusterIndex
	var localGoImports []string
	if hasGoDirect {
		if !allLocalRegs {
			if err := waitMeta(); err != nil {
				return err
			}
		}
		directReqs, regClusters, localGoImports = expandGoClusterReqs(m.GoWorkDir(projectDir), directReqs, regPaths)
	}

	// Realize toolchains + direct packages via Nix!
	// - Pure fast-path when no [overrides], no private package repos, and no --with-src / generate_vendor
	// - Expression resolver path when [overrides], private packages, or --with-src / generate_vendor is requested
	// - Separate JS `$types` outputs (.d.ts) are realized ONLY when TypeScript is used!
	needJSTypes := projectNeedsJSTypes(projectDir, m)
	needSrc := opts.WithSrc || m.Build.Go.GenerateVendor
	var tcPaths map[string]string
	var directStorePaths []string
	var srcPaths map[string]string
	var typesPaths map[string]string

	tracks := m.Toolchain.TracksMap()
	if !m.HasOverrides() && !needSrc && !hasPrivateReqs(directReqs) && len(tracks) == 0 {
		tcPaths, directStorePaths, typesPaths, err = realizePureInstallables(runner, system, resolvedRefs, tcSlots, directReqs, needJSTypes)
	} else {
		tcPaths, directStorePaths, srcPaths, typesPaths, err = realizeWithExpr(runner, projectDir, system, resolvedRefs, m.Overrides, tracks, tcSlots, directReqs, needSrc, needJSTypes)
	}
	if err != nil {
		_ = waitMeta()
		return fmt.Errorf("realizing packages via Nix: %w", err)
	}
	if metaErr := waitMeta(); metaErr != nil {
		return metaErr
	}

	lockedTC := buildLockedToolchains(tcPaths)

	// Load Universal Package ABI v1 manifests for direct & transitive dependencies
	directs := make([]nix.DirectSelection, 0, len(directReqs))
	directMeta := make(map[string]directReq) // storePath -> directReq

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
		directMeta[sp] = req
	}

	graph, err := nix.LoadGraph(directs)
	if err != nil {
		return err
	}

	// If local Go files directly import an optional cluster of a *transitive* split Go module,
	// realize those extra cluster(s) as well and merge them into the graph!
	if len(regClusters) > 0 && len(localGoImports) > 0 {
		realizedKeys := make(map[string]bool, len(directReqs))
		for _, r := range directReqs {
			if r.eco == "go" {
				pkg := r.spec.Package
				if pkg == "" {
					pkg = r.spec.Key
				}
				realizedKeys[r.registry+"|"+pkg] = true
			}
		}
		transModRegs := make(map[string]string)
		for _, pm := range graph.Ordered {
			if pm.Ecosystem != "go" {
				continue
			}
			if _, _, isCluster := splitGoClusterID(pm.Name); isCluster {
				continue
			}
			for regName, idx := range regClusters {
				if len(idx[pm.Name]) > 0 {
					if _, exists := transModRegs[pm.Name]; !exists {
						transModRegs[pm.Name] = regName
					}
				}
			}
		}
		var extraReqs []directReq
		for _, hit := range matchImportsToGoClusters(localGoImports, transModRegs, regClusters) {
			cid := hit.Module + "#" + hit.Cluster
			if realizedKeys[hit.Registry+"|"+cid] {
				continue
			}
			realizedKeys[hit.Registry+"|"+cid] = true
			extraReqs = append(extraReqs, directReq{
				eco: "go",
				spec: manifest.DepSpec{
					Key:      cid,
					Package:  cid,
					Registry: hit.Registry,
				},
				registry: hit.Registry,
			})
		}
		if len(extraReqs) > 0 {
			var extraPaths []string
			var extraSrc map[string]string
			if !m.HasOverrides() && !needSrc && len(tracks) == 0 {
				_, extraPaths, _, err = realizePureInstallables(runner, system, resolvedRefs, nil, extraReqs, false)
			} else {
				_, extraPaths, extraSrc, _, err = realizeWithExpr(runner, projectDir, system, resolvedRefs, m.Overrides, tracks, nil, extraReqs, needSrc, false)
			}
			if err != nil {
				return fmt.Errorf("realizing transitive Go subpackage clusters: %w", err)
			}
			for k, v := range extraSrc {
				if srcPaths == nil {
					srcPaths = make(map[string]string)
				}
				srcPaths[k] = v
			}
			for i, req := range extraReqs {
				sp := extraPaths[i]
				pm, err := nix.LoadPkgManifest(sp)
				if err != nil {
					return fmt.Errorf("loading ABI manifest for %s/%s (%s): %w", req.eco, req.spec.Package, sp, err)
				}
				directReqs = append(directReqs, req)
				directStorePaths = append(directStorePaths, sp)
				directs = append(directs, nix.DirectSelection{
					Ecosystem: req.eco,
					Alias:     req.spec.Alias,
					Manifest:  pm,
				})
				directMeta[sp] = req
			}
			graph, err = nix.LoadGraph(directs)
			if err != nil {
				return err
			}
		}
	}

	// If any transitive Go dependency requires CGO (e.g. mattn/go-sqlite3), automatically
	// realize go-stdlib-cache-cgo & go-cc so local builds & tests work out of the box!
	if graphHasGoCgo(graph.Ordered) {
		addTC("go-stdlib-cache-cgo")
		addTC("go-cc")
		if err := ensureGoCgoToolchains(runner, system, resolvedRefs["default"], tracks, &lockedTC); err != nil {
			return err
		}
	}

	// Verify compiler toolchain ABI consistency across Go & Rust packages (critical for multi-registry picks!)
	if err := verifyToolchainABI(graph); err != nil {
		return err
	}

	// Enforce minimum release age policy (default 5d, overridable via [security] or --min-age/--ignore-min-age)
	if err := enforceMinReleaseAge(graph.Ordered, m.Security, opts.MinAge, opts.IgnoreMinAge, time.Now()); err != nil {
		return err
	}

	// Collect NAR hashes & sizes from Nix store for cryptographic lockfile integrity.
	// Because /nix/store paths are content-addressed and immutable, reuse NarHash & NarSize
	// from any existing nixpm.lock and ONLY invoke `nix path-info` for new store paths!
	prevLF, _ := manifest.LoadLockfile(projectDir)
	pathInfos := make(map[string]nix.StorePathInfo, len(graph.Ordered))
	if prevLF != nil {
		for _, prev := range prevLF.Packages {
			for _, art := range prev.Platforms {
				if art.StorePath != "" && art.NarHash != "" {
					pathInfos[art.StorePath] = nix.StorePathInfo{
						Path:    art.StorePath,
						NarHash: art.NarHash,
						NarSize: art.NarSize,
					}
				}
			}
		}
	}
	var missingInfoPaths []string
	for _, pm := range graph.Ordered {
		if _, ok := pathInfos[pm.StorePath]; !ok {
			missingInfoPaths = append(missingInfoPaths, pm.StorePath)
		}
	}
	if len(missingInfoPaths) > 0 {
		fetched, err := runner.PathInfos(missingInfoPaths)
		if err != nil {
			return fmt.Errorf("querying Nix store path-info: %w", err)
		}
		for k, v := range fetched {
			pathInfos[k] = v
		}
	}

	lf := &manifest.Lockfile{
		Schema:          manifest.LockfileSchema,
		Registry:        lockedRegs["default"],
		Registries:      lockedRegs,
		ToolchainTracks: tracks,
		Overrides:       lockedOverrides,
		Toolchains: map[string]manifest.LockedToolchains{
			system: lockedTC,
		},
	}

	for _, pm := range graph.Ordered {
		req, isDirect := directMeta[pm.StorePath]
		depIDs := make([]string, 0, len(pm.Deps))
		for _, dep := range pm.Deps {
			depIDs = append(depIDs, dep.ID)
		}
		sort.Strings(depIDs)
		pi := pathInfos[pm.StorePath]

		regLabel := "default"
		if isDirect {
			if req.spec.Path != "" {
				regLabel = "private:path:" + req.spec.Path
			} else if req.spec.Git != "" {
				regLabel = "private:git:" + req.spec.Git
				if req.spec.Rev != "" {
					regLabel += "@" + req.spec.Rev
				}
			} else if req.registry != "" {
				regLabel = req.registry
			}
		}
		ov, isOverridden := overrideTargets[pm.Ecosystem+"/"+pm.Name]
		if isOverridden {
			if ov.Registry != "" {
				regLabel = ov.Registry
			} else if ov.Path != "" {
				regLabel = "path:" + ov.Path
			} else if len(ov.Features) > 0 {
				regLabel = "features:" + strings.Join(ov.Features, ",")
			}
		}

		lf.Packages = append(lf.Packages, manifest.LockedPackage{
			ID:         pm.ID,
			Ecosystem:  pm.Ecosystem,
			Name:       pm.Name,
			Version:    pm.Version,
			Direct:     isDirect,
			Alias:      req.spec.Alias,
			Registry:   regLabel,
			Overridden: isOverridden,
			Deps:       depIDs,
			Platforms: map[string]manifest.LockedPlatformArtifact{
				system: {
					StorePath: pm.StorePath,
					SrcPath:   srcPaths[pm.StorePath],
					TypesPath: typesPaths[pm.StorePath],
					NarHash:   pi.NarHash,
					NarSize:   pi.NarSize,
				},
			},
		})
	}

	// Preserve any OTHER platforms already locked in nixpm.lock (zero cross-OS churn!)
	lf.MergePreservedSystems(prevLF, system)

	// Populate any additional systems requested via `--systems` via pure Nix eval!
	if err := populateExtraSystemsInLockfile(runner, projectDir, system, opts.Systems, resolvedRefs, m.Overrides, tracks, tcSlots, directReqs, needSrc, needJSTypes, lf); err != nil {
		return err
	}

	if err := lf.SaveWithOptions(projectDir, m.Lockfile.SaveOptions()); err != nil {
		return fmt.Errorf("writing %s: %w", manifest.LockfileFilename, err)
	}

	report, err := shim.AssembleAll(&shim.Context{
		ProjectDir: projectDir,
		System:     system,
		Manifest:   m,
		Lockfile:   lf,
		Graph:      graph,
		SrcPaths:   srcPaths,
		TypesPaths: typesPaths,
	})
	if err != nil {
		return fmt.Errorf("assembling local shims: %w", err)
	}
	manifest.SaveStoreIndex(projectDir, lf)
	if len(regClusters) > 0 {
		writeShimGoClustersIndex(filepath.Join(projectDir, shim.NixpmDir), regClusters)
	}

	elapsed := time.Since(start)
	directCount := len(directs)
	saveInstallState(projectDir, system, m, resolvedRefs, lf, opts, report, directCount)
	transCount := len(graph.Ordered) - directCount
	ecoStr := strings.Join(report.Ecosystems, ", ")
	if ecoStr == "" {
		ecoStr = "none"
	}
	fmt.Printf("nixpm: assembled %d packages (%d direct, %d transitive) across [%s] in %s\n",
		len(graph.Ordered), directCount, transCount, ecoStr, elapsed.Round(time.Millisecond))
	if len(lockedRegs) > 1 || len(lockedOverrides) > 0 {
		fmt.Printf("       registries=%d | surgical overrides=%d (ABI-verified against primary toolchain)\n",
			len(lockedRegs), len(lockedOverrides))
	}
	fmt.Printf("       %d zero-copy symlinks -> /nix/store (0 files copied, 0 language package managers used)\n",
		report.SymlinksCreated)
	if len(report.BinariesLinked) > 0 {
		fmt.Printf("       binaries in .nixpm/bin: %s\n", strings.Join(report.BinariesLinked, ", "))
	}
	printAdvisoryWarnings(graph.Ordered)
	return nil
}

func hasPrivateReqs(reqs []directReq) bool {
	for _, r := range reqs {
		if r.spec.IsPrivate() {
			return true
		}
	}
	return false
}

func printAdvisoryWarnings(pkgs []*nix.PkgManifest) {
	for _, pm := range pkgs {
		if pm.Meta.Deprecated != "" {
			fmt.Printf("  [ADVISORY] %s is deprecated: %s\n", pm.ID, pm.Meta.Deprecated)
		}
		if len(pm.Meta.Insecure) > 0 {
			fmt.Printf("  [ADVISORY] %s has security advisory: %s\n", pm.ID, strings.Join(pm.Meta.Insecure, "; "))
		}
	}
}

// projectNeedsJSTypes reports whether any JS/TS target in the project uses TypeScript
// (so `nixpm install` automatically realizes split `$types` outputs with zero flags).
func projectNeedsJSTypes(projectDir string, m *manifest.Manifest) bool {
	if m.Build.JS.TypeScript {
		return true
	}
	for _, ws := range m.Workspace.JS {
		if ws.TypeScript {
			return true
		}
	}
	if _, err := os.Stat(filepath.Join(projectDir, "tsconfig.json")); err == nil {
		return true
	}
	if jsDir := m.JSWorkDir(projectDir); jsDir != projectDir {
		if _, err := os.Stat(filepath.Join(jsDir, "tsconfig.json")); err == nil {
			return true
		}
	}
	for _, d := range m.Deps["js"] {
		if strings.HasPrefix(d.Package, "@types/") {
			return true
		}
	}
	for _, app := range m.Apps {
		if app.Build.JS.TypeScript {
			return true
		}
		appDir := projectDir
		if app.Dir != "" && app.Dir != "." {
			appDir = filepath.Join(projectDir, app.Dir)
		}
		if _, err := os.Stat(filepath.Join(appDir, "tsconfig.json")); err == nil {
			return true
		}
		for _, d := range app.Deps["js"] {
			if strings.HasPrefix(d.Package, "@types/") {
				return true
			}
		}
	}
	return false
}

func realizePureInstallables(
	runner *nix.Runner,
	system string,
	resolvedRefs map[string]string,
	tcSlots []string,
	directReqs []directReq,
	needJSTypes bool,
) (map[string]string, []string, map[string]string, error) {
	defaultRef := resolvedRefs["default"]
	var installables []string
	for _, slot := range tcSlots {
		installables = append(installables, fmt.Sprintf("%s#packages.%s.\"toolchain/%s\"", defaultRef, system, slot))
	}
	for _, req := range directReqs {
		ref := resolvedRefs[req.registry]
		installables = append(installables, fmt.Sprintf("%s#packages.%s.\"%s/%s\"", ref, system, req.eco, req.spec.Package))
	}
	var jsTypeReqIdx []int
	if needJSTypes {
		for i, req := range directReqs {
			if req.eco == "js" {
				ref := resolvedRefs[req.registry]
				installables = append(installables, fmt.Sprintf("%s#packages.%s.\"js/%s\".types", ref, system, req.spec.Package))
				jsTypeReqIdx = append(jsTypeReqIdx, i)
			}
		}
	}

	outPaths, err := runner.BuildInstallables(installables)
	if err != nil {
		return nil, nil, nil, err
	}
	if len(outPaths) != len(installables) {
		return nil, nil, nil, fmt.Errorf("nix build returned %d paths for %d installables", len(outPaths), len(installables))
	}

	tcPaths := make(map[string]string, len(tcSlots))
	for i, slot := range tcSlots {
		tcPaths[slot] = outPaths[i]
	}
	directOut := outPaths[len(tcSlots) : len(tcSlots)+len(directReqs)]
	var typesPaths map[string]string
	if len(jsTypeReqIdx) > 0 {
		typesPaths = make(map[string]string, len(jsTypeReqIdx))
		base := len(tcSlots) + len(directReqs)
		for j, reqIdx := range jsTypeReqIdx {
			typesPaths[directOut[reqIdx]] = outPaths[base+j]
		}
	}
	return tcPaths, directOut, typesPaths, nil
}

type exprResolvedPlan struct {
	Toolchains map[string]string `json:"toolchains"`
	Deps       []string          `json:"deps"`
	SrcPairs   []struct {
		Out string `json:"out"`
		Src string `json:"src"`
	} `json:"srcPairs,omitempty"`
	TypesPairs []struct {
		Out   string `json:"out"`
		Types string `json:"types"`
	} `json:"typesPairs,omitempty"`
}

func nixToolchainTracksExpr(tracks map[string]string) string {
	if len(tracks) == 0 {
		return "{ }"
	}
	keys := make([]string, 0, len(tracks))
	for k, v := range tracks {
		if strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return "{ }"
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("{ ")
	for _, k := range keys {
		fmt.Fprintf(&b, "%s = %s; ", strconv.Quote(k), strconv.Quote(tracks[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// realizeWithExpr composes surgical transitive DAG overrides cleanly inside Nix
// via `defaultFlake.lib.loadWithOverrides`, and optionally realizes separate `$src`
// or `$types` outputs (keeping default JS-only installs lean!).
func realizeWithExpr(
	runner *nix.Runner,
	projectDir string,
	system string,
	resolvedRefs map[string]string,
	overrides map[string][]manifest.OverrideSpec,
	toolchainTracks map[string]string,
	tcSlots []string,
	directReqs []directReq,
	withSrc bool,
	needJSTypes bool,
) (map[string]string, []string, map[string]string, map[string]string, error) {
	var b strings.Builder
	b.WriteString("let\n")

	regNames := make([]string, 0, len(resolvedRefs))
	for k := range resolvedRefs {
		regNames = append(regNames, k)
	}
	sort.Strings(regNames)
	for _, name := range regNames {
		fmt.Fprintf(&b, "  reg_%s = builtins.getFlake %s;\n", sanitizeNixIdent(name), strconv.Quote(resolvedRefs[name]))
	}

	b.WriteString("  overrideFiles = {\n")
	for _, eco := range []string{"js", "go", "rust"} {
		list := overrides[eco]
		ovSeen := make(map[string]bool, len(list))
		var privReqs []directReq
		for _, ov := range list {
			ovSeen[ov.Target] = true
		}
		for _, req := range directReqs {
			if req.eco == eco && req.spec.IsPrivate() && !ovSeen[req.spec.Package] {
				ovSeen[req.spec.Package] = true
				privReqs = append(privReqs, req)
			}
		}
		if len(list) == 0 && len(privReqs) == 0 {
			continue
		}
		fmt.Fprintf(&b, "    %s = {\n", eco)
		for _, ov := range list {
			if ov.Path != "" {
				absPath := ov.Path
				if !filepath.IsAbs(absPath) {
					var err error
					absPath, err = filepath.Abs(filepath.Join(projectDir, absPath))
					if err != nil {
						return nil, nil, nil, nil, err
					}
				}
				pkgFile := absPath
				if fi, err := os.Stat(absPath); err == nil && fi.IsDir() {
					pkgFile = filepath.Join(absPath, "package.nix")
				}
				if _, err := os.Stat(pkgFile); err != nil {
					return nil, nil, nil, nil, fmt.Errorf("override [overrides.%s].%s: %s not found", eco, ov.Target, pkgFile)
				}
				fmt.Fprintf(&b, "      %s = %s;\n", strconv.Quote(ov.Target), pkgFile)
			} else if len(ov.Features) > 0 {
				quotedFeats := make([]string, len(ov.Features))
				for i, f := range ov.Features {
					quotedFeats[i] = strconv.Quote(f)
				}
				baseExpr := "null"
				if ov.Registry != "" {
					srcPkg := ov.Package
					if srcPkg == "" {
						srcPkg = ov.Target
					}
					baseExpr = fmt.Sprintf("reg_%s.packageSpecs.%s.%s",
						sanitizeNixIdent(ov.Registry), eco, strconv.Quote(srcPkg))
				}
				fmt.Fprintf(&b, "      %s = { kind = \"configPatch\"; base = %s; config = { features = [ %s ]; }; };\n",
					strconv.Quote(ov.Target), baseExpr, strings.Join(quotedFeats, " "))
			} else {
				srcPkg := ov.Package
				if srcPkg == "" {
					srcPkg = ov.Target
				}
				fmt.Fprintf(&b, "      %s = reg_%s.packageSpecs.%s.%s;\n",
					strconv.Quote(ov.Target), sanitizeNixIdent(ov.Registry), eco, strconv.Quote(srcPkg))
			}
		}
		for _, req := range privReqs {
			srcExpr, err := privateSrcNixExpr(projectDir, req)
			if err != nil {
				return nil, nil, nil, nil, err
			}
			fmt.Fprintf(&b, "      %s = { kind = \"privateSrc\"; src = %s; };\n",
				strconv.Quote(req.spec.Package), srcExpr)
		}
		b.WriteString("    };\n")
	}
	b.WriteString("  };\n")

	if len(toolchainTracks) > 0 {
		fmt.Fprintf(&b, "  merged = reg_default.lib.loadWithOverrides { system = %s; overrides = overrideFiles; toolchainTracks = %s; };\n",
			strconv.Quote(system), nixToolchainTracksExpr(toolchainTracks))
	} else {
		fmt.Fprintf(&b, "  merged = reg_default.lib.loadWithOverrides { system = %s; overrides = overrideFiles; };\n", strconv.Quote(system))
	}
	b.WriteString("  directDrvs = [\n")
	for _, req := range directReqs {
		if req.registry == "default" {
			fmt.Fprintf(&b, "    merged.packageSets.%s.%s\n", req.eco, strconv.Quote(req.spec.Package))
		} else {
			fmt.Fprintf(&b, "    reg_%s.packages.%s.%s\n",
				sanitizeNixIdent(req.registry), strconv.Quote(system), strconv.Quote(req.eco+"/"+req.spec.Package))
		}
	}
	b.WriteString("  ];\n")
	if withSrc {
		b.WriteString("  allDrvs = builtins.concatMap (p: (p.passthru.nixpm.transitiveDeps or []) ++ [ p ]) directDrvs;\n")
	}
	b.WriteString("in\n")
	b.WriteString("merged.writeText \"nixpm-resolved.json\" (builtins.toJSON {\n")
	b.WriteString("  toolchains = {\n")
	for _, slot := range tcSlots {
		fmt.Fprintf(&b, "    %s = \"${merged.toolchainPackages.%s}\";\n", strconv.Quote(slot), strconv.Quote(slot))
	}
	b.WriteString("  };\n")
	b.WriteString("  deps = map (p: \"${p}\") directDrvs;\n")
	if withSrc {
		b.WriteString("  srcPairs = map (p: { out = \"${p}\"; src = if p ? source then \"${p.source}\" else \"${p}/src\"; }) allDrvs;\n")
	}
	if needJSTypes {
		b.WriteString("  typesPairs = map (p: { out = \"${p}\"; types = \"${p.types}\"; }) (builtins.filter (p: (p.passthru.nixpm.ecosystem or \"\") == \"js\" && p ? types) directDrvs);\n")
	}
	b.WriteString("})\n")

	planPath, err := runner.BuildExprOutPath(b.String())
	if err != nil {
		return nil, nil, nil, nil, err
	}
	data, err := os.ReadFile(planPath)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("reading resolved plan %s: %w", planPath, err)
	}
	var plan exprResolvedPlan
	if err := json.Unmarshal(data, &plan); err != nil {
		return nil, nil, nil, nil, fmt.Errorf("parsing resolved plan JSON: %w", err)
	}
	if len(plan.Deps) != len(directReqs) {
		return nil, nil, nil, nil, fmt.Errorf("resolved plan returned %d deps for %d requests", len(plan.Deps), len(directReqs))
	}
	srcMap := make(map[string]string, len(plan.SrcPairs))
	for _, pair := range plan.SrcPairs {
		srcMap[pair.Out] = pair.Src
	}
	typesMap := make(map[string]string, len(plan.TypesPairs))
	for _, pair := range plan.TypesPairs {
		typesMap[pair.Out] = pair.Types
	}
	return plan.Toolchains, plan.Deps, srcMap, typesMap, nil
}

func sanitizeNixIdent(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}

func sanitizeStoreName(s string) string {
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' || r == '.' || r == '+' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.TrimLeft(b.String(), ".-")
	if res == "" {
		return "pkg"
	}
	return res
}

func privateSrcNixExpr(projectDir string, req directReq) (string, error) {
	if req.spec.Path != "" {
		absPath := req.spec.Path
		if !filepath.IsAbs(absPath) {
			var err error
			absPath, err = filepath.Abs(filepath.Join(projectDir, absPath))
			if err != nil {
				return "", err
			}
		}
		fi, err := os.Stat(absPath)
		if err != nil || !fi.IsDir() {
			return "", fmt.Errorf("private package [deps.%s].%s: directory %s does not exist", req.eco, req.spec.Key, absPath)
		}
		_, hasToml := os.Stat(filepath.Join(absPath, "nixpm-pkg.toml"))
		_, hasNix := os.Stat(filepath.Join(absPath, "package.nix"))
		if hasToml != nil && hasNix != nil {
			return "", fmt.Errorf("private package [deps.%s].%s at %s must contain 'nixpm-pkg.toml' or 'package.nix'", req.eco, req.spec.Key, absPath)
		}
		storeName := "nixpm-priv-" + sanitizeStoreName(req.eco+"-"+req.spec.Package)
		return fmt.Sprintf(`(builtins.path { path = /. + %s; name = %s; filter = p: _: let bn = builtins.baseNameOf p; in bn != ".git" && bn != ".nixpm" && bn != "node_modules" && bn != "target" && bn != "dist" && bn != "bin"; })`,
			strconv.Quote(absPath), strconv.Quote(storeName)), nil
	}

	// Git-hosted private repository (supports SSH, HTTPS, file:// via Nix's builtins.fetchGit)
	var fields []string
	fields = append(fields, fmt.Sprintf("url = %s;", strconv.Quote(req.spec.Git)))
	if req.spec.Rev != "" {
		fields = append(fields, fmt.Sprintf("rev = %s;", strconv.Quote(req.spec.Rev)))
		if req.spec.Ref == "" {
			fields = append(fields, "allRefs = true;")
		}
	}
	if req.spec.Ref != "" {
		fields = append(fields, fmt.Sprintf("ref = %s;", strconv.Quote(req.spec.Ref)))
	}
	fetchExpr := fmt.Sprintf("builtins.fetchGit { %s }", strings.Join(fields, " "))
	if req.spec.Subdir != "" {
		sub := strings.TrimPrefix(filepath.ToSlash(filepath.Clean(req.spec.Subdir)), "/")
		return fmt.Sprintf(`(let f = %s; in "${f}/%s")`, fetchExpr, sub), nil
	}
	return fmt.Sprintf(`(let f = %s; in "${f}")`, fetchExpr), nil
}

// verifyToolchainABI ensures all Go and Rust packages in the resolved graph share
// a single exact compiler version & ABI (preventing silent .a / .rlib ABI mismatches
// when mixing packages directly from different registry snapshots).
func verifyToolchainABI(graph *nix.ResolvedGraph) error {
	for _, eco := range []string{"go", "rust"} {
		var baseline string
		var baselinePkg string
		for _, pm := range graph.Ordered {
			if pm.Ecosystem != eco {
				continue
			}
			sig := fmt.Sprintf("%s@%s(%s)",
				pm.ToolchainString("compiler"),
				pm.ToolchainString("version"),
				pm.ToolchainString("abi"),
			)
			if baseline == "" {
				baseline = sig
				baselinePkg = pm.ID
				continue
			}
			if sig != baseline {
				return fmt.Errorf(
					"%s compiler ABI mismatch across multi-registry packages: %s was compiled with %s, but %s was compiled with %s.\n"+
						"Hint: use [overrides.%s] so nixpm compiles the cherry-picked package under your primary registry's toolchain!",
					eco, baselinePkg, baseline, pm.ID, sig, eco,
				)
			}
		}
	}
	return nil
}

func buildLockedToolchains(tcPaths map[string]string) manifest.LockedToolchains {
	var lockedTC manifest.LockedToolchains
	if p := tcPaths["nodejs"]; p != "" {
		lockedTC.NodeJS = filepath.Join(p, "bin", "node")
	}
	if p := tcPaths["typescript"]; p != "" {
		lockedTC.TypeScript = filepath.Join(p, "bin", "tsc")
	}
	if p := tcPaths["go"]; p != "" {
		lockedTC.Go = filepath.Join(p, "bin", "go")
	}
	if p := tcPaths["go-stdlib-cache"]; p != "" {
		lockedTC.GoStdlibCache = p
	}
	if p := tcPaths["go-stdlib-cache-cgo"]; p != "" {
		lockedTC.GoStdlibCacheCgo = p
	}
	if p := tcPaths["go-compile"]; p != "" {
		lockedTC.GoCompile = filepath.Join(p, "bin", "nixpm-go-compile")
	}
	if p := tcPaths["go-cc"]; p != "" {
		lockedTC.GoCC = filepath.Join(p, "bin", "cc")
	}
	if p := tcPaths["rustc"]; p != "" {
		lockedTC.Rustc = filepath.Join(p, "bin", "rustc")
	}
	if p := tcPaths["cc"]; p != "" {
		lockedTC.LinkerCC = filepath.Join(p, "bin", "cc")
	}
	return lockedTC
}

func graphHasGoCgo(pkgs []*nix.PkgManifest) bool {
	for _, pm := range pkgs {
		if pm.Ecosystem == "go" && pm.MetaBool("cgo") {
			return true
		}
	}
	return false
}

func ensureGoCgoToolchains(runner *nix.Runner, system, defaultRegRef string, toolchainTracks map[string]string, lockedTC *manifest.LockedToolchains) error {
	var needed []string
	if lockedTC.GoStdlibCacheCgo == "" {
		needed = append(needed, "go-stdlib-cache-cgo")
	}
	if lockedTC.GoCC == "" {
		needed = append(needed, "go-cc")
	}
	if len(needed) == 0 {
		return nil
	}
	goTrack := toolchainTracks["go"]
	installables := make([]string, len(needed))
	for i, slot := range needed {
		if slot == "go-stdlib-cache-cgo" && goTrack != "" {
			installables[i] = fmt.Sprintf("%s#tracks.%s.go.%s.toolchainPackages.go-stdlib-cache-cgo", defaultRegRef, system, strconv.Quote(goTrack))
		} else {
			installables[i] = fmt.Sprintf("%s#packages.%s.\"toolchain/%s\"", defaultRegRef, system, slot)
		}
	}
	outPaths, err := runner.BuildInstallables(installables)
	if err != nil {
		return fmt.Errorf("realizing Go CGO toolchains: %w", err)
	}
	for i, slot := range needed {
		switch slot {
		case "go-stdlib-cache-cgo":
			lockedTC.GoStdlibCacheCgo = outPaths[i]
		case "go-cc":
			lockedTC.GoCC = filepath.Join(outPaths[i], "bin", "cc")
		}
	}
	return nil
}

type extraSysEvalPlan struct {
	Toolchains map[string]string `json:"toolchains"`
	Packages   []struct {
		ID        string `json:"id"`
		Out       string `json:"out"`
		Src       string `json:"src,omitempty"`
		Types     string `json:"types,omitempty"`
	} `json:"packages"`
}

// populateExtraSystemsInLockfile evaluates derivation output paths for additional Nix
// systems requested via `--systems` using pure `nix eval --json` (zero cross-compilation!),
// enabling a single developer to generate a complete multi-OS `nixpm.lock` for `--frozen`.
func populateExtraSystemsInLockfile(
	runner *nix.Runner,
	projectDir, hostSystem string,
	extraSystems []string,
	resolvedRefs map[string]string,
	overrides map[string][]manifest.OverrideSpec,
	toolchainTracks map[string]string,
	tcSlots []string,
	directReqs []directReq,
	withSrc, needJSTypes bool,
	lf *manifest.Lockfile,
) error {
	if len(extraSystems) == 0 {
		return nil
	}
	pkgIdxByID := make(map[string]int, len(lf.Packages))
	for i, lp := range lf.Packages {
		pkgIdxByID[lp.ID] = i
	}
	regNames := make([]string, 0, len(resolvedRefs))
	for k := range resolvedRefs {
		regNames = append(regNames, k)
	}
	sort.Strings(regNames)

	for _, sys := range extraSystems {
		sys = strings.TrimSpace(sys)
		if sys == "" || sys == hostSystem {
			continue
		}
		var b strings.Builder
		b.WriteString("let\n")
		for _, name := range regNames {
			fmt.Fprintf(&b, "  reg_%s = builtins.getFlake %s;\n", sanitizeNixIdent(name), strconv.Quote(resolvedRefs[name]))
		}
		b.WriteString("  overrideFiles = {\n")
		for _, eco := range []string{"js", "go", "rust"} {
			list := overrides[eco]
			ovSeen := make(map[string]bool, len(list))
			var privReqs []directReq
			for _, ov := range list {
				ovSeen[ov.Target] = true
			}
			for _, req := range directReqs {
				if req.eco == eco && req.spec.IsPrivate() && !ovSeen[req.spec.Package] {
					ovSeen[req.spec.Package] = true
					privReqs = append(privReqs, req)
				}
			}
			if len(list) == 0 && len(privReqs) == 0 {
				continue
			}
			fmt.Fprintf(&b, "    %s = {\n", eco)
			for _, ov := range list {
				if ov.Path != "" {
					absPath := ov.Path
					if !filepath.IsAbs(absPath) {
						absPath, _ = filepath.Abs(filepath.Join(projectDir, absPath))
					}
					pkgFile := absPath
					if fi, err := os.Stat(absPath); err == nil && fi.IsDir() {
						pkgFile = filepath.Join(absPath, "package.nix")
					}
					fmt.Fprintf(&b, "      %s = %s;\n", strconv.Quote(ov.Target), pkgFile)
				} else if len(ov.Features) > 0 {
					quotedFeats := make([]string, len(ov.Features))
					for i, f := range ov.Features {
						quotedFeats[i] = strconv.Quote(f)
					}
					baseExpr := "null"
					if ov.Registry != "" {
						srcPkg := ov.Package
						if srcPkg == "" {
							srcPkg = ov.Target
						}
						baseExpr = fmt.Sprintf("reg_%s.packageSpecs.%s.%s", sanitizeNixIdent(ov.Registry), eco, strconv.Quote(srcPkg))
					}
					fmt.Fprintf(&b, "      %s = { kind = \"configPatch\"; base = %s; config = { features = [ %s ]; }; };\n",
						strconv.Quote(ov.Target), baseExpr, strings.Join(quotedFeats, " "))
				} else {
					srcPkg := ov.Package
					if srcPkg == "" {
						srcPkg = ov.Target
					}
					fmt.Fprintf(&b, "      %s = reg_%s.packageSpecs.%s.%s;\n",
						strconv.Quote(ov.Target), sanitizeNixIdent(ov.Registry), eco, strconv.Quote(srcPkg))
				}
			}
			for _, req := range privReqs {
				srcExpr, err := privateSrcNixExpr(projectDir, req)
				if err != nil {
					return err
				}
				fmt.Fprintf(&b, "      %s = { kind = \"privateSrc\"; src = %s; };\n", strconv.Quote(req.spec.Package), srcExpr)
			}
			b.WriteString("    };\n")
		}
		b.WriteString("  };\n")
		if len(toolchainTracks) > 0 {
			fmt.Fprintf(&b, "  merged = reg_default.lib.loadWithOverrides { system = %s; overrides = overrideFiles; toolchainTracks = %s; };\n",
				strconv.Quote(sys), nixToolchainTracksExpr(toolchainTracks))
		} else {
			fmt.Fprintf(&b, "  merged = reg_default.lib.loadWithOverrides { system = %s; overrides = overrideFiles; };\n", strconv.Quote(sys))
		}
		b.WriteString("  directDrvs = [\n")
		for _, req := range directReqs {
			if req.registry == "default" {
				fmt.Fprintf(&b, "    merged.packageSets.%s.%s\n", req.eco, strconv.Quote(req.spec.Package))
			} else {
				fmt.Fprintf(&b, "    reg_%s.packages.%s.%s\n",
					sanitizeNixIdent(req.registry), strconv.Quote(sys), strconv.Quote(req.eco+"/"+req.spec.Package))
			}
		}
		b.WriteString("  ];\n")
		b.WriteString("  allDrvs = builtins.concatMap (p: (p.passthru.nixpm.transitiveDeps or []) ++ [ p ]) directDrvs;\n")
		b.WriteString("in {\n")
		b.WriteString("  toolchains = {\n")
		for _, slot := range tcSlots {
			fmt.Fprintf(&b, "    %s = merged.toolchainPackages.%s.outPath;\n", strconv.Quote(slot), strconv.Quote(slot))
		}
		b.WriteString("  };\n")
		b.WriteString("  packages = map (p: {\n")
		b.WriteString("    id = \"${p.passthru.nixpm.ecosystem}/${p.passthru.nixpm.name}@${p.version}\";\n")
		b.WriteString("    out = p.outPath;\n")
		if withSrc {
			b.WriteString("    src = if p ? source then p.source.outPath else \"\";\n")
		}
		if needJSTypes {
			b.WriteString("    types = if (p.passthru.nixpm.ecosystem or \"\") == \"js\" && p ? types then p.types.outPath else \"\";\n")
		}
		b.WriteString("  }) allDrvs;\n")
		b.WriteString("}\n")

		var plan extraSysEvalPlan
		if err := runner.EvalExprJSON(b.String(), &plan); err != nil {
			return fmt.Errorf("evaluating multi-system lock entries for %s: %w", sys, err)
		}
		lf.SetToolchains(sys, buildLockedToolchains(plan.Toolchains))
		for _, ep := range plan.Packages {
			if idx, ok := pkgIdxByID[ep.ID]; ok {
				if lf.Packages[idx].Platforms == nil {
					lf.Packages[idx].Platforms = make(map[string]manifest.LockedPlatformArtifact)
				}
				lf.Packages[idx].Platforms[sys] = manifest.LockedPlatformArtifact{
					StorePath: ep.Out,
					SrcPath:   ep.Src,
					TypesPath: ep.Types,
				}
			}
		}
	}
	return nil
}

func runFrozenInstall(projectDir string, m *manifest.Manifest, runner *nix.Runner, opts InstallOptions, start time.Time) error {
	lf, err := manifest.LoadLockfile(projectDir)
	if err != nil {
		return fmt.Errorf("--frozen requires an existing %s: %w", manifest.LockfileFilename, err)
	}
	system, err := runner.CurrentSystem()
	if err != nil {
		return fmt.Errorf("detecting Nix system: %w", err)
	}
	if !lf.HasSystem(system) {
		manifest.HydrateStorePathsFromIndex(projectDir, lf, system)
	}
	if !lf.HasSystem(system) {
		return fmt.Errorf("--frozen: %s has no locked entries for %s (locked systems: %s) — run 'nixpm install --systems %s'",
			manifest.LockfileFilename, system, strings.Join(lf.Systems(), ", "), strings.Join(append(lf.Systems(), system), ","))
	}

	var missing []string
	checkPath := func(p string) {
		if p == "" {
			return
		}
		if _, err := os.Stat(p); err != nil {
			missing = append(missing, storeRootOf(p))
		}
	}
	tc := lf.ToolchainsFor(system)
	for _, p := range tc.AllPaths() {
		checkPath(p)
	}
	srcPaths := make(map[string]string)
	typesPaths := make(map[string]string)
	for _, pkg := range lf.Packages {
		art, ok := pkg.ArtifactFor(system)
		if !ok {
			return fmt.Errorf("--frozen: locked package %s has no store path for %s", pkg.ID, system)
		}
		checkPath(art.StorePath)
		if art.SrcPath != "" {
			checkPath(art.SrcPath)
			srcPaths[art.StorePath] = art.SrcPath
		}
		if art.TypesPath != "" {
			checkPath(art.TypesPath)
			typesPaths[art.StorePath] = art.TypesPath
		}
	}

	if len(missing) > 0 {
		pulled := false
		for _, sub := range runner.EffectiveSubstituters() {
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
		pm, err := nix.LoadPkgManifest(pkg.StorePathFor(system))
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
		System:     system,
		Manifest:   m,
		Lockfile:   lf,
		Graph:      graph,
		SrcPaths:   srcPaths,
		TypesPaths: typesPaths,
	})
	if err != nil {
		return err
	}
	manifest.SaveStoreIndex(projectDir, lf)

	fmt.Printf("nixpm: [frozen] assembled %d locked packages across [%s] in %s (%d symlinks, 0 evals, 0 builds)\n",
		len(graph.Ordered), strings.Join(report.Ecosystems, ", "), time.Since(start).Round(time.Millisecond), report.SymlinksCreated)
	return nil
}

func storeRootOf(p string) string {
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
