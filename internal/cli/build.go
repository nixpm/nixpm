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
	if _, err := os.Stat(filepath.Join(dir, shim.NixpmDir)); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	explicit := *onlyJS || *onlyGo || *onlyRust
	builtAny := false

	if (!explicit && m.Build.JS.Entry != "") || *onlyJS {
		if m.Build.JS.Entry == "" {
			return fmt.Errorf("[build.js].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildJS(dir, m); err != nil {
			return err
		}
		builtAny = true
	}

	if (!explicit && m.Build.Go.Entry != "") || *onlyGo {
		if m.Build.Go.Entry == "" {
			return fmt.Errorf("[build.go].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildGo(dir, m); err != nil {
			return err
		}
		builtAny = true
	}

	if (!explicit && m.Build.Rust.Entry != "") || *onlyRust {
		if m.Build.Rust.Entry == "" {
			return fmt.Errorf("[build.rust].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildRust(dir, m); err != nil {
			return err
		}
		builtAny = true
	}

	if !builtAny {
		return fmt.Errorf("no [build.<js|go|rust>] targets configured in %s", manifest.ManifestFilename)
	}
	return nil
}

func buildJS(dir string, m *manifest.Manifest) error {
	start := time.Now()
	binDir := filepath.Join(dir, shim.NixpmDir, "bin")

	if m.Build.JS.TypeScript {
		tscBin := filepath.Join(binDir, "tsc")
		tsconfig := filepath.Join(dir, "tsconfig.json")
		var cmd *exec.Cmd
		if _, err := os.Stat(tsconfig); err == nil {
			cmd = exec.Command(tscBin, "-p", tsconfig)
		} else {
			outDir := m.Build.JS.OutDir
			if outDir == "" {
				outDir = "dist"
			}
			cmd = exec.Command(tscBin,
				"--target", "ES2022",
				"--module", "NodeNext",
				"--moduleResolution", "NodeNext",
				"--strict",
				"--skipLibCheck",
				"--outDir", filepath.Join(dir, outDir),
				filepath.Join(dir, m.Build.JS.Entry),
			)
		}
		cmd.Dir = dir
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("tsc build failed: %w", err)
		}
		fmt.Printf("nixpm build [js/ts]: type-checked & compiled via pinned tsc in %s\n", time.Since(start).Round(time.Millisecond))
		return nil
	}

	nodeBin := filepath.Join(binDir, "node")
	entryPath := filepath.Join(dir, m.Build.JS.Entry)
	cmd := exec.Command(nodeBin, "--check", entryPath)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("node syntax check failed: %w", err)
	}
	fmt.Printf("nixpm build [js]: verified %s via pinned node in %s\n", m.Build.JS.Entry, time.Since(start).Round(time.Millisecond))
	return nil
}

