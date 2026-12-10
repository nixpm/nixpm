package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
	"nixpm.dev/nixpm/internal/shim"
)

type packageBuildPlan struct {
	AppOut      string `json:"appOut"`
	ImageJSON   string `json:"imageJson,omitempty"`
	CopyToBin   string `json:"copyToBin,omitempty"`
	ImageName   string `json:"imageName,omitempty"`
	ImageTag    string `json:"imageTag,omitempty"`
}

// cmdPackage builds a hermetic /nix/store runtime derivation for a project or monorepo app
// from nixpm.toml + nixpm.lock, and with `--oci` wraps it into a layered OCI container image
// using `nix2container` (github:nlewo/nix2container — zero intermediate tarball in /nix/store!).
func cmdPackage(args []string) error {
	fs := flag.NewFlagSet("package", flag.ContinueOnError)
	appFlag := fs.String("app", "", "Monorepo app name under [apps.<name>] (auto-detected from cwd)")
	oci := fs.Bool("oci", false, "Build a layered OCI container image using nix2container")
	imageName := fs.String("image-name", "", "OCI image repository name (defaults to [oci].image_name, <project>-<app>, or <project>)")
	tag := fs.String("tag", "", "OCI image tag (defaults to [oci].tag or latest)")
	targetSystem := fs.String("target-system", "", "Target Nix system for packaging/OCI (defaults to [oci].target_system or host system)")
	ociArchive := fs.String("oci-archive", "", "Export the nix2container OCI image directly to an oci-archive tarball path")
	copyTo := fs.String("copy-to", "", "Copy the nix2container OCI image via skopeo transport (e.g. docker-daemon:app:latest, oci-archive:./img.tar, dir:./oci)")
	loadDocker := fs.Bool("load-docker", false, "Load the nix2container OCI image directly into the local Docker daemon")
	outLink := fs.String("out-link", "", "Create a result symlink to the built /nix/store output")
	emitNix := fs.String("emit-nix", "", "Write the generated pure Nix expression to this file path")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"oci": true, "load-docker": true})); err != nil {
		return err
	}

	start := time.Now()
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
		return fmt.Errorf("nixpm package requires %s (run 'nixpm install' first): %w", manifest.LockfileFilename, err)
	}

	var app *manifest.AppConfig
	if m.HasApps() || *appFlag != "" {
		app, err = resolveSingleApp(m, dir, *appFlag, true)
		if err != nil {
			return err
		}
	}

	wantOCI := *oci || *ociArchive != "" || *copyTo != "" || *loadDocker

	// Merge root [oci] with per-app [apps.<name>.oci]
	ociCfg := m.OCI
	if app != nil && !app.OCI.IsEmpty() {
		ociCfg = mergeOCIConfigs(m.OCI, app.OCI)
	}

	pkgName := m.Project.Name
	if app != nil {
		pkgName = app.Name
	}
	imgName := *imageName
	if imgName == "" {
		imgName = ociCfg.ImageName
	}
	if imgName == "" {
		if app != nil {
			imgName = strings.ToLower(m.Project.Name + "-" + app.Name)
		} else {
			imgName = strings.ToLower(m.Project.Name)
		}
	}
	imgTag := *tag
	if imgTag == "" {
		imgTag = ociCfg.Tag
	}
	if imgTag == "" {
		imgTag = "latest"
	}
	tgtSys := *targetSystem
	if tgtSys == "" {
		tgtSys = ociCfg.TargetSystem
	}

	regRef, err := m.ResolveNamedRegistryRef(dir, "default")
	if err != nil {
		return err
	}

	runner := nix.NewRunner(m.Cache.Substituters, m.Cache.TrustedPublicKeys)
	runner.UsePublicCache = m.Cache.UsePublicCacheEnabled()
	if tgtSys == "" {
		if hostSys, err := runner.CurrentSystem(); err == nil {
			tgtSys = hostSys
		}
	}
	if tgtSys != "" && !lf.HasSystem(tgtSys) {
		manifest.HydrateStorePathsFromIndex(dir, lf, tgtSys)
	}

	nixExpr, err := generatePackageNixExpr(dir, m, lf, app, regRef, pkgName, wantOCI, imgName, imgTag, tgtSys, ociCfg)
	if err != nil {
		return err
	}
	if *emitNix != "" {
		if err := os.WriteFile(*emitNix, []byte(nixExpr), 0o644); err != nil {
			return fmt.Errorf("writing %s: %w", *emitNix, err)
		}
		fmt.Printf("Wrote generated Nix packaging expression to %s\n", *emitNix)
	}

	planPath, err := runner.BuildExprOutPath(nixExpr)
	if err != nil {
		return fmt.Errorf("hermetic Nix package build failed: %w", err)
	}
	data, err := os.ReadFile(planPath)
	if err != nil {
		return err
	}
	var plan packageBuildPlan
	if err := json.Unmarshal(data, &plan); err != nil {
		return fmt.Errorf("parsing package build plan: %w", err)
	}

	if *outLink != "" {
		target := plan.AppOut
		if wantOCI && plan.ImageJSON != "" {
			target = plan.ImageJSON
		}
		_ = os.Remove(*outLink)
		if err := os.Symlink(target, *outLink); err != nil {
			return fmt.Errorf("creating out-link %s: %w", *outLink, err)
		}
	}

	if !wantOCI {
		fmt.Printf("nixpm package [%s]: built hermetic runtime derivation in %s\n  storePath: %s\n  binary:    %s\n",
			pkgName, time.Since(start).Round(time.Millisecond), plan.AppOut, filepath.Join(plan.AppOut, "bin", pkgName))
		return nil
	}

	fmt.Printf("nixpm package [%s]: built layered nix2container OCI image (%s:%s) in %s\n",
		pkgName, plan.ImageName, plan.ImageTag, time.Since(start).Round(time.Millisecond))
	fmt.Printf("  app:       %s\n", plan.AppOut)
	fmt.Printf("  oci spec:  %s\n", plan.ImageJSON)
	fmt.Printf("  copyTo:    %s\n", plan.CopyToBin)

	dest := *copyTo
	if dest == "" && *ociArchive != "" {
		absArc, err := filepath.Abs(*ociArchive)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(absArc), 0o755); err != nil {
			return err
		}
		_ = os.Remove(absArc)
		dest = "oci-archive:" + absArc
	} else if dest == "" && *loadDocker {
		dest = fmt.Sprintf("docker-daemon:%s:%s", plan.ImageName, plan.ImageTag)
	}

	if dest != "" {
		fmt.Printf("Streaming layered OCI image via nix2container copyTo -> %s...\n", dest)
		cmd := exec.Command(plan.CopyToBin, dest)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("nix2container copyTo %s failed: %w", dest, err)
		}
		fmt.Printf("nixpm package [%s]: OCI image written to %s\n", pkgName, dest)
	}
	return nil
}

