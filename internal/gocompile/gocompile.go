// Package gocompile compiles multi-package Go modules and links binaries in-process
// by invoking the pinned Go toolchain's raw compiler/assembler/packer/linker binaries
// directly from GOROOT/pkg/tool — zero `go` driver spawns and zero helper subprocess!
package gocompile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/build"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
)

type Stats struct {
	Discovered  int
	Compiled    int
	Cached      int
	LinkSkipped bool
}

type Options struct {
	GoBin           string
	Module          string
	SrcDir          string
	OutLibDir       string
	BaseImportCfg   string
	Pkgs            []string
	Roots           []string // optional relative package dirs to prune discovery to their reachable local import closure
	Skip            []string
	BuildTags       []string
	LinkMain        string
	LinkOut         string
	LinkFlags       string // defaults to "-s -w"
	CacheDir        string // optional content-addressed local .a cache dir (reuses unchanged local packages across builds)
	LinkStampPath   string // optional per-target link stamp file to skip relinking on warm no-op builds
	Stats           *Stats // optional output stats (discovered, compiled, cached, linkSkipped)
	EmitDwarf       bool
	AllowIncomplete bool
	AllowZero       bool   // allow 0 library packages (e.g. pre-compiling intra-module libs before testing a main-only module)
	CgoEnabled      bool   // enable CGO_ENABLED=1 and external C linker when linking
	CC              string // optional C compiler path for -extld when CgoEnabled=true
	ExtLdFlags      string // optional -extldflags for external linking (e.g. -Wl,-rpath,...)
	GOOS            string // optional GOOS override
	GOARCH          string // optional GOARCH override
}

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

