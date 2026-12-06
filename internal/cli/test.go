package cli

import (
	"flag"
	"fmt"
	"go/ast"
	"go/build"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"nixpm.dev/nixpm/internal/gocompile"
	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
	"nixpm.dev/nixpm/internal/shim"
)

type goTestOptions struct {
	Tags    []string
	Run     string
	Skip    string
	Verbose bool
	Count   string
	Timeout string
	Short   bool
	Race    bool
	Filters []string
}

// cmdTest executes native unit tests across JS/TS (`node --test`), Go (`go tool compile` +
// `testing.MainStart` against pre-compiled `.a` archives), and Rust (`rustc --test`) with ZERO
// npm, Cargo, or GOPROXY! Supports --app, --affected, --all, -j parallel execution, and
// standard Go test flags (-tags, -run, -v, -count, -timeout, -short, -race, package filters).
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
	tagsFlag := fs.String("tags", "", "Go build tags (comma- or space-separated)")
	runFlag := fs.String("run", "", "Run only Go tests matching regexp (-test.run)")
	skipFlag := fs.String("skip", "", "Skip Go tests matching regexp (-test.skip)")
	verboseFlag := fs.Bool("v", false, "Verbose Go test output (-test.v)")
	countFlag := fs.String("count", "", "Run each Go test N times (-test.count)")
	timeoutFlag := fs.String("timeout", "", "Go test timeout duration (-test.timeout)")
	shortFlag := fs.Bool("short", false, "Enable Go short test mode (-test.short)")
	raceFlag := fs.Bool("race", false, "Enable Go data race detector (requires vendor / --with-src)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"js": true, "go": true, "rust": true, "affected": true, "all": true,
		"v": true, "short": true, "race": true,
	})); err != nil {
		return err
	}

	goOpts := goTestOptions{
		Tags:    splitTagsFlag(*tagsFlag),
		Run:     *runFlag,
		Skip:    *skipFlag,
		Verbose: *verboseFlag,
		Count:   *countFlag,
		Timeout: *timeoutFlag,
		Short:   *shortFlag,
		Race:    *raceFlag,
		Filters: fs.Args(),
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
			return testAppTarget(dir, m, app, goOpts)
		})
	}

	nixpmDir := filepath.Join(dir, shim.NixpmDir)
	if _, err := os.Stat(nixpmDir); err != nil {
		return fmt.Errorf("shims not assembled yet — run 'nixpm install' first")
	}

	explicit := *onlyJS || *onlyGo || *onlyRust
	testedAny := false
	if (!explicit && (m.Build.JS.Entry != "" || m.Build.JS.Dir != "")) || *onlyJS {
		if err := testJSWith(dir, m.JSWorkDir(dir), nixpmDir, m.Build.JS, m.Workspace.JS, ""); err != nil {
			return err
		}
		testedAny = true
	}
	if (!explicit && (m.Build.Go.Entry != "" || m.Build.Go.Module != "" || m.Build.Go.Dir != "")) || *onlyGo {
		if err := testGoWith(dir, m.GoWorkDir(dir), nixpmDir, m.Build.Go, m.Workspace.Go, "", goOpts); err != nil {
			return err
		}
		testedAny = true
	}
	if (!explicit && (m.Build.Rust.Entry != "" || m.Build.Rust.Dir != "")) || *onlyRust {
		if err := testRustWith(dir, m.RustWorkDir(dir), nixpmDir, m.Build.Rust, m.Workspace.Rust, ""); err != nil {
			return err
		}
		testedAny = true
	}
	if !testedAny {
		return fmt.Errorf("no testable targets configured in %s", manifest.ManifestFilename)
	}
	return nil
}

func splitTagsFlag(raw string) []string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var out []string
	for _, field := range strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || unicode.IsSpace(r)
	}) {
		if field != "" {
			out = append(out, field)
		}
	}
	return out
}

func testAppTarget(projectDir string, m *manifest.Manifest, app *manifest.AppConfig, goOpts goTestOptions) error {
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
		return testGoWith(projectDir, appDir, shimDir, app.Build.Go, gws, app.Name, goOpts)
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

func readModulePathFromGoMod(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "module ") {
			fields := strings.Fields(strings.TrimPrefix(line, "module "))
			if len(fields) > 0 {
				return strings.Trim(fields[0], `"`)
			}
		}
	}
	return ""
}