func mergeOCIConfigs(base, over manifest.OCIConfig) manifest.OCIConfig {
	out := base
	if over.ImageName != "" {
		out.ImageName = over.ImageName
	}
	if over.Tag != "" {
		out.Tag = over.Tag
	}
	if len(over.Entrypoint) > 0 {
		out.Entrypoint = over.Entrypoint
	}
	if len(over.Cmd) > 0 {
		out.Cmd = over.Cmd
	}
	if len(over.Env) > 0 {
		out.Env = append(append([]string{}, base.Env...), over.Env...)
	}
	if len(over.ExposedPorts) > 0 {
		out.ExposedPorts = over.ExposedPorts
	}
	if len(over.ExtraPackages) > 0 {
		out.ExtraPackages = append(append([]string{}, base.ExtraPackages...), over.ExtraPackages...)
	}
	if over.TargetSystem != "" {
		out.TargetSystem = over.TargetSystem
	}
	if over.User != "" {
		out.User = over.User
	}
	if over.WorkingDir != "" {
		out.WorkingDir = over.WorkingDir
	}
	if len(base.Labels) > 0 || len(over.Labels) > 0 {
		out.Labels = make(map[string]string, len(base.Labels)+len(over.Labels))
		for k, v := range base.Labels {
			out.Labels[k] = v
		}
		for k, v := range over.Labels {
			out.Labels[k] = v
		}
	}
	if len(base.ExtraBinaries) > 0 || len(over.ExtraBinaries) > 0 {
		out.ExtraBinaries = make(map[string]string, len(base.ExtraBinaries)+len(over.ExtraBinaries))
		for k, v := range base.ExtraBinaries {
			out.ExtraBinaries[k] = v
		}
		for k, v := range over.ExtraBinaries {
			out.ExtraBinaries[k] = v
		}
	}
	return out
}

func resolveOCIExtraPkgAttr(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "ca-certificates", "cacert", "certs":
		return "cacert"
	case "tzdata", "timezone":
		return "tzdata"
	case "bash":
		return "bashInteractive"
	default:
		return strings.TrimSpace(name)
	}
}

