package cli

import (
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

type appDirectBinding struct {
	eco    string
	spec   manifest.DepSpec
	reqIdx int
}

// runAppsInstall realizes ONLY the toolchains & dependencies required by `targetApps`
// (skipping all other apps in the monorepo!), merges/updates `nixpm.lock`, and assembles
// isolated per-app shims under `.nixpm/apps/<name>/`.
func runAppsInstall(
	projectDir string,
	m *manifest.Manifest,
	runner *nix.Runner,
	targetApps []*manifest.AppConfig,
	isScoped bool,
	opts InstallOptions,
	start time.Time,
) error {
	system, err := runner.CurrentSystem()
	if err != nil {
		return fmt.Errorf("detecting Nix system: %w", err)
	}

	allRegRaw := m.AllRegistries()
	if allRegRaw["default"] == "" {
		return fmt.Errorf("manifest [registry].url or [registries].default is required")
	}

	// Collect minimal ecosystems & deduplicated direct requests across ONLY targetApps
	activeEcoSet := map[string]bool{}
	var uniqueReqs []directReq
	reqIdxByKey := map[string]int{} // "eco|reg|pkg" -> index in uniqueReqs
	appBindings := make(map[string][]appDirectBinding, len(targetApps))
	neededRegs := map[string]bool{"default": true}

	for _, app := range targetApps {
		for _, eco := range m.ActiveEcosystemsForApp(app) {
			activeEcoSet[eco] = true
		}
		effDeps, err := m.EffectiveDepsForApp(app)
		if err != nil {
			return err
		}
		for _, eco := range []string{"js", "go", "rust"} {
			for _, dep := range effDeps[eco] {
				regName := dep.Registry
				if regName == "" {
					regName = "default"
				}
				if _, ok := allRegRaw[regName]; !ok {
					return fmt.Errorf("[apps.%s.deps.%s].%s references unknown registry %q (define it under [registries])",
						app.Name, eco, dep.Key, regName)
				}
				neededRegs[regName] = true
				dedupKey := eco + "|" + regName + "|" + dep.Package + "|" + dep.Path + "|" + dep.Git + "|" + dep.Rev + "|" + dep.Ref + "|" + dep.Subdir
				idx, exists := reqIdxByKey[dedupKey]
				if !exists {
					idx = len(uniqueReqs)
					reqIdxByKey[dedupKey] = idx
					uniqueReqs = append(uniqueReqs, directReq{
						eco:      eco,
						spec:     dep,
						registry: regName,
					})
				}
				appBindings[app.Name] = append(appBindings[app.Name], appDirectBinding{
					eco:    eco,
					spec:   dep,
					reqIdx: idx,
				})
			}
		}
	}

	// Validate overrides & mark their referenced registries as needed
	var lockedOverrides []manifest.LockedOverride
	overrideTargets := make(map[string]manifest.OverrideSpec)
	for _, eco := range []string{"js", "go", "rust"} {
		for _, ov := range m.Overrides[eco] {
			if ov.Registry != "" {
				if _, ok := allRegRaw[ov.Registry]; !ok {
					return fmt.Errorf("[overrides.%s].%s references unknown registry %q", eco, ov.Target, ov.Registry)
				}
				neededRegs[ov.Registry] = true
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

	// Resolve flake metadata ONLY for needed registries
	regNames := make([]string, 0, len(neededRegs))
	for name := range neededRegs {
		regNames = append(regNames, name)
	}
	sort.Strings(regNames)

	resolvedRefs := make(map[string]string, len(regNames))
	lockedRegs := make(map[string]manifest.LockedRegistry, len(regNames))
	regPaths := make(map[string]string, len(regNames))
	for _, name := range regNames {
		var ref string
		if over, ok := opts.RegistryRefOverrides[name]; ok && over != "" {
			ref = over
		} else {
			var err error
			ref, err = m.ResolveNamedRegistryRef(projectDir, name)
			if err != nil {
				return err
			}
		}
		resolvedRefs[name] = ref
		if strings.HasPrefix(ref, "path:") {
			regPaths[name] = strings.TrimPrefix(ref, "path:")
		}
		meta, err := runner.FlakeMetadata(ref)
		if err != nil {
			return fmt.Errorf("reading registry %q flake metadata (%s): %w", name, ref, err)
		}
		if regPaths[name] == "" && meta.Path != "" {
			regPaths[name] = meta.Path
		}
		lockedRegs[name] = manifest.LockedRegistry{
			URL:          allRegRaw[name],
			LockedURL:    meta.ResolvedURL,
			Rev:          meta.Locked.Rev,
			NarHash:      meta.Locked.NarHash,
			LastModified: meta.LastModified,
		}
	}

	// Expand optional Go subpackage clusters per app (explicit `subpkgs` or local Go imports)
	var appRegClusters map[string]GoClusterIndex
	if activeEcoSet["go"] {
		for _, app := range targetApps {
			appWorkDir := projectDir
			if app.Dir != "" && app.Dir != "." {
				appWorkDir = filepath.Join(projectDir, app.Dir)
			}
			var appReqs []directReq
			for _, b := range appBindings[app.Name] {
				if b.eco == "go" {
					appReqs = append(appReqs, uniqueReqs[b.reqIdx])
				}
			}
			if len(appReqs) == 0 {
				continue
			}
			expanded, rc, _ := expandGoClusterReqs(appWorkDir, appReqs, regPaths)
			if len(rc) > 0 {
				appRegClusters = rc
			}
			for _, er := range expanded[len(appReqs):] {
				dedupKey := er.eco + "|" + er.registry + "|" + er.spec.Package + "|" + er.spec.Path + "|" + er.spec.Git + "|" + er.spec.Rev + "|" + er.spec.Ref + "|" + er.spec.Subdir
				idx, exists := reqIdxByKey[dedupKey]
				if !exists {
					idx = len(uniqueReqs)
					reqIdxByKey[dedupKey] = idx
					uniqueReqs = append(uniqueReqs, er)
				}
				appBindings[app.Name] = append(appBindings[app.Name], appDirectBinding{
					eco:    er.eco,
					spec:   er.spec,
					reqIdx: idx,
				})
			}
		}
	}

	// Minimal toolchain slots for ONLY the ecosystems active in targetApps!
	needCgo := false
	needVendorSrc := false
	for _, app := range targetApps {
		if app.Build.Go.CgoEnabled {
			needCgo = true
		}
		if app.Build.Go.GenerateVendor {
			needVendorSrc = true
		}
	}
	var tcSlots []string
	if activeEcoSet["js"] {
		tcSlots = append(tcSlots, "nodejs", "typescript")
	}
	if activeEcoSet["go"] {
		tcSlots = append(tcSlots, "go", "go-stdlib-cache", "go-compile")
		if needCgo {
			tcSlots = append(tcSlots, "go-stdlib-cache-cgo", "go-cc")
		}
	}
	if activeEcoSet["rust"] {
		tcSlots = append(tcSlots, "rustc", "cc")
	}

	// Realize ONLY targetApps' toolchains & unique direct packages via Nix!
	needJSTypes := projectNeedsJSTypes(projectDir, m)
	needSrc := opts.WithSrc || needVendorSrc
	var tcPaths map[string]string
	var directStorePaths []string
	var srcPaths map[string]string
	var typesPaths map[string]string

	tracks := m.Toolchain.TracksMap()
	if !m.HasOverrides() && !needSrc && !hasPrivateReqs(uniqueReqs) && len(tracks) == 0 {
		tcPaths, directStorePaths, typesPaths, err = realizePureInstallables(runner, system, resolvedRefs, tcSlots, uniqueReqs, needJSTypes)
	} else {
		tcPaths, directStorePaths, srcPaths, typesPaths, err = realizeWithExpr(runner, projectDir, system, resolvedRefs, m.Overrides, tracks, tcSlots, uniqueReqs, needSrc, needJSTypes)
	}
	if err != nil {
		return fmt.Errorf("realizing packages via Nix: %w", err)
	}

	lockedTC := buildLockedToolchains(tcPaths)

	// Load Universal Package ABI v1 manifests for realized direct packages
	directManifests := make([]*nix.PkgManifest, len(uniqueReqs))
	directReqByPath := make(map[string]directReq, len(uniqueReqs))
	for i, req := range uniqueReqs {
		sp := directStorePaths[i]
		pm, err := nix.LoadPkgManifest(sp)
		if err != nil {
			return fmt.Errorf("loading ABI manifest for %s/%s (%s): %w", req.eco, req.spec.Package, sp, err)
		}
		directManifests[i] = pm
		directReqByPath[sp] = req
	}

	// Build an isolated dependency graph per target app!
	appGraphs := make(map[string]*nix.ResolvedGraph, len(targetApps))
	lockedApps := make(map[string]manifest.LockedApp, len(targetApps))
	allPkgByPath := make(map[string]*nix.PkgManifest)

	for _, app := range targetApps {
		bindings := appBindings[app.Name]
		directs := make([]nix.DirectSelection, 0, len(bindings))
		lockedDirects := make([]manifest.LockedAppDirect, 0, len(bindings))
		for _, b := range bindings {
			pm := directManifests[b.reqIdx]
			directs = append(directs, nix.DirectSelection{
				Ecosystem: b.eco,
				Alias:     b.spec.Alias,
				Manifest:  pm,
			})
			lockedDirects = append(lockedDirects, manifest.LockedAppDirect{
				ID:        pm.ID,
				Ecosystem: b.eco,
				Alias:     b.spec.Alias,
			})
		}
		graph, err := nix.LoadGraph(directs)
		if err != nil {
			return fmt.Errorf("app %q graph: %w", app.Name, err)
		}
		if err := verifyToolchainABI(graph); err != nil {
			return fmt.Errorf("app %q: %w", app.Name, err)
		}
		appGraphs[app.Name] = graph

		pkgIDs := make([]string, 0, len(graph.Ordered))
		for _, pm := range graph.Ordered {
			pkgIDs = append(pkgIDs, pm.ID)
			allPkgByPath[pm.StorePath] = pm
		}
		sort.Strings(pkgIDs)

		lockedApps[app.Name] = manifest.LockedApp{
			Name:       app.Name,
			Dir:        app.Dir,
			Ecosystems: m.ActiveEcosystemsForApp(app),
			Directs:    lockedDirects,
			PackageIDs: pkgIDs,
		}
	}

	// Query NAR info for all newly realized packages in one batch
	allStorePaths := make([]string, 0, len(allPkgByPath))
	for sp := range allPkgByPath {
		allStorePaths = append(allStorePaths, sp)
	}
	sort.Strings(allStorePaths)

	// Enforce minimum release age policy (default 5d) across all target apps before updating lockfile
	orderedForAge := make([]*nix.PkgManifest, 0, len(allStorePaths))
	for _, sp := range allStorePaths {
		orderedForAge = append(orderedForAge, allPkgByPath[sp])
	}
	if graphHasGoCgo(orderedForAge) {
		if !needCgo {
			tcSlots = append(tcSlots, "go-stdlib-cache-cgo", "go-cc")
		}
		if err := ensureGoCgoToolchains(runner, system, resolvedRefs["default"], tracks, &lockedTC); err != nil {
			return err
		}
	}
	if err := enforceMinReleaseAge(orderedForAge, m.Security, opts.MinAge, opts.IgnoreMinAge, time.Now()); err != nil {
		return err
	}
	pathInfos, err := runner.PathInfos(allStorePaths)
	if err != nil {
		return fmt.Errorf("querying Nix store path-info: %w", err)
	}

	newLockedPkgs := make(map[string]manifest.LockedPackage, len(allStorePaths))
	for _, sp := range allStorePaths {
		pm := allPkgByPath[sp]
		req, isDirect := directReqByPath[sp]
		depIDs := make([]string, 0, len(pm.Deps))
		for _, dep := range pm.Deps {
			depIDs = append(depIDs, dep.ID)
		}
		sort.Strings(depIDs)
		pi := pathInfos[sp]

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

		newLockedPkgs[pm.ID] = manifest.LockedPackage{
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
		Apps: lockedApps,
	}

	existingLF, _ := manifest.LoadLockfile(projectDir)
	// If installing a strict subset of apps, preserve untouched apps' lockfile entries when
	// compatible with the current default registry snapshot!
	if isScoped && existingLF != nil &&
		existingLF.Registry.LockedURL == lockedRegs["default"].LockedURL &&
		existingLF.Registry.Rev == lockedRegs["default"].Rev {
		mergeUntouchedAppsIntoLockfile(lf, existingLF, system, newLockedPkgs)
	}

	for _, lp := range newLockedPkgs {
		lf.Packages = append(lf.Packages, lp)
	}
	lf.MergePreservedSystems(existingLF, system)
	if err := populateExtraSystemsInLockfile(runner, projectDir, system, opts.Systems, resolvedRefs, m.Overrides, tracks, tcSlots, uniqueReqs, needSrc, needJSTypes, lf); err != nil {
		return err
	}
	if err := lf.SaveWithOptions(projectDir, m.Lockfile.SaveOptions()); err != nil {
		return fmt.Errorf("writing %s: %w", manifest.LockfileFilename, err)
	}

	// On full monorepo install, clear stale .nixpm/apps/* entries from removed apps
	if !isScoped {
		_ = os.RemoveAll(filepath.Join(projectDir, shim.NixpmDir))
	}

	// Assemble isolated per-app shims!
	totalSymlinks := 0
	var appNames []string
	var ecoList []string
	for _, eco := range []string{"js", "go", "rust"} {
		if activeEcoSet[eco] {
			ecoList = append(ecoList, eco)
		}
	}
	for _, app := range targetApps {
		appNames = append(appNames, app.Name)
		report, err := shim.AssembleAll(&shim.Context{
			ProjectDir:       projectDir,
			System:           system,
			Manifest:         m,
			Lockfile:         lf,
			Graph:            appGraphs[app.Name],
			SrcPaths:         srcPaths,
			TypesPaths:       typesPaths,
			App:              app,
			ActiveEcosystems: m.ActiveEcosystemsForApp(app),
		})
		if err != nil {
			return fmt.Errorf("assembling shims for app %q: %w", app.Name, err)
		}
		if len(appRegClusters) > 0 {
			writeShimGoClustersIndex(filepath.Join(projectDir, shim.NixpmDir, "apps", app.Name), appRegClusters)
		}
		totalSymlinks += report.SymlinksCreated
	}
	manifest.SaveStoreIndex(projectDir, lf)

	elapsed := time.Since(start)
	scopeLabel := fmt.Sprintf("apps: %s", strings.Join(appNames, ", "))
	fmt.Printf("nixpm: [%s] assembled %d unique packages across [%s] in %s\n",
		scopeLabel, len(allPkgByPath), strings.Join(ecoList, ", "), elapsed.Round(time.Millisecond))
	if isScoped {
		skipped := len(m.Apps) - len(targetApps)
		fmt.Printf("       scoped %d/%d monorepo apps (skipped %d unrelated app(s) & their toolchains/deps!)\n",
			len(targetApps), len(m.Apps), skipped)
	}
	fmt.Printf("       %d zero-copy symlinks -> /nix/store (isolated under .nixpm/apps/, 0 files copied)\n",
		totalSymlinks)
	orderedAll := make([]*nix.PkgManifest, 0, len(allStorePaths))
	for _, sp := range allStorePaths {
		orderedAll = append(orderedAll, allPkgByPath[sp])
	}
	printAdvisoryWarnings(orderedAll)
	return nil
}

func mergeUntouchedAppsIntoLockfile(dst, existing *manifest.Lockfile, system string, pkgsByID map[string]manifest.LockedPackage) {
	if dst.Apps == nil {
		dst.Apps = make(map[string]manifest.LockedApp)
	}
	if dst.Registries == nil {
		dst.Registries = make(map[string]manifest.LockedRegistry)
	}
	for k, v := range existing.Registries {
		if _, ok := dst.Registries[k]; !ok {
			dst.Registries[k] = v
		}
	}

	// Preserve toolchain paths for ecosystems not touched by this scoped install
	dst.SetToolchains(system, dst.ToolchainsFor(system).MergeFrom(existing.ToolchainsFor(system)))

	// Keep untouched apps and the packages they reference
	neededIDs := make(map[string]bool)
	for name, app := range existing.Apps {
		if _, updated := dst.Apps[name]; !updated {
			dst.Apps[name] = app
			for _, id := range app.PackageIDs {
				neededIDs[id] = true
			}
		}
	}
	for _, pkg := range existing.Packages {
		if neededIDs[pkg.ID] {
			if _, already := pkgsByID[pkg.ID]; !already {
				pkgsByID[pkg.ID] = pkg
			}
		}
	}
}

// runFrozenAppsInstall substitutes ONLY the locked store paths & toolchains needed
// by `targetApps` from binary caches (never touching unrelated apps in nixpm.lock!),
// and assembles their isolated `.nixpm/apps/<name>/` shims in milliseconds.
func runFrozenAppsInstall(
	projectDir string,
	m *manifest.Manifest,
	runner *nix.Runner,
	targetApps []*manifest.AppConfig,
	isScoped bool,
	opts InstallOptions,
	start time.Time,
) error {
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

	pkgByID := make(map[string]manifest.LockedPackage, len(lf.Packages))
	for _, p := range lf.Packages {
		pkgByID[p.ID] = p
	}

	// Determine ONLY the exact store paths & toolchains required by targetApps!
	missingSeen := make(map[string]bool)
	var missing []string
	checkPath := func(p string) {
		if p == "" {
			return
		}
		if _, err := os.Stat(p); err != nil {
			root := storeRootOf(p)
			if !missingSeen[root] {
				missingSeen[root] = true
				missing = append(missing, root)
			}
		}
	}

	activeEcoSet := map[string]bool{}
	srcPaths := make(map[string]string)
	typesPaths := make(map[string]string)
	lockedTargetApps := make([]manifest.LockedApp, 0, len(targetApps))

	for _, app := range targetApps {
		la, ok := lf.Apps[app.Name]
		if !ok {
			return fmt.Errorf("--frozen: app %q is not present in %s (run 'nixpm install --app %s' first)", app.Name, manifest.LockfileFilename, app.Name)
		}
		lockedTargetApps = append(lockedTargetApps, la)
		for _, eco := range la.Ecosystems {
			activeEcoSet[eco] = true
		}
		for _, id := range la.PackageIDs {
			lp, ok := pkgByID[id]
			if !ok {
				return fmt.Errorf("--frozen: app %q references locked package %q missing from %s", app.Name, id, manifest.LockfileFilename)
			}
			art, ok := lp.ArtifactFor(system)
			if !ok {
				return fmt.Errorf("--frozen: locked package %s has no store path for %s", lp.ID, system)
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
	}

	// Check ONLY toolchains for ecosystems actually used by targetApps!
	tc := lf.ToolchainsFor(system)
	if activeEcoSet["js"] {
		checkPath(tc.NodeJS)
		checkPath(tc.TypeScript)
	}
	if activeEcoSet["go"] {
		checkPath(tc.Go)
		checkPath(tc.GoStdlibCache)
		checkPath(tc.GoStdlibCacheCgo)
		checkPath(tc.GoCompile)
		checkPath(tc.GoCC)
	}
	if activeEcoSet["rust"] {
		checkPath(tc.Rustc)
		checkPath(tc.LinkerCC)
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
			return fmt.Errorf("--frozen: %d locked store paths for target apps are missing locally and could not be substituted from binary caches: %v", len(missing), missing)
		}
	}

	totalSymlinks := 0
	uniquePkgs := make(map[string]bool)
	var appNames []string
	var ecoList []string
	for _, eco := range []string{"js", "go", "rust"} {
		if activeEcoSet[eco] {
			ecoList = append(ecoList, eco)
		}
	}

	for i, app := range targetApps {
		la := lockedTargetApps[i]
		appNames = append(appNames, app.Name)
		directs := make([]nix.DirectSelection, 0, len(la.Directs))
		for _, d := range la.Directs {
			sp := pkgByID[d.ID].StorePathFor(system)
			pm, err := nix.LoadPkgManifest(sp)
			if err != nil {
				return err
			}
			directs = append(directs, nix.DirectSelection{
				Ecosystem: d.Ecosystem,
				Alias:     d.Alias,
				Manifest:  pm,
			})
		}
		graph, err := nix.LoadGraph(directs)
		if err != nil {
			return err
		}
		for _, pm := range graph.Ordered {
			uniquePkgs[pm.StorePath] = true
		}
		report, err := shim.AssembleAll(&shim.Context{
			ProjectDir:       projectDir,
			System:           system,
			Manifest:         m,
			Lockfile:         lf,
			Graph:            graph,
			SrcPaths:         srcPaths,
			TypesPaths:       typesPaths,
			App:              app,
			ActiveEcosystems: la.Ecosystems,
		})
		if err != nil {
			return err
		}
		totalSymlinks += report.SymlinksCreated
	}
	manifest.SaveStoreIndex(projectDir, lf)

	skippedNote := ""
	if isScoped {
		skippedNote = fmt.Sprintf(", skipped %d unrelated app(s)", len(m.Apps)-len(targetApps))
	}
	fmt.Printf("nixpm: [frozen, apps: %s] assembled %d locked packages across [%s] in %s (%d symlinks, 0 evals, 0 builds%s)\n",
		strings.Join(appNames, ", "), len(uniquePkgs), strings.Join(ecoList, ", "),
		time.Since(start).Round(time.Millisecond), totalSymlinks, skippedNote)
	return nil
}
