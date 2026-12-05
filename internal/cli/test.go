package cli

import (
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/gocompile"
	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/shim"
)

// cmdTest executes native unit tests across JS/TS (`node --test`), Go (`go tool compile` +
// `testing.Main` against pre-compiled `.a` archives), and Rust (`rustc --test`) with ZERO
// npm, Cargo, or GOPROXY! Supports --app, --affected, --all, and -j parallel execution.
func cmdTest(args []string) error {
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	onlyJS := fs.Bool("js", false, "Test only JS/TS targets")
	onlyGo := fs.Bool("go", false, "Test only Go targets")
	onlyRust := fs.Bool("rust", false, "Test only Rust targets")
	appFlag := fs.String("app", "", "Test ONLY the specified monorepo app(s), comma-separated")
	affected := fs.Bool("affected", false, "Test ONLY monorepo apps affected by git changes")
	baseRef := fs.String("base", "HEAD", "Git base ref for --affected")
	allApps := fs.Bool("all", false, "Test all monorepo apps even when running inside an app subdirectory")
	jobs := fs.Int("j", 0, "Parallel concurrency across apps (default: NumCPU)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"js": true, "go": true, "rust": true, "affected": true, "all": true})); err != nil {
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

	// Multi-app monorepo mode
	targetApps, _, err := resolveTargetAppsWithAffected(m, dir, *appFlag, *affected, *baseRef, *allApps)
	if err != nil {
		return err
	}
	if *affected && len(targetApps) == 0 {
		fmt.Printf("nixpm test: no apps affected (base=%s) — nothing to test.\n", *baseRef)
		return nil
	}
	if len(targetApps) > 0 {
		return runAppsConcurrently(targetApps, *jobs, func(app *manifest.AppConfig) error {
			return testAppTarget(dir, m, app)
		})
	}

	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	if _, err := os.Stat(nixpmDir); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	explicit := *onlyJS || *onlyGo || *onlyRust
	testedAny := false
	if (!explicit && m.Build.JS.Entry != "") || *onlyJS {
		if err := testJSWith(dir, dir, nixpmDir, m.Build.JS, m.Workspace.JS, ""); err != nil {
			return err
		}
		testedAny = true
	}
	if (!explicit && m.Build.Go.Entry != "") || *onlyGo {
		if err := testGoWith(dir, dir, nixpmDir, m.Build.Go, m.Workspace.Go, ""); err != nil {
			return err
		}
		testedAny = true
	}
	if (!explicit && m.Build.Rust.Entry != "") || *onlyRust {
		if err := testRustWith(dir, dir, nixpmDir, m.Build.Rust, m.Workspace.Rust, ""); err != nil {
			return err
		}
		testedAny = true
	}
	if !testedAny {
		return fmt.Errorf("no testable targets configured in %s", manifest.ManifestFilename)
	}
	return nil
}

func testAppTarget(projectDir string, m *manifest.Manifest, app *manifest.AppConfig) error {
	shimDir := shim.AppShimDir(projectDir, app.Name)
	if _, err := os.Stat(shimDir); err != nil {
		return fmt.Errorf("app %q shims not assembled yet — run 'nixpm install --app %s' first", app.Name, app.Name)
	}
	appDir := projectDir
	if app.Dir != "" && app.Dir != "." {
		appDir = filepath.Join(projectDir, app.Dir)
	}

	switch app.Lang {
	case "js":
		jws, err := m.JSWorkspaceForApp(app)
		if err != nil {
			return err
		}
		return testJSWith(projectDir, appDir, shimDir, app.Build.JS, jws, app.Name)
	case "go":
		gws, err := m.GoWorkspaceForApp(app)
		if err != nil {
			return err
		}
		return testGoWith(projectDir, appDir, shimDir, app.Build.Go, gws, app.Name)
	case "rust":
		rws, err := m.RustWorkspaceForApp(app)
		if err != nil {
			return err
		}
		return testRustWith(projectDir, appDir, shimDir, app.Build.Rust, rws, app.Name)
	default:
		return fmt.Errorf("app %q has unknown language %q", app.Name, app.Lang)
	}
}

func testJSWith(projectDir, workDir, nixpmDir string, cfg manifest.JSBuildConfig, wsMembers []manifest.JSWorkspaceMember, appLabel string) error {
	start := time.Now()
	binDir := filepath.Join(nixpmDir, "bin")
	nodeBin := filepath.Join(binDir, "node")
	tag := "js"
	if appLabel != "" {
		tag = appLabel + ":js"
	}

	if len(wsMembers) > 0 {
		if _, _, err := buildJSWorkspace(projectDir, nixpmDir, binDir, wsMembers); err != nil {
			return err
		}
	}

	// Find JS/TS test files (`*.test.{ts,js,mjs,cjs}`) — Node 24 executes both JS and TS
	// tests natively via built-in type stripping (no @types/node required for `node:test`!).
	var testFiles []string
	_ = filepath.Walk(workDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		base := filepath.Base(path)
		if info.IsDir() {
			switch base {
			case "node_modules", ".nixpm", ".git", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case strings.HasSuffix(base, ".test.ts"),
			strings.HasSuffix(base, ".test.js"),
			strings.HasSuffix(base, ".test.mjs"),
			strings.HasSuffix(base, ".test.cjs"):
			testFiles = append(testFiles, path)
		}
		return nil
	})
	sort.Strings(testFiles)

	if len(testFiles) == 0 {
		fmt.Printf("nixpm test [%s]: no *.test.{ts,js,mjs,cjs} files found\n", tag)
		return nil
	}

	args := append([]string{"--test"}, testFiles...)
	cmd := exec.Command(nodeBin, args...)
	cmd.Dir = workDir
	cmd.Env = buildShimEnv(nixpmDir)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("node --test failed: %w", err)
	}
	fmt.Printf("nixpm test [%s]: %d test file(s) passed via pinned node --test in %s\n", tag, len(testFiles), time.Since(start).Round(time.Millisecond))
	return nil
}