func testGoWith(projectDir, workDir, nixpmDir string, cfg manifest.GoBuildConfig, wsMembers []manifest.GoWorkspaceMember, appLabel string, goOpts goTestOptions) error {
	start := time.Now()
	goBin := filepath.Join(nixpmDir, "bin", "go")
	goCompileBin := filepath.Join(nixpmDir, "bin", "nixpm-go-compile")
	tag := "go"
	if appLabel != "" {
		tag = appLabel + ":go"
	}

	// Merge build tags from [build.go].tags, NIXPM_GO_TAGS, and CLI -tags
	var allTags []string
	seenTag := make(map[string]bool)
	addTag := func(t string) {
		t = strings.TrimSpace(t)
		if t != "" && !seenTag[t] {
			seenTag[t] = true
			allTags = append(allTags, t)
		}
	}
	for _, t := range cfg.Tags {
		addTag(t)
	}
	for _, t := range splitTagsFlag(os.Getenv("NIXPM_GO_TAGS")) {
		addTag(t)
	}
	for _, t := range goOpts.Tags {
		addTag(t)
	}

	// If -race is requested, run pinned `go test -race` offline against generated vendor/
	if goOpts.Race {
		return runGoRaceTest(projectDir, workDir, nixpmDir, goBin, cfg, allTags, goOpts, tag, start)
	}

	useCgo, cgoCC, cgoExtLdFlags := resolveGoCgoSettings(nixpmDir, cfg)
	compileCfg := selectGoImportCfg(nixpmDir, useCgo)

	goroot, _ := gocompile.GetGoRoot(goBin)
	cgoVal := "0"
	if useCgo {
		cgoVal = "1"
	}
	env := append(os.Environ(), "GOPROXY=off", "CGO_ENABLED="+cgoVal, "GOTELEMETRY=off")
	if goroot != "" {
		env = append(env, "GOROOT="+goroot)
	}
	if useCgo && cgoCC != "" {
		env = append(env, "CC="+cgoCC)
	}
	compileTool := ""
	linkTool := ""
	asmTool := ""
	packTool := ""
	if goroot != "" {
		compileTool = gocompile.GoToolBin(goroot, "compile")
		linkTool = gocompile.GoToolBin(goroot, "link")
		asmTool = gocompile.GoToolBin(goroot, "asm")
		packTool = gocompile.GoToolBin(goroot, "pack")
	}

	activeCfg := compileCfg
	var rootSkipDirs []string
	if len(wsMembers) > 0 {
		var err error
		activeCfg, rootSkipDirs, _, _, err = buildGoWorkspace(projectDir, workDir, nixpmDir, goBin, goCompileBin, compileCfg, wsMembers, env)
		if err != nil {
			return err
		}
	}

	tmpDir, err := os.MkdirTemp("", "nixpm-go-test-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	modPath := cfg.Module
	if modPath == "" {
		modPath = readModulePathFromGoMod(workDir)
	}

	// Collect directories containing *_test.go across workspace members & workDir
	type goTestDir struct {
		dir        string
		rel        string
		importPath string
		goLang     string
		modRoot    string
		modPath    string
	}
	var testDirs []goTestDir
	seenDirs := make(map[string]bool)
	skipSet := make(map[string]bool, len(rootSkipDirs))
	for _, s := range rootSkipDirs {
		skipSet[strings.TrimPrefix(filepath.ToSlash(s), "./")] = true
	}

	scanDir := func(root, baseMod string, respectRootSkips bool) {
		goLang := gocompile.ReadGoModLang(root)
		_ = filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil {
				return nil
			}
			base := filepath.Base(path)
			if info.IsDir() {
				if path != root {
					switch base {
					case ".git", ".nixpm", "vendor", "node_modules", "bin", "testdata":
						return filepath.SkipDir
					}
					if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
						return filepath.SkipDir
					}
					// Skip nested Go submodules (they are scanned via wsMembers if configured)
					if _, err := os.Stat(filepath.Join(path, "go.mod")); err == nil {
						return filepath.SkipDir
					}
					if respectRootSkips {
						if rel, err := filepath.Rel(root, path); err == nil {
							if skipSet[strings.TrimPrefix(filepath.ToSlash(rel), "./")] {
								return filepath.SkipDir
							}
						}
					}
				}
				return nil
			}
			if strings.HasSuffix(base, "_test.go") {
				d := filepath.Dir(path)
				if !seenDirs[d] {
					seenDirs[d] = true
					rel, _ := filepath.Rel(root, d)
					relSlash := filepath.ToSlash(rel)
					imp := baseMod
					if relSlash != "" && relSlash != "." {
						if imp != "" {
							imp = strings.TrimSuffix(baseMod, "/") + "/" + relSlash
						} else {
							imp = "nixpm.local/" + relSlash
						}
					}
					if imp == "" {
						imp = "nixpm.local/testpkg"
					}
					testDirs = append(testDirs, goTestDir{
						dir:        d,
						rel:        relSlash,
						importPath: imp,
						goLang:     goLang,
						modRoot:    root,
						modPath:    baseMod,
					})
				}
			}
			return nil
		})
	}
	for _, ws := range wsMembers {
		scanDir(filepath.Join(projectDir, ws.Path), ws.Module, false)
	}
	scanDir(workDir, modPath, true)

	// Apply positional package filters (e.g. `./pkg/foo`, `./pkg/...`, `example.com/app/pkg/foo`)
	if len(goOpts.Filters) > 0 {
		var filtered []goTestDir
		for _, td := range testDirs {
			if matchGoTestFilters(workDir, td.dir, td.rel, td.importPath, goOpts.Filters) {
				filtered = append(filtered, td)
			}
		}
		testDirs = filtered
	}

	if len(testDirs) == 0 {
		fmt.Printf("nixpm test [%s]: no *_test.go files found\n", tag)
		return nil
	}

	sort.Slice(testDirs, func(i, j int) bool { return testDirs[i].importPath < testDirs[j].importPath })

	ctx := build.Default
	ctx.GOOS = runtime.GOOS
	ctx.GOARCH = runtime.GOARCH
	ctx.CgoEnabled = useCgo
	ctx.GOROOT = goroot
	ctx.GOPATH = ""
	ctx.UseAllFiles = false
	ctx.BuildTags = allTags

	// Pre-compile ONLY the intra-module sibling library packages reachable by the matched
	// test directories, reusing the shared content-addressed `.a` cache in `.nixpm/go/pkg-cache`!
	if modPath != "" {
		rootSet := make(map[string]bool)
		addLocalImp := func(imp string) {
			if imp == modPath {
				rootSet["."] = true
			} else if strings.HasPrefix(imp, modPath+"/") {
				rootSet[strings.TrimPrefix(imp, modPath+"/")] = true
			}
		}
		for _, td := range testDirs {
			bpkg, err := ctx.ImportDir(td.dir, 0)
			if err != nil {
				continue
			}
			for _, imp := range bpkg.Imports {
				addLocalImp(imp)
			}
			for _, imp := range bpkg.TestImports {
				addLocalImp(imp)
			}
			for _, imp := range bpkg.XTestImports {
				addLocalImp(imp)
			}
			if len(bpkg.XTestGoFiles) > 0 && bpkg.Name != "main" {
				addLocalImp(td.importPath)
			}
		}
		if len(rootSet) > 0 {
			localRoots := make([]string, 0, len(rootSet))
			for r := range rootSet {
				localRoots = append(localRoots, r)
			}
			sort.Strings(localRoots)
			modLibDir := filepath.Join(tmpDir, "mod-lib")
			if _, err := gocompile.Run(gocompile.Options{
				GoBin:           goBin,
				Module:          modPath,
				SrcDir:          workDir,
				OutLibDir:       modLibDir,
				BaseImportCfg:   activeCfg,
				Roots:           localRoots,
				Skip:            rootSkipDirs,
				BuildTags:       allTags,
				CacheDir:        filepath.Join(nixpmDir, "go", "pkg-cache"),
				EmitDwarf:       false,
				AllowIncomplete: true,
				AllowZero:       true,
				CgoEnabled:      useCgo,
			}); err != nil {
				return fmt.Errorf("pre-compiling intra-module Go packages for tests: %w", err)
			}
			modCfgPath := filepath.Join(modLibDir, "importcfg")
			if modCfgBytes, err := os.ReadFile(modCfgPath); err == nil && len(strings.TrimSpace(string(modCfgBytes))) > 0 {
				mergedCfg := filepath.Join(tmpDir, "merged.importcfg")
				if err := mergeImportCfgs(activeCfg, string(modCfgBytes), mergedCfg); err != nil {
					return err
				}
				activeCfg = mergedCfg
			}
		}
	}

	totalFuncs := 0
	ranPkgs := 0
	for idx, td := range testDirs {
		n, ran, err := runSingleGoTestPkg(
			&ctx, goBin, goroot, compileTool, linkTool, asmTool, packTool,
			activeCfg, td.modRoot, td.modPath, td.dir, td.importPath, td.goLang,
			filepath.Join(tmpDir, fmt.Sprintf("pkg-%d", idx)),
			env, allTags, useCgo, cgoCC, cgoExtLdFlags, goOpts,
		)
		if err != nil {
			return fmt.Errorf("go test %s: %w", td.importPath, err)
		}
		if ran {
			ranPkgs++
			totalFuncs += n
		}
	}
	fmt.Printf("nixpm test [%s]: %d test(s) across %d Go package(s) passed in %s (0 external deps recompiled)\n",
		tag, totalFuncs, ranPkgs, time.Since(start).Round(time.Millisecond))
	return nil
}