func buildGo(dir string, m *manifest.Manifest) error {
	start := time.Now()
	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	goBin := filepath.Join(nixpmDir, "bin", "go")
	goCompileBin := filepath.Join(nixpmDir, "bin", "nixpm-go-compile")
	compileCfg := filepath.Join(nixpmDir, "go", "importcfg.compile")
	linkCfg := filepath.Join(nixpmDir, "go", "importcfg.link")

	outRel := m.Build.Go.Output
	if outRel == "" {
		outRel = filepath.Join("bin", m.Project.Name)
	}
	outPath := filepath.Join(dir, outRel)
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	objDir := filepath.Join(nixpmDir, "go", "build")
	if err := os.MkdirAll(objDir, 0o755); err != nil {
		return err
	}

	env := append(os.Environ(), "GOPROXY=off", "CGO_ENABLED=0")

	// Compile any local [workspace.go] submodules in topological order first!
	// Their compiled archives shadow any older registry entries for the same module paths.
	activeCompileCfg := compileCfg
	activeLinkCfg := linkCfg
	var rootSkipDirs []string
	if len(m.Workspace.Go) > 0 {
		if _, err := os.Stat(goCompileBin); err != nil {
			return fmt.Errorf("[workspace.go] requires nixpm-go-compile helper in .nixpm/bin (run 'nixpm install')")
		}
		var err error
		activeCompileCfg, rootSkipDirs, err = buildGoWorkspace(dir, nixpmDir, goBin, goCompileBin, compileCfg, m.Workspace.Go, env)
		if err != nil {
			return err
		}
		activeLinkCfg = activeCompileCfg
	}

	// Multi-package Go build via pinned nixpm-go-compile (handles multi-pkg repos, .s asm, //go:embed!)
	if _, err := os.Stat(goCompileBin); err == nil && m.Build.Go.Module != "" {
		goCompileArgs := []string{
			"-go", goBin,
			"-module", m.Build.Go.Module,
			"-src", dir,
			"-out-lib", objDir,
			"-importcfg", activeCompileCfg,
			"-link-main", m.Build.Go.Entry,
			"-link-out", outPath,
		}
		if len(rootSkipDirs) > 0 {
			goCompileArgs = append(goCompileArgs, "-skip", strings.Join(rootSkipDirs, ","))
		}
		cmd := exec.Command(goCompileBin, goCompileArgs...)
		cmd.Dir = dir
		cmd.Env = env
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("nixpm-go-compile failed: %w", err)
		}
		wsNote := ""
		if len(m.Workspace.Go) > 0 {
			wsNote = fmt.Sprintf(", %d workspace modules", len(m.Workspace.Go))
		}
		fmt.Printf("nixpm build [go]: compiled & linked -> %s in %s (0 external deps recompiled%s)\n",
			outRel, time.Since(start).Round(time.Millisecond), wsNote)
		return nil
	}

	entryPath := filepath.Join(dir, m.Build.Go.Entry)
	var goFiles []string
	fi, err := os.Stat(entryPath)
	if err != nil {
		return fmt.Errorf("go entry %q: %w", m.Build.Go.Entry, err)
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

	// Step 1: `go tool compile` directly against pre-compiled /nix/store/*.a archives!
	compileArgs := append([]string{
		"tool", "compile",
		"-p", "main",
		"-complete",
		"-pack",
		"-importcfg", activeCompileCfg,
		"-o", mainObj,
	}, goFiles...)
	c1 := exec.Command(goBin, compileArgs...)
	c1.Dir = dir
	c1.Env = env
	c1.Stdout = os.Stdout
	c1.Stderr = os.Stderr
	if err := c1.Run(); err != nil {
		return fmt.Errorf("go tool compile failed: %w", err)
	}

	// Step 2: `go tool link` directly against pre-compiled /nix/store/*.a archives!
	c2 := exec.Command(goBin, "tool", "link", "-importcfg", activeLinkCfg, "-o", outPath, mainObj)
	c2.Dir = dir
	c2.Env = env
	c2.Stdout = os.Stdout
	c2.Stderr = os.Stderr
	if err := c2.Run(); err != nil {
		return fmt.Errorf("go tool link failed: %w", err)
	}

	fmt.Printf("nixpm build [go]: compiled & linked -> %s in %s (0 dependencies recompiled!)\n",
		outRel, time.Since(start).Round(time.Millisecond))
	return nil
}

