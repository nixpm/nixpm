package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/build"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	"nixpm.dev/nixpm/internal/gocompile"
	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/shim"
)

// cmdGoVendor materializes a zero-copy symlinked Go `vendor/` tree, `vendor/modules.txt`,
// and matching synthetic `go.mod` outside of `.nixpm/` — designed for pure-Nix CI
// derivations (`goEnv.vendor`) and standalone hermetic tooling (`golangci-lint`, `go vet`,
// `go test -mod=vendor`) with byte-for-byte parity with `nixpm install`.
func cmdGoVendor(args []string) error {
	fs := flag.NewFlagSet("go-vendor", flag.ContinueOnError)
	outDir := fs.String("out", "", "Output directory for vendor/, vendor/modules.txt, and synthetic go.mod (required)")
	specPath := fs.String("spec", "", "Path to JSON array of {importPath, version, out, source, packages?} module entries")
	lockfilePath := fs.String("lockfile", "", "Path to nixpm.lock (used together with -paths)")
	pathsPath := fs.String("paths", "", "Path to JSON map {name -> {out, source, importPath?}} for packages in -lockfile")
	modulePath := fs.String("module", "", "Module import path for synthetic go.mod (auto-detected from -src-gomod if omitted)")
	srcGoMod := fs.String("src-gomod", "", "Optional path to project go.mod to preserve module path and local replace directives")
	goVersion := fs.String("go-version", "", "Go minor version (e.g. 1.27; auto-detected from -go if omitted)")
	goBin := fs.String("go", "", "Optional path to pinned go binary for Go version detection")
	if err := fs.Parse(reorderFlags(args, nil)); err != nil {
		return err
	}

	if *outDir == "" {
		return fmt.Errorf("usage: nixpm go-vendor -out <dir> (-spec <json> | -lockfile <nixpm.lock> -paths <json>)")
	}

	var modules []shim.GoVendorModule
	switch {
	case *specPath != "":
		data, err := os.ReadFile(*specPath)
		if err != nil {
			return fmt.Errorf("reading -spec %s: %w", *specPath, err)
		}
		if err := json.Unmarshal(data, &modules); err != nil {
			return fmt.Errorf("parsing -spec %s: %w", *specPath, err)
		}
	case *lockfilePath != "" && *pathsPath != "":
		var err error
		modules, err = loadVendorModulesFromLockAndPaths(*lockfilePath, *pathsPath)
		if err != nil {
			return err
		}
	default:
		return fmt.Errorf("either -spec <json> or both -lockfile <nixpm.lock> and -paths <json> are required")
	}

	res, err := shim.BuildGoVendorTree(shim.GoVendorOptions{
		OutDir:     *outDir,
		Modules:    modules,
		ModulePath: *modulePath,
		SrcGoMod:   *srcGoMod,
		GoVersion:  *goVersion,
		GoBin:      *goBin,
	})
	if err != nil {
		return err
	}
	fmt.Printf("nixpm go-vendor: materialized %d Go module(s) (%d symlinks) -> %s\n",
		res.ModulesCount, res.SymlinksCreated, *outDir)
	return nil
}

type vendorPathEntry struct {
	Out        string   `json:"out"`
	Source     string   `json:"source"`
	ImportPath string   `json:"importPath,omitempty"`
	Packages   []string `json:"packages,omitempty"`
}

func loadVendorModulesFromLockAndPaths(lockfilePath, pathsPath string) ([]shim.GoVendorModule, error) {
	lockBytes, err := os.ReadFile(lockfilePath)
	if err != nil {
		return nil, fmt.Errorf("reading -lockfile %s: %w", lockfilePath, err)
	}
	lf, err := manifest.ParseLockfileBytes(lockBytes)
	if err != nil {
		return nil, fmt.Errorf("parsing -lockfile %s: %w", lockfilePath, err)
	}

	pathBytes, err := os.ReadFile(pathsPath)
	if err != nil {
		return nil, fmt.Errorf("reading -paths %s: %w", pathsPath, err)
	}
	var pathMap map[string]vendorPathEntry
	if err := json.Unmarshal(pathBytes, &pathMap); err != nil {
		return nil, fmt.Errorf("parsing -paths %s: %w", pathsPath, err)
	}

	var modules []shim.GoVendorModule
	for _, pkg := range lf.Packages {
		if pkg.Ecosystem != "go" {
			continue
		}
		pe, ok := pathMap[pkg.Name]
		if !ok {
			pe, ok = pathMap[pkg.ID]
		}
		if !ok {
			return nil, fmt.Errorf("package %q (%s) from %s missing in -paths %s", pkg.Name, pkg.ID, lockfilePath, pathsPath)
		}
		imp := pe.ImportPath
		if imp == "" {
			imp = pkg.Name
			if idx := strings.IndexByte(imp, '#'); idx > 0 {
				imp = imp[:idx]
			}
		}
		modules = append(modules, shim.GoVendorModule{
			ImportPath: imp,
			Version:    pkg.Version,
			SrcDir:     pe.Source,
			OutDir:     pe.Out,
			Packages:   pe.Packages,
		})
	}
	return modules, nil
}

