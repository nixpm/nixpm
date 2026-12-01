package cli

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/shim"
)

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	onlyJS := fs.Bool("js", false, "Build only the JS/TS target")
	onlyGo := fs.Bool("go", false, "Build only the Go target")
	onlyRust := fs.Bool("rust", false, "Build only the Rust target")
	appFlag := fs.String("app", "", "Build ONLY the specified monorepo app(s), comma-separated")
	allApps := fs.Bool("all", false, "Build all monorepo apps even when running inside an app subdirectory")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"js": true, "go": true, "rust": true, "all": true})); err != nil {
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

	// Multi-app monorepo mode ([apps.<name>])
	targetApps, _, err := resolveTargetApps(m, dir, *appFlag, *allApps)
	if err != nil {
		return err
	}
	if len(targetApps) > 0 {
		for _, app := range targetApps {
			if err := buildAppTarget(dir, m, app); err != nil {
				return err
			}
		}
		return nil
	}

	if _, err := os.Stat(filepath.Join(dir, shim.NixpmDir)); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	explicit := *onlyJS || *onlyGo || *onlyRust
	builtAny := false

	if (!explicit && m.Build.JS.Entry != "") || *onlyJS {
		if m.Build.JS.Entry == "" {
			return fmt.Errorf("[build.js].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildJSWith(dir, filepath.Join(dir, shim.NixpmDir), m.Build.JS, ""); err != nil {
			return err
		}
		builtAny = true
	}

	if (!explicit && m.Build.Go.Entry != "") || *onlyGo {
		if m.Build.Go.Entry == "" {
			return fmt.Errorf("[build.go].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildGoWith(dir, dir, filepath.Join(dir, shim.NixpmDir), m.Project.Name, m.Build.Go, m.Workspace.Go, ""); err != nil {
			return err
		}
		builtAny = true
	}

	if (!explicit && m.Build.Rust.Entry != "") || *onlyRust {
		if m.Build.Rust.Entry == "" {
			return fmt.Errorf("[build.rust].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildRustWith(dir, dir, filepath.Join(dir, shim.NixpmDir), m.Project.Name, m.Build.Rust, m.Workspace.Rust, ""); err != nil {
			return err
		}
		builtAny = true
	}

	if !builtAny {
		return fmt.Errorf("no [build.<js|go|rust>] targets configured in %s", manifest.ManifestFilename)
	}
	return nil
}

func buildAppTarget(projectDir string, m *manifest.Manifest, app *manifest.AppConfig) error {
	shimDir := shim.AppShimDir(projectDir, app.Name)
	if _, err := os.Stat(shimDir); err != nil {
		return fmt.Errorf("app %q shims not assembled yet — run 'nixpm install --app %s' first", app.Name, app.Name)
	}
	appDir := projectDir
	if app.Dir != "" && app.Dir != "." {
		appDir = filepath.Join(projectDir, app.Dir)
	}

	builtAny := false
	if app.Build.JS.Entry != "" {
		if err := buildJSWith(appDir, shimDir, app.Build.JS, app.Name); err != nil {
			return err
		}
		builtAny = true
	}
	if app.Build.Go.Entry != "" {
		gws, err := m.GoWorkspaceForApp(app)
		if err != nil {
			return err
		}
		if err := buildGoWith(projectDir, appDir, shimDir, app.Name, app.Build.Go, gws, app.Name); err != nil {
			return err
		}
		builtAny = true
	}
	if app.Build.Rust.Entry != "" {
		rws, err := m.RustWorkspaceForApp(app)
		if err != nil {
			return err
		}
		if err := buildRustWith(projectDir, appDir, shimDir, app.Name, app.Build.Rust, rws, app.Name); err != nil {
			return err
		}
		builtAny = true
	}
	if !builtAny {
		return fmt.Errorf("[apps.%s] has no entry configured in %s", app.Name, manifest.ManifestFilename)
	}
	return nil
}

func buildJSWith(workDir, nixpmDir string, cfg manifest.JSBuildConfig, appLabel string) error {
	start := time.Now()
	binDir := filepath.Join(nixpmDir, "bin")
	tag := "js"
	if cfg.TypeScript {
		tag = "js/ts"
	}
	if appLabel != "" {
		tag = appLabel + ":" + tag
	}

	if cfg.TypeScript {
		tscBin := filepath.Join(binDir, "tsc")
		tsconfig := filepath.Join(workDir, "tsconfig.json")
		var cmd *exec.Cmd
		if _, err := os.Stat(tsconfig); err == nil {
			cmd = exec.Command(tscBin, "-p", tsconfig)
		} else {
			outDir := cfg.OutDir
			if outDir == "" {
				outDir = "dist"
			}
			cmd = exec.Command(tscBin,
				"--target", "ES2022",
				"--module", "NodeNext",
				"--moduleResolution", "NodeNext",
				"--strict",
				"--skipLibCheck",
				"--outDir", filepath.Join(workDir, outDir),
				filepath.Join(workDir, cfg.Entry),
			)
		}
		cmd.Dir = workDir
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("tsc build failed: %w", err)
		}
		fmt.Printf("nixpm build [%s]: type-checked & compiled via pinned tsc in %s\n", tag, time.Since(start).Round(time.Millisecond))
		return nil
	}

	nodeBin := filepath.Join(binDir, "node")
	entryPath := filepath.Join(workDir, cfg.Entry)
	cmd := exec.Command(nodeBin, "--check", entryPath)
	cmd.Dir = workDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("node syntax check failed: %w", err)
	}
	fmt.Printf("nixpm build [%s]: verified %s via pinned node in %s\n", tag, cfg.Entry, time.Since(start).Round(time.Millisecond))
	return nil
}

func buildGoWith(projectDir, workDir, nixpmDir, defaultBinName string, cfg manifest.GoBuildConfig, wsMembers []manifest.GoWorkspaceMember, appLabel string) error {
	start := time.Now()
	goBin := filepath.Join(nixpmDir, "bin", "go")
	goCompileBin := filepath.Join(nixpmDir, "bin", "nixpm-go-compile")
	compileCfg := filepath.Join(nixpmDir, "go", "importcfg.compile")
	linkCfg := filepath.Join(nixpmDir, "go", "importcfg.link")

	tag := "go"
	if appLabel != "" {
		tag = appLabel + ":go"
	}

	outRel := cfg.Output
	if outRel == "" {
		outRel = filepath.Join("bin", defaultBinName)
	}
	outPath := outRel
	if !filepath.IsAbs(outPath) {
		outPath = filepath.Join(workDir, outRel)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	objDir := filepath.Join(nixpmDir, "go", "build")
	if err := os.MkdirAll(objDir, 0o755); err != nil {
		return err
	}

	env := append(os.Environ(), "GOPROXY=off", "CGO_ENABLED=0")

	// Compile ONLY the local [workspace.go] submodules needed by this target in topological order!
	activeCompileCfg := compileCfg
	activeLinkCfg := linkCfg
	var rootSkipDirs []string
	if len(wsMembers) > 0 {
		if _, err := os.Stat(goCompileBin); err != nil {
			return fmt.Errorf("[workspace.go] requires nixpm-go-compile helper in %s/bin (run 'nixpm install')", nixpmDir)
		}
		var err error
		activeCompileCfg, rootSkipDirs, err = buildGoWorkspace(projectDir, workDir, nixpmDir, goBin, goCompileBin, compileCfg, wsMembers, env)
		if err != nil {
			return err
		}
		activeLinkCfg = activeCompileCfg
	}

	// Multi-package Go build via pinned nixpm-go-compile (handles multi-pkg repos, .s asm, //go:embed!)
	if _, err := os.Stat(goCompileBin); err == nil && cfg.Module != "" {
		goCompileArgs := []string{
			"-go", goBin,
			"-module", cfg.Module,
			"-src", workDir,
			"-out-lib", objDir,
			"-importcfg", activeCompileCfg,
			"-link-main", cfg.Entry,
			"-link-out", outPath,
		}
		if len(rootSkipDirs) > 0 {
			goCompileArgs = append(goCompileArgs, "-skip", strings.Join(rootSkipDirs, ","))
		}
		cmd := exec.Command(goCompileBin, goCompileArgs...)
		cmd.Dir = workDir
		cmd.Env = env
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("nixpm-go-compile failed: %w", err)
		}
		wsNote := ""
		if len(wsMembers) > 0 {
			wsNote = fmt.Sprintf(", %d workspace modules", len(wsMembers))
		}
		fmt.Printf("nixpm build [%s]: compiled & linked -> %s in %s (0 external deps recompiled%s)\n",
			tag, outRel, time.Since(start).Round(time.Millisecond), wsNote)
		return nil
	}

	entryPath := filepath.Join(workDir, cfg.Entry)
	var goFiles []string
	fi, err := os.Stat(entryPath)
	if err != nil {
		return fmt.Errorf("go entry %q: %w", cfg.Entry, err)
	}
	if fi.IsDir() {
		entries, err := os.ReadDir(entryPath)
		if err != nil {
			return err
		}
		for _, e := range entries {
			name := e.Name()
			if !e.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
				goFiles = append(goFiles, filepath.Join(entryPath, name))
			}
		}
		sort.Strings(goFiles)
	} else {
		goFiles = []string{entryPath}
	}
	if len(goFiles) == 0 {
		return fmt.Errorf("no .go source files found in %s", entryPath)
	}

	mainObj := filepath.Join(objDir, "main.a")

	compileArgs := append([]string{
		"tool", "compile",
		"-p", "main",
		"-complete",
		"-pack",
		"-importcfg", activeCompileCfg,
		"-o", mainObj,
	}, goFiles...)
	c1 := exec.Command(goBin, compileArgs...)
	c1.Dir = workDir
	c1.Env = env
	c1.Stdout = os.Stdout
	c1.Stderr = os.Stderr
	if err := c1.Run(); err != nil {
		return fmt.Errorf("go tool compile failed: %w", err)
	}

	c2 := exec.Command(goBin, "tool", "link", "-importcfg", activeLinkCfg, "-o", outPath, mainObj)
	c2.Dir = workDir
	c2.Env = env
	c2.Stdout = os.Stdout
	c2.Stderr = os.Stderr
	if err := c2.Run(); err != nil {
		return fmt.Errorf("go tool link failed: %w", err)
	}

	fmt.Printf("nixpm build [%s]: compiled & linked -> %s in %s (0 dependencies recompiled!)\n",
		tag, outRel, time.Since(start).Round(time.Millisecond))
	return nil
}

