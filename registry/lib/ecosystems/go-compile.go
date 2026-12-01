package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/build"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

// nixpm-go-compile compiles an entire multi-package Go module hermetically inside
// the Nix sandbox using ONLY Go's raw compiler tools (`go tool compile`, `go tool asm`,
// `go tool pack`) and pre-compiled upstream `/nix/store/*.a` archives via `-importcfg`.
//
// Features:
//   - Multi-package Go modules with intra-module topological sorting
//   - Full Go build tag filtering (go/build with GOOS/GOARCH/CGO_ENABLED=0)
//   - Go assembly (.s) via `go tool asm -gensymabis` + `-asmhdr go_asm.h` + `go tool pack r`
//   - `//go:embed` via `-embedcfg` JSON (including files, globs, directories, and `all:`)
//   - Zero `go get`, zero `GOPROXY`, zero `go.sum`, zero recompilation of upstream deps!

type pkgTask struct {
	importPath string
	relDir     string
	absDir     string
	bpkg       *build.Package
}

type embedCfg struct {
	Patterns map[string][]string `json:"Patterns"`
	Files    map[string]string   `json:"Files"`
}

func main() {
	modPath := flag.String("module", "", "Canonical Go module import path (e.g. github.com/gorilla/mux)")
	srcDir := flag.String("src", ".", "Module source root directory")
	outLibDir := flag.String("out-lib", "", "Output lib directory for compiled .a archives and importcfg")
	baseImportCfg := flag.String("importcfg", "", "Base importcfg containing stdlib + upstream nixpm .a archives")
	goBin := flag.String("go", "go", "Path to pinned go binary")
	pkgsCSV := flag.String("pkgs", "", "Optional comma-separated relative package subdirs to compile (empty = all satisfiable)")
	skipCSV := flag.String("skip", "", "Optional comma-separated relative package subdirs to skip")
	linkMain := flag.String("link-main", "", "Optional relative dir of a `main` package to compile & link")
	linkOut := flag.String("link-out", "", "Output executable path when --link-main is set")
	allowIncomplete := flag.Bool("allow-incomplete", true, "Skip subpackages whose external imports are not in importcfg (e.g. unused tools/examples)")
	flag.Parse()

	if *modPath == "" || *outLibDir == "" || *baseImportCfg == "" {
		fatalf("usage: nixpm-go-compile -module <path> -src <dir> -out-lib <dir> -importcfg <file>")
	}

	absSrc, err := filepath.Abs(*srcDir)
	if err != nil {
		fatalf("abs src: %v", err)
	}
	absOutLib, err := filepath.Abs(*outLibDir)
	if err != nil {
		fatalf("abs out-lib: %v", err)
	}
	if err := os.MkdirAll(absOutLib, 0o755); err != nil {
		fatalf("mkdir out-lib: %v", err)
	}
	goLang := readGoModLang(absSrc)

	// Read base importcfg to know every already-compiled stdlib & upstream package!
	baseBytes, err := os.ReadFile(*baseImportCfg)
	if err != nil {
		fatalf("read importcfg: %v", err)
	}
	available := parseImportCfg(string(baseBytes))
	// `unsafe` is a compiler built-in (never needs an archive entry)
	available["unsafe"] = "<builtin>"

	goBinPath := *goBin
	if strings.Contains(goBinPath, string(os.PathSeparator)) {
		if absGo, err := filepath.Abs(goBinPath); err == nil {
			goBinPath = absGo
		}
	}
	*goBin = goBinPath

	goroot, err := getGoRoot(*goBin)
	if err != nil {
		fatalf("go env GOROOT: %v", err)
	}

	ctx := build.Default
	ctx.GOOS = envOr("GOOS", runtime.GOOS)
	ctx.GOARCH = envOr("GOARCH", runtime.GOARCH)
	ctx.CgoEnabled = false
	ctx.GOROOT = goroot
	ctx.GOPATH = ""
	ctx.UseAllFiles = false
	ctx.BuildTags = splitNonEmpty(os.Getenv("NIXPM_GO_TAGS"), ",")

	onlyPkgs := toSet(splitNonEmpty(*pkgsCSV, ","))
	skipPkgs := toSet(splitNonEmpty(*skipCSV, ","))

	// 1. Discover all Go packages under absSrc (skipping nested go.mod submodules, vendor, testdata)
	discovered, err := discoverPackages(&ctx, absSrc, *modPath, *linkMain != "", onlyPkgs, skipPkgs)
	if err != nil {
		fatalf("discover packages: %v", err)
	}

	// 2. Iteratively compile packages in topological order whenever all their imports are available!
	tmpDir, err := os.MkdirTemp("", "nixpm-go-compile-*")
	if err != nil {
		fatalf("mktemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	workCfgPath := filepath.Join(tmpDir, "work.importcfg")
	if err := os.WriteFile(workCfgPath, baseBytes, 0o644); err != nil {
		fatalf("write work importcfg: %v", err)
	}

	byImport := make(map[string]*pkgTask, len(discovered))
	for _, t := range discovered {
		byImport[t.importPath] = t
	}

	compiled := make(map[string]string) // importPath -> archivePath
	var exportedLines []string

	// Multi-pass topological compilation
	for {
		progressed := false
		// Sort deterministically
		var remaining []*pkgTask
		for _, t := range discovered {
			if _, done := compiled[t.importPath]; !done {
				// Skip `main` packages unless this exact dir is --link-main
				if t.bpkg.Name == "main" && (*linkMain == "" || cleanRel(t.relDir) != cleanRel(*linkMain)) {
					continue
				}
				remaining = append(remaining, t)
			}
		}
		sort.Slice(remaining, func(i, j int) bool { return remaining[i].importPath < remaining[j].importPath })

		for _, t := range remaining {
			if !depsSatisfied(t, available) {
				continue
			}
			isMainTarget := *linkMain != "" && cleanRel(t.relDir) == cleanRel(*linkMain)
			compilePkgPath := t.importPath
			if isMainTarget {
				compilePkgPath = "main"
			}

			archiveName := encodeArchiveName(t.importPath) + ".a"
			archivePath := filepath.Join(absOutLib, archiveName)
			if isMainTarget {
				archivePath = filepath.Join(tmpDir, "main.a")
			}

			if err := compileOne(*goBin, goroot, goLang, tmpDir, workCfgPath, compilePkgPath, t, archivePath); err != nil {
				fatalf("compiling %s: %v", t.importPath, err)
			}

			compiled[t.importPath] = archivePath
			if !isMainTarget {
				available[t.importPath] = archivePath
				line := fmt.Sprintf("packagefile %s=%s\n", t.importPath, archivePath)
				exportedLines = append(exportedLines, line)
				f, err := os.OpenFile(workCfgPath, os.O_APPEND|os.O_WRONLY, 0o644)
				if err != nil {
					fatalf("append workCfg: %v", err)
				}
				_, _ = f.WriteString(line)
				_ = f.Close()
			}
			progressed = true
		}

		if !progressed {
			break
		}
	}

	// If --link-main was requested, verify it compiled and link it now!
	if *linkMain != "" {
		mainImp := joinImport(*modPath, cleanRel(*linkMain))
		mainArchive, ok := compiled[mainImp]
		if !ok {
			// Show missing imports for debugging!
			var missing []string
			if t, exists := byImport[mainImp]; exists {
				missing = findMissingDeps(t, byImport, available, map[string]bool{})
			}
			fatalf("main target %s (%s) could not be compiled; missing imports: %v", *linkMain, mainImp, missing)
		}
		if *linkOut == "" {
			fatalf("--link-out is required with --link-main")
		}
		if err := os.MkdirAll(filepath.Dir(*linkOut), 0o755); err != nil {
			fatalf("mkdir link-out parent: %v", err)
		}
		cmd := exec.Command(*goBin, "tool", "link", "-importcfg", workCfgPath, "-o", *linkOut, mainArchive)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")
		if out, err := cmd.CombinedOutput(); err != nil {
			fatalf("go tool link %s failed: %v\n%s", *linkOut, err, string(out))
		}
		fmt.Printf("nixpm-go-compile: compiled %d local packages and linked %s\n", len(compiled), *linkOut)
		return
	}

	// Check for uncompiled packages if strict mode or explicit -pkgs was specified
	if !*allowIncomplete || len(onlyPkgs) > 0 {
		var uncompiled []string
		for _, t := range discovered {
			if t.bpkg.Name == "main" {
				continue
			}
			if _, ok := compiled[t.importPath]; !ok {
				missing := findMissingDeps(t, byImport, available, map[string]bool{})
				uncompiled = append(uncompiled, fmt.Sprintf("%s (missing: %v)", t.importPath, missing))
			}
		}
		if len(uncompiled) > 0 {
			fatalf("failed to compile %d package(s) in %s:\n  %s", len(uncompiled), *modPath, strings.Join(uncompiled, "\n  "))
		}
	}

	if len(exportedLines) == 0 {
		fatalf("module %s produced 0 compiled library packages", *modPath)
	}

	sort.Strings(exportedLines)
	outCfg := filepath.Join(absOutLib, "importcfg")
	if err := os.WriteFile(outCfg, []byte(strings.Join(exportedLines, "")), 0o644); err != nil {
		fatalf("write out importcfg: %v", err)
	}
}

func discoverPackages(ctx *build.Context, absSrc, modPath string, includeMain bool, onlyPkgs, skipPkgs map[string]bool) ([]*pkgTask, error) {
	var tasks []*pkgTask
	err := filepath.WalkDir(absSrc, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(absSrc, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		base := d.Name()

		if rel != "." {
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") || base == "testdata" || base == "vendor" || base == "node_modules" {
				return filepath.SkipDir
			}
			// Do not cross into nested Go submodules (separate go.mod) unless explicitly requested
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil && len(onlyPkgs) == 0 {
				return filepath.SkipDir
			}
		}
		if skipPkgs[cleanRel(rel)] {
			return filepath.SkipDir
		}
		if len(onlyPkgs) > 0 && !onlyPkgs[cleanRel(rel)] {
			return nil
		}

		bpkg, err := ctx.ImportDir(p, 0)
		if err != nil {
			if _, isNoGo := err.(*build.NoGoError); isNoGo {
				return nil
			}
			// Multiple packages in dir (e.g. build-ignored demo files) -> skip cleanly
			if _, isMulti := err.(*build.MultiplePackageError); isMulti {
				return nil
			}
			return nil
		}
		if len(bpkg.GoFiles) == 0 {
			return nil
		}
		if bpkg.Name == "main" && !includeMain {
			return nil
		}

		imp := joinImport(modPath, cleanRel(rel))
		tasks = append(tasks, &pkgTask{
			importPath: imp,
			relDir:     cleanRel(rel),
			absDir:     p,
			bpkg:       bpkg,
		})
		return nil
	})
	return tasks, err
}

func compileOne(goBin, goroot, goLang, tmpDir, importCfgPath, pkgPath string, t *pkgTask, outArchive string) error {
	pkgWork := filepath.Join(tmpDir, encodeArchiveName(t.importPath))
	if err := os.MkdirAll(pkgWork, 0o755); err != nil {
		return err
	}

	env := append(os.Environ(), "CGO_ENABLED=0", "GOPROXY=off")

	// Prepare optional -embedcfg JSON for //go:embed directives
	var embedCfgPath string
	if len(t.bpkg.EmbedPatterns) > 0 {
		ecfg, err := buildEmbedCfg(t.absDir, t.bpkg.EmbedPatterns)
		if err != nil {
			return fmt.Errorf("embedcfg: %w", err)
		}
		data, err := json.MarshalIndent(ecfg, "", "  ")
		if err != nil {
			return err
		}
		embedCfgPath = filepath.Join(pkgWork, "embedcfg.json")
		if err := os.WriteFile(embedCfgPath, data, 0o644); err != nil {
			return err
		}
	}

	goFiles := make([]string, len(t.bpkg.GoFiles))
	for i, f := range t.bpkg.GoFiles {
		goFiles[i] = filepath.Join(t.absDir, f)
	}
	hasAsm := len(t.bpkg.SFiles) > 0
	sFiles := make([]string, len(t.bpkg.SFiles))
	for i, f := range t.bpkg.SFiles {
		sFiles[i] = filepath.Join(t.absDir, f)
	}

	includeDir := filepath.Join(goroot, "pkg", "include")
	var symabisPath string
	var asmHdrPath string

	if hasAsm {
		symabisPath = filepath.Join(pkgWork, "symabis")
		asmHdrPath = filepath.Join(pkgWork, "go_asm.h")
		// Go's toolchain creates an empty placeholder go_asm.h before -gensymabis
		if err := os.WriteFile(asmHdrPath, nil, 0o644); err != nil {
			return fmt.Errorf("placeholder go_asm.h: %w", err)
		}

		// Step A: `go tool asm -gensymabis`
		asmArgs := []string{
			"tool", "asm",
			"-p", pkgPath,
			"-trimpath", pkgWork + "=>",
			"-I", pkgWork,
			"-I", t.absDir,
			"-I", includeDir,
			"-D", "GOOS_" + envOr("GOOS", runtime.GOOS),
			"-D", "GOARCH_" + envOr("GOARCH", runtime.GOARCH),
			"-gensymabis",
			"-o", symabisPath,
		}
		asmArgs = append(asmArgs, sFiles...)
		if err := runCmd(goBin, asmArgs, t.absDir, env); err != nil {
			return fmt.Errorf("asm -gensymabis: %w", err)
		}
	}

	// Step B: `go tool compile`
	compileArgs := []string{
		"tool", "compile",
		"-p", pkgPath,
		"-pack",
		"-importcfg", importCfgPath,
		"-o", outArchive,
	}
	if goLang != "" {
		compileArgs = append(compileArgs, "-lang="+goLang)
	}
	if !hasAsm {
		compileArgs = append(compileArgs, "-complete")
	} else {
		compileArgs = append(compileArgs, "-symabis", symabisPath, "-asmhdr", asmHdrPath)
	}
	if embedCfgPath != "" {
		compileArgs = append(compileArgs, "-embedcfg", embedCfgPath)
	}
	compileArgs = append(compileArgs, goFiles...)
	if err := runCmd(goBin, compileArgs, t.absDir, env); err != nil {
		return fmt.Errorf("compile: %w", err)
	}

	// Step C: Assemble .s files and pack into the .a archive!
	if hasAsm {
		var objFiles []string
		for idx, sf := range sFiles {
			obj := filepath.Join(pkgWork, fmt.Sprintf("asm_%d.o", idx))
			asmArgs := []string{
				"tool", "asm",
				"-p", pkgPath,
				"-trimpath", pkgWork + "=>",
				"-I", pkgWork,
				"-I", t.absDir,
				"-I", includeDir,
				"-D", "GOOS_" + envOr("GOOS", runtime.GOOS),
				"-D", "GOARCH_" + envOr("GOARCH", runtime.GOARCH),
				"-o", obj,
				sf,
			}
			if err := runCmd(goBin, asmArgs, t.absDir, env); err != nil {
				return fmt.Errorf("asm %s: %w", filepath.Base(sf), err)
			}
			objFiles = append(objFiles, obj)
		}
		packArgs := append([]string{"tool", "pack", "r", outArchive}, objFiles...)
		if err := runCmd(goBin, packArgs, t.absDir, env); err != nil {
			return fmt.Errorf("pack: %w", err)
		}
	}

	return nil
}

func buildEmbedCfg(pkgDir string, patterns []string) (*embedCfg, error) {
	cfg := &embedCfg{
		Patterns: make(map[string][]string),
		Files:    make(map[string]string),
	}
	for _, pat := range patterns {
		includeHidden := false
		rawPat := pat
		if strings.HasPrefix(rawPat, "all:") {
			includeHidden = true
			rawPat = strings.TrimPrefix(rawPat, "all:")
		}
		matches, err := filepath.Glob(filepath.Join(pkgDir, filepath.FromSlash(rawPat)))
		if err != nil {
			return nil, fmt.Errorf("glob %q: %w", pat, err)
		}
		var matchedFiles []string
		for _, m := range matches {
			fi, err := os.Stat(m)
			if err != nil {
				continue
			}
			if !fi.IsDir() {
				rel, _ := filepath.Rel(pkgDir, m)
				rel = filepath.ToSlash(rel)
				matchedFiles = append(matchedFiles, rel)
				cfg.Files[rel] = m
			} else {
				_ = filepath.WalkDir(m, func(p string, d fs.DirEntry, err error) error {
					if err != nil {
						return nil
					}
					name := d.Name()
					if p != m && !includeHidden && (strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_")) {
						if d.IsDir() {
							return filepath.SkipDir
						}
						return nil
					}
					if !d.IsDir() {
						rel, _ := filepath.Rel(pkgDir, p)
						rel = filepath.ToSlash(rel)
						matchedFiles = append(matchedFiles, rel)
						cfg.Files[rel] = p
					}
					return nil
				})
			}
		}
		sort.Strings(matchedFiles)
		cfg.Patterns[pat] = matchedFiles
	}
	return cfg, nil
}

func depsSatisfied(t *pkgTask, available map[string]string) bool {
	for _, imp := range t.bpkg.Imports {
		if imp == "C" || imp == "unsafe" {
			continue
		}
		if _, ok := available[imp]; !ok {
			return false
		}
	}
	return true
}

func findMissingDeps(t *pkgTask, byImport map[string]*pkgTask, available map[string]string, visited map[string]bool) []string {
	if visited[t.importPath] {
		return nil
	}
	visited[t.importPath] = true
	seen := make(map[string]bool)
	var out []string
	for _, imp := range t.bpkg.Imports {
		if imp == "C" || imp == "unsafe" {
			continue
		}
		if _, ok := available[imp]; ok {
			continue
		}
		if sub, isLocal := byImport[imp]; isLocal {
			for _, m := range findMissingDeps(sub, byImport, available, visited) {
				if !seen[m] {
					seen[m] = true
					out = append(out, m)
				}
			}
		} else if !seen[imp] {
			seen[imp] = true
			out = append(out, imp)
		}
	}
	sort.Strings(out)
	return out
}

func runCmd(bin string, args []string, dir string, env []string) error {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%w\n%s", err, strings.TrimSpace(buf.String()))
	}
	return nil
}