// cmdGoCompile is a standalone sandbox-friendly Go module compiler/linker backed by
// `internal/gocompile`. Unlike a full-module walk, when `-link-main` or `-roots` is set
// it automatically prunes compilation to the reachable local import closure!
func cmdGoCompile(args []string) error {
	fs := flag.NewFlagSet("go-compile", flag.ContinueOnError)
	modPath := fs.String("module", "", "Canonical Go module import path (auto-detected from <src>/go.mod if omitted)")
	srcDir := fs.String("src", ".", "Module source root directory")
	outLibDir := fs.String("out-lib", "", "Output lib directory for compiled .a archives and importcfg")
	baseImportCfg := fs.String("importcfg", "", "Base importcfg containing stdlib + upstream nixpm .a archives")
	goBin := fs.String("go", "go", "Path to pinned go binary")
	pkgsCSV := fs.String("pkgs", "", "Optional comma-separated relative package subdirs to compile")
	rootsCSV := fs.String("roots", "", "Optional comma-separated relative root package dirs to prune reachable closure")
	skipCSV := fs.String("skip", "", "Optional comma-separated relative package subdirs to skip")
	tagsFlag := fs.String("tags", "", "Go build tags (comma- or space-separated)")
	linkMain := fs.String("link-main", "", "Optional relative dir of a `main` package to compile & link")
	linkOut := fs.String("link-out", "", "Output executable path when -link-main is set")
	allowIncomplete := fs.Bool("allow-incomplete", false, "Skip subpackages whose external imports are not in importcfg")
	emitDwarf := fs.Bool("dwarf", false, "Emit DWARF debug info in compiled .a archives")
	linkFlags := fs.String("ldflags", "-s -w", "Flags passed to `go tool link`")
	useCgo := fs.Bool("cgo", false, "Enable CGO_ENABLED=1 during compilation and external C linking")
	extLd := fs.String("extld", "", "External C linker binary passed via -extld when -cgo is enabled")
	extLdFlags := fs.String("extldflags", "", "External C linker flags passed via -extldflags when -cgo is enabled")
	goos := fs.String("goos", "", "Optional GOOS override (defaults to GOOS env or runtime.GOOS)")
	goarch := fs.String("goarch", "", "Optional GOARCH override (defaults to GOARCH env or runtime.GOARCH)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"allow-incomplete": true, "dwarf": true, "cgo": true,
	})); err != nil {
		return err
	}

	if *baseImportCfg == "" {
		return fmt.Errorf("usage: nixpm go-compile -importcfg <file> -src <dir> [-module <path>] [-out-lib <dir>] [-link-main <dir> -link-out <bin>]")
	}

	absSrc, err := filepath.Abs(*srcDir)
	if err != nil {
		return fmt.Errorf("abs -src: %w", err)
	}
	resolvedMod := strings.TrimSpace(*modPath)
	if resolvedMod == "" {
		resolvedMod = readModulePathFromGoMod(absSrc)
	}
	if resolvedMod == "" {
		return fmt.Errorf("-module is required (could not read `module` line from %s/go.mod)", absSrc)
	}

	outLib := *outLibDir
	if outLib == "" {
		tmp, err := os.MkdirTemp("", "nixpm-go-compile-out-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(tmp)
		outLib = tmp
	}

	var stats gocompile.Stats
	_, err = gocompile.Run(gocompile.Options{
		GoBin:           *goBin,
		Module:          resolvedMod,
		SrcDir:          absSrc,
		OutLibDir:       outLib,
		BaseImportCfg:   *baseImportCfg,
		Pkgs:            splitCSV(*pkgsCSV),
		Roots:           splitCSV(*rootsCSV),
		Skip:            splitCSV(*skipCSV),
		BuildTags:       splitTagsFlag(*tagsFlag),
		LinkMain:        *linkMain,
		LinkOut:         *linkOut,
		LinkFlags:       *linkFlags,
		EmitDwarf:       *emitDwarf,
		AllowIncomplete: *allowIncomplete,
		CgoEnabled:      *useCgo,
		CC:              *extLd,
		ExtLdFlags:      *extLdFlags,
		GOOS:            *goos,
		GOARCH:          *goarch,
		Stats:           &stats,
	})
	if err != nil {
		return err
	}
	return nil
}