// buildGoWorkspace compiles local Go monorepo submodules in topological dependency order,
// shadowing any older registry entries for those module paths.
func buildGoWorkspace(
	projectDir, workDir, nixpmDir, goBin, goCompileBin, baseImportCfg string,
	members []manifest.GoWorkspaceMember,
	env []string,
) (string, []string, error) {
	ordered, err := topoSortGoWorkspace(members)
	if err != nil {
		return "", nil, err
	}

	wsRoot := filepath.Join(nixpmDir, "go", "workspace")
	_ = os.RemoveAll(wsRoot)
	if err := os.MkdirAll(wsRoot, 0o755); err != nil {
		return "", nil, err
	}

	baseBytes, err := os.ReadFile(baseImportCfg)
	if err != nil {
		return "", nil, err
	}
	var filteredLines []string
	for _, line := range strings.Split(string(baseBytes), "\n") {
		trimmed := strings.TrimSpace(line)
		shadowed := false
		if strings.HasPrefix(trimmed, "packagefile ") {
			rest := strings.TrimPrefix(trimmed, "packagefile ")
			if eq := strings.IndexByte(rest, '='); eq > 0 {
				imp := rest[:eq]
				for _, mem := range ordered {
					if imp == mem.Module || strings.HasPrefix(imp, mem.Module+"/") {
						shadowed = true
						break
					}
				}
			}
		}
		if !shadowed {
			filteredLines = append(filteredLines, line)
		}
	}

	workCfgPath := filepath.Join(wsRoot, "workspace.importcfg")
	if err := os.WriteFile(workCfgPath, []byte(strings.Join(filteredLines, "\n")+"\n"), 0o644); err != nil {
		return "", nil, err
	}

	var rootSkipDirs []string
	for idx, mem := range ordered {
		modDir := mem.Path
		if !filepath.IsAbs(modDir) {
			modDir = filepath.Join(projectDir, modDir)
		}
		relFromWork, relErr := filepath.Rel(workDir, modDir)
		if relErr == nil && !strings.HasPrefix(relFromWork, "..") && relFromWork != "." {
			rootSkipDirs = append(rootSkipDirs, filepath.ToSlash(relFromWork))
		}

		outLib := filepath.Join(wsRoot, fmt.Sprintf("mod-%02d", idx))
		args := []string{
			"-go", goBin,
			"-module", mem.Module,
			"-src", modDir,
			"-out-lib", outLib,
			"-importcfg", workCfgPath,
		}
		if len(mem.Skip) > 0 {
			args = append(args, "-skip", strings.Join(mem.Skip, ","))
		}
		cmd := exec.Command(goCompileBin, args...)
		cmd.Dir = projectDir
		cmd.Env = env
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return "", nil, fmt.Errorf("[workspace.go] building %s (%s): %w", mem.Module, mem.Path, err)
		}

		modCfg, err := os.ReadFile(filepath.Join(outLib, "importcfg"))
		if err != nil {
			return "", nil, fmt.Errorf("[workspace.go] reading compiled importcfg for %s: %w", mem.Module, err)
		}
		f, err := os.OpenFile(workCfgPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return "", nil, err
		}
		_, wErr := f.Write(modCfg)
		_ = f.Close()
		if wErr != nil {
			return "", nil, wErr
		}
	}

	return workCfgPath, rootSkipDirs, nil
}