func runGoRaceTest(projectDir, workDir, nixpmDir, goBin string, cfg manifest.GoBuildConfig, tags []string, goOpts goTestOptions, tag string, start time.Time) error {
	vendorModulesTxt := filepath.Join(workDir, "vendor", "modules.txt")
	hasVendor := fileExists(vendorModulesTxt)
	// Require vendor/ only when the project actually has external Go dependencies.
	if !hasVendor && hasExternalGoDeps(nixpmDir) {
		return fmt.Errorf("-race requires offline vendor/ (enable `generate_vendor = true` in [build.go] or run `nixpm install --with-src`)")
	}

	// `go test -race ./...` requires a `go.mod` in the module root (even for 0-dep libraries,
	// because Go's `-modfile` flag cannot locate a module root without a `go.mod` on disk).
	// If the project has no `go.mod`, materialize a temporary one from `.nixpm/.../go/go.mod`
	// and remove it on return so the working tree stays untouched.
	if !hasGoModInTree(workDir, projectDir) {
		tempGoMod := filepath.Join(workDir, "go.mod")
		var content []byte
		if synthBytes, err := os.ReadFile(filepath.Join(nixpmDir, "go", "go.mod")); err == nil && len(synthBytes) > 0 {
			content = synthBytes
		} else {
			modPath := cfg.Module
			if modPath == "" {
				modPath = "nixpm.local/" + filepath.Base(workDir)
			}
			content = []byte(fmt.Sprintf("module %s\n\ngo 1.24\n", modPath))
		}
		if err := os.WriteFile(tempGoMod, content, 0o644); err != nil {
			return fmt.Errorf("writing temporary go.mod for -race: %w", err)
		}
		defer os.Remove(tempGoMod)
	}

	args := []string{"test"}
	if hasVendor {
		args = append(args, "-mod=vendor")
		if synthMod := resolveGoVendorModfile(nixpmDir); synthMod != "" {
			args = append(args, "-modfile="+synthMod)
		}
	}
	args = append(args, "-race")
	if len(tags) > 0 {
		args = append(args, "-tags", strings.Join(tags, ","))
	}
	if goOpts.Run != "" {
		args = append(args, "-run", goOpts.Run)
	}
	if goOpts.Skip != "" {
		args = append(args, "-skip", goOpts.Skip)
	}
	if goOpts.Verbose {
		args = append(args, "-v")
	}
	if goOpts.Count != "" {
		args = append(args, "-count", goOpts.Count)
	}
	if goOpts.Timeout != "" {
		args = append(args, "-timeout", goOpts.Timeout)
	}
	if goOpts.Short {
		args = append(args, "-short")
	}
	if len(goOpts.Filters) > 0 {
		args = append(args, goOpts.Filters...)
	} else {
		args = append(args, "./...")
	}

	ccBin, err := ensureGoRaceCC(projectDir, nixpmDir)
	if err != nil {
		return err
	}

	cmd := exec.Command(goBin, args...)
	cmd.Dir = workDir
	env := append(buildShimEnv(nixpmDir), "CGO_ENABLED=1", "GOWORK=off")
	if ccBin != "" {
		env = append(env, "CC="+ccBin)
	}
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go test -race failed: %w", err)
	}
	fmt.Printf("nixpm test [%s]: race-detector tests passed in %s\n", tag, time.Since(start).Round(time.Millisecond))
	return nil
}