// buildGoWorkspace compiles local Go monorepo submodules declared under [workspace.go]
// in topological dependency order, shadowing any older registry entries for those module paths.
func buildGoWorkspace(
	projectDir, nixpmDir, goBin, goCompileBin, baseImportCfg string,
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

	// Filter base importcfg to strip any older registry entries for local workspace modules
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
		relFromRoot, relErr := filepath.Rel(projectDir, modDir)
		if relErr == nil && !strings.HasPrefix(relFromRoot, "..") && relFromRoot != "." {
			rootSkipDirs = append(rootSkipDirs, filepath.ToSlash(relFromRoot))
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

func buildRust(dir string, m *manifest.Manifest) error {
	start := time.Now()
	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	rustcBin := filepath.Join(nixpmDir, "bin", "rustc")
	argsFile := filepath.Join(nixpmDir, "rust", "rustc.args")

	edition := m.Build.Rust.Edition
	if edition == "" {
		edition = "2021"
	}
	outRel := m.Build.Rust.Output
	if outRel == "" {
		outRel = filepath.Join("bin", m.Project.Name)
	}
	outPath := filepath.Join(dir, outRel)
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}

	rustcArgs := []string{
		"@" + argsFile,
		"--edition", edition,
	}

	// Compile local [workspace.rust] crates in topological order first (zero Cargo!)
	if len(m.Workspace.Rust) > 0 {
		wsArgs, err := buildRustWorkspace(dir, nixpmDir, rustcBin, argsFile, edition, m.Build.Rust.OptLevel, m.Workspace.Rust)
		if err != nil {
			return err
		}
		rustcArgs = append(rustcArgs, wsArgs...)
	}

	if m.Build.Rust.OptLevel != "" {
		rustcArgs = append(rustcArgs, "-C", "opt-level="+m.Build.Rust.OptLevel)
	}
	if m.Build.Rust.CrateName != "" {
		rustcArgs = append(rustcArgs, "--crate-name", m.Build.Rust.CrateName)
	}
	rustcArgs = append(rustcArgs, filepath.Join(dir, m.Build.Rust.Entry), "-o", outPath)

	cmd := exec.Command(rustcBin, rustcArgs...)
	cmd.Dir = dir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rustc build failed: %w", err)
	}

	wsNote := ""
	if len(m.Workspace.Rust) > 0 {
		wsNote = fmt.Sprintf(", %d workspace crates", len(m.Workspace.Rust))
	}
	fmt.Printf("nixpm build [rust]: compiled & linked -> %s in %s (0 external crates recompiled%s)\n",
		outRel, time.Since(start).Round(time.Millisecond), wsNote)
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
	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	if _, err := os.Stat(nixpmDir); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	passArgs := fs.Args()

	// Run a package CLI binary from .nixpm/bin/
	if *binName != "" {
		target := filepath.Join(nixpmDir, "bin", *binName)
		if _, err := os.Stat(target); err != nil {
			return fmt.Errorf("binary %q not found in .nixpm/bin/", *binName)
		}
		return execPassthrough(dir, nixpmDir, target, passArgs)
	}

	// Infer single target if no ecosystem flag was given
	if !*runJS && !*runGo && !*runRust {
		var configured []string
		if m.Build.JS.Entry != "" {
			configured = append(configured, "js")
		}
		if m.Build.Go.Entry != "" {
			configured = append(configured, "go")
		}
		if m.Build.Rust.Entry != "" {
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
			*runJS = true
		case "go":
			*runGo = true
		case "rust":
			*runRust = true
		}
	}

	if *runJS {
		entry := filepath.Join(dir, m.Build.JS.Entry)
		if m.Build.JS.TypeScript {
			if err := buildJS(dir, m); err != nil {
				return err
			}
			outDir := m.Build.JS.OutDir
			if outDir == "" {
				outDir = "dist"
			}
			base := strings.TrimSuffix(filepath.Base(m.Build.JS.Entry), ".ts") + ".js"
			entry = filepath.Join(dir, outDir, base)
		}
		nodeBin := filepath.Join(nixpmDir, "bin", "node")
		return execPassthrough(dir, nixpmDir, nodeBin, append([]string{entry}, passArgs...))
	}

	if *runGo {
		if err := buildGo(dir, m); err != nil {
			return err
		}
		outRel := m.Build.Go.Output
		if outRel == "" {
			outRel = filepath.Join("bin", m.Project.Name)
		}
		return execPassthrough(dir, nixpmDir, filepath.Join(dir, outRel), passArgs)
	}

	if *runRust {
		if err := buildRust(dir, m); err != nil {
			return err
		}
		outRel := m.Build.Rust.Output
		if outRel == "" {
			outRel = filepath.Join("bin", m.Project.Name)
		}
		return execPassthrough(dir, nixpmDir, filepath.Join(dir, outRel), passArgs)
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