func topoSortGoWorkspace(members []manifest.GoWorkspaceMember) ([]manifest.GoWorkspaceMember, error) {
	byMod := make(map[string]manifest.GoWorkspaceMember, len(members))
	for _, m := range members {
		byMod[m.Module] = m
	}
	state := make(map[string]int, len(members)) // 0=unvisited, 1=visiting, 2=done
	var out []manifest.GoWorkspaceMember
	var visit func(mod string) error
	visit = func(mod string) error {
		switch state[mod] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("[workspace.go]: cyclic dependency involving %q", mod)
		}
		state[mod] = 1
		mem := byMod[mod]
		for _, dep := range mem.Deps {
			if _, ok := byMod[dep]; !ok {
				return fmt.Errorf("[workspace.go].%s depends on unknown workspace module %q", mod, dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[mod] = 2
		out = append(out, mem)
		return nil
	}
	for _, m := range members {
		if err := visit(m.Module); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func buildRustWith(projectDir, workDir, nixpmDir, defaultBinName string, cfg manifest.RustBuildConfig, wsMembers []manifest.RustWorkspaceMember, appLabel string) error {
	start := time.Now()
	rustcBin := filepath.Join(nixpmDir, "bin", "rustc")
	argsFile := filepath.Join(nixpmDir, "rust", "rustc.args")

	tag := "rust"
	if appLabel != "" {
		tag = appLabel + ":rust"
	}

	edition := cfg.Edition
	if edition == "" {
		edition = "2021"
	}
	outRel := cfg.Output
	if outRel == "" {
		outRel = filepath.Join("bin", defaultBinName)
	}
	outPath := outRel
	if !filepath.IsAbs(outPath) {
		outPath = filepath.Join(workDir, outRel)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	rustcArgs := []string{
		"@" + argsFile,
		"--edition", edition,
	}

	// Compile ONLY the local [workspace.rust] crates needed by this target in topological order!
	if len(wsMembers) > 0 {
		wsArgs, err := buildRustWorkspace(projectDir, nixpmDir, rustcBin, argsFile, edition, cfg.OptLevel, wsMembers)
		if err != nil {
			return err
		}
		rustcArgs = append(rustcArgs, wsArgs...)
	}

	if cfg.OptLevel != "" {
		rustcArgs = append(rustcArgs, "-C", "opt-level="+cfg.OptLevel)
	}
	if cfg.CrateName != "" {
		rustcArgs = append(rustcArgs, "--crate-name", cfg.CrateName)
	}
	rustcArgs = append(rustcArgs, filepath.Join(workDir, cfg.Entry), "-o", outPath)

	cmd := exec.Command(rustcBin, rustcArgs...)
	cmd.Dir = workDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rustc build failed: %w", err)
	}

	wsNote := ""
	if len(wsMembers) > 0 {
		wsNote = fmt.Sprintf(", %d workspace crates", len(wsMembers))
	}
	fmt.Printf("nixpm build [%s]: compiled & linked -> %s in %s (0 external crates recompiled%s)\n",
		tag, outRel, time.Since(start).Round(time.Millisecond), wsNote)
	return nil
}

// buildRustWorkspace compiles local Rust library/proc-macro crates declared under
// [workspace.rust] in topological order into .nixpm/rust/workspace/ and returns the
// extra rustc flags (-L dependency=... + --extern <crate>=<artifact>) for downstream targets.
func buildRustWorkspace(
	projectDir, nixpmDir, rustcBin, baseArgsFile, defaultEdition, defaultOptLevel string,
	members []manifest.RustWorkspaceMember,
) ([]string, error) {
	ordered, err := topoSortRustWorkspace(members)
	if err != nil {
		return nil, err
	}

	wsDir := filepath.Join(nixpmDir, "rust", "workspace")
	_ = os.RemoveAll(wsDir)
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		return nil, err
	}

	artifacts := make(map[string]string, len(ordered)) // normalized crate name -> artifact path
	for _, mem := range ordered {
		crateIdent := strings.ReplaceAll(mem.Name, "-", "_")
		ed := mem.Edition
		if ed == "" {
			ed = defaultEdition
		}
		ct := mem.CrateType
		if ct == "" {
			ct = "rlib"
		}
		entry := mem.Entry
		if entry == "" {
			entry = "src/lib.rs"
		}
		entryPath := filepath.Join(projectDir, mem.Path, entry)

		args := []string{
			"@" + baseArgsFile,
			"--crate-name", crateIdent,
			"--crate-type", ct,
			"--edition", ed,
			"-L", "dependency=" + wsDir,
			"--out-dir", wsDir,
		}
		if defaultOptLevel != "" {
			args = append(args, "-C", "opt-level="+defaultOptLevel)
		}
		if ct == "proc-macro" {
			args = append(args, "--extern", "proc_macro")
		}
		for _, f := range mem.Features {
			args = append(args, "--cfg", fmt.Sprintf(`feature=%q`, f))
		}
		for _, dep := range mem.Deps {
			depIdent := strings.ReplaceAll(dep, "-", "_")
			art := artifacts[depIdent]
			if art == "" {
				return nil, fmt.Errorf("[workspace.rust].%s: missing compiled artifact for workspace dep %q", mem.Name, dep)
			}
			args = append(args, "--extern", fmt.Sprintf("%s=%s", depIdent, art))
		}
		args = append(args, entryPath)

		cmd := exec.Command(rustcBin, args...)
		cmd.Dir = projectDir
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("[workspace.rust] compiling %s (%s): %w", mem.Name, entryPath, err)
		}

		ext := ".rlib"
		if ct == "proc-macro" {
			ext = ".so"
		}
		artPath := filepath.Join(wsDir, "lib"+crateIdent+ext)
		if _, err := os.Stat(artPath); err != nil {
			return nil, fmt.Errorf("[workspace.rust] expected compiled artifact %s not found: %w", artPath, err)
		}
		artifacts[crateIdent] = artPath
	}

	extraArgs := []string{"-L", "dependency=" + wsDir}
	for _, mem := range ordered {
		crateIdent := strings.ReplaceAll(mem.Name, "-", "_")
		extraArgs = append(extraArgs, "--extern", fmt.Sprintf("%s=%s", crateIdent, artifacts[crateIdent]))
	}
	return extraArgs, nil
}

func topoSortRustWorkspace(members []manifest.RustWorkspaceMember) ([]manifest.RustWorkspaceMember, error) {
	byName := make(map[string]manifest.RustWorkspaceMember, len(members))
	for _, m := range members {
		byName[strings.ReplaceAll(m.Name, "-", "_")] = m
	}
	state := make(map[string]int, len(members))
	var out []manifest.RustWorkspaceMember
	var visit func(ident string) error
	visit = func(ident string) error {
		switch state[ident] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("[workspace.rust]: cyclic crate dependency involving %q", ident)
		}
		state[ident] = 1
		mem := byName[ident]
		for _, dep := range mem.Deps {
			depIdent := strings.ReplaceAll(dep, "-", "_")
			if _, ok := byName[depIdent]; !ok {
				return fmt.Errorf("[workspace.rust].%s depends on unknown workspace crate %q", mem.Name, dep)
			}
			if err := visit(depIdent); err != nil {
				return err
			}
		}
		state[ident] = 2
		out = append(out, mem)
		return nil
	}
	for _, m := range members {
		if err := visit(strings.ReplaceAll(m.Name, "-", "_")); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func cmdRun(args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	runJS := fs.Bool("js", false, "Run the JS/TS target")
	runGo := fs.Bool("go", false, "Build & run the Go target")
	runRust := fs.Bool("rust", false, "Build & run the Rust target")
	appFlag := fs.String("app", "", "Run a specific monorepo app declared under [apps.<name>]")
	binName := fs.String("bin", "", "Run an installed package binary from .nixpm/bin/<name>")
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
	passArgs := fs.Args()

	// Multi-app monorepo mode ([apps.<name>])
	if m.HasApps() || *appFlag != "" {
		app, err := resolveSingleApp(m, dir, *appFlag, true)
		if err != nil {
			return err
		}
		shimDir := shim.AppShimDir(dir, app.Name)
		if _, err := os.Stat(shimDir); err != nil {
			return fmt.Errorf("app %q shims not assembled yet — run 'nixpm install --app %s' first", app.Name, app.Name)
		}
		appDir := dir
		if app.Dir != "" && app.Dir != "." {
			appDir = filepath.Join(dir, app.Dir)
		}
		if *binName != "" {
			target := filepath.Join(shimDir, "bin", *binName)
			if _, err := os.Stat(target); err != nil {
				return fmt.Errorf("binary %q not found in app %q (.nixpm/apps/%s/bin/)", *binName, app.Name, app.Name)
			}
			return execPassthrough(appDir, shimDir, target, passArgs)
		}
		return runTarget(dir, appDir, shimDir, app.Name, app.Build, app, m, *runJS, *runGo, *runRust, passArgs)
	}

	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	if _, err := os.Stat(nixpmDir); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	// Run a package CLI binary from .nixpm/bin/
	if *binName != "" {
		target := filepath.Join(nixpmDir, "bin", *binName)
		if _, err := os.Stat(target); err != nil {
			return fmt.Errorf("binary %q not found in .nixpm/bin/", *binName)
		}
		return execPassthrough(dir, nixpmDir, target, passArgs)
	}

	return runTarget(dir, dir, nixpmDir, m.Project.Name, m.Build, nil, m, *runJS, *runGo, *runRust, passArgs)
}

func runTarget(
	projectDir, workDir, nixpmDir, defaultName string,
	buildCfg manifest.BuildConfig,
	app *manifest.AppConfig,
	m *manifest.Manifest,
	runJS, runGo, runRust bool,
	passArgs []string,
) error {
	appLabel := ""
	if app != nil {
		appLabel = app.Name
	}

	// Infer single target if no ecosystem flag was given
	if !runJS && !runGo && !runRust {
		var configured []string
		if buildCfg.JS.Entry != "" {
			configured = append(configured, "js")
		}
		if buildCfg.Go.Entry != "" {
			configured = append(configured, "go")
		}
		if buildCfg.Rust.Entry != "" {
			configured = append(configured, "rust")
		}
		if len(configured) == 0 {
			return fmt.Errorf("no build targets configured in %s (or specify --bin <name>)", manifest.ManifestFilename)
		}
		if len(configured) > 1 {
			return fmt.Errorf("multiple build targets configured (%s); specify --js, --go, or --rust", strings.Join(configured, ", "))
		}
		switch configured[0] {
		case "js":
			runJS = true
		case "go":
			runGo = true
		case "rust":
			runRust = true
		}
	}

	if runJS {
		entry := filepath.Join(workDir, buildCfg.JS.Entry)
		if buildCfg.JS.TypeScript {
			if err := buildJSWith(workDir, nixpmDir, buildCfg.JS, appLabel); err != nil {
				return err
			}
			outDir := buildCfg.JS.OutDir
			if outDir == "" {
				outDir = "dist"
			}
			base := strings.TrimSuffix(filepath.Base(buildCfg.JS.Entry), ".ts") + ".js"
			entry = filepath.Join(workDir, outDir, base)
		}
		nodeBin := filepath.Join(nixpmDir, "bin", "node")
		return execPassthrough(workDir, nixpmDir, nodeBin, append([]string{entry}, passArgs...))
	}

	if runGo {
		gws, err := m.GoWorkspaceForApp(app)
		if err != nil {
			return err
		}
		if err := buildGoWith(projectDir, workDir, nixpmDir, defaultName, buildCfg.Go, gws, appLabel); err != nil {
			return err
		}
		outRel := buildCfg.Go.Output
		if outRel == "" {
			outRel = filepath.Join("bin", defaultName)
		}
		outPath := outRel
		if !filepath.IsAbs(outPath) {
			outPath = filepath.Join(workDir, outRel)
		}
		return execPassthrough(workDir, nixpmDir, outPath, passArgs)
	}

	if runRust {
		rws, err := m.RustWorkspaceForApp(app)
		if err != nil {
			return err
		}
		if err := buildRustWith(projectDir, workDir, nixpmDir, defaultName, buildCfg.Rust, rws, appLabel); err != nil {
			return err
		}
		outRel := buildCfg.Rust.Output
		if outRel == "" {
			outRel = filepath.Join("bin", defaultName)
		}
		outPath := outRel
		if !filepath.IsAbs(outPath) {
			outPath = filepath.Join(workDir, outRel)
		}
		return execPassthrough(workDir, nixpmDir, outPath, passArgs)
	}

	return nil
}

func execPassthrough(dir, nixpmDir, binary string, args []string) error {
	cmd := exec.Command(binary, args...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	cmd.Env = buildShimEnv(nixpmDir)
	return cmd.Run()
}

func buildShimEnv(nixpmDir string) []string {
	env := os.Environ()
	binDir := filepath.Join(nixpmDir, "bin")
	updated := make([]string, 0, len(env)+6)
	pathSet := false
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			updated = append(updated, "PATH="+binDir+":"+strings.TrimPrefix(kv, "PATH="))
			pathSet = true
		} else {
			updated = append(updated, kv)
		}
	}
	if !pathSet {
		updated = append(updated, "PATH="+binDir)
	}
	updated = append(updated,
		"NIXPM_ROOT="+nixpmDir,
		"GOPROXY=off",
		"CGO_ENABLED=0",
		"NIXPM_RUSTC_ARGS="+filepath.Join(nixpmDir, "rust", "rustc.args"),
		"NIXPM_GO_IMPORTCFG="+filepath.Join(nixpmDir, "go", "importcfg.compile"),
		"NIXPM_GO_LINKCFG="+filepath.Join(nixpmDir, "go", "importcfg.link"),
	)
	return updated
}