func Run(opts Options) (int, error) {
	if opts.Module == "" || opts.OutLibDir == "" || opts.BaseImportCfg == "" {
		return 0, fmt.Errorf("gocompile: Module, OutLibDir, and BaseImportCfg are required")
	}
	if opts.LinkFlags == "" {
		opts.LinkFlags = "-s -w"
	}

	absSrc, err := filepath.Abs(opts.SrcDir)
	if err != nil {
		return 0, fmt.Errorf("abs src: %w", err)
	}
	absOutLib, err := filepath.Abs(opts.OutLibDir)
	if err != nil {
		return 0, fmt.Errorf("abs out-lib: %w", err)
	}
	if err := os.MkdirAll(absOutLib, 0o755); err != nil {
		return 0, fmt.Errorf("mkdir out-lib: %w", err)
	}
	goLang := readGoModLang(absSrc)

	baseBytes, err := os.ReadFile(opts.BaseImportCfg)
	if err != nil {
		return 0, fmt.Errorf("read importcfg: %w", err)
	}
	available := parseImportCfg(string(baseBytes))
	available["unsafe"] = "<builtin>"

	goBinPath := opts.GoBin
	if strings.Contains(goBinPath, string(os.PathSeparator)) {
		if absGo, err := filepath.Abs(goBinPath); err == nil {
			goBinPath = absGo
		}
	}

	goroot, err := getGoRoot(goBinPath)
	if err != nil {
		return 0, fmt.Errorf("detecting GOROOT: %w", err)
	}

	goos := opts.GOOS
	if goos == "" {
		goos = envOr("GOOS", runtime.GOOS)
	}
	goarch := opts.GOARCH
	if goarch == "" {
		goarch = envOr("GOARCH", runtime.GOARCH)
	}
	cgoVal := "0"
	if opts.CgoEnabled {
		cgoVal = "1"
	}

	ctx := build.Default
	ctx.GOOS = goos
	ctx.GOARCH = goarch
	ctx.CgoEnabled = opts.CgoEnabled
	ctx.GOROOT = goroot
	ctx.GOPATH = ""
	ctx.UseAllFiles = false
	var tags []string
	tags = append(tags, splitNonEmpty(os.Getenv("NIXPM_GO_TAGS"), ",")...)
	tags = append(tags, opts.BuildTags...)
	ctx.BuildTags = tags

	onlyPkgs := toSet(opts.Pkgs)
	skipPkgs := toSet(opts.Skip)

	var discovered []*pkgTask
	var bfsRoots []string
	if len(onlyPkgs) == 0 {
		if opts.LinkMain != "" {
			bfsRoots = append(bfsRoots, cleanRel(opts.LinkMain))
		}
		for _, r := range opts.Roots {
			cr := cleanRel(r)
			if cr != "" {
				bfsRoots = append(bfsRoots, cr)
			}
		}
	}
	if len(bfsRoots) > 0 {
		discovered, err = discoverReachablePackages(&ctx, absSrc, opts.Module, opts.LinkMain, bfsRoots, skipPkgs, available)
	} else {
		discovered, err = discoverPackages(&ctx, absSrc, opts.Module, opts.LinkMain != "", onlyPkgs, skipPkgs)
	}
	if err != nil {
		return 0, fmt.Errorf("discover packages: %w", err)
	}

	var stats Stats
	stats.Discovered = len(discovered)

	goBinReal, _ := filepath.EvalSymlinks(goBinPath)
	if goBinReal == "" {
		goBinReal = goBinPath
	}
	baseCfgSum := sha256.Sum256(baseBytes)
	baseCfgHash := hex.EncodeToString(baseCfgSum[:])

	var absCacheDir string
	if opts.CacheDir != "" {
		absCacheDir, err = filepath.Abs(opts.CacheDir)
		if err != nil {
			return 0, fmt.Errorf("abs cache-dir: %w", err)
		}
		if err := os.MkdirAll(absCacheDir, 0o755); err != nil {
			return 0, fmt.Errorf("mkdir cache-dir: %w", err)
		}
	}

	tmpDir, err := os.MkdirTemp("", "nixpm-go-compile-*")
	if err != nil {
		return 0, fmt.Errorf("mktemp: %w", err)
	}
	defer os.RemoveAll(tmpDir)

	workCfgPath := filepath.Join(tmpDir, "work.importcfg")
	if err := os.WriteFile(workCfgPath, baseBytes, 0o644); err != nil {
		return 0, fmt.Errorf("write work importcfg: %w", err)
	}

	byImport := make(map[string]*pkgTask, len(discovered))
	for _, t := range discovered {
		byImport[t.importPath] = t
	}

	compiled := make(map[string]string)
	pkgActionKeys := make(map[string]string, len(discovered))
	var depHashMu sync.Mutex
	depFileHashes := make(map[string]string)
	depKeyFor := func(imp string) string {
		if k, ok := pkgActionKeys[imp]; ok {
			return "local:" + k
		}
		p := available[imp]
		if p == "" || p == "<builtin>" || strings.HasPrefix(p, "/nix/store/") {
			return "store:" + p
		}
		depHashMu.Lock()
		if cached, ok := depFileHashes[p]; ok {
			depHashMu.Unlock()
			return cached
		}
		depHashMu.Unlock()
		h := sha256.New()
		if f, err := os.Open(p); err == nil {
			_, _ = io.Copy(h, f)
			_ = f.Close()
		}
		val := "file:" + hex.EncodeToString(h.Sum(nil))
		depHashMu.Lock()
		depFileHashes[p] = val
		depHashMu.Unlock()
		return val
	}

	var exportedLines []string

	maxWorkers := runtime.GOMAXPROCS(0)
	if maxWorkers < 1 {
		maxWorkers = 1
	}

	type waveResult struct {
		task         *pkgTask
		isMainTarget bool
		archivePath  string
		actionKey    string
		cacheHit     bool
		err          error
	}

	runTask := func(task *pkgTask) waveResult {
		isMainTarget := opts.LinkMain != "" && cleanRel(task.relDir) == cleanRel(opts.LinkMain)
		compilePkgPath := task.importPath
		if isMainTarget {
			compilePkgPath = "main"
		}
		actionKey, keyErr := computePkgActionKey(
			goBinReal, goLang, goos, goarch, cgoVal, opts.EmitDwarf,
			ctx.BuildTags, opts.CC, opts.ExtLdFlags, compilePkgPath, task, depKeyFor,
		)
		if keyErr == nil && absCacheDir != "" {
			cachePath := filepath.Join(absCacheDir, actionKey[:2], actionKey+".a")
			if fi, statErr := os.Stat(cachePath); statErr == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
				return waveResult{
					task:         task,
					isMainTarget: isMainTarget,
					archivePath:  cachePath,
					actionKey:    actionKey,
					cacheHit:     true,
				}
			}
			// Cache miss: compile into temp file in same cache bucket dir and atomically rename!
			bucketDir := filepath.Dir(cachePath)
			if err := os.MkdirAll(bucketDir, 0o755); err == nil {
				tf, tfErr := os.CreateTemp(bucketDir, actionKey+".*.tmp")
				if tfErr == nil {
					tmpArchive := tf.Name()
					_ = tf.Close()
					if err := compileOne(goBinPath, goroot, goLang, goos, goarch, cgoVal, absSrc, opts.Module, opts.EmitDwarf, tmpDir, workCfgPath, compilePkgPath, task, tmpArchive); err != nil {
						_ = os.Remove(tmpArchive)
						return waveResult{task: task, isMainTarget: isMainTarget, actionKey: actionKey, err: err}
					}
					if err := os.Rename(tmpArchive, cachePath); err != nil {
						_ = os.Remove(tmpArchive)
						// Another concurrent build may have won the race
						if fi, statErr := os.Stat(cachePath); statErr == nil && fi.Size() > 0 {
							return waveResult{task: task, isMainTarget: isMainTarget, archivePath: cachePath, actionKey: actionKey}
						}
						return waveResult{task: task, isMainTarget: isMainTarget, actionKey: actionKey, err: err}
					}
					return waveResult{
						task:         task,
						isMainTarget: isMainTarget,
						archivePath:  cachePath,
						actionKey:    actionKey,
					}
				}
			}
		}
		archivePath := filepath.Join(absOutLib, encodeArchiveName(task.importPath)+".a")
		if isMainTarget {
			archivePath = filepath.Join(tmpDir, "main.a")
		}
		err := compileOne(goBinPath, goroot, goLang, goos, goarch, cgoVal, absSrc, opts.Module, opts.EmitDwarf, tmpDir, workCfgPath, compilePkgPath, task, archivePath)
		return waveResult{task: task, isMainTarget: isMainTarget, archivePath: archivePath, actionKey: actionKey, err: err}
	}

	for {
		var ready []*pkgTask
		for _, t := range discovered {
			if _, done := compiled[t.importPath]; done {
				continue
			}
			if t.bpkg.Name == "main" && (opts.LinkMain == "" || cleanRel(t.relDir) != cleanRel(opts.LinkMain)) {
				continue
			}
			if depsSatisfied(t, available) {
				ready = append(ready, t)
			}
		}
		if len(ready) == 0 {
			break
		}
		sort.Slice(ready, func(i, j int) bool { return ready[i].importPath < ready[j].importPath })

		results := make([]waveResult, len(ready))
		if len(ready) == 1 || maxWorkers == 1 {
			for i, t := range ready {
				results[i] = runTask(t)
			}
		} else {
			sem := make(chan struct{}, maxWorkers)
			var wg sync.WaitGroup
			for i, t := range ready {
				wg.Add(1)
				go func(idx int, task *pkgTask) {
					defer wg.Done()
					sem <- struct{}{}
					defer func() { <-sem }()
					results[idx] = runTask(task)
				}(i, t)
			}
			wg.Wait()
		}

		var waveCfgLines strings.Builder
		for _, r := range results {
			if r.err != nil {
				if opts.Stats != nil {
					*opts.Stats = stats
				}
				return len(compiled), fmt.Errorf("compiling %s: %w", r.task.importPath, r.err)
			}
			if r.cacheHit {
				stats.Cached++
			} else {
				stats.Compiled++
			}
			compiled[r.task.importPath] = r.archivePath
			if r.actionKey != "" {
				pkgActionKeys[r.task.importPath] = r.actionKey
			}
			if !r.isMainTarget {
				available[r.task.importPath] = r.archivePath
				line := fmt.Sprintf("packagefile %s=%s\n", r.task.importPath, r.archivePath)
				exportedLines = append(exportedLines, line)
				waveCfgLines.WriteString(line)
			}
		}
		if waveCfgLines.Len() > 0 {
			f, err := os.OpenFile(workCfgPath, os.O_APPEND|os.O_WRONLY, 0o644)
			if err != nil {
				return len(compiled), fmt.Errorf("append workCfg: %w", err)
			}
			_, _ = f.WriteString(waveCfgLines.String())
			_ = f.Close()
		}
	}

	if opts.LinkMain != "" {
		mainImp := joinImport(opts.Module, cleanRel(opts.LinkMain))
		mainArchive, ok := compiled[mainImp]
		if !ok {
			var missing []string
			if t, exists := byImport[mainImp]; exists {
				missing = findMissingDeps(t, byImport, available, map[string]bool{})
			}
			if opts.Stats != nil {
				*opts.Stats = stats
			}
			return len(compiled), fmt.Errorf("main target %s (%s) could not be compiled; missing imports: %v", opts.LinkMain, mainImp, missing)
		}
		if opts.LinkOut == "" {
			return len(compiled), fmt.Errorf("LinkOut is required with LinkMain")
		}

		// Compute per-target link stamp over main's transitive action key + base importcfg + linker flags!
		linkKey := ""
		if opts.LinkStampPath != "" && pkgActionKeys[mainImp] != "" {
			lh := sha256.New()
			_, _ = io.WriteString(lh, "go="+goBinReal+"\n")
			_, _ = io.WriteString(lh, "goos="+goos+"\n")
			_, _ = io.WriteString(lh, "goarch="+goarch+"\n")
			_, _ = io.WriteString(lh, "cgo="+cgoVal+"\n")
			_, _ = io.WriteString(lh, "cc="+opts.CC+"\n")
			_, _ = io.WriteString(lh, "extldflags="+opts.ExtLdFlags+"\n")
			_, _ = io.WriteString(lh, "ldflags="+opts.LinkFlags+"\n")
			_, _ = io.WriteString(lh, "out="+opts.LinkOut+"\n")
			_, _ = io.WriteString(lh, "basecfg="+baseCfgHash+"\n")
			_, _ = io.WriteString(lh, "main="+pkgActionKeys[mainImp]+"\n")
			linkKey = hex.EncodeToString(lh.Sum(nil))
			if stats.Compiled == 0 {
				if fi, statErr := os.Stat(opts.LinkOut); statErr == nil && fi.Mode().IsRegular() && fi.Size() > 0 {
					if prev, err := os.ReadFile(opts.LinkStampPath); err == nil && strings.TrimSpace(string(prev)) == linkKey {
						stats.LinkSkipped = true
						if opts.Stats != nil {
							*opts.Stats = stats
						}
						return len(compiled), nil
					}
				}
			}
		}

		if err := os.MkdirAll(filepath.Dir(opts.LinkOut), 0o755); err != nil {
			return len(compiled), fmt.Errorf("mkdir link-out parent: %w", err)
		}
		linkArgs := []string{"-buildid=", "-importcfg", workCfgPath}
		for _, f := range SplitShellArgs(opts.LinkFlags) {
			linkArgs = append(linkArgs, f)
		}
		if opts.CgoEnabled {
			if opts.CC != "" {
				linkArgs = append(linkArgs, "-extld", opts.CC)
			}
			if opts.ExtLdFlags != "" {
				linkArgs = append(linkArgs, "-extldflags", opts.ExtLdFlags)
			}
		}
		linkArgs = append(linkArgs, "-o", opts.LinkOut, mainArchive)
		linkBin := goToolBin(goroot, "link")
		var cmd *exec.Cmd
		if linkBin != "" {
			cmd = exec.Command(linkBin, linkArgs...)
		} else {
			cmd = exec.Command(goBinPath, append([]string{"tool", "link"}, linkArgs...)...)
		}
		cmd.Env = append(os.Environ(), "CGO_ENABLED="+cgoVal, "GOOS="+goos, "GOARCH="+goarch, "GOPROXY=off", "GOTELEMETRY=off", "GOROOT="+goroot)
		if opts.CC != "" {
			cmd.Env = append(cmd.Env, "CC="+opts.CC)
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			if opts.Stats != nil {
				*opts.Stats = stats
			}
			return len(compiled), fmt.Errorf("go tool link %s failed: %w\n%s", opts.LinkOut, err, string(out))
		}
		if linkKey != "" && opts.LinkStampPath != "" {
			_ = os.MkdirAll(filepath.Dir(opts.LinkStampPath), 0o755)
			_ = os.WriteFile(opts.LinkStampPath, []byte(linkKey+"\n"), 0o644)
		}
		if opts.Stats != nil {
			*opts.Stats = stats
		}
		return len(compiled), nil
	}

	if opts.Stats != nil {
		*opts.Stats = stats
	}

	if !opts.AllowIncomplete || len(onlyPkgs) > 0 {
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
			return len(compiled), fmt.Errorf("failed to compile %d package(s) in %s:\n  %s", len(uncompiled), opts.Module, strings.Join(uncompiled, "\n  "))
		}
	}

	if len(exportedLines) == 0 && !opts.AllowZero {
		return 0, fmt.Errorf("module %s produced 0 compiled library packages", opts.Module)
	}

	sort.Strings(exportedLines)
	if err := os.WriteFile(filepath.Join(absOutLib, "importcfg"), []byte(strings.Join(exportedLines, "")), 0o644); err != nil {
		return len(compiled), fmt.Errorf("write out importcfg: %w", err)
	}
	return len(compiled), nil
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
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") || base == "testdata" || base == "vendor" || base == "node_modules" || base == "bin" {
				return filepath.SkipDir
			}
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
			return nil
		}
		if len(bpkg.GoFiles) == 0 {
			return nil
		}
		if bpkg.Name == "main" && !includeMain {
			return nil
		}
		tasks = append(tasks, &pkgTask{
			importPath: joinImport(modPath, cleanRel(rel)),
			relDir:     cleanRel(rel),
			absDir:     p,
			bpkg:       bpkg,
		})
		return nil
	})
	return tasks, err
}