func readGoModLang(srcRoot string) string {
	data, err := os.ReadFile(filepath.Join(srcRoot, "go.mod"))
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(string(data), "\n") {
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = line[:idx]
		}
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "go ") {
			ver := strings.Fields(strings.TrimPrefix(line, "go "))
			if len(ver) > 0 {
				parts := strings.Split(ver[0], ".")
				if len(parts) >= 2 {
					return "go" + parts[0] + "." + parts[1]
				}
			}
		}
	}
	return ""
}

func getGoRoot(goBin string) (string, error) {
	out, err := exec.Command(goBin, "env", "GOROOT").Output()
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func parseImportCfg(content string) map[string]string {
	m := make(map[string]string)
	for _, line := range strings.Split(content, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "packagefile ") {
			continue
		}
		rest := strings.TrimPrefix(line, "packagefile ")
		if eq := strings.IndexByte(rest, '='); eq > 0 {
			m[rest[:eq]] = rest[eq+1:]
		}
	}
	return m
}

func encodeArchiveName(imp string) string {
	r := strings.NewReplacer("/", "__", ".", "_d_", ":", "_c_")
	return r.Replace(imp)
}

func joinImport(modPath, rel string) string {
	if rel == "" || rel == "." {
		return modPath
	}
	return path.Join(modPath, rel)
}

func cleanRel(rel string) string {
	rel = strings.TrimPrefix(filepath.ToSlash(rel), "./")
	if rel == "" {
		return "."
	}
	return rel
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func splitNonEmpty(s, sep string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var out []string
	for _, p := range strings.Split(s, sep) {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func toSet(items []string) map[string]bool {
	m := make(map[string]bool, len(items))
	for _, it := range items {
		m[cleanRel(it)] = true
	}
	return m
}

func fatalf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "nixpm-go-compile: "+format+"\n", args...)
	os.Exit(1)
}