func testGoWith(projectDir, workDir, nixpmDir string, cfg manifest.GoBuildConfig, wsMembers []manifest.GoWorkspaceMember, appLabel string) error {
	start := time.Now()
	goBin := filepath.Join(nixpmDir, "bin", "go")
	goCompileBin := filepath.Join(nixpmDir, "bin", "nixpm-go-compile")
	compileCfg := filepath.Join(nixpmDir, "go", "importcfg.compile")
	goroot, _ := gocompile.GetGoRoot(goBin)
	env := append(os.Environ(), "GOPROXY=off", "CGO_ENABLED=0", "GOTELEMETRY=off")
	if goroot != "" {
		env = append(env, "GOROOT="+goroot)
	}
	compileTool := ""
	linkTool := ""
	if goroot != "" {
		compileTool = gocompile.GoToolBin(goroot, "compile")
		linkTool = gocompile.GoToolBin(goroot, "link")
	}
	tag := "go"
	if appLabel != "" {
		tag = appLabel + ":go"
	}

	activeCfg := compileCfg
	if len(wsMembers) > 0 {
		var err error
		activeCfg, _, _, _, err = buildGoWorkspace(projectDir, workDir, nixpmDir, goBin, goCompileBin, compileCfg, wsMembers, env)
		if err != nil {
			return err
		}
	}

	// Collect directories containing *_test.go across workspace members & workDir
	type goTestDir struct {
		dir        string
		importPath string
	}
	var testDirs []goTestDir
	seenDirs := make(map[string]bool)
	scanDir := func(root, baseMod string) {
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			base := filepath.Base(path)
			if info.IsDir() {
				switch base {
				case ".git", ".nixpm", "vendor", "node_modules", "bin":
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasSuffix(base, "_test.go") {
				d := filepath.Dir(path)
				if !seenDirs[d] {
					seenDirs[d] = true
					rel, _ := filepath.Rel(root, d)
					imp := baseMod
					if rel != "" && rel != "." {
						imp = strings.TrimSuffix(baseMod, "/") + "/" + filepath.ToSlash(rel)
					}
					if imp == "" {
						imp = "nixpm.local/testpkg"
					}
					testDirs = append(testDirs, goTestDir{dir: d, importPath: imp})
				}
			}
			return nil
		})
	}
	for _, ws := range wsMembers {
		scanDir(filepath.Join(projectDir, ws.Path), ws.Module)
	}
	scanDir(workDir, cfg.Module)

	if len(testDirs) == 0 {
		fmt.Printf("nixpm test [%s]: no *_test.go files found\n", tag)
		return nil
	}

	tmpDir, err := os.MkdirTemp("", "nixpm-go-test-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	totalFuncs := 0
	for idx, td := range testDirs {
		n, err := runSingleGoTestPkg(goBin, compileTool, linkTool, activeCfg, td.dir, td.importPath, filepath.Join(tmpDir, fmt.Sprintf("pkg-%d", idx)), env)
		if err != nil {
			return fmt.Errorf("go test %s: %w", td.importPath, err)
		}
		totalFuncs += n
	}
	fmt.Printf("nixpm test [%s]: %d test(s) across %d Go package(s) passed in %s (0 external deps recompiled)\n",
		tag, totalFuncs, len(testDirs), time.Since(start).Round(time.Millisecond))
	return nil
}

func goToolCmd(goBin, directBin, tool string, args ...string) *exec.Cmd {
	if directBin != "" {
		return exec.Command(directBin, args...)
	}
	return exec.Command(goBin, append([]string{"tool", tool}, args...)...)
}

func runSingleGoTestPkg(goBin, compileTool, linkTool, importCfg, pkgDir, importPath, workTmp string, env []string) (int, error) {
	if err := os.MkdirAll(workTmp, 0o755); err != nil {
		return 0, err
	}
	entries, err := os.ReadDir(pkgDir)
	if err != nil {
		return 0, err
	}
	fset := token.NewFileSet()
	var srcFiles []string
	var testFuncs []string
	pkgName := ""

	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		full := filepath.Join(pkgDir, e.Name())
		f, err := parser.ParseFile(fset, full, nil, 0)
		if err != nil {
			return 0, fmt.Errorf("parsing %s: %w", full, err)
		}
		if pkgName == "" {
			pkgName = f.Name.Name
		}
		srcFiles = append(srcFiles, full)
		if strings.HasSuffix(e.Name(), "_test.go") {
			for _, decl := range f.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Test") && fn.Name.Name != "TestMain" {
					testFuncs = append(testFuncs, fn.Name.Name)
				}
			}
		}
	}
	sort.Strings(srcFiles)
	sort.Strings(testFuncs)
	if len(testFuncs) == 0 {
		return 0, nil
	}

	// For `package main` tests, compile everything together with a synthetic testmain runner
	// (replacing `func main()` in a temp copy so it doesn't collide with our test runner's `main()`).
	if pkgName == "main" {
		var rewritten []string
		for _, sf := range srcFiles {
			data, err := os.ReadFile(sf)
			if err != nil {
				return 0, err
			}
			content := strings.ReplaceAll(string(data), "func main()", "func _nixpm_orig_main()")
			dst := filepath.Join(workTmp, filepath.Base(sf))
			if err := os.WriteFile(dst, []byte(content), 0o644); err != nil {
				return 0, err
			}
			rewritten = append(rewritten, dst)
		}
		var tm strings.Builder
		tm.WriteString("package main\nimport \"testing\"\nfunc main() {\n\ttesting.Main(func(pat, str string) (bool, error) { return true, nil }, []testing.InternalTest{\n")
		for _, fn := range testFuncs {
			fmt.Fprintf(&tm, "\t\t{Name: %q, F: %s},\n", fn, fn)
		}
		tm.WriteString("\t}, nil, nil)\n}\n")
		tmPath := filepath.Join(workTmp, "zz_nixpm_testmain.go")
		if err := os.WriteFile(tmPath, []byte(tm.String()), 0o644); err != nil {
			return 0, err
		}
		rewritten = append(rewritten, tmPath)

		mainObj := filepath.Join(workTmp, "testmain.a")
		c1 := goToolCmd(goBin, compileTool, "compile", append([]string{"-p", "main", "-complete", "-pack", "-dwarf=false", "-importcfg", importCfg, "-o", mainObj}, rewritten...)...)
		c1.Env = env
		c1.Stdout = os.Stdout
		c1.Stderr = os.Stderr
		if err := c1.Run(); err != nil {
			return 0, fmt.Errorf("go tool compile (main test): %w", err)
		}
		binPath := filepath.Join(workTmp, "test.bin")
		c2 := goToolCmd(goBin, linkTool, "link", "-s", "-w", "-importcfg", importCfg, "-o", binPath, mainObj)
		c2.Env = env
		c2.Stdout = os.Stdout
		c2.Stderr = os.Stderr
		if err := c2.Run(); err != nil {
			return 0, fmt.Errorf("go tool link (main test): %w", err)
		}
		run := exec.Command(binPath, "-test.v")
		run.Dir = pkgDir
		run.Stdout = os.Stdout
		run.Stderr = os.Stderr
		return len(testFuncs), run.Run()
	}

	// Non-main package: compile package + *_test.go into pkg.a, then link a tiny testmain importing it!
	pkgObj := filepath.Join(workTmp, "pkg.a")
	c1 := goToolCmd(goBin, compileTool, "compile", append([]string{"-p", importPath, "-complete", "-pack", "-dwarf=false", "-importcfg", importCfg, "-o", pkgObj}, srcFiles...)...)
	c1.Env = env
	c1.Stdout = os.Stdout
	c1.Stderr = os.Stderr
	if err := c1.Run(); err != nil {
		return 0, fmt.Errorf("go tool compile (%s): %w", importPath, err)
	}

	// Build test importcfg shadowing importPath with our test-enabled pkg.a
	baseCfgBytes, err := os.ReadFile(importCfg)
	if err != nil {
		return 0, err
	}
	var cfgLines []string
	for _, line := range strings.Split(string(baseCfgBytes), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "packagefile "+importPath+"=") {
			continue
		}
		cfgLines = append(cfgLines, line)
	}
	cfgLines = append(cfgLines, fmt.Sprintf("packagefile %s=%s", importPath, pkgObj))
	testCfg := filepath.Join(workTmp, "test.importcfg")
	if err := os.WriteFile(testCfg, []byte(strings.Join(cfgLines, "\n")+"\n"), 0o644); err != nil {
		return 0, err
	}

	var tm strings.Builder
	fmt.Fprintf(&tm, "package main\nimport (\n\t\"testing\"\n\ttestpkg %q\n)\nfunc main() {\n\ttesting.Main(func(pat, str string) (bool, error) { return true, nil }, []testing.InternalTest{\n", importPath)
	for _, fn := range testFuncs {
		fmt.Fprintf(&tm, "\t\t{Name: %q, F: testpkg.%s},\n", fn, fn)
	}
	tm.WriteString("\t}, nil, nil)\n}\n")
	tmPath := filepath.Join(workTmp, "testmain.go")
	if err := os.WriteFile(tmPath, []byte(tm.String()), 0o644); err != nil {
		return 0, err
	}

	mainObj := filepath.Join(workTmp, "testmain.a")
	c2 := goToolCmd(goBin, compileTool, "compile", "-p", "main", "-complete", "-pack", "-dwarf=false", "-importcfg", testCfg, "-o", mainObj, tmPath)
	c2.Env = env
	c2.Stdout = os.Stdout
	c2.Stderr = os.Stderr
	if err := c2.Run(); err != nil {
		return 0, fmt.Errorf("go tool compile (testmain): %w", err)
	}

	binPath := filepath.Join(workTmp, "test.bin")
	c3 := goToolCmd(goBin, linkTool, "link", "-s", "-w", "-importcfg", testCfg, "-o", binPath, mainObj)
	c3.Env = env
	c3.Stdout = os.Stdout
	c3.Stderr = os.Stderr
	if err := c3.Run(); err != nil {
		return 0, fmt.Errorf("go tool link (testmain): %w", err)
	}

	run := exec.Command(binPath, "-test.v")
	run.Dir = pkgDir
	run.Stdout = os.Stdout
	run.Stderr = os.Stderr
	return len(testFuncs), run.Run()
}