func hasExternalGoDeps(nixpmDir string) bool {
	data, err := os.ReadFile(filepath.Join(nixpmDir, "go", "vendor", "modules.txt"))
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(data)) != ""
}

func hasGoModInTree(workDir, stopDir string) bool {
	cur := filepath.Clean(workDir)
	stop := filepath.Clean(stopDir)
	for {
		if fileExists(filepath.Join(cur, "go.mod")) {
			return true
		}
		if cur == stop {
			return false
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

// ensureGoRaceCC returns a pinned C compiler path for `go test -race` (which always needs CGO).
// It checks `.nixpm/bin/go-cc`, then `nixpm.lock`, and if absent (e.g. a pure-Go project on a
// host without system `gcc`), realizes `toolchain/go-cc` on-demand from the locked registry.
func ensureGoRaceCC(projectDir, nixpmDir string) (string, error) {
	goCCLink := filepath.Join(nixpmDir, "bin", "go-cc")
	if fileExists(goCCLink) {
		return goCCLink, nil
	}
	m, err := manifest.Load(projectDir)
	if err != nil {
		return "", nil
	}
	runner := nix.NewRunner(m.Cache.Substituters, m.Cache.TrustedPublicKeys)
	runner.UsePublicCache = m.Cache.UsePublicCacheEnabled()
	system, err := runner.CurrentSystem()
	if err != nil {
		return "", fmt.Errorf("detecting Nix system for -race C compiler: %w", err)
	}
	if lf, err := manifest.LoadLockfile(projectDir); err == nil {
		if tc := lf.ToolchainsFor(system); tc.GoCC != "" && fileExists(tc.GoCC) {
			_ = os.MkdirAll(filepath.Join(nixpmDir, "bin"), 0o755)
			_ = os.Remove(goCCLink)
			_ = os.Symlink(tc.GoCC, goCCLink)
			return tc.GoCC, nil
		}
	}
	regRef, err := m.ResolveNamedRegistryRef(projectDir, "default")
	if err != nil {
		return "", nil
	}
	installable := fmt.Sprintf("%s#packages.%s.\"toolchain/go-cc\"", regRef, system)
	outPaths, err := runner.BuildInstallables([]string{installable})
	if err != nil || len(outPaths) == 0 {
		return "", fmt.Errorf("realizing toolchain/go-cc for -race: %w", err)
	}
	ccPath := filepath.Join(outPaths[0], "bin", "cc")
	if !fileExists(ccPath) {
		return "", fmt.Errorf("toolchain/go-cc at %s did not contain bin/cc", outPaths[0])
	}
	_ = os.MkdirAll(filepath.Join(nixpmDir, "bin"), 0o755)
	_ = os.Remove(goCCLink)
	_ = os.Symlink(ccPath, goCCLink)
	return ccPath, nil
}

func matchGoTestFilters(workDir, pkgDir, rel, importPath string, filters []string) bool {
	relClean := strings.TrimPrefix(filepath.ToSlash(rel), "./")
	if relClean == "" {
		relClean = "."
	}
	cwd, _ := os.Getwd()
	for _, raw := range filters {
		f := filepath.ToSlash(strings.TrimSpace(raw))
		if f == "" {
			continue
		}
		if f == "./..." || f == "..." {
			return true
		}
		// Match by importPath prefix (`...`) or exact importPath
		if strings.HasSuffix(f, "/...") {
			prefix := strings.TrimSuffix(f, "/...")
			prefixRel := strings.TrimPrefix(prefix, "./")
			if relClean == prefixRel || strings.HasPrefix(relClean, prefixRel+"/") {
				return true
			}
			if importPath == prefix || strings.HasPrefix(importPath, prefix+"/") {
				return true
			}
			if cwd != "" {
				absPref := filepath.Clean(filepath.Join(cwd, filepath.FromSlash(prefix)))
				if pkgDir == absPref || strings.HasPrefix(pkgDir, absPref+string(filepath.Separator)) {
					return true
				}
			}
			continue
		}
		fClean := strings.TrimPrefix(f, "./")
		if fClean == "" {
			fClean = "."
		}
		if relClean == fClean || importPath == f {
			return true
		}
		if cwd != "" {
			absTarget := filepath.Clean(filepath.Join(cwd, filepath.FromSlash(f)))
			if pkgDir == absTarget {
				return true
			}
		}
	}
	return false
}

// mergeImportCfgs overlays extraLines on top of baseCfgPath, replacing any duplicate packagefile keys.
func mergeImportCfgs(baseCfgPath, extraLines, outPath string) error {
	baseBytes, err := os.ReadFile(baseCfgPath)
	if err != nil {
		return err
	}
	overrides := make(map[string]string)
	var extraOrder []string
	for _, line := range strings.Split(extraLines, "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "packagefile ") {
			continue
		}
		rest := strings.TrimPrefix(trimmed, "packagefile ")
		if eq := strings.IndexByte(rest, '='); eq > 0 {
			imp := rest[:eq]
			if _, seen := overrides[imp]; !seen {
				extraOrder = append(extraOrder, imp)
			}
			overrides[imp] = trimmed
		}
	}
	var outLines []string
	for _, line := range strings.Split(string(baseBytes), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "packagefile ") {
			rest := strings.TrimPrefix(trimmed, "packagefile ")
			if eq := strings.IndexByte(rest, '='); eq > 0 {
				if _, shadowed := overrides[rest[:eq]]; shadowed {
					continue
				}
			}
		}
		if line != "" {
			outLines = append(outLines, line)
		}
	}
	for _, imp := range extraOrder {
		outLines = append(outLines, overrides[imp])
	}
	return os.WriteFile(outPath, []byte(strings.Join(outLines, "\n")+"\n"), 0o644)
}

func goToolCmd(goBin, directBin, tool string, args ...string) *exec.Cmd {
	if directBin != "" {
		return exec.Command(directBin, args...)
	}
	return exec.Command(goBin, append([]string{"tool", tool}, args...)...)
}

type discoveredTests struct {
	tests       []string
	benchmarks  []string
	hasTestMain bool
}

func isGoTestFuncName(name, prefix string) bool {
	if !strings.HasPrefix(name, prefix) {
		return false
	}
	if len(name) == len(prefix) {
		return true
	}
	r, _ := utf8.DecodeRuneInString(name[len(prefix):])
	return !unicode.IsLower(r)
}

func scanGoTestFuncs(pkgDir string, files []string) (*discoveredTests, error) {
	fset := token.NewFileSet()
	res := &discoveredTests{}
	for _, name := range files {
		full := filepath.Join(pkgDir, name)
		f, err := parser.ParseFile(fset, full, nil, 0)
		if err != nil {
			return nil, fmt.Errorf("parsing %s: %w", full, err)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil {
				continue
			}
			fname := fn.Name.Name
			if fname == "TestMain" {
				if fn.Type.Params != nil && len(fn.Type.Params.List) == 1 {
					res.hasTestMain = true
				}
				continue
			}
			if isGoTestFuncName(fname, "Test") {
				res.tests = append(res.tests, fname)
			} else if isGoTestFuncName(fname, "Benchmark") {
				res.benchmarks = append(res.benchmarks, fname)
			}
		}
	}
	sort.Strings(res.tests)
	sort.Strings(res.benchmarks)
	return res, nil
}

// rewriteMainFuncAST renames top-level `func main()` to `func _nixpm_orig_main()`
// using exact AST token byte offsets so comments, string literals, and `//go:embed`
// directives are never corrupted. Returns (pathToUse, err).
func rewriteMainFuncAST(srcPath, workTmp string) (string, error) {
	data, err := os.ReadFile(srcPath)
	if err != nil {
		return "", err
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, srcPath, data, 0)
	if err != nil {
		return "", fmt.Errorf("parsing %s: %w", srcPath, err)
	}
	var offsets []int
	for _, decl := range f.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if ok && fn.Recv == nil && fn.Name.Name == "main" {
			offsets = append(offsets, fset.Position(fn.Name.Pos()).Offset)
		}
	}
	if len(offsets) == 0 {
		return srcPath, nil
	}
	// Replace from back to front so earlier byte offsets remain valid
	sort.Sort(sort.Reverse(sort.IntSlice(offsets)))
	patched := append([]byte(nil), data...)
	for _, off := range offsets {
		if off >= 0 && off+4 <= len(patched) && string(patched[off:off+4]) == "main" {
			patched = append(patched[:off], append([]byte("_nixpm_orig_main"), patched[off+4:]...)...)
		}
	}
	dst := filepath.Join(workTmp, "rewritten_"+filepath.Base(srcPath))
	if err := os.WriteFile(dst, patched, 0o644); err != nil {
		return "", err
	}
	return dst, nil
}

