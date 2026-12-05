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
	imageName := fs.String("image-name", "", "OCI image repository name (defaults to <project>-<app> or <project>)")
	tag := fs.String("tag", "latest", "OCI image tag (default: latest)")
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

	pkgName := m.Project.Name
	if app != nil {
		pkgName = app.Name
	}
	imgName := *imageName
	if imgName == "" {
		if app != nil {
			imgName = strings.ToLower(m.Project.Name + "-" + app.Name)
		} else {
			imgName = strings.ToLower(m.Project.Name)
		}
	}

	regRef, err := m.ResolveNamedRegistryRef(dir, "default")
	if err != nil {
		return err
	}

	nixExpr, err := generatePackageNixExpr(dir, m, lf, app, regRef, pkgName, wantOCI, imgName, *tag)
	if err != nil {
		return err
	}
	if *emitNix != "" {
		if err := os.WriteFile(*emitNix, []byte(nixExpr), 0o644); err != nil {
			return fmt.Errorf("writing %s: %w", *emitNix, err)
		}
		fmt.Printf("Wrote generated Nix packaging expression to %s\n", *emitNix)
	}

	runner := nix.NewRunner(m.Cache.Substituters, m.Cache.TrustedPublicKeys)
	runner.UsePublicCache = m.Cache.UsePublicCacheEnabled()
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
					StorePath: lp.StorePath,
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
		sp := d.StorePath
		if sp == "" {
			sp = pkgByID[d.ID].StorePath
		}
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
		pm, err := nix.LoadPkgManifest(lp.StorePath)
		if err != nil {
			return "", fmt.Errorf("loading ABI manifest for %s: %w", lp.ID, err)
		}
		allManifests = append(allManifests, pm)
	}

	var b strings.Builder
	b.WriteString("let\n")
	fmt.Fprintf(&b, "  system = %s;\n", strconv.Quote(lf.System))
	fmt.Fprintf(&b, "  reg = builtins.getFlake %s;\n", strconv.Quote(regRef))
	b.WriteString("  pkgs = reg.pkgs.${system};\n")
	b.WriteString("  tc = reg.toolchainPackages.${system};\n")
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

		b.WriteString("  appDrv = pkgs.stdenvNoCC.mkDerivation {\n")
		fmt.Fprintf(&b, "    pname = %s;\n", strconv.Quote("nixpm-app-"+sanitizeNixIdent(pkgName)))
		fmt.Fprintf(&b, "    version = %s;\n", strconv.Quote(m.Project.Version))
		b.WriteString("    src = appSrc;\n")
		b.WriteString("    nativeBuildInputs = [ tc.go tc.go-compile pkgs.removeReferencesTo ];\n")
		b.WriteString("    dontConfigure = true;\n")
		b.WriteString("    buildPhase = ''\n")
		b.WriteString("      export HOME=\"$TMPDIR/home\" GOCACHE=\"$TMPDIR/gocache\" GOPATH=\"$TMPDIR/gopath\" GOPROXY=off CGO_ENABLED=0\n")
		b.WriteString("      mkdir -p \"$HOME\" \"$GOCACHE\" \"$GOPATH\" \"$TMPDIR/obj\" \"$out/bin\"\n")
		b.WriteString("      cp \"${tc.go-stdlib-cache}/stdlib.importcfg\" \"$TMPDIR/compile.importcfg\"\n")
		b.WriteString("      chmod u+w \"$TMPDIR/compile.importcfg\"\n")
		for _, pm := range allManifests {
			v := depVarByPath[pm.StorePath]
			fmt.Fprintf(&b, "      if [ -f \"${%s}/lib/importcfg\" ]; then cat \"${%s}/lib/importcfg\" >> \"$TMPDIR/compile.importcfg\"; fi\n", v, v)
		}
		for i, ws := range orderedWS {
			skipFlag := ""
			if len(ws.Skip) > 0 {
				skipFlag = fmt.Sprintf(" -skip %s", strconv.Quote(strings.Join(ws.Skip, ",")))
			}
			fmt.Fprintf(&b, "      mkdir -p \"$TMPDIR/ws-%d\"\n", i)
			fmt.Fprintf(&b, "      ${tc.go-compile}/bin/nixpm-go-compile -go \"${tc.go}/bin/go\" -module %s -src \"${wsSrc_%d}\" -out-lib \"$TMPDIR/ws-%d\" -importcfg \"$TMPDIR/compile.importcfg\"%s\n",
				strconv.Quote(ws.Module), i, i, skipFlag)
			fmt.Fprintf(&b, "      cat \"$TMPDIR/ws-%d/importcfg\" >> \"$TMPDIR/compile.importcfg\"\n", i)
		}
		fmt.Fprintf(&b, "      ${tc.go-compile}/bin/nixpm-go-compile -go \"${tc.go}/bin/go\" -module %s -src \"$PWD\" -out-lib \"$TMPDIR/obj\" -importcfg \"$TMPDIR/compile.importcfg\" -link-main %s -link-out \"$out/bin/%s\"\n",
			strconv.Quote(modPath), strconv.Quote(buildCfg.Go.Entry), pkgName)
		fmt.Fprintf(&b, "      remove-references-to -t \"${tc.go}\" \"$out/bin/%s\"\n", pkgName)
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
		b.WriteString("    nativeBuildInputs = [ tc.rustc tc.cc ] ++ lib.optionals pkgs.stdenv.isLinux [ pkgs.patchelf ];\n")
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
			fmt.Fprintf(&b, "      ${tc.rustc}/bin/rustc --crate-name %s --crate-type %s --edition %s -C opt-level=%s \"''${BASE_ARGS[@]}\" -L \"dependency=$TMPDIR/ws\"%s --out-dir \"$TMPDIR/ws\" \"${wsSrc_%d}/%s\"\n",
				ident, ct, wsEd, opt, extraFlags, i, wsEntry)
			fmt.Fprintf(&b, "      WS_ARGS+=(--extern %s=\"$TMPDIR/ws/lib%s%s\")\n", ident, ident, ext)
		}
		fmt.Fprintf(&b, "      ${tc.rustc}/bin/rustc --edition %s -C opt-level=%s \"''${BASE_ARGS[@]}\" \"''${WS_ARGS[@]}\" %s -o \"$out/bin/%s\"\n",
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
		b.WriteString("              FOUND=\"$d/$need\"\n")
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

		// Precompute the immutable /nix/store JS resolve map in Go so the packaged binary
		// resolves all package imports in O(1) memory lookups with ZERO node_modules walks!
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
		b.WriteString("    nativeBuildInputs = [ tc.nodejs tc.typescript ];\n")
		b.WriteString("    dontConfigure = true;\n")
		b.WriteString("    dontPatchShebangs = true;\n")
		b.WriteString("    buildPhase = ''\n")
		b.WriteString("      mkdir -p \"$out/app/node_modules\" \"$out/app/.nixpm/js\" \"$out/bin\"\n")
		b.WriteString("      cp -r . \"$out/app/\"\n")
		b.WriteString("      chmod -R u+w \"$out/app\"\n")
		b.WriteString("      cat > \"$out/app/.nixpm/js/tsconfig.nixpm.json\" <<'TSCFG'\n")
		b.WriteString("{\n  \"compilerOptions\": {\n    \"target\": \"ES2022\",\n    \"module\": \"NodeNext\",\n    \"moduleResolution\": \"NodeNext\",\n    \"strict\": true,\n    \"skipLibCheck\": true,\n    \"esModuleInterop\": true\n  }\n}\n")
		b.WriteString("TSCFG\n")
		b.WriteString("      cp \"${jsResolveMapFile}\" \"$out/app/resolve-map.json\"\n")
		b.WriteString("      cp \"${jsLoaderCjsFile}\" \"$out/app/nixpm-loader.cjs\"\n")
		for _, d := range directManifests {
			imp := d.Alias
			if imp == "" {
				imp = d.PM.MetaString("packageName")
			}
			if imp == "" {
				imp = d.PM.Name
			}
			v := depVarByPath[d.PM.StorePath]
			fmt.Fprintf(&b, "      mkdir -p \"$(dirname \"$out/app/node_modules/%s\")\"\n", imp)
			fmt.Fprintf(&b, "      ln -s \"${%s}/%s\" \"$out/app/node_modules/%s\"\n", v, d.PM.Artifacts.Lib, imp)
		}
		for i, ws := range orderedWS {
			fmt.Fprintf(&b, "      mkdir -p \"$out/app/ws-libs/ws-%d\"\n", i)
			fmt.Fprintf(&b, "      cp -r \"${wsSrc_%d}\"/. \"$out/app/ws-libs/ws-%d/\"\n", i, i)
			fmt.Fprintf(&b, "      chmod -R u+w \"$out/app/ws-libs/ws-%d\"\n", i)
			fmt.Fprintf(&b, "      ln -s \"$out/app/node_modules\" \"$out/app/ws-libs/ws-%d/node_modules\"\n", i)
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
				fmt.Fprintf(&b, "      (cd \"$out/app/ws-libs/ws-%d\" && ${tc.typescript}/bin/tsc --target ES2022 --module ESNext --moduleResolution bundler --declaration --strict --skipLibCheck --outDir %s %s)\n",
					i, strconv.Quote(wsOut), strconv.Quote(wsEntry))
				pkgJSON := fmt.Sprintf(`{"name":%q,"type":"module","main":"./%s","types":"./%s","exports":{".":{"types":"./%s","import":"./%s","default":"./%s"}}}`,
					ws.Name, baseJS, baseDTS, baseDTS, baseJS, baseJS)
				fmt.Fprintf(&b, "      printf '%%s\\n' %s > \"$out/app/ws-libs/ws-%d/%s/package.json\"\n",
					strconv.Quote(pkgJSON), i, wsOut)
				fmt.Fprintf(&b, "      mkdir -p \"$(dirname \"$out/app/node_modules/%s\")\"\n", ws.Name)
				fmt.Fprintf(&b, "      ln -s \"$out/app/ws-libs/ws-%d/%s\" \"$out/app/node_modules/%s\"\n", i, wsOut, ws.Name)
			} else {
				fmt.Fprintf(&b, "      mkdir -p \"$(dirname \"$out/app/node_modules/%s\")\"\n", ws.Name)
				fmt.Fprintf(&b, "      ln -s \"$out/app/ws-libs/ws-%d\" \"$out/app/node_modules/%s\"\n", i, ws.Name)
			}
		}
		if buildCfg.JS.TypeScript {
			fmt.Fprintf(&b, "      (cd \"$out/app\" && if [ -f tsconfig.json ]; then ${tc.typescript}/bin/tsc -p tsconfig.json; else ${tc.typescript}/bin/tsc --target ES2022 --module NodeNext --moduleResolution NodeNext --strict --skipLibCheck --outDir %s %s; fi)\n",
				strconv.Quote(outDir), strconv.Quote(buildCfg.JS.Entry))
		}
		// Direct #!node entrypoint: ZERO /bin/sh process spawn + synchronous O(1) Nix resolve hooks!
		fmt.Fprintf(&b, "      cat > \"$out/bin/%s\" <<EOF\n", pkgName)
		b.WriteString("#!${tc.nodejs}/bin/node\n")
		b.WriteString("\"use strict\";\n")
		b.WriteString("const path = require(\"node:path\");\n")
		b.WriteString("const { pathToFileURL } = require(\"node:url\");\n")
		b.WriteString("const appDir = \"$out/app\";\n")
		b.WriteString("require(path.join(appDir, \"nixpm-loader.cjs\")).installNixpmHooks(path.join(appDir, \"resolve-map.json\"));\n")
		fmt.Fprintf(&b, "import(pathToFileURL(path.join(appDir, %s)).href).catch((err) => { console.error(err); process.exit(1); });\n", strconv.Quote(runEntry))
		b.WriteString("EOF\n")
		fmt.Fprintf(&b, "      chmod +x \"$out/bin/%s\"\n", pkgName)
		b.WriteString("    '';\n")
		b.WriteString("    installPhase = ''test -x \"$out/bin/" + pkgName + "\"'';\n")
		b.WriteString("  };\n")

	default:
		return "", fmt.Errorf("unsupported package language %q", lang)
	}

	if wantOCI {
		b.WriteString("  n2c = reg.nix2container.${system};\n")
		b.WriteString("  ociImage = n2c.buildImage {\n")
		fmt.Fprintf(&b, "    name = %s;\n", strconv.Quote(imageName))
		fmt.Fprintf(&b, "    tag = %s;\n", strconv.Quote(imageTag))
		b.WriteString("    maxLayers = 100;\n")
		b.WriteString("    copyToRoot = pkgs.buildEnv {\n")
		fmt.Fprintf(&b, "      name = %s;\n", strconv.Quote(pkgName+"-root"))
		b.WriteString("      paths = [ appDrv ];\n")
		b.WriteString("      pathsToLink = [ \"/bin\" ];\n")
		b.WriteString("    };\n")
		b.WriteString("    config = {\n")
		fmt.Fprintf(&b, "      Entrypoint = [ \"/bin/%s\" ];\n", pkgName)
		b.WriteString("      Env = [ \"PATH=/bin\" ];\n")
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