func testRustWith(projectDir, workDir, nixpmDir string, cfg manifest.RustBuildConfig, wsMembers []manifest.RustWorkspaceMember, appLabel string) error {
	start := time.Now()
	rustcBin := filepath.Join(nixpmDir, "bin", "rustc")
	argsFile := filepath.Join(nixpmDir, "rust", "rustc.args")
	edition := cfg.Edition
	if edition == "" {
		edition = "2021"
	}
	tag := "rust"
	if appLabel != "" {
		tag = appLabel + ":rust"
	}

	var wsArgs []string
	if len(wsMembers) > 0 {
		var err error
		wsArgs, _, _, err = buildRustWorkspace(projectDir, nixpmDir, rustcBin, argsFile, edition, cfg.OptLevel, wsMembers)
		if err != nil {
			return err
		}
	}

	tmpDir, err := os.MkdirTemp("", "nixpm-rust-test-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	ran := 0
	// 1. Test workspace library crates that have #[test]
	wsDir := filepath.Join(nixpmDir, "rust", "workspace")
	for _, mem := range wsMembers {
		if mem.CrateType == "proc-macro" {
			continue
		}
		entry := mem.Entry
		if entry == "" {
			entry = "src/lib.rs"
		}
		entryPath := filepath.Join(projectDir, mem.Path, entry)
		ed := mem.Edition
		if ed == "" {
			ed = edition
		}
		crateIdent := strings.ReplaceAll(mem.Name, "-", "_")
		testBin := filepath.Join(tmpDir, "test-"+crateIdent)
		args := []string{
			"--test",
			"@" + argsFile,
			"--crate-name", crateIdent,
			"--edition", ed,
			"-L", "dependency=" + wsDir,
		}
		for _, f := range mem.Features {
			args = append(args, "--cfg", fmt.Sprintf(`feature=%q`, f))
		}
		for _, dep := range mem.Deps {
			depIdent := strings.ReplaceAll(dep, "-", "_")
			args = append(args, "--extern", fmt.Sprintf("%s=%s", depIdent, filepath.Join(wsDir, "lib"+depIdent+".rlib")))
		}
		args = append(args, entryPath, "-o", testBin)
		c := exec.Command(rustcBin, args...)
		c.Dir = projectDir
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		if err := c.Run(); err != nil {
			return fmt.Errorf("rustc --test %s failed: %w", mem.Name, err)
		}
		run := exec.Command(testBin)
		run.Dir = filepath.Join(projectDir, mem.Path)
		run.Stdout = os.Stdout
		run.Stderr = os.Stderr
		if err := run.Run(); err != nil {
			return fmt.Errorf("rust tests in %s failed: %w", mem.Name, err)
		}
		ran++
	}

	// 2. Test app crate entry
	if cfg.Entry != "" {
		testBin := filepath.Join(tmpDir, "test-app")
		args := []string{"--test", "@" + argsFile, "--edition", edition}
		args = append(args, wsArgs...)
		args = append(args, filepath.Join(workDir, cfg.Entry), "-o", testBin)
		c := exec.Command(rustcBin, args...)
		c.Dir = workDir
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		if err := c.Run(); err != nil {
			return fmt.Errorf("rustc --test app failed: %w", err)
		}
		run := exec.Command(testBin)
		run.Dir = workDir
		run.Stdout = os.Stdout
		run.Stderr = os.Stderr
		if err := run.Run(); err != nil {
			return fmt.Errorf("rust app tests failed: %w", err)
		}
		ran++
	}

	fmt.Printf("nixpm test [%s]: %d crate test suite(s) passed via pinned rustc --test in %s\n", tag, ran, time.Since(start).Round(time.Millisecond))
	return nil
}