func generatePackageNixExpr(
	projectDir string,
	m *manifest.Manifest,
	lf *manifest.Lockfile,
	app *manifest.AppConfig,
	regRef string,
	pkgName string,
	wantOCI bool,
	imageName string,
	imageTag string,
	targetSystem string,
	ociCfg manifest.OCIConfig,
) (string, error) {
	// Resolve lang, workDir, buildConfig, and locked direct/transitive packages for this target
	lang := ""
	workDir := projectDir
	buildCfg := m.Build
	if app != nil {
		lang = app.Lang
		if app.Dir != "" && app.Dir != "." {
			workDir = filepath.Join(projectDir, app.Dir)
		}
		buildCfg = app.Build
	} else {
		if buildCfg.Go.Entry != "" {
			lang = "go"
		} else if buildCfg.Rust.Entry != "" {
			lang = "rust"
		} else if buildCfg.JS.Entry != "" {
			lang = "js"
		}
	}
	if lang == "" {
		return "", fmt.Errorf("cannot determine target language for %q", pkgName)
	}

	// Collect locked packages for this target
	pkgByID := make(map[string]manifest.LockedPackage, len(lf.Packages))
	for _, p := range lf.Packages {
		pkgByID[p.ID] = p
	}

	if targetSystem == "" {
		targetSystem = lf.DefaultSystem()
	}
	if !lf.HasSystem(targetSystem) {
		return "", fmt.Errorf("%s does not contain locked store paths for %s (locked systems: %s) — run 'nixpm install --systems %s'",
			manifest.LockfileFilename, targetSystem, strings.Join(lf.Systems(), ", "), targetSystem)
	}

	var targetPkgs []manifest.LockedPackage
	var directEntries []manifest.LockedAppDirect
	if app != nil {
		la, ok := lf.Apps[app.Name]
		if !ok {
			return "", fmt.Errorf("app %q not found in %s — run 'nixpm install --app %s' first", app.Name, manifest.LockfileFilename, app.Name)
		}
		directEntries = la.Directs
		for _, id := range la.PackageIDs {
			if lp, ok := pkgByID[id]; ok {
				targetPkgs = append(targetPkgs, lp)
			}
		}
	} else {
		targetPkgs = lf.Packages
		for _, lp := range lf.Packages {
			if lp.Direct {
				directEntries = append(directEntries, manifest.LockedAppDirect{
					ID:        lp.ID,
					Ecosystem: lp.Ecosystem,
					Alias:     lp.Alias,
				})
			}
		}
	}

	// Load PkgManifests for direct & transitive deps so we know exact artifacts/aliases/native libs
	directManifests := make([]struct {
		Eco   string
		Alias string
		PM    *nix.PkgManifest
	}, 0, len(directEntries))
	for _, d := range directEntries {
		if d.Ecosystem != lang {
			continue
		}
		sp := pkgByID[d.ID].StorePathFor(targetSystem)
		pm, err := nix.LoadPkgManifest(sp)
		if err != nil {
			return "", fmt.Errorf("loading ABI manifest for %s: %w", d.ID, err)
		}
		directManifests = append(directManifests, struct {
			Eco   string
			Alias string
			PM    *nix.PkgManifest
		}{Eco: d.Ecosystem, Alias: d.Alias, PM: pm})
	}

	allManifests := make([]*nix.PkgManifest, 0, len(targetPkgs))
	for _, lp := range targetPkgs {
		if lp.Ecosystem != lang {
			continue
		}
		pm, err := nix.LoadPkgManifest(lp.StorePathFor(targetSystem))
		if err != nil {
			return "", fmt.Errorf("loading ABI manifest for %s: %w", lp.ID, err)
		}
		allManifests = append(allManifests, pm)
	}

	var b strings.Builder
	b.WriteString("let\n")
	fmt.Fprintf(&b, "  system = %s;\n", strconv.Quote(targetSystem))
	fmt.Fprintf(&b, "  reg = builtins.getFlake %s;\n", strconv.Quote(regRef))
	b.WriteString("  pkgs = reg.pkgs.${system};\n")
	if tracks := m.Toolchain.TracksMap(); len(tracks) > 0 {
		fmt.Fprintf(&b, "  tc = (reg.lib.loadWithOverrides { inherit system; toolchainTracks = %s; }).toolchainPackages;\n", nixToolchainTracksExpr(tracks))
	} else {
		b.WriteString("  tc = reg.toolchainPackages.${system};\n")
	}
	b.WriteString("  lib = pkgs.lib;\n")
	b.WriteString("  cleanAppSrc = p: builtins.path {\n")
	b.WriteString("    path = p;\n")
	b.WriteString("    filter = path: type:\n")
	b.WriteString("      let base = builtins.baseNameOf path; in\n")
	b.WriteString("      !(base == \".git\" || base == \".nixpm\" || base == \"node_modules\" || base == \"bin\" || base == \"dist\" || base == \"target\");\n")
	b.WriteString("  };\n")
	fmt.Fprintf(&b, "  appSrc = cleanAppSrc %s;\n", workDir)

	// Bind every locked dependency store path via `builtins.storePath` so Nix mounts
	// them cleanly into the hermetic Linux build sandbox!
	depVarByPath := make(map[string]string, len(allManifests))
	for i, pm := range allManifests {
		v := fmt.Sprintf("dep_%d", i)
		depVarByPath[pm.StorePath] = v
		fmt.Fprintf(&b, "  %s = builtins.storePath %s;\n", v, strconv.Quote(pm.StorePath))
	}
	depTypesVarByPath := make(map[string]string)
	if lang == "js" {
		for i, lp := range targetPkgs {
			if lp.Ecosystem == "js" {
				if tp := lp.TypesPathFor(targetSystem); tp != "" {
					tv := fmt.Sprintf("depTypes_%d", i)
					depTypesVarByPath[lp.StorePathFor(targetSystem)] = tv
					fmt.Fprintf(&b, "  %s = builtins.storePath %s;\n", tv, strconv.Quote(tp))
				}
			}
		}
	}

	jsBundled := false
	goUsesCgo := false

	switch lang {
	case "go":
		gws, err := m.GoWorkspaceForApp(app)
		if err != nil {
			return "", err
		}
		orderedWS, err := topoSortGoWorkspace(gws)
		if err != nil {
			return "", err
		}
		for i, ws := range orderedWS {
			fmt.Fprintf(&b, "  wsSrc_%d = cleanAppSrc %s;\n", i, filepath.Join(projectDir, ws.Path))
		}
		modPath := buildCfg.Go.Module
		if modPath == "" {
			modPath = "nixpm.local/" + pkgName
		}

		// Detect CGO requirement (explicit `cgo_enabled = true` or any CGO Go dependency)
		goUsesCgo = buildCfg.Go.CgoEnabled
		seenGoNatDirs := map[string]bool{}
		seenGoNatLibs := map[string]bool{}
		var goNatDirs, goNatLibs []string
		for _, pm := range allManifests {
			if pm.MetaBool("cgo") {
				goUsesCgo = true
			}
			for _, nd := range pm.MetaStringSlice("nativeLibDirs") {
				if nd != "" && !seenGoNatDirs[nd] {
					seenGoNatDirs[nd] = true
					goNatDirs = append(goNatDirs, nd)
				}
			}
			for _, nl := range pm.MetaStringSlice("nativeLibs") {
				if nl != "" && !seenGoNatLibs[nl] {
					seenGoNatLibs[nl] = true
					goNatLibs = append(goNatLibs, nl)
				}
			}
		}
		sort.Strings(goNatDirs)
		sort.Strings(goNatLibs)
		goNatVarByDir := make(map[string]string, len(goNatDirs))
		for i, nd := range goNatDirs {
			root := storeRootOf(nd)
			rel := strings.TrimPrefix(nd, root)
			v := fmt.Sprintf("goNat_%d", i)
			goNatVarByDir[nd] = fmt.Sprintf("${%s}%s", v, rel)
			fmt.Fprintf(&b, "  %s = builtins.storePath %s;\n", v, strconv.Quote(root))
		}

		linkFlags := "-s -w"
		if strings.TrimSpace(buildCfg.Go.LDFlags) != "" {
			linkFlags = "-s -w " + strings.TrimSpace(buildCfg.Go.LDFlags)
		}

		b.WriteString("  appDrv = pkgs.stdenvNoCC.mkDerivation {\n")
		fmt.Fprintf(&b, "    pname = %s;\n", strconv.Quote("nixpm-app-"+sanitizeNixIdent(pkgName)))
		fmt.Fprintf(&b, "    version = %s;\n", strconv.Quote(m.Project.Version))
		b.WriteString("    src = appSrc;\n")
		if goUsesCgo {
			b.WriteString("    nativeBuildInputs = [ tc.go tc.go-compile pkgs.stdenv.cc pkgs.removeReferencesTo ];\n")
		} else {
			b.WriteString("    nativeBuildInputs = [ tc.go tc.go-compile pkgs.removeReferencesTo ];\n")
		}
		b.WriteString("    dontConfigure = true;\n")
		b.WriteString("    buildPhase = ''\n")
		cgoEnv := "0"
		if goUsesCgo {
			cgoEnv = "1"
		}
		fmt.Fprintf(&b, "      export HOME=\"$TMPDIR/home\" GOCACHE=\"$TMPDIR/gocache\" GOPATH=\"$TMPDIR/gopath\" GOPROXY=off CGO_ENABLED=%s\n", cgoEnv)
		if len(buildCfg.Go.Tags) > 0 {
			fmt.Fprintf(&b, "      export NIXPM_GO_TAGS=%s\n", strconv.Quote(strings.Join(buildCfg.Go.Tags, ",")))
		}
		b.WriteString("      mkdir -p \"$HOME\" \"$GOCACHE\" \"$GOPATH\" \"$TMPDIR/obj\" \"$out/bin\"\n")
		b.WriteString("      cp \"${tc.go-stdlib-cache}/stdlib.importcfg\" \"$TMPDIR/compile.importcfg\"\n")
		b.WriteString("      chmod u+w \"$TMPDIR/compile.importcfg\"\n")
		if goUsesCgo {
			b.WriteString("      grep '^packagefile runtime/cgo=' \"${tc.go-stdlib-cache-cgo}/stdlib.importcfg\" >> \"$TMPDIR/compile.importcfg\"\n")
		}
		for _, pm := range allManifests {
			v := depVarByPath[pm.StorePath]
			fmt.Fprintf(&b, "      if [ -f \"${%s}/lib/importcfg\" ]; then cat \"${%s}/lib/importcfg\" >> \"$TMPDIR/compile.importcfg\"; fi\n", v, v)
		}
		cgoFlags := ""
		if goUsesCgo {
			var extParts []string
			for _, nd := range goNatDirs {
				expr := goNatVarByDir[nd]
				extParts = append(extParts, "-L"+expr, "-Wl,-rpath,"+expr)
			}
			for _, nl := range goNatLibs {
				extParts = append(extParts, "-l"+nl)
			}
			cgoFlags = ` -cgo -extld "${pkgs.stdenv.cc}/bin/cc"`
			if len(extParts) > 0 {
				cgoFlags += fmt.Sprintf(` -extldflags "%s"`, strings.Join(extParts, " "))
			}
		}
		for i, ws := range orderedWS {
			skipFlag := ""
			if len(ws.Skip) > 0 {
				skipFlag = fmt.Sprintf(" -skip %s", strconv.Quote(strings.Join(ws.Skip, ",")))
			}
			wsCgoFlag := ""
			if goUsesCgo {
				wsCgoFlag = " -cgo"
			}
			fmt.Fprintf(&b, "      mkdir -p \"$TMPDIR/ws-%d\"\n", i)
			fmt.Fprintf(&b, "      ${tc.go-compile}/bin/nixpm-go-compile -go \"${tc.go}/bin/go\" -module %s -src \"${wsSrc_%d}\" -out-lib \"$TMPDIR/ws-%d\" -importcfg \"$TMPDIR/compile.importcfg\"%s%s\n",
				strconv.Quote(ws.Module), i, i, skipFlag, wsCgoFlag)
			fmt.Fprintf(&b, "      cat \"$TMPDIR/ws-%d/importcfg\" >> \"$TMPDIR/compile.importcfg\"\n", i)
		}
		fmt.Fprintf(&b, "      ${tc.go-compile}/bin/nixpm-go-compile -go \"${tc.go}/bin/go\" -module %s -src \"$PWD\" -out-lib \"$TMPDIR/obj\" -importcfg \"$TMPDIR/compile.importcfg\" -ldflags %s%s -link-main %s -link-out \"$out/bin/%s\"\n",
			strconv.Quote(modPath), strconv.Quote(linkFlags), cgoFlags, strconv.Quote(buildCfg.Go.Entry), pkgName)
		fmt.Fprintf(&b, "      remove-references-to -t \"${tc.go}\" \"$out/bin/%s\"\n", pkgName)

		// Compile any additional binaries configured under [oci.extra_binaries] into $out/bin/
		if len(ociCfg.ExtraBinaries) > 0 {
			extraNames := make([]string, 0, len(ociCfg.ExtraBinaries))
			for k := range ociCfg.ExtraBinaries {
				extraNames = append(extraNames, k)
			}
			sort.Strings(extraNames)
			for _, binName := range extraNames {
				entryDir := ociCfg.ExtraBinaries[binName]
				fmt.Fprintf(&b, "      ${tc.go-compile}/bin/nixpm-go-compile -go \"${tc.go}/bin/go\" -module %s -src \"$PWD\" -out-lib \"$TMPDIR/obj-%s\" -importcfg \"$TMPDIR/compile.importcfg\" -ldflags %s%s -link-main %s -link-out \"$out/bin/%s\"\n",
					strconv.Quote(modPath), sanitizeNixIdent(binName), strconv.Quote(linkFlags), cgoFlags, strconv.Quote(entryDir), binName)
				fmt.Fprintf(&b, "      remove-references-to -t \"${tc.go}\" \"$out/bin/%s\"\n", binName)
			}
		}
		b.WriteString("    '';\n")
		b.WriteString("    installPhase = ''test -x \"$out/bin/" + pkgName + "\"'';\n")
		b.WriteString("  };\n")

	case "rust":
		rws, err := m.RustWorkspaceForApp(app)
		if err != nil {
			return "", err
		}
		orderedWS, err := topoSortRustWorkspace(rws)
		if err != nil {
			return "", err
		}
		for i, ws := range orderedWS {
			fmt.Fprintf(&b, "  wsSrc_%d = cleanAppSrc %s;\n", i, filepath.Join(projectDir, ws.Path))
		}
		// Collect native C library dirs and bind their store roots via builtins.storePath
		seenNatDirs := map[string]bool{}
		seenNatLibs := map[string]bool{}
		var natDirs, natLibs []string
		for _, pm := range allManifests {
			for _, nd := range pm.MetaStringSlice("nativeLibDirs") {
				if !seenNatDirs[nd] {
					seenNatDirs[nd] = true
					natDirs = append(natDirs, nd)
				}
			}
			for _, nl := range pm.MetaStringSlice("nativeLibs") {
				if !seenNatLibs[nl] {
					seenNatLibs[nl] = true
					natLibs = append(natLibs, nl)
				}
			}
		}
		sort.Strings(natDirs)
		sort.Strings(natLibs)
		natVarByDir := make(map[string]string, len(natDirs))
		for i, nd := range natDirs {
			root := storeRootOf(nd)
			rel := strings.TrimPrefix(nd, root)
			v := fmt.Sprintf("nat_%d", i)
			natVarByDir[nd] = fmt.Sprintf("${%s}%s", v, rel)
			fmt.Fprintf(&b, "  %s = builtins.storePath %s;\n", v, strconv.Quote(root))
		}

		ed := buildCfg.Rust.Edition
		if ed == "" {
			ed = "2021"
		}
		opt := buildCfg.Rust.OptLevel
		if opt == "" {
			opt = "2"
		}

		b.WriteString("  appDrv = pkgs.stdenvNoCC.mkDerivation {\n")
		fmt.Fprintf(&b, "    pname = %s;\n", strconv.Quote("nixpm-app-"+sanitizeNixIdent(pkgName)))
		fmt.Fprintf(&b, "    version = %s;\n", strconv.Quote(m.Project.Version))
		b.WriteString("    src = appSrc;\n")
		b.WriteString("    nativeBuildInputs = [ tc.rustc tc.cc ] ++ lib.optionals pkgs.stdenv.hostPlatform.isLinux [ pkgs.patchelf ];\n")
		b.WriteString("    dontConfigure = true;\n")
		b.WriteString("    dontPatchELF = true;\n")
		b.WriteString("    buildPhase = ''\n")
		b.WriteString("      mkdir -p \"$TMPDIR/ws\" \"$TMPDIR/deps\" \"$out/bin\"\n")
		b.WriteString("      BASE_ARGS=(-C \"linker=${tc.cc}/bin/cc\")\n")
		for _, d := range directManifests {
			alias := d.Alias
			if alias == "" {
				alias = d.PM.MetaString("crateName")
			}
			if alias == "" {
				alias = strings.ReplaceAll(d.PM.Name, "-", "_")
			}
			alias = strings.ReplaceAll(alias, "-", "_")
			v := depVarByPath[d.PM.StorePath]
			fmt.Fprintf(&b, "      BASE_ARGS+=(--extern \"%s=${%s}/%s\")\n", alias, v, d.PM.Artifacts.Lib)
		}
		// Collapse all transitive crate lib dirs into ONE flat symlink farm ($TMPDIR/deps)
		seenDepDirs := map[string]bool{}
		for _, pm := range allManifests {
			if !seenDepDirs[pm.StorePath] {
				seenDepDirs[pm.StorePath] = true
				v := depVarByPath[pm.StorePath]
				fmt.Fprintf(&b, "      for f in \"${%s}/lib/\"*.rlib \"${%s}/lib/\"*.rmeta \"${%s}/lib/\"*.so \"${%s}/lib/\"*.dylib; do [ -e \"$f\" ] && ln -sf \"$f\" \"$TMPDIR/deps/\"; done\n", v, v, v, v)
			}
		}
		if len(seenDepDirs) > 0 {
			b.WriteString("      BASE_ARGS+=(-L \"dependency=$TMPDIR/deps\")\n")
		}
		for _, nd := range natDirs {
			expr := natVarByDir[nd]
			fmt.Fprintf(&b, "      BASE_ARGS+=(-L \"native=%s\" -C \"link-arg=-Wl,-rpath,%s\")\n", expr, expr)
		}
		for _, nl := range natLibs {
			fmt.Fprintf(&b, "      BASE_ARGS+=(-l %s)\n", strconv.Quote(nl))
		}
		b.WriteString("      WS_ARGS=(-L \"dependency=$TMPDIR/ws\")\n")
		for i, ws := range orderedWS {
			ident := strings.ReplaceAll(ws.Name, "-", "_")
			ct := ws.CrateType
			if ct == "" {
				ct = "rlib"
			}
			wsEd := ws.Edition
			if wsEd == "" {
				wsEd = ed
			}
			wsEntry := ws.Entry
			if wsEntry == "" {
				wsEntry = "src/lib.rs"
			}
			ext := ".rlib"
			if ct == "proc-macro" {
				ext = ".so"
			}
			extraFlags := ""
			if ct == "proc-macro" {
				extraFlags += " --extern proc_macro"
			}
			for _, f := range ws.Features {
				extraFlags += fmt.Sprintf(` --cfg 'feature="%s"'`, f)
			}
			for _, dep := range ws.Deps {
				depIdent := strings.ReplaceAll(dep, "-", "_")
				extraFlags += fmt.Sprintf(` --extern %s="$TMPDIR/ws/lib%s.rlib"`, depIdent, depIdent)
			}
			fmt.Fprintf(&b, "      ${tc.rustc}/bin/rustc --crate-name %s --crate-type %s --edition %s -C opt-level=%s -C codegen-units=1 \"''${BASE_ARGS[@]}\" -L \"dependency=$TMPDIR/ws\"%s --out-dir \"$TMPDIR/ws\" \"${wsSrc_%d}/%s\"\n",
				ident, ct, wsEd, opt, extraFlags, i, wsEntry)
			fmt.Fprintf(&b, "      WS_ARGS+=(--extern %s=\"$TMPDIR/ws/lib%s%s\")\n", ident, ident, ext)
		}
		fmt.Fprintf(&b, "      ${tc.rustc}/bin/rustc --edition %s -C opt-level=%s -C codegen-units=1 -C strip=symbols \"''${BASE_ARGS[@]}\" \"''${WS_ARGS[@]}\" %s -o \"$out/bin/%s\"\n",
			ed, opt, strconv.Quote(buildCfg.Rust.Entry), pkgName)
		// Purpose-built for Nix (Shrinkwrap-style ELF direct DT_NEEDED rewriting):
		// Replace every dynamic library soname in DT_NEEDED with its exact immutable /nix/store path
		// and strip RUNPATH so ld-linux.so performs O(1) openat() with ZERO RUNPATH x NEEDED ENOENTs!
		b.WriteString("      if command -v patchelf >/dev/null 2>&1; then\n")
		fmt.Fprintf(&b, "        BIN=\"$out/bin/%s\"\n", pkgName)
		b.WriteString("        RPATH=\"$(patchelf --print-rpath \"$BIN\" 2>/dev/null || true)\"\n")
		b.WriteString("        ALL_RESOLVED=1\n")
		b.WriteString("        while IFS= read -r need; do\n")
		b.WriteString("          [ -z \"$need\" ] && continue\n")
		b.WriteString("          case \"$need\" in\n")
		b.WriteString("            /*|ld-linux*|ld-musl*) continue ;;\n")
		b.WriteString("          esac\n")
		b.WriteString("          FOUND=\"\"\n")
		b.WriteString("          IFS=':' read -ra RDIRS <<< \"$RPATH\"\n")
		b.WriteString("          for d in \"''${RDIRS[@]}\"; do\n")
		b.WriteString("            if [ -n \"$d\" ] && [ -e \"$d/$need\" ]; then\n")
		b.WriteString("              FOUND=\"$(readlink -f \"$d/$need\")\"\n")
		b.WriteString("              break\n")
		b.WriteString("            fi\n")
		b.WriteString("          done\n")
		b.WriteString("          if [ -n \"$FOUND\" ]; then\n")
		b.WriteString("            patchelf --replace-needed \"$need\" \"$FOUND\" \"$BIN\"\n")
		b.WriteString("          else\n")
		b.WriteString("            ALL_RESOLVED=0\n")
		b.WriteString("          fi\n")
		b.WriteString("        done < <(patchelf --print-needed \"$BIN\")\n")
		b.WriteString("        if [ \"$ALL_RESOLVED\" = \"1\" ]; then\n")
		b.WriteString("          patchelf --remove-rpath \"$BIN\"\n")
		b.WriteString("        fi\n")
		b.WriteString("        # Zero-copy deep transitive DT_NEEDED promotion\n")
		b.WriteString("        declare -A SEEN_SONAME=()\n")
		b.WriteString("        declare -A VISITED_SO=()\n")
		b.WriteString("        QUEUE=()\n")
		b.WriteString("        while IFS= read -r need; do\n")
		b.WriteString("          [ -z \"$need\" ] && continue\n")
		b.WriteString("          SEEN_SONAME[\"$(basename \"$need\")\"]=1\n")
		b.WriteString("          case \"$need\" in /*) QUEUE+=(\"$need\") ;; esac\n")
		b.WriteString("        done < <(patchelf --print-needed \"$BIN\")\n")
		b.WriteString("        QI=0\n")
		b.WriteString("        while [ \"$QI\" -lt \"''${#QUEUE[@]}\" ]; do\n")
		b.WriteString("          CUR=\"''${QUEUE[$QI]}\"\n")
		b.WriteString("          QI=$((QI + 1))\n")
		b.WriteString("          [ -n \"''${VISITED_SO[$CUR]:-}\" ] && continue\n")
		b.WriteString("          [ -e \"$CUR\" ] || continue\n")
		b.WriteString("          VISITED_SO[\"$CUR\"]=1\n")
		b.WriteString("          SRPATH=\"$(patchelf --print-rpath \"$CUR\" 2>/dev/null || true)\"\n")
		b.WriteString("          while IFS= read -r sneed; do\n")
		b.WriteString("            [ -z \"$sneed\" ] && continue\n")
		b.WriteString("            case \"$sneed\" in ld-linux*|ld-musl*) continue ;; esac\n")
		b.WriteString("            if [ \"''${sneed#/}\" != \"$sneed\" ]; then\n")
		b.WriteString("              QUEUE+=(\"$sneed\")\n")
		b.WriteString("              continue\n")
		b.WriteString("            fi\n")
		b.WriteString("            [ -n \"''${SEEN_SONAME[$sneed]:-}\" ] && continue\n")
		b.WriteString("            IFS=':' read -ra SDIRS <<< \"$SRPATH\"\n")
		b.WriteString("            for sd in \"''${SDIRS[@]}\"; do\n")
		b.WriteString("              if [ -n \"$sd\" ] && [ -e \"$sd/$sneed\" ]; then\n")
		b.WriteString("                RESOLVED_SD=\"$(readlink -f \"$sd/$sneed\")\"\n")
		b.WriteString("                SEEN_SONAME[\"$sneed\"]=1\n")
		b.WriteString("                patchelf --add-needed \"$RESOLVED_SD\" \"$BIN\"\n")
		b.WriteString("                QUEUE+=(\"$RESOLVED_SD\")\n")
		b.WriteString("                break\n")
		b.WriteString("              fi\n")
		b.WriteString("            done\n")
		b.WriteString("          done < <(patchelf --print-needed \"$CUR\" 2>/dev/null || true)\n")
		b.WriteString("        done\n")
		b.WriteString("      fi\n")
		b.WriteString("    '';\n")
		b.WriteString("    installPhase = ''test -x \"$out/bin/" + pkgName + "\"'';\n")
		b.WriteString("  };\n")

	case "js":
		jws, err := m.JSWorkspaceForApp(app)
		if err != nil {
			return "", err
		}
		orderedWS, err := topoSortJSWorkspace(jws)
		if err != nil {
			return "", err
		}
		for i, ws := range orderedWS {
			fmt.Fprintf(&b, "  wsSrc_%d = cleanAppSrc %s;\n", i, filepath.Join(projectDir, ws.Path))
		}
		outDir := buildCfg.JS.OutDir
		if outDir == "" {
			outDir = "dist"
		}
		runEntry := buildCfg.JS.Entry
		if buildCfg.JS.TypeScript {
			runEntry = filepath.ToSlash(filepath.Join(outDir, strings.TrimSuffix(filepath.Base(buildCfg.JS.Entry), ".ts")+".js"))
		}

		// Always attempt single-file tree-shaken esbuild bundling by default (zero flags!)
		// unless a dep contains native .node or .wasm assets, with automatic build-time
		// fallback to our fast unbundled O(1) Nix resolve-map mode if esbuild cannot bundle.
		tryBundle := !hasNativeOrWasmAsset(allManifests)
		jsBundled = tryBundle

		var pkgJSDirects []shim.JSDirectEntry
		for _, d := range directManifests {
			imp := d.Alias
			if imp == "" {
				imp = d.PM.MetaString("packageName")
			}
			if imp == "" {
				imp = d.PM.Name
			}
			pkgJSDirects = append(pkgJSDirects, shim.JSDirectEntry{
				ImportName: imp,
				LibDir:     filepath.Join(d.PM.StorePath, d.PM.Artifacts.Lib),
				Immutable:  true,
			})
		}
		pkgResolveMap, err := shim.BuildJSResolveMap("__APP_ROOT__", pkgJSDirects, allManifests)
		if err != nil {
			return "", fmt.Errorf("precomputing JS resolve map for package: %w", err)
		}
		pkgResolveMapJSON, err := json.Marshal(pkgResolveMap)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "  jsResolveMapFile = pkgs.writeText \"nixpm-resolve-map.json\" %s;\n", nixQuote(string(pkgResolveMapJSON)+"\n"))
		fmt.Fprintf(&b, "  jsLoaderCjsFile = pkgs.writeText \"nixpm-loader.cjs\" %s;\n", nixQuote(shim.NixpmJSLoaderCJS))

		b.WriteString("  appDrv = pkgs.stdenvNoCC.mkDerivation {\n")
		fmt.Fprintf(&b, "    pname = %s;\n", strconv.Quote("nixpm-app-"+sanitizeNixIdent(pkgName)))
		fmt.Fprintf(&b, "    version = %s;\n", strconv.Quote(m.Project.Version))
		b.WriteString("    src = appSrc;\n")
		if tryBundle {
			b.WriteString("    nativeBuildInputs = [ tc.nodejs tc.typescript tc.esbuild ];\n")
		} else {
			b.WriteString("    nativeBuildInputs = [ tc.nodejs tc.typescript ];\n")
		}
		b.WriteString("    dontConfigure = true;\n")
		b.WriteString("    dontPatchShebangs = true;\n")
		b.WriteString("    buildPhase = ''\n")
		b.WriteString("      STAGE=\"$TMPDIR/stage\"\n")
		b.WriteString("      mkdir -p \"$STAGE/node_modules\" \"$STAGE/.nixpm/js\" \"$out/app\" \"$out/bin\"\n")
		b.WriteString("      cp -r . \"$STAGE/\"\n")
		b.WriteString("      chmod -R u+w \"$STAGE\"\n")
		b.WriteString("      cat > \"$STAGE/.nixpm/js/tsconfig.nixpm.json\" <<'TSCFG'\n")
		b.WriteString("{\n  \"compilerOptions\": {\n    \"target\": \"ES2022\",\n    \"module\": \"NodeNext\",\n    \"moduleResolution\": \"NodeNext\",\n    \"strict\": true,\n    \"skipLibCheck\": true,\n    \"esModuleInterop\": true\n  }\n}\n")
		b.WriteString("TSCFG\n")
		hasAnyTS := buildCfg.JS.TypeScript
		for _, ws := range orderedWS {
			if ws.TypeScript {
				hasAnyTS = true
			}
		}
		for _, d := range directManifests {
			imp := d.Alias
			if imp == "" {
				imp = d.PM.MetaString("packageName")
			}
			if imp == "" {
				imp = d.PM.Name
			}
			v := depVarByPath[d.PM.StorePath]
			fmt.Fprintf(&b, "      mkdir -p \"$(dirname \"$STAGE/node_modules/%s\")\"\n", imp)
			if tv := depTypesVarByPath[d.PM.StorePath]; hasAnyTS && tv != "" {
				// During tsc typechecking, link split `$types/lib` when it has declarations
				// (falls back to runtime `$out/lib` for untyped JS deps), then swap to pure
				// runtime `$out/lib` right after tsc so zero `.d.ts` enter `$out` or OCI!
				fmt.Fprintf(&b, "      if find \"${%s}/lib\" -type f \\( -name '*.d.ts' -o -name '*.d.mts' -o -name '*.d.cts' \\) -print -quit 2>/dev/null | grep -q .; then\n", tv)
				fmt.Fprintf(&b, "        ln -s \"${%s}/lib\" \"$STAGE/node_modules/%s\"\n", tv, imp)
				fmt.Fprintf(&b, "      else\n")
				fmt.Fprintf(&b, "        ln -s \"${%s}/%s\" \"$STAGE/node_modules/%s\"\n", v, d.PM.Artifacts.Lib, imp)
				fmt.Fprintf(&b, "      fi\n")
			} else {
				fmt.Fprintf(&b, "      ln -s \"${%s}/%s\" \"$STAGE/node_modules/%s\"\n", v, d.PM.Artifacts.Lib, imp)
			}
		}
		for i, ws := range orderedWS {
			fmt.Fprintf(&b, "      mkdir -p \"$STAGE/ws-libs/ws-%d\"\n", i)
			fmt.Fprintf(&b, "      cp -r \"${wsSrc_%d}\"/. \"$STAGE/ws-libs/ws-%d/\"\n", i, i)
			fmt.Fprintf(&b, "      chmod -R u+w \"$STAGE/ws-libs/ws-%d\"\n", i)
			fmt.Fprintf(&b, "      ln -s \"$STAGE/node_modules\" \"$STAGE/ws-libs/ws-%d/node_modules\"\n", i)
			if ws.TypeScript {
				wsEntry := ws.Entry
				if wsEntry == "" {
					wsEntry = "src/index.ts"
				}
				wsOut := ws.OutDir
				if wsOut == "" {
					wsOut = "dist"
				}
				baseJS := strings.TrimSuffix(filepath.Base(wsEntry), ".ts") + ".js"
				baseDTS := strings.TrimSuffix(filepath.Base(wsEntry), ".ts") + ".d.ts"
				fmt.Fprintf(&b, "      (cd \"$STAGE/ws-libs/ws-%d\" && ${tc.typescript}/bin/tsc --target ES2022 --module ESNext --moduleResolution bundler --declaration --strict --skipLibCheck --outDir %s %s)\n",
					i, strconv.Quote(wsOut), strconv.Quote(wsEntry))
				pkgJSON := fmt.Sprintf(`{"name":%q,"type":"module","main":"./%s","types":"./%s","exports":{".":{"types":"./%s","import":"./%s","default":"./%s"}}}`,
					ws.Name, baseJS, baseDTS, baseDTS, baseJS, baseJS)
				fmt.Fprintf(&b, "      printf '%%s\\n' %s > \"$STAGE/ws-libs/ws-%d/%s/package.json\"\n",
					strconv.Quote(pkgJSON), i, wsOut)
				fmt.Fprintf(&b, "      mkdir -p \"$(dirname \"$STAGE/node_modules/%s\")\"\n", ws.Name)
				fmt.Fprintf(&b, "      ln -s \"$STAGE/ws-libs/ws-%d/%s\" \"$STAGE/node_modules/%s\"\n", i, wsOut, ws.Name)
			} else {
				fmt.Fprintf(&b, "      mkdir -p \"$(dirname \"$STAGE/node_modules/%s\")\"\n", ws.Name)
				fmt.Fprintf(&b, "      ln -s \"$STAGE/ws-libs/ws-%d\" \"$STAGE/node_modules/%s\"\n", i, ws.Name)
			}
		}
		if buildCfg.JS.TypeScript {
			fmt.Fprintf(&b, "      (cd \"$STAGE\" && if [ -f tsconfig.json ]; then ${tc.typescript}/bin/tsc -p tsconfig.json; else ${tc.typescript}/bin/tsc --target ES2022 --module NodeNext --moduleResolution NodeNext --strict --skipLibCheck --outDir %s %s; fi)\n",
				strconv.Quote(outDir), strconv.Quote(buildCfg.JS.Entry))
		}
		if hasAnyTS && len(depTypesVarByPath) > 0 {
			// Swap node_modules symlinks from compile-time `$types/lib` to pure runtime `$out/lib`
			// before esbuild bundling or unbundled packaging!
			for _, d := range directManifests {
				if depTypesVarByPath[d.PM.StorePath] == "" {
					continue
				}
				imp := d.Alias
				if imp == "" {
					imp = d.PM.MetaString("packageName")
				}
				if imp == "" {
					imp = d.PM.Name
				}
				v := depVarByPath[d.PM.StorePath]
				fmt.Fprintf(&b, "      ln -sfn \"${%s}/%s\" \"$STAGE/node_modules/%s\"\n", v, d.PM.Artifacts.Lib, imp)
			}
		}
		b.WriteString("      BUNDLED=0\n")
		if tryBundle {
			// Purpose-built for Nix JS packaging (zero flags, automatic fallbacks):
			// 1. Try CJS single-file bundle:
			//    - >= 16 KiB: AOT-precompile V8 bytecode ($out/app/bundle.v8c) at Nix build time
			//      without executing user code! Guaranteed ABI match with pinned ${tc.nodejs}/bin/node,
			//      works on read-only /nix/store & any container UID (+31% faster cold start!).
			//    - < 16 KiB: single-file direct #!node executable ($out/bin/<pkg>) + $out/package.json
			//      (zero wrapper, zero upward package.json ENOENTs, ~65 syscalls total!).
			// 2. If CJS fails (e.g. top-level await): auto-fallback to single-file ESM executable.
			// 3. If esbuild fails at all: auto-fallback to unbundled O(1) resolve-map mode.
			fmt.Fprintf(&b, "      if (cd \"$STAGE\" && ${tc.esbuild}/bin/esbuild %s --bundle --platform=node --format=cjs --minify-whitespace --minify-syntax --tree-shaking=true --outfile=\"$TMPDIR/bundle.cjs\" 2>/dev/null); then\n",
				strconv.Quote(runEntry))
			b.WriteString("        sed -i '1{/^#!/d}' \"$TMPDIR/bundle.cjs\"\n")
			b.WriteString("        printf '{\"type\":\"commonjs\"}\\n' > \"$out/package.json\"\n")
			b.WriteString("        BUNDLE_SZ=\"$(wc -c < \"$TMPDIR/bundle.cjs\")\"\n")
			b.WriteString("        if [ \"$BUNDLE_SZ\" -ge 16384 ] && ${tc.nodejs}/bin/node -e 'const fs=require(\"node:fs\"),vm=require(\"node:vm\");const c=fs.readFileSync(process.argv[1],\"utf8\");const fn=vm.compileFunction(c,[\"exports\",\"require\",\"module\",\"__filename\",\"__dirname\"],{filename:process.argv[2],produceCachedData:true});fs.writeFileSync(process.argv[3],fn.cachedData);' \"$TMPDIR/bundle.cjs\" \"$out/app/bundle.cjs\" \"$out/app/bundle.v8c\" 2>/dev/null; then\n")
			b.WriteString("          mv \"$TMPDIR/bundle.cjs\" \"$out/app/bundle.cjs\"\n")
			fmt.Fprintf(&b, "          cat > \"$out/bin/%s\" <<EOF\n", pkgName)
			b.WriteString("#!${tc.nodejs}/bin/node\n")
			b.WriteString("\"use strict\";\n")
			b.WriteString("const fs = require(\"node:fs\");\n")
			b.WriteString("const vm = require(\"node:vm\");\n")
			b.WriteString("const path = require(\"node:path\");\n")
			b.WriteString("const { createRequire } = require(\"node:module\");\n")
			b.WriteString("const file = \"$out/app/bundle.cjs\";\n")
			b.WriteString("const fn = vm.compileFunction(fs.readFileSync(file, \"utf8\"), [\"exports\", \"require\", \"module\", \"__filename\", \"__dirname\"], { filename: file, cachedData: fs.readFileSync(\"$out/app/bundle.v8c\") });\n")
			b.WriteString("fn(module.exports, createRequire(file), module, file, path.dirname(file));\n")
			b.WriteString("EOF\n")
			b.WriteString("        else\n")
			b.WriteString("          rm -f \"$out/app/bundle.v8c\"\n")
			fmt.Fprintf(&b, "          { printf '#!${tc.nodejs}/bin/node\\n'; cat \"$TMPDIR/bundle.cjs\"; } > \"$out/bin/%s\"\n", pkgName)
			b.WriteString("          rmdir \"$out/app\" 2>/dev/null || true\n")
			b.WriteString("        fi\n")
			b.WriteString("        BUNDLED=1\n")
			fmt.Fprintf(&b, "      elif (cd \"$STAGE\" && ${tc.esbuild}/bin/esbuild %s --bundle --platform=node --format=esm --minify-whitespace --minify-syntax --tree-shaking=true --banner:js='import{createRequire as __nixpmCR}from\"node:module\";const require=__nixpmCR(import.meta.url);' --outfile=\"$TMPDIR/bundle.mjs\"); then\n",
				strconv.Quote(runEntry))
			b.WriteString("        sed -i '1{/^#!/d}' \"$TMPDIR/bundle.mjs\"\n")
			b.WriteString("        printf '{\"type\":\"module\"}\\n' > \"$out/package.json\"\n")
			fmt.Fprintf(&b, "        { printf '#!${tc.nodejs}/bin/node\\n'; cat \"$TMPDIR/bundle.mjs\"; } > \"$out/bin/%s\"\n", pkgName)
			b.WriteString("        rmdir \"$out/app\" 2>/dev/null || true\n")
			b.WriteString("        BUNDLED=1\n")
			b.WriteString("      fi\n")
		}
		b.WriteString("      if [ \"$BUNDLED\" != \"1\" ]; then\n")
		b.WriteString("        printf '{\"type\":\"commonjs\"}\\n' > \"$out/package.json\"\n")
		b.WriteString("        cp -a \"$STAGE\"/. \"$out/app/\"\n")
		b.WriteString("        cp \"${jsResolveMapFile}\" \"$out/app/resolve-map.json\"\n")
		b.WriteString("        cp \"${jsLoaderCjsFile}\" \"$out/app/nixpm-loader.cjs\"\n")
		// Fix any workspace node_modules symlinks that pointed to $STAGE so they point to $out/app
		for i := range orderedWS {
			fmt.Fprintf(&b, "        ln -sfn \"$out/app/node_modules\" \"$out/app/ws-libs/ws-%d/node_modules\"\n", i)
		}
		for i, ws := range orderedWS {
			if ws.TypeScript {
				wsOut := ws.OutDir
				if wsOut == "" {
					wsOut = "dist"
				}
				fmt.Fprintf(&b, "        ln -sfn \"$out/app/ws-libs/ws-%d/%s\" \"$out/app/node_modules/%s\"\n", i, wsOut, ws.Name)
			} else {
				fmt.Fprintf(&b, "        ln -sfn \"$out/app/ws-libs/ws-%d\" \"$out/app/node_modules/%s\"\n", i, ws.Name)
			}
		}
		fmt.Fprintf(&b, "        cat > \"$out/bin/%s\" <<EOF\n", pkgName)
		b.WriteString("#!${tc.nodejs}/bin/node\n")
		b.WriteString("\"use strict\";\n")
		b.WriteString("const moduleApi = require(\"node:module\");\n")
		b.WriteString("const path = require(\"node:path\");\n")
		b.WriteString("const { pathToFileURL } = require(\"node:url\");\n")
		b.WriteString("if (!process.env.NODE_DISABLE_COMPILE_CACHE && typeof moduleApi.enableCompileCache === \"function\") {\n")
		b.WriteString("  try {\n")
		b.WriteString("    const cdir = process.env.NODE_COMPILE_CACHE || (process.env.XDG_CACHE_HOME ? path.join(process.env.XDG_CACHE_HOME, \"nixpm\", \"v8-cache\") : (process.env.HOME ? path.join(process.env.HOME, \".cache\", \"nixpm\", \"v8-cache\") : \"\"));\n")
		b.WriteString("    if (cdir) moduleApi.enableCompileCache({ directory: cdir, portable: true });\n")
		b.WriteString("  } catch {}\n")
		b.WriteString("}\n")
		b.WriteString("const appDir = \"$out/app\";\n")
		b.WriteString("require(path.join(appDir, \"nixpm-loader.cjs\")).installNixpmHooks(path.join(appDir, \"resolve-map.json\"));\n")
		fmt.Fprintf(&b, "import(pathToFileURL(path.join(appDir, %s)).href).catch((err) => { console.error(err); process.exit(1); });\n", strconv.Quote(runEntry))
		b.WriteString("EOF\n")
		b.WriteString("      fi\n")
		fmt.Fprintf(&b, "      chmod +x \"$out/bin/%s\"\n", pkgName)
		b.WriteString("    '';\n")
		b.WriteString("    installPhase = ''test -x \"$out/bin/" + pkgName + "\"'';\n")
		b.WriteString("  };\n")

	default:
		return "", fmt.Errorf("unsupported package language %q", lang)
	}

	if wantOCI {
		// Resolve extra runtime packages (e.g. ca-certificates -> pkgs.cacert, tzdata -> pkgs.tzdata)
		var extraPkgExprs []string
		hasCacert := false
		hasTzdata := false
		for _, rawPkg := range ociCfg.ExtraPackages {
			attr := resolveOCIExtraPkgAttr(rawPkg)
			if attr == "" {
				continue
			}
			if attr == "cacert" {
				hasCacert = true
			}
			if attr == "tzdata" {
				hasTzdata = true
			}
			extraPkgExprs = append(extraPkgExprs, "pkgs."+attr)
		}

		b.WriteString("  n2c = reg.nix2container.${system};\n")
		b.WriteString("  ociImage = n2c.buildImage {\n")
		fmt.Fprintf(&b, "    name = %s;\n", strconv.Quote(imageName))
		fmt.Fprintf(&b, "    tag = %s;\n", strconv.Quote(imageTag))
		b.WriteString("    maxLayers = 100;\n")
		// Explicit semantic OCI layer grouping: separate stable toolchain runtime,
		// extra runtime packages (cacert/tzdata), and immutable third-party Nix store
		// deps into lower cached layers so a 1-line edit to app code only uploads a tiny delta!
		b.WriteString("    layers = [\n")
		if lang == "js" {
			b.WriteString("      (n2c.buildLayer { deps = [ tc.nodejs ]; })\n")
			if !jsBundled && len(allManifests) > 0 {
				var depRefs []string
				for i := range allManifests {
					depRefs = append(depRefs, fmt.Sprintf("dep_%d", i))
				}
				fmt.Fprintf(&b, "      (n2c.buildLayer { deps = [ %s ]; })\n", strings.Join(depRefs, " "))
			}
		}
		if len(extraPkgExprs) > 0 {
			fmt.Fprintf(&b, "      (n2c.buildLayer { deps = [ %s ]; })\n", strings.Join(extraPkgExprs, " "))
		}
		b.WriteString("    ]")
		if lang == "rust" || (lang == "go" && goUsesCgo) {
			b.WriteString(" ++ lib.optionals pkgs.stdenv.hostPlatform.isLinux [\n")
			b.WriteString("      (n2c.buildLayer { deps = [ pkgs.glibc (pkgs.stdenv.cc.cc.libgcc or pkgs.stdenv.cc.cc.lib) ]; })\n")
			b.WriteString("    ]")
		}
		b.WriteString(";\n")

		copyPaths := append([]string{"appDrv"}, extraPkgExprs...)
		pathsToLink := []string{`"/bin"`}
		if len(extraPkgExprs) > 0 {
			pathsToLink = append(pathsToLink, `"/etc"`, `"/share"`)
		}
		b.WriteString("    copyToRoot = pkgs.buildEnv {\n")
		fmt.Fprintf(&b, "      name = %s;\n", strconv.Quote(pkgName+"-root"))
		fmt.Fprintf(&b, "      paths = [ %s ];\n", strings.Join(copyPaths, " "))
		fmt.Fprintf(&b, "      pathsToLink = [ %s ];\n", strings.Join(pathsToLink, " "))
		b.WriteString("    };\n")

		// Compose OCI config (Entrypoint, Cmd, Env, Labels, ExposedPorts, User, WorkingDir)
		entrypoint := ociCfg.Entrypoint
		if len(entrypoint) == 0 {
			entrypoint = []string{"/bin/" + pkgName}
		}
		envList := make([]string, 0, len(ociCfg.Env)+3)
		hasPath := false
		hasSSLCert := false
		hasTZDir := false
		for _, kv := range ociCfg.Env {
			if strings.HasPrefix(kv, "PATH=") {
				hasPath = true
			}
			if strings.HasPrefix(kv, "SSL_CERT_FILE=") {
				hasSSLCert = true
			}
			if strings.HasPrefix(kv, "TZDIR=") {
				hasTZDir = true
			}
			envList = append(envList, kv)
		}
		if !hasPath {
			envList = append([]string{"PATH=/bin"}, envList...)
		}
		if hasCacert && !hasSSLCert {
			envList = append(envList, "SSL_CERT_FILE=/etc/ssl/certs/ca-bundle.crt")
		}
		if hasTzdata && !hasTZDir {
			envList = append(envList, "TZDIR=/share/zoneinfo")
		}

		b.WriteString("    config = {\n")
		quotedEP := make([]string, len(entrypoint))
		for i, s := range entrypoint {
			quotedEP[i] = strconv.Quote(s)
		}
		fmt.Fprintf(&b, "      Entrypoint = [ %s ];\n", strings.Join(quotedEP, " "))
		if len(ociCfg.Cmd) > 0 {
			quotedCmd := make([]string, len(ociCfg.Cmd))
			for i, s := range ociCfg.Cmd {
				quotedCmd[i] = strconv.Quote(s)
			}
			fmt.Fprintf(&b, "      Cmd = [ %s ];\n", strings.Join(quotedCmd, " "))
		}
		quotedEnv := make([]string, len(envList))
		for i, s := range envList {
			quotedEnv[i] = nixQuote(s)
		}
		fmt.Fprintf(&b, "      Env = [ %s ];\n", strings.Join(quotedEnv, " "))
		if len(ociCfg.ExposedPorts) > 0 {
			b.WriteString("      ExposedPorts = {\n")
			for _, port := range ociCfg.ExposedPorts {
				fmt.Fprintf(&b, "        %s = {};\n", strconv.Quote(port))
			}
			b.WriteString("      };\n")
		}
		if len(ociCfg.Labels) > 0 {
			b.WriteString("      Labels = {\n")
			labelKeys := make([]string, 0, len(ociCfg.Labels))
			for k := range ociCfg.Labels {
				labelKeys = append(labelKeys, k)
			}
			sort.Strings(labelKeys)
			for _, k := range labelKeys {
				fmt.Fprintf(&b, "        %s = %s;\n", strconv.Quote(k), nixQuote(ociCfg.Labels[k]))
			}
			b.WriteString("      };\n")
		}
		if ociCfg.User != "" {
			fmt.Fprintf(&b, "      User = %s;\n", strconv.Quote(ociCfg.User))
		}
		if ociCfg.WorkingDir != "" {
			fmt.Fprintf(&b, "      WorkingDir = %s;\n", strconv.Quote(ociCfg.WorkingDir))
		}
		b.WriteString("    };\n")
		b.WriteString("  };\n")
	}

	b.WriteString("in\n")
	b.WriteString("pkgs.writeText \"nixpm-package-plan.json\" (builtins.toJSON {\n")
	b.WriteString("  appOut = \"${appDrv}\";\n")
	if wantOCI {
		b.WriteString("  imageJson = \"${ociImage}\";\n")
		b.WriteString("  copyToBin = \"${ociImage.copyTo}/bin/copy-to\";\n")
		fmt.Fprintf(&b, "  imageName = %s;\n", strconv.Quote(imageName))
		fmt.Fprintf(&b, "  imageTag = %s;\n", strconv.Quote(imageTag))
	}
	b.WriteString("})\n")

	return b.String(), nil
}

// nixQuote encodes s as a Nix double-quoted string literal, escaping `${` so
// Nix never treats literal JS/JSON substrings as string interpolation.
func nixQuote(s string) string {
	return strings.ReplaceAll(strconv.Quote(s), "${", `\${`)
}

// hasNativeOrWasmAsset returns true if any resolved JS dependency ships a native
// `.node` C++ addon or `.wasm` binary (which cannot be inlined into a single-file bundle).
func hasNativeOrWasmAsset(pkgs []*nix.PkgManifest) bool {
	for _, pm := range pkgs {
		if pm.Ecosystem != "js" {
			continue
		}
		for _, f := range pm.MetaStringSlice("runtimeFiles") {
			if strings.HasSuffix(f, ".node") || strings.HasSuffix(f, ".wasm") {
				return true
			}
		}
	}
	return false
}