func runSingleGoTestPkg(
	ctx *build.Context,
	goBin, goroot, compileTool, linkTool, asmTool, packTool string,
	importCfg, modRoot, modPath, pkgDir, importPath, goLang, workTmp string,
	env []string,
	allTags []string,
	useCgo bool,
	cgoCC, cgoExtLdFlags string,
	goOpts goTestOptions,
) (int, bool, error) {
	bpkg, err := ctx.ImportDir(pkgDir, 0)
	if err != nil {
		if _, isNoGo := err.(*build.NoGoError); isNoGo {
			return 0, false, nil
		}
		return 0, false, fmt.Errorf("loading Go package %s: %w", pkgDir, err)
	}
	if len(bpkg.TestGoFiles) == 0 && len(bpkg.XTestGoFiles) == 0 {
		return 0, false, nil
	}

	intDisc, err := scanGoTestFuncs(pkgDir, bpkg.TestGoFiles)
	if err != nil {
		return 0, false, err
	}
	extDisc, err := scanGoTestFuncs(pkgDir, bpkg.XTestGoFiles)
	if err != nil {
		return 0, false, err
	}
	totalFound := len(intDisc.tests) + len(extDisc.tests)
	if totalFound == 0 && len(intDisc.benchmarks) == 0 && len(extDisc.benchmarks) == 0 && !intDisc.hasTestMain && !extDisc.hasTestMain {
		return 0, false, nil
	}

	if err := os.MkdirAll(workTmp, 0o755); err != nil {
		return 0, false, err
	}

	testCfgPath := filepath.Join(workTmp, "test.importcfg")
	baseBytes, err := os.ReadFile(importCfg)
	if err != nil {
		return 0, false, err
	}
	if err := os.WriteFile(testCfgPath, baseBytes, 0o644); err != nil {
		return 0, false, err
	}

	compileArchive := func(pkgPath string, goFiles []string, sFiles []string, embedPatterns []string, cfgPath, outArchive string) error {
		hasAsm := len(sFiles) > 0
		includeDir := filepath.Join(goroot, "pkg", "include")
		var symabisPath, asmHdrPath string
		if hasAsm {
			symabisPath = filepath.Join(workTmp, "symabis")
			asmHdrPath = filepath.Join(workTmp, "go_asm.h")
			if err := os.WriteFile(asmHdrPath, nil, 0o644); err != nil {
				return err
			}
			asmArgs := []string{
				"-p", pkgPath,
				"-I", workTmp,
				"-I", pkgDir,
				"-I", includeDir,
				"-D", "GOOS_" + ctx.GOOS,
				"-D", "GOARCH_" + ctx.GOARCH,
				"-gensymabis",
				"-o", symabisPath,
			}
			asmArgs = append(asmArgs, sFiles...)
			cAsm := goToolCmd(goBin, asmTool, "asm", asmArgs...)
			cAsm.Dir = pkgDir
			cAsm.Env = env
			cAsm.Stdout = os.Stdout
			cAsm.Stderr = os.Stderr
			if err := cAsm.Run(); err != nil {
				return fmt.Errorf("go tool asm -gensymabis (%s): %w", pkgPath, err)
			}
		}

		compileArgs := []string{"-p", pkgPath, "-pack", "-dwarf=false", "-importcfg", cfgPath, "-o", outArchive}
		if goLang != "" {
			compileArgs = append(compileArgs, "-lang="+goLang)
		}
		if !hasAsm {
			compileArgs = append(compileArgs, "-complete")
		} else {
			compileArgs = append(compileArgs, "-symabis", symabisPath, "-asmhdr", asmHdrPath)
		}
		if len(embedPatterns) > 0 {
			embedPath := filepath.Join(workTmp, "embed_"+strings.NewReplacer("/", "_", ".", "_").Replace(pkgPath)+".json")
			if err := gocompile.WriteEmbedCfg(pkgDir, embedPatterns, embedPath); err != nil {
				return fmt.Errorf("embedcfg (%s): %w", pkgPath, err)
			}
			compileArgs = append(compileArgs, "-embedcfg", embedPath)
		}
		compileArgs = append(compileArgs, goFiles...)
		c := goToolCmd(goBin, compileTool, "compile", compileArgs...)
		c.Dir = pkgDir
		c.Env = env
		c.Stdout = os.Stdout
		c.Stderr = os.Stderr
		if err := c.Run(); err != nil {
			return fmt.Errorf("go tool compile (%s): %w", pkgPath, err)
		}

		if hasAsm {
			var objFiles []string
			for i, sf := range sFiles {
				obj := filepath.Join(workTmp, fmt.Sprintf("asm_%d.o", i))
				asmArgs := []string{
					"-p", pkgPath,
					"-I", workTmp,
					"-I", pkgDir,
					"-I", includeDir,
					"-D", "GOOS_" + ctx.GOOS,
					"-D", "GOARCH_" + ctx.GOARCH,
					"-o", obj,
					sf,
				}
				cAsm := goToolCmd(goBin, asmTool, "asm", asmArgs...)
				cAsm.Dir = pkgDir
				cAsm.Env = env
				cAsm.Stdout = os.Stdout
				cAsm.Stderr = os.Stderr
				if err := cAsm.Run(); err != nil {
					return fmt.Errorf("go tool asm (%s): %w", filepath.Base(sf), err)
				}
				objFiles = append(objFiles, obj)
			}
			cPack := goToolCmd(goBin, packTool, "pack", append([]string{"r", outArchive}, objFiles...)...)
			cPack.Dir = pkgDir
			cPack.Env = env
			cPack.Stdout = os.Stdout
			cPack.Stderr = os.Stderr
			if err := cPack.Run(); err != nil {
				return fmt.Errorf("go tool pack (%s): %w", pkgPath, err)
			}
		}
		return nil
	}

	linkAndRun := func(mainObj, cfgPath string) error {
		binPath := filepath.Join(workTmp, "test.bin")
		linkArgs := []string{"-s", "-w", "-buildid=", "-importcfg", cfgPath}
		if useCgo {
			if cgoCC != "" {
				linkArgs = append(linkArgs, "-extld", cgoCC)
			}
			if cgoExtLdFlags != "" {
				linkArgs = append(linkArgs, "-extldflags", cgoExtLdFlags)
			}
		}
		linkArgs = append(linkArgs, "-o", binPath, mainObj)
		cLink := goToolCmd(goBin, linkTool, "link", linkArgs...)
		cLink.Env = env
		cLink.Stdout = os.Stdout
		cLink.Stderr = os.Stderr
		if err := cLink.Run(); err != nil {
			return fmt.Errorf("go tool link (%s): %w", importPath, err)
		}

		var runArgs []string
		if goOpts.Verbose {
			runArgs = append(runArgs, "-test.v")
		}
		if goOpts.Run != "" {
			runArgs = append(runArgs, "-test.run="+goOpts.Run)
		}
		if goOpts.Skip != "" {
			runArgs = append(runArgs, "-test.skip="+goOpts.Skip)
		}
		if goOpts.Count != "" {
			runArgs = append(runArgs, "-test.count="+goOpts.Count)
		}
		if goOpts.Timeout != "" {
			runArgs = append(runArgs, "-test.timeout="+goOpts.Timeout)
		}
		if goOpts.Short {
			runArgs = append(runArgs, "-test.short")
		}
		run := exec.Command(binPath, runArgs...)
		run.Dir = pkgDir
		run.Stdout = os.Stdout
		run.Stderr = os.Stderr
		return run.Run()
	}

	sFiles := make([]string, len(bpkg.SFiles))
	for i, f := range bpkg.SFiles {
		sFiles[i] = filepath.Join(pkgDir, f)
	}

	// Compile external `_test` package (`package foo_test`) if present
	xtestImp := importPath + "_test"
	hasXTest := len(bpkg.XTestGoFiles) > 0 && (len(extDisc.tests) > 0 || len(extDisc.benchmarks) > 0 || extDisc.hasTestMain)

	// Compile the package under test (both library packages AND `package main`!)
	// into an importable archive using `-p <importPath>` — matching upstream `cmd/go`:
	//   - `package main` files (including user's `func main()`) are NEVER rewritten or
	//     merged with testmain.go, preventing both init cycles and recursive `main()` calls!
	//   - When `len(bpkg.TestGoFiles) > 0` and an external `package foo_test` imports a local
	//     package that transitively imports `importPath` (e.g. `foo_test -> foo/sub -> foo`),
	//     we recompile ONLY those stale local dependents against `pkg.a` so `go tool link`
	//     never sees an export-data fingerprint mismatch!
	recompiledTestedPkg := false
	if len(bpkg.TestGoFiles) > 0 {
		var pkgFiles []string
		for _, f := range bpkg.GoFiles {
			pkgFiles = append(pkgFiles, filepath.Join(pkgDir, f))
		}
		for _, f := range bpkg.TestGoFiles {
			pkgFiles = append(pkgFiles, filepath.Join(pkgDir, f))
		}
		allEmbeds := append(append([]string{}, bpkg.EmbedPatterns...), bpkg.TestEmbedPatterns...)
		pkgObj := filepath.Join(workTmp, "pkg.a")
		if err := compileArchive(importPath, pkgFiles, sFiles, allEmbeds, testCfgPath, pkgObj); err != nil {
			return 0, false, err
		}
		if err := mergeImportCfgs(testCfgPath, fmt.Sprintf("packagefile %s=%s\n", importPath, pkgObj), testCfgPath); err != nil {
			return 0, false, err
		}
		recompiledTestedPkg = true
	} else if len(bpkg.GoFiles) > 0 && bpkg.Name != "main" {
		// Ensure the package itself is in test.importcfg for external `_test` packages even if
		// modPath wasn't set or pre-compile didn't emit it
		if !strings.Contains(string(baseBytes), "packagefile "+importPath+"=") {
			var pkgFiles []string
			for _, f := range bpkg.GoFiles {
				pkgFiles = append(pkgFiles, filepath.Join(pkgDir, f))
			}
			pkgObj := filepath.Join(workTmp, "pkg.a")
			if err := compileArchive(importPath, pkgFiles, sFiles, bpkg.EmbedPatterns, testCfgPath, pkgObj); err != nil {
				return 0, false, err
			}
			if err := mergeImportCfgs(testCfgPath, fmt.Sprintf("packagefile %s=%s\n", importPath, pkgObj), testCfgPath); err != nil {
				return 0, false, err
			}
		}
	}

	if hasXTest {
		if recompiledTestedPkg {
			if err := recompileStaleLocalDependents(
				ctx, goBin, modRoot, modPath, importPath, testCfgPath, workTmp,
				allTags, useCgo, cgoCC, cgoExtLdFlags, bpkg.XTestImports,
			); err != nil {
				return 0, false, err
			}
		}
		xFiles := make([]string, len(bpkg.XTestGoFiles))
		for i, f := range bpkg.XTestGoFiles {
			xFiles[i] = filepath.Join(pkgDir, f)
		}
		xObj := filepath.Join(workTmp, "xtest.a")
		if err := compileArchive(xtestImp, xFiles, nil, bpkg.XTestEmbedPatterns, testCfgPath, xObj); err != nil {
			return 0, false, err
		}
		if err := mergeImportCfgs(testCfgPath, fmt.Sprintf("packagefile %s=%s\n", xtestImp, xObj), testCfgPath); err != nil {
			return 0, false, err
		}
	}

	intImport := ""
	if len(intDisc.tests) > 0 || len(intDisc.benchmarks) > 0 || intDisc.hasTestMain {
		intImport = importPath
	}
	extImport := ""
	if hasXTest {
		extImport = xtestImp
	}

	tmSrc := generateTestMainSource(importPath, intImport, intDisc, extImport, extDisc)
	tmPath := filepath.Join(workTmp, "testmain.go")
	if err := os.WriteFile(tmPath, []byte(tmSrc), 0o644); err != nil {
		return 0, false, err
	}
	mainObj := filepath.Join(workTmp, "testmain.a")
	if err := compileArchive("main", []string{tmPath}, nil, nil, testCfgPath, mainObj); err != nil {
		return 0, false, err
	}
	return totalFound, true, linkAndRun(mainObj, testCfgPath)
}