// discoverReachablePackages performs a fast BFS starting from `roots` and inspects ONLY
// local packages transitively imported within `modPath` — avoiding walking/compiling hundreds
// of unrelated packages in large single-module Go monorepos!
func discoverReachablePackages(
	ctx *build.Context,
	absSrc, modPath, linkMain string,
	roots []string,
	skipPkgs map[string]bool,
	available map[string]string,
) ([]*pkgTask, error) {
	isSkipped := func(rel string) bool {
		if len(skipPkgs) == 0 {
			return false
		}
		if skipPkgs[rel] {
			return true
		}
		cur := rel
		for cur != "." && cur != "" {
			if skipPkgs[cur] {
				return true
			}
			next := path.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
		return false
	}

	hasNestedGoMod := func(rel string) bool {
		if rel == "." || rel == "" {
			return false
		}
		cur := rel
		for cur != "." && cur != "" {
			if _, err := os.Stat(filepath.Join(absSrc, filepath.FromSlash(cur), "go.mod")); err == nil {
				return true
			}
			next := path.Dir(cur)
			if next == cur {
				break
			}
			cur = next
		}
		return false
	}

	linkMainRel := ""
	if linkMain != "" {
		linkMainRel = cleanRel(linkMain)
	}

	visited := make(map[string]bool, len(roots)*4)
	queue := make([]string, 0, len(roots)*4)
	for _, r := range roots {
		cr := cleanRel(r)
		if !visited[cr] {
			visited[cr] = true
			queue = append(queue, cr)
		}
	}

	var tasks []*pkgTask
	for len(queue) > 0 {
		rel := queue[0]
		queue = queue[1:]

		if isSkipped(rel) || hasNestedGoMod(rel) {
			continue
		}
		absDir := absSrc
		if rel != "." {
			absDir = filepath.Join(absSrc, filepath.FromSlash(rel))
		}
		fi, err := os.Stat(absDir)
		if err != nil || !fi.IsDir() {
			continue
		}
		bpkg, err := ctx.ImportDir(absDir, 0)
		if err != nil || len(bpkg.GoFiles) == 0 {
			continue
		}
		if bpkg.Name == "main" && (linkMainRel == "" || rel != linkMainRel) {
			continue
		}
		impPath := joinImport(modPath, rel)
		tasks = append(tasks, &pkgTask{
			importPath: impPath,
			relDir:     rel,
			absDir:     absDir,
			bpkg:       bpkg,
		})

		for _, imp := range bpkg.Imports {
			if _, ok := available[imp]; ok {
				continue
			}
			var childRel string
			if imp == modPath {
				childRel = "."
			} else if strings.HasPrefix(imp, modPath+"/") {
				childRel = cleanRel(strings.TrimPrefix(imp, modPath+"/"))
			} else {
				continue
			}
			if !visited[childRel] {
				visited[childRel] = true
				queue = append(queue, childRel)
			}
		}
	}
	return tasks, nil
}

// computePkgActionKey computes a deterministic SHA-256 cache key for a single local Go package
// from toolchain/build flags, all source/asm/header/embed file contents, and direct dependency keys.
func computePkgActionKey(
	goBinReal, goLang, goos, goarch, cgoVal string,
	emitDwarf bool,
	buildTags []string,
	cc, extLdFlags, compilePkgPath string,
	t *pkgTask,
	depKeyFor func(imp string) string,
) (string, error) {
	h := sha256.New()
	writeKV := func(k, v string) {
		_, _ = io.WriteString(h, k)
		_, _ = io.WriteString(h, "=")
		_, _ = io.WriteString(h, v)
		_, _ = io.WriteString(h, "\n")
	}
	writeKV("v", "gocompile-cache-v1")
	writeKV("go", goBinReal)
	writeKV("lang", goLang)
	writeKV("goos", goos)
	writeKV("goarch", goarch)
	writeKV("cgo", cgoVal)
	writeKV("dwarf", fmt.Sprintf("%v", emitDwarf))
	writeKV("tags", strings.Join(buildTags, ","))
	writeKV("pkgpath", compilePkgPath)
	writeKV("imp", t.importPath)

	// Collect all input files of this package (Go, asm, headers, C/C++, syso, embeds)
	fileSet := make(map[string]bool)
	addFiles := func(list []string) {
		for _, f := range list {
			if f != "" {
				fileSet[f] = true
			}
		}
	}
	addFiles(t.bpkg.GoFiles)
	addFiles(t.bpkg.CgoFiles)
	addFiles(t.bpkg.SFiles)
	addFiles(t.bpkg.HFiles)
	addFiles(t.bpkg.CFiles)
	addFiles(t.bpkg.CXXFiles)
	addFiles(t.bpkg.MFiles)
	addFiles(t.bpkg.FFiles)
	addFiles(t.bpkg.SwigFiles)
	addFiles(t.bpkg.SwigCXXFiles)
	addFiles(t.bpkg.SysoFiles)

	if len(t.bpkg.CgoFiles) > 0 {
		writeKV("cc", cc)
		writeKV("extldflags", extLdFlags)
		writeKV("cgo_cflags", strings.Join(t.bpkg.CgoCFLAGS, " ")+"|"+os.Getenv("CGO_CFLAGS"))
		writeKV("cgo_ldflags", strings.Join(t.bpkg.CgoLDFLAGS, " ")+"|"+os.Getenv("CGO_LDFLAGS"))
	}

	if len(t.bpkg.EmbedPatterns) > 0 {
		ecfg, err := buildEmbedCfg(t.absDir, t.bpkg.EmbedPatterns)
		if err != nil {
			return "", err
		}
		pats := make([]string, 0, len(ecfg.Patterns))
		for pat := range ecfg.Patterns {
			pats = append(pats, pat)
		}
		sort.Strings(pats)
		for _, pat := range pats {
			writeKV("embedpat:"+pat, strings.Join(ecfg.Patterns[pat], ","))
		}
		for rel := range ecfg.Files {
			fileSet[filepath.FromSlash(rel)] = true
		}
	}

	files := make([]string, 0, len(fileSet))
	for f := range fileSet {
		files = append(files, f)
	}
	sort.Strings(files)
	for _, rel := range files {
		_, _ = io.WriteString(h, "file:")
		_, _ = io.WriteString(h, filepath.ToSlash(rel))
		_, _ = io.WriteString(h, "\x00")
		f, err := os.Open(filepath.Join(t.absDir, rel))
		if err != nil {
			return "", err
		}
		_, cpErr := io.Copy(h, f)
		_ = f.Close()
		if cpErr != nil {
			return "", cpErr
		}
		_, _ = io.WriteString(h, "\n")
	}

	imps := append([]string(nil), t.bpkg.Imports...)
	sort.Strings(imps)
	for _, imp := range imps {
		if imp == "unsafe" || imp == "C" {
			writeKV("imp:"+imp, "<builtin>")
			continue
		}
		writeKV("imp:"+imp, depKeyFor(imp))
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func compileOne(goBin, goroot, goLang, goos, goarch, cgoVal, absSrc, modPath string, emitDwarf bool, tmpDir, importCfgPath, pkgPath string, t *pkgTask, outArchive string) error {
	pkgWork := filepath.Join(tmpDir, encodeArchiveName(t.importPath))
	if err := os.MkdirAll(pkgWork, 0o755); err != nil {
		return err
	}

	env := append(os.Environ(), "CGO_ENABLED="+cgoVal, "GOOS="+goos, "GOARCH="+goarch, "GOPROXY=off", "GOTELEMETRY=off", "GOROOT="+goroot)

	var embedCfgPath string
	if len(t.bpkg.EmbedPatterns) > 0 {
		ecfg, err := buildEmbedCfg(t.absDir, t.bpkg.EmbedPatterns)
		if err != nil {
			return fmt.Errorf("embedcfg: %w", err)
		}
		data, err := json.Marshal(ecfg)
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
	var symabisPath, asmHdrPath string

	if hasAsm {
		symabisPath = filepath.Join(pkgWork, "symabis")
		asmHdrPath = filepath.Join(pkgWork, "go_asm.h")
		if err := os.WriteFile(asmHdrPath, nil, 0o644); err != nil {
			return fmt.Errorf("placeholder go_asm.h: %w", err)
		}
		asmArgs := []string{
			"-p", pkgPath,
			"-trimpath", pkgWork + "=>",
			"-I", pkgWork,
			"-I", t.absDir,
			"-I", includeDir,
			"-D", "GOOS_" + goos,
			"-D", "GOARCH_" + goarch,
			"-gensymabis",
			"-o", symabisPath,
		}
		asmArgs = append(asmArgs, sFiles...)
		if err := runGoTool(goroot, goBin, "asm", asmArgs, t.absDir, env); err != nil {
			return fmt.Errorf("asm -gensymabis: %w", err)
		}
	}

	compileArgs := []string{
		"-p", pkgPath,
		"-pack",
		"-trimpath", absSrc + "=>" + modPath,
		"-importcfg", importCfgPath,
		"-o", outArchive,
	}
	if !emitDwarf {
		compileArgs = append(compileArgs, "-dwarf=false")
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
	if err := runGoTool(goroot, goBin, "compile", compileArgs, t.absDir, env); err != nil {
		return fmt.Errorf("compile: %w", err)
	}

	if hasAsm {
		var objFiles []string
		for idx, sf := range sFiles {
			obj := filepath.Join(pkgWork, fmt.Sprintf("asm_%d.o", idx))
			asmArgs := []string{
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
			if err := runGoTool(goroot, goBin, "asm", asmArgs, t.absDir, env); err != nil {
				return fmt.Errorf("asm %s: %w", filepath.Base(sf), err)
			}
			objFiles = append(objFiles, obj)
		}
		packArgs := append([]string{"r", outArchive}, objFiles...)
		if err := runGoTool(goroot, goBin, "pack", packArgs, t.absDir, env); err != nil {
			return fmt.Errorf("pack: %w", err)
		}
	}
	return nil
}

func buildEmbedCfg(pkgDir string, patterns []string) (*embedCfg, error) {
	cfg := &embedCfg{
		Patterns: make(map[string][]string, len(patterns)),
		Files:    make(map[string]string),
	}
	for _, pat := range patterns {
		includeHidden := false
		cleanPat := pat
		if strings.HasPrefix(cleanPat, "all:") {
			includeHidden = true
			cleanPat = strings.TrimPrefix(cleanPat, "all:")
		}
		matches, err := filepath.Glob(filepath.Join(pkgDir, filepath.FromSlash(cleanPat)))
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

// GoToolBin resolves the direct path to a Go compiler tool (compile, link, asm, pack)
// under <GOROOT>/pkg/tool/<GOOS>_<GOARCH>/, avoiding the `go tool` driver overhead.
func GoToolBin(goroot, tool string) string {
	return goToolBin(goroot, tool)
}

// GetGoRoot resolves the GOROOT directory directly from a Go binary symlink path
// without spawning `go env GOROOT` when possible.
func GetGoRoot(goBin string) (string, error) {
	return getGoRoot(goBin)
}

func goToolBin(goroot, tool string) string {
	p := filepath.Join(goroot, "pkg", "tool", runtime.GOOS+"_"+runtime.GOARCH, tool)
	if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
		return p
	}
	return ""
}

func runGoTool(goroot, goBin, tool string, args []string, dir string, env []string) error {
	if direct := goToolBin(goroot, tool); direct != "" {
		return runCmd(direct, args, dir, env)
	}
	return runCmd(goBin, append([]string{"tool", tool}, args...), dir, env)
}

func runCmd(bin string, args []string, dir string, env []string) error {
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("%s %s: %w\n%s", filepath.Base(bin), strings.Join(args, " "), err, string(out))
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
	if realGo, err := filepath.EvalSymlinks(goBin); err == nil {
		base := filepath.Dir(filepath.Dir(realGo))
		for _, cand := range []string{base, filepath.Join(base, "share", "go")} {
			if _, err := os.Stat(filepath.Join(cand, "pkg", "tool", runtime.GOOS+"_"+runtime.GOARCH, "compile")); err == nil {
				return cand, nil
			}
		}
	}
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
	return strings.NewReplacer("/", "__", ".", "_d_", ":", "_c_").Replace(imp)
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

// WriteEmbedCfg builds and writes a Go `-embedcfg` JSON file for pkgDir + patterns.
func WriteEmbedCfg(pkgDir string, patterns []string, outPath string) error {
	ecfg, err := buildEmbedCfg(pkgDir, patterns)
	if err != nil {
		return err
	}
	data, err := json.Marshal(ecfg)
	if err != nil {
		return err
	}
	return os.WriteFile(outPath, data, 0o644)
}

// ReadGoModLang returns the `-lang=goX.Y` string parsed from go.mod in srcDir, or "".
func ReadGoModLang(srcDir string) string {
	return readGoModLang(srcDir)
}

// SplitShellArgs splits a flag string like `-s -w -X 'main.ver=1.0 2'` respecting single/double quotes.
func SplitShellArgs(s string) []string {
	var args []string
	var cur strings.Builder
	inSingle, inDouble, escaped, hasToken := false, false, false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		if escaped {
			cur.WriteByte(c)
			escaped = false
			hasToken = true
			continue
		}
		if c == '\\' && !inSingle {
			escaped = true
			continue
		}
		if c == '\'' && !inDouble {
			inSingle = !inSingle
			hasToken = true
			continue
		}
		if c == '"' && !inSingle {
			inDouble = !inDouble
			hasToken = true
			continue
		}
		if (c == ' ' || c == '\t' || c == '\n' || c == '\r') && !inSingle && !inDouble {
			if hasToken {
				args = append(args, cur.String())
				cur.Reset()
				hasToken = false
			}
			continue
		}
		cur.WriteByte(c)
		hasToken = true
	}
	if hasToken {
		args = append(args, cur.String())
	}
	return args
}