// cmdGoTest is a standalone sandbox-friendly Go test runner that compiles and runs
// Go unit tests directly against a precompiled `-importcfg` without requiring `.nixpm/`
// and without recompiling any third-party dependencies.
func cmdGoTest(args []string) error {
	fs := flag.NewFlagSet("go-test", flag.ContinueOnError)
	importCfg := fs.String("importcfg", "", "Precompiled deps importcfg file (stdlib + third-party .a archives)")
	srcDir := fs.String("src", ".", "Go module source root directory (may be read-only inside Nix sandbox)")
	modPathFlag := fs.String("module", "", "Go module import path (auto-detected from <src>/go.mod if omitted)")
	goBinFlag := fs.String("go", "go", "Path to pinned go binary")
	ccBinFlag := fs.String("cc", "", "Path to C compiler for -cgo or -race (defaults to $CC)")
	useCgo := fs.Bool("cgo", false, "Enable CGO_ENABLED=1 for compiling and linking tests")
	extLdFlags := fs.String("extldflags", "", "Optional -extldflags for external CGO linking")
	tagsFlag := fs.String("tags", "", "Go build tags (comma- or space-separated)")
	runFlag := fs.String("run", "", "Run only tests matching regexp (-test.run)")
	skipFlag := fs.String("skip", "", "Skip tests matching regexp (-test.skip)")
	timeoutFlag := fs.String("timeout", "", "Test timeout duration (-test.timeout)")
	countFlag := fs.String("count", "", "Run each test N times (-test.count)")
	shortFlag := fs.Bool("short", false, "Enable Go short test mode (-test.short)")
	verboseFlag := fs.Bool("v", false, "Verbose test output (-test.v)")
	raceFlag := fs.Bool("race", false, "Enable Go data race detector (runs offline `go test -race -mod=vendor` using -vendor)")
	vendorDir := fs.String("vendor", "", "Vendor directory containing vendor/ and synthetic go.mod (for -race)")
	jobs := fs.Int("j", 1, "Parallel test package workers (default 1 for deterministic un-interleaved output)")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"cgo": true, "short": true, "v": true, "race": true,
	})); err != nil {
		return err
	}

	start := time.Now()
	absSrc, err := filepath.Abs(*srcDir)
	if err != nil {
		return fmt.Errorf("abs -src: %w", err)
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

	// Merge NIXPM_GO_TAGS with -tags
	var allTags []string
	seenTag := make(map[string]bool)
	for _, t := range append(splitTagsFlag(os.Getenv("NIXPM_GO_TAGS")), goOpts.Tags...) {
		if t != "" && !seenTag[t] {
			seenTag[t] = true
			allTags = append(allTags, t)
		}
	}

	goBin := *goBinFlag
	if strings.Contains(goBin, string(os.PathSeparator)) {
		if absGo, err := filepath.Abs(goBin); err == nil {
			goBin = absGo
		}
	}
	ccBin := *ccBinFlag
	if ccBin == "" {
		ccBin = os.Getenv("CC")
	}

	// Race-detector mode: run pinned `go test -race -mod=vendor` offline in a sandbox-safe workspace
	if goOpts.Race {
		return runStandaloneGoRaceTest(absSrc, goBin, ccBin, *vendorDir, *modPathFlag, allTags, goOpts, start)
	}

	if *importCfg == "" {
		return fmt.Errorf("usage: nixpm go-test -importcfg <file> -src <dir> [-module <path>] [flags] [packages...]")
	}
	absCfg, err := filepath.Abs(*importCfg)
	if err != nil {
		return fmt.Errorf("abs -importcfg: %w", err)
	}

	modPath := strings.TrimSpace(*modPathFlag)
	if modPath == "" {
		modPath = readModulePathFromGoMod(absSrc)
	}

	goroot, err := gocompile.GetGoRoot(goBin)
	if err != nil {
		return fmt.Errorf("detecting GOROOT from %s: %w", goBin, err)
	}

	cgoVal := "0"
	if *useCgo {
		cgoVal = "1"
	}

	tmpDir, err := os.MkdirTemp("", "nixpm-go-test-standalone-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	goCache := os.Getenv("GOCACHE")
	if goCache == "" {
		goCache = filepath.Join(tmpDir, "go-build")
		_ = os.MkdirAll(goCache, 0o755)
	}

	env := append(os.Environ(),
		"GOPROXY=off",
		"GOWORK=off",
		"GOTELEMETRY=off",
		"CGO_ENABLED="+cgoVal,
		"GOROOT="+goroot,
		"GOCACHE="+goCache,
	)
	if *useCgo && ccBin != "" {
		env = append(env, "CC="+ccBin)
	}

	compileTool := gocompile.GoToolBin(goroot, "compile")
	linkTool := gocompile.GoToolBin(goroot, "link")
	asmTool := gocompile.GoToolBin(goroot, "asm")
	packTool := gocompile.GoToolBin(goroot, "pack")

	type goTestDir struct {
		dir        string
		rel        string
		importPath string
		goLang     string
	}
	var testDirs []goTestDir
	seenDirs := make(map[string]bool)
	goLang := gocompile.ReadGoModLang(absSrc)

	_ = filepath.Walk(absSrc, func(p string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		base := filepath.Base(p)
		if info.IsDir() {
			if p != absSrc {
				switch base {
				case ".git", ".nixpm", "vendor", "node_modules", "bin", "testdata":
					return filepath.SkipDir
				}
				if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
					return filepath.SkipDir
				}
				if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if strings.HasSuffix(base, "_test.go") {
			d := filepath.Dir(p)
			if !seenDirs[d] {
				seenDirs[d] = true
				rel, _ := filepath.Rel(absSrc, d)
				relSlash := filepath.ToSlash(rel)
				imp := modPath
				if relSlash != "" && relSlash != "." {
					if imp != "" {
						imp = strings.TrimSuffix(modPath, "/") + "/" + relSlash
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
				})
			}
		}
		return nil
	})

	if len(goOpts.Filters) > 0 {
		var filtered []goTestDir
		for _, td := range testDirs {
			if matchGoTestFilters(absSrc, td.dir, td.rel, td.importPath, goOpts.Filters) {
				filtered = append(filtered, td)
			}
		}
		testDirs = filtered
	}

	if len(testDirs) == 0 {
		fmt.Printf("nixpm go-test: no *_test.go files matched in %s\n", absSrc)
		return nil
	}
	sort.Slice(testDirs, func(i, j int) bool { return testDirs[i].importPath < testDirs[j].importPath })

	ctx := build.Default
	ctx.GOOS = runtime.GOOS
	ctx.GOARCH = runtime.GOARCH
	ctx.CgoEnabled = *useCgo
	ctx.GOROOT = goroot
	ctx.GOPATH = ""
	ctx.UseAllFiles = false
	ctx.BuildTags = allTags

	activeCfg := absCfg

	// Pre-compile ONLY the intra-module sibling library packages reachable by the matched
	// test directories (using BFS discovery so sharded CI checks never compile unrelated packages!).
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
				SrcDir:          absSrc,
				OutLibDir:       modLibDir,
				BaseImportCfg:   activeCfg,
				Roots:           localRoots,
				BuildTags:       allTags,
				EmitDwarf:       false,
				AllowIncomplete: true,
				AllowZero:       true,
				CgoEnabled:      *useCgo,
				CC:              ccBin,
				ExtLdFlags:      *extLdFlags,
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

	workers := *jobs
	if workers < 1 {
		workers = 1
	}

	type pkgRunResult struct {
		importPath string
		funcs      int
		ran        bool
		err        error
	}

	results := make([]pkgRunResult, len(testDirs))
	if workers == 1 || len(testDirs) == 1 {
		for idx, td := range testDirs {
			n, ran, err := runSingleGoTestPkg(
				&ctx, goBin, goroot, compileTool, linkTool, asmTool, packTool,
				activeCfg, absSrc, modPath, td.dir, td.importPath, td.goLang,
				filepath.Join(tmpDir, fmt.Sprintf("pkg-%d", idx)),
				env, allTags, *useCgo, ccBin, *extLdFlags, goOpts,
			)
			results[idx] = pkgRunResult{importPath: td.importPath, funcs: n, ran: ran, err: err}
			if err != nil {
				return fmt.Errorf("go test %s: %w", td.importPath, err)
			}
		}
	} else {
		sem := make(chan struct{}, workers)
		var wg sync.WaitGroup
		for idx, td := range testDirs {
			wg.Add(1)
			go func(i int, item goTestDir) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				localCtx := ctx
				n, ran, err := runSingleGoTestPkg(
					&localCtx, goBin, goroot, compileTool, linkTool, asmTool, packTool,
					activeCfg, absSrc, modPath, item.dir, item.importPath, item.goLang,
					filepath.Join(tmpDir, fmt.Sprintf("pkg-%d", i)),
					env, allTags, *useCgo, ccBin, *extLdFlags, goOpts,
				)
				results[i] = pkgRunResult{importPath: item.importPath, funcs: n, ran: ran, err: err}
			}(idx, td)
		}
		wg.Wait()
	}

	totalFuncs := 0
	ranPkgs := 0
	var errs []string
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, fmt.Sprintf("go test %s: %v", r.importPath, r.err))
			continue
		}
		if r.ran {
			ranPkgs++
			totalFuncs += r.funcs
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "\n"))
	}

	fmt.Printf("nixpm go-test: %d test(s) across %d Go package(s) passed in %s (0 external deps recompiled)\n",
		totalFuncs, ranPkgs, time.Since(start).Round(time.Millisecond))
	return nil
}