// recompileStaleLocalDependents finds any local package Q in `modPath` reachable from
// `xtestImports` that transitively depends on `testedImportPath` (e.g. `foo_test -> foo/sub -> foo`)
// and recompiles ONLY those Qs against the newly compiled test archive of `testedImportPath`
// so `go tool link` never hits a fingerprint mismatch.
func recompileStaleLocalDependents(
	ctx *build.Context,
	goBin, modRoot, modPath, testedImportPath, testCfgPath, workTmp string,
	allTags []string,
	useCgo bool,
	cgoCC, cgoExtLdFlags string,
	xtestImports []string,
) error {
	if modPath == "" || modRoot == "" || len(xtestImports) == 0 {
		return nil
	}
	modPrefix := strings.TrimSuffix(modPath, "/") + "/"
	toRelDir := func(imp string) (string, bool) {
		if imp == modPath {
			return ".", true
		}
		if strings.HasPrefix(imp, modPrefix) {
			return strings.TrimPrefix(imp, modPrefix), true
		}
		return "", false
	}

	// BFS local imports reachable from xtestImports
	localAdj := make(map[string][]string)
	visited := make(map[string]bool)
	var queue []string
	for _, imp := range xtestImports {
		if imp == testedImportPath {
			continue
		}
		if _, ok := toRelDir(imp); ok && !visited[imp] {
			visited[imp] = true
			queue = append(queue, imp)
		}
	}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		rel, ok := toRelDir(cur)
		if !ok {
			continue
		}
		dir := modRoot
		if rel != "." {
			dir = filepath.Join(modRoot, filepath.FromSlash(rel))
		}
		bpkg, err := ctx.ImportDir(dir, 0)
		if err != nil {
			continue
		}
		for _, dep := range bpkg.Imports {
			if dep == testedImportPath {
				localAdj[cur] = append(localAdj[cur], dep)
				continue
			}
			if _, isLocal := toRelDir(dep); isLocal {
				localAdj[cur] = append(localAdj[cur], dep)
				if !visited[dep] {
					visited[dep] = true
					queue = append(queue, dep)
				}
			}
		}
	}

	// Determine which visited local packages transitively reach testedImportPath
	memo := make(map[string]bool)
	inStack := make(map[string]bool)
	var reachesTested func(imp string) bool
	reachesTested = func(imp string) bool {
		if imp == testedImportPath {
			return true
		}
		if v, done := memo[imp]; done {
			return v
		}
		if inStack[imp] {
			return false
		}
		inStack[imp] = true
		found := false
		for _, dep := range localAdj[imp] {
			if reachesTested(dep) {
				found = true
				break
			}
		}
		inStack[imp] = false
		memo[imp] = found
		return found
	}

	staleImps := make(map[string]bool)
	var staleRelDirs []string
	for imp := range visited {
		if reachesTested(imp) {
			staleImps[imp] = true
			if rel, ok := toRelDir(imp); ok {
				staleRelDirs = append(staleRelDirs, rel)
			}
		}
	}
	if len(staleRelDirs) == 0 {
		return nil
	}
	sort.Strings(staleRelDirs)

	// Strip stale packagefile entries from testCfgPath (preserving testedImportPath=pkg.a and all unaffected deps)
	rawCfg, err := os.ReadFile(testCfgPath)
	if err != nil {
		return err
	}
	var keptLines []string
	for _, line := range strings.Split(string(rawCfg), "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "packagefile ") {
			rest := strings.TrimPrefix(trimmed, "packagefile ")
			if eq := strings.IndexByte(rest, '='); eq > 0 && staleImps[rest[:eq]] {
				continue
			}
		}
		if line != "" {
			keptLines = append(keptLines, line)
		}
	}
	strippedCfg := filepath.Join(workTmp, "xdeps-base.importcfg")
	if err := os.WriteFile(strippedCfg, []byte(strings.Join(keptLines, "\n")+"\n"), 0o644); err != nil {
		return err
	}

	xdepsLibDir := filepath.Join(workTmp, "xdeps-lib")
	if _, err := gocompile.Run(gocompile.Options{
		GoBin:           goBin,
		Module:          modPath,
		SrcDir:          modRoot,
		OutLibDir:       xdepsLibDir,
		BaseImportCfg:   strippedCfg,
		Pkgs:            staleRelDirs,
		BuildTags:       allTags,
		EmitDwarf:       false,
		AllowIncomplete: false,
		AllowZero:       true,
		CgoEnabled:      useCgo,
		CC:              cgoCC,
		ExtLdFlags:      cgoExtLdFlags,
	}); err != nil {
		return fmt.Errorf("recompiling local dependents of %s for external tests: %w", testedImportPath, err)
	}
	xdepsCfgBytes, err := os.ReadFile(filepath.Join(xdepsLibDir, "importcfg"))
	if err != nil {
		return err
	}
	return mergeImportCfgs(strippedCfg, string(xdepsCfgBytes), testCfgPath)
}

func generateTestMainSource(importPath, intImport string, intDisc *discoveredTests, extImport string, extDisc *discoveredTests) string {
	var tm strings.Builder
	tm.WriteString("package main\n\nimport (\n")
	tm.WriteString("\t\"os\"\n")
	if intDisc.hasTestMain || extDisc.hasTestMain {
		tm.WriteString("\t\"reflect\"\n")
	}
	tm.WriteString("\t\"testing\"\n")
	tm.WriteString("\t\"testing/internal/testdeps\"\n")
	if intImport != "" {
		fmt.Fprintf(&tm, "\t_testpkg %q\n", intImport)
	}
	if extImport != "" {
		fmt.Fprintf(&tm, "\t_xtestpkg %q\n", extImport)
	}
	tm.WriteString(")\n\n")

	intPrefix := ""
	if intImport != "" {
		intPrefix = "_testpkg."
	}

	tm.WriteString("var _nixpmTests = []testing.InternalTest{\n")
	for _, fn := range intDisc.tests {
		fmt.Fprintf(&tm, "\t{Name: %q, F: %s%s},\n", fn, intPrefix, fn)
	}
	if extImport != "" {
		for _, fn := range extDisc.tests {
			fmt.Fprintf(&tm, "\t{Name: %q, F: _xtestpkg.%s},\n", fn, fn)
		}
	}
	tm.WriteString("}\n\n")

	tm.WriteString("var _nixpmBenchmarks = []testing.InternalBenchmark{\n")
	for _, fn := range intDisc.benchmarks {
		fmt.Fprintf(&tm, "\t{Name: %q, F: %s%s},\n", fn, intPrefix, fn)
	}
	if extImport != "" {
		for _, fn := range extDisc.benchmarks {
			fmt.Fprintf(&tm, "\t{Name: %q, F: _xtestpkg.%s},\n", fn, fn)
		}
	}
	tm.WriteString("}\n\n")

	tm.WriteString("func main() {\n")
	fmt.Fprintf(&tm, "\ttestdeps.ImportPath = %q\n", importPath)
	tm.WriteString("\tm := testing.MainStart(testdeps.TestDeps{}, _nixpmTests, _nixpmBenchmarks, nil, nil)\n")
	if intDisc.hasTestMain {
		fmt.Fprintf(&tm, "\t%sTestMain(m)\n", intPrefix)
		tm.WriteString("\tos.Exit(int(reflect.ValueOf(m).Elem().FieldByName(\"exitCode\").Int()))\n")
	} else if extDisc.hasTestMain && extImport != "" {
		tm.WriteString("\t_xtestpkg.TestMain(m)\n")
		tm.WriteString("\tos.Exit(int(reflect.ValueOf(m).Elem().FieldByName(\"exitCode\").Int()))\n")
	} else {
		tm.WriteString("\tos.Exit(m.Run())\n")
	}
	tm.WriteString("}\n")
	return tm.String()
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