func runStandaloneGoRaceTest(absSrc, goBin, ccBin, vendorRoot, modPathFlag string, tags []string, goOpts goTestOptions, start time.Time) error {
	tmpDir, err := os.MkdirTemp("", "nixpm-go-test-race-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmpDir)

	// Inside a Nix sandbox, absSrc is read-only in /nix/store, so create a lightweight
	// writable workspace view using top-level symlinks so we can mount `vendor/` and `go.mod`.
	workDir := filepath.Join(tmpDir, "work")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(absSrc)
	if err != nil {
		return fmt.Errorf("reading -src %s: %w", absSrc, err)
	}
	for _, e := range entries {
		name := e.Name()
		if name == "vendor" && vendorRoot != "" {
			continue
		}
		if err := os.Symlink(filepath.Join(absSrc, name), filepath.Join(workDir, name)); err != nil {
			return err
		}
	}

	hasVendor := false
	synthModFile := ""
	if vendorRoot != "" {
		absVendor, err := filepath.Abs(vendorRoot)
		if err != nil {
			return err
		}
		vSub := filepath.Join(absVendor, "vendor")
		if fileExists(filepath.Join(vSub, "modules.txt")) {
			if err := os.Symlink(vSub, filepath.Join(workDir, "vendor")); err != nil {
				return err
			}
			hasVendor = true
		} else if fileExists(filepath.Join(absVendor, "modules.txt")) {
			if err := os.Symlink(absVendor, filepath.Join(workDir, "vendor")); err != nil {
				return err
			}
			hasVendor = true
		}
		if fileExists(filepath.Join(absVendor, "go.mod")) {
			synthModFile = filepath.Join(absVendor, "go.mod")
		}
	} else if fileExists(filepath.Join(workDir, "vendor", "modules.txt")) {
		hasVendor = true
	}

	if !fileExists(filepath.Join(workDir, "go.mod")) {
		if synthModFile != "" {
			if data, err := os.ReadFile(synthModFile); err == nil {
				_ = os.WriteFile(filepath.Join(workDir, "go.mod"), data, 0o644)
			}
		} else {
			mp := modPathFlag
			if mp == "" {
				mp = "nixpm.local/" + filepath.Base(absSrc)
			}
			_ = os.WriteFile(filepath.Join(workDir, "go.mod"), []byte(fmt.Sprintf("module %s\n\ngo 1.24\n", mp)), 0o644)
		}
	}

	goCache := os.Getenv("GOCACHE")
	if goCache == "" {
		goCache = filepath.Join(tmpDir, "go-build")
		_ = os.MkdirAll(goCache, 0o755)
	}
	goPath := os.Getenv("GOPATH")
	if goPath == "" {
		goPath = filepath.Join(tmpDir, "gopath")
		_ = os.MkdirAll(goPath, 0o755)
	}

	args := []string{"test"}
	if hasVendor {
		args = append(args, "-mod=vendor")
		if synthModFile != "" {
			args = append(args, "-modfile="+synthModFile)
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

	cmd := exec.Command(goBin, args...)
	cmd.Dir = workDir
	env := append(os.Environ(),
		"GOPROXY=off",
		"GOWORK=off",
		"GOTELEMETRY=off",
		"CGO_ENABLED=1",
		"GOCACHE="+goCache,
		"GOPATH="+goPath,
	)
	if ccBin != "" {
		env = append(env, "CC="+ccBin)
	}
	cmd.Env = env
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("go test -race failed: %w", err)
	}
	fmt.Printf("nixpm go-test: race-detector tests passed in %s\n", time.Since(start).Round(time.Millisecond))
	return nil
}
