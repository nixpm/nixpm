package cli

import (
	"encoding/json"
	"flag"
	"fmt"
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

func cmdBuild(args []string) error {
	fs := flag.NewFlagSet("build", flag.ContinueOnError)
	onlyJS := fs.Bool("js", false, "Build only the JS/TS target")
	onlyGo := fs.Bool("go", false, "Build only the Go target")
	onlyRust := fs.Bool("rust", false, "Build only the Rust target")
	appFlag := fs.String("app", "", "Build ONLY the specified monorepo app(s), comma-separated")
	affected := fs.Bool("affected", false, "Build ONLY monorepo apps affected by git changes")
	baseRef := fs.String("base", "HEAD", "Git base ref for --affected (e.g. origin/main)")
	allApps := fs.Bool("all", false, "Build all monorepo apps even when running inside an app subdirectory")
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

	// Multi-app monorepo mode ([apps.<name>])
	targetApps, _, err := resolveTargetAppsWithAffected(m, dir, *appFlag, *affected, *baseRef, *allApps)
	if err != nil {
		return err
	}
	if *affected && len(targetApps) == 0 {
		fmt.Printf("nixpm build: no apps affected (base=%s) — nothing to build.\n", *baseRef)
		return nil
	}
	if len(targetApps) > 0 {
		return runAppsConcurrently(targetApps, *jobs, func(app *manifest.AppConfig) error {
			return buildAppTarget(dir, m, app)
		})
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
		if err := buildJSWith(dir, m.JSWorkDir(dir), filepath.Join(dir, shim.NixpmDir), m.Build.JS, m.Workspace.JS, ""); err != nil {
			return err
		}
		builtAny = true
	}

	if (!explicit && m.Build.Go.Entry != "") || *onlyGo {
		if m.Build.Go.Entry == "" {
			return fmt.Errorf("[build.go].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildGoWith(dir, m.GoWorkDir(dir), filepath.Join(dir, shim.NixpmDir), m.Project.Name, m.Build.Go, m.Workspace.Go, ""); err != nil {
			return err
		}
		builtAny = true
	}

	if (!explicit && m.Build.Rust.Entry != "") || *onlyRust {
		if m.Build.Rust.Entry == "" {
			return fmt.Errorf("[build.rust].entry is not configured in %s", manifest.ManifestFilename)
		}
		if err := buildRustWith(dir, m.RustWorkDir(dir), filepath.Join(dir, shim.NixpmDir), m.Project.Name, m.Build.Rust, m.Workspace.Rust, ""); err != nil {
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
		jws, err := m.JSWorkspaceForApp(app)
		if err != nil {
			return err
		}
		if err := buildJSWith(projectDir, appDir, shimDir, app.Build.JS, jws, app.Name); err != nil {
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

func buildJSWith(projectDir, workDir, nixpmDir string, cfg manifest.JSBuildConfig, wsMembers []manifest.JSWorkspaceMember, appLabel string) error {
	start := time.Now()
	binDir := filepath.Join(nixpmDir, "bin")
	tag := "js"
	if cfg.TypeScript {
		tag = "js/ts"
	}
	if appLabel != "" {
		tag = appLabel + ":" + tag
	}

	wsBuilt, wsCached := 0, 0
	if len(wsMembers) > 0 {
		var err error
		wsBuilt, wsCached, err = buildJSWorkspace(projectDir, nixpmDir, binDir, wsMembers)
		if err != nil {
			return err
		}
	}

	if cfg.TypeScript {
		tscBin := filepath.Join(binDir, "tsc")
		tscReal, _ := filepath.EvalSymlinks(tscBin)
		outDir := cfg.OutDir
		if outDir == "" {
			outDir = "dist"
		}
		outEntry := filepath.Join(workDir, outDir, strings.TrimSuffix(filepath.Base(cfg.Entry), ".ts")+".js")
		stampPath := filepath.Join(nixpmDir, "build-stamps", "js.hash")
		nmHash := hashNodeModulesLinks(filepath.Join(nixpmDir, "js", "node_modules"))
		appFP, fpErr := computeWorkspaceFingerprint(workDir,
			"tsc="+tscReal,
			"entry="+cfg.Entry,
			"out="+outDir,
			"nm="+nmHash,
			fmt.Sprintf("wsBuilt=%d", wsBuilt),
		)
		if fpErr == nil && wsBuilt == 0 {
			if _, statErr := os.Stat(outEntry); statErr == nil {
				if prev, err := os.ReadFile(stampPath); err == nil && strings.TrimSpace(string(prev)) == appFP {
					wsNote := formatWSCacheNote(wsBuilt, wsCached, "JS workspace pkgs")
					fmt.Printf("nixpm build [%s]: up to date (100%% cached) in %s%s\n", tag, time.Since(start).Round(time.Millisecond), wsNote)
					return nil
				}
			}
		}

		tsconfig := filepath.Join(workDir, "tsconfig.json")
		var cmd *exec.Cmd
		if _, err := os.Stat(tsconfig); err == nil {
			cmd = exec.Command(tscBin, "-p", tsconfig)
		} else {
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
		if fpErr == nil {
			_ = os.MkdirAll(filepath.Dir(stampPath), 0o755)
			_ = os.WriteFile(stampPath, []byte(appFP+"\n"), 0o644)
		}
		wsNote := formatWSCacheNote(wsBuilt, wsCached, "JS workspace pkgs")
		fmt.Printf("nixpm build [%s]: type-checked & compiled via pinned tsc in %s%s\n", tag, time.Since(start).Round(time.Millisecond), wsNote)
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
	wsNote := formatWSCacheNote(wsBuilt, wsCached, "JS workspace pkgs")
	fmt.Printf("nixpm build [%s]: verified %s via pinned node in %s%s\n", tag, cfg.Entry, time.Since(start).Round(time.Millisecond), wsNote)
	return nil
}

func formatWSCacheNote(rebuilt, cached int, unit string) string {
	total := rebuilt + cached
	if total == 0 {
		return ""
	}
	if cached > 0 && rebuilt == 0 {
		return fmt.Sprintf(" (%d %s: 100%% cached)", total, unit)
	}
	if cached > 0 {
		return fmt.Sprintf(" (%d %s: %d rebuilt, %d cached)", total, unit, rebuilt, cached)
	}
	return fmt.Sprintf(" (%d %s)", total, unit)
}

func buildJSWorkspace(projectDir, nixpmDir, binDir string, members []manifest.JSWorkspaceMember) (int, int, error) {
	ordered, err := topoSortJSWorkspace(members)
	if err != nil {
		return 0, 0, err
	}
	tscBin := filepath.Join(binDir, "tsc")
	nmDir := filepath.Join(nixpmDir, "js", "node_modules")
	nmHash := hashNodeModulesLinks(nmDir)

	rebuilt, cached := 0, 0
	depHashes := make(map[string]string, len(ordered))

	for _, mem := range ordered {
		pkgDir := filepath.Join(projectDir, mem.Path)
		extra := []string{"name=" + mem.Name, "entry=" + mem.Entry, "out=" + mem.OutDir, "nm=" + nmHash}
		if mem.TypeScript {
			extra = append(extra, "ts=true")
		}
		for _, dep := range mem.Deps {
			extra = append(extra, "dep:"+dep+"="+depHashes[dep])
		}
		fp, err := computeWorkspaceFingerprint(pkgDir, extra...)
		if err != nil {
			return 0, 0, fmt.Errorf("[workspace.js].%s fingerprint: %w", mem.Name, err)
		}
		depHashes[mem.Name] = fp

		if !mem.TypeScript {
			// Ensure minimal package.json exists if needed for ESM resolution
			pkgJSON := filepath.Join(pkgDir, "package.json")
			if _, err := os.Stat(pkgJSON); err != nil {
				entry := mem.Entry
				if entry == "" {
					entry = "index.mjs"
				}
				content := fmt.Sprintf("{\"name\":%q,\"type\":\"module\",\"main\":\"./%s\",\"exports\":{\".\":{\"import\":\"./%s\",\"default\":\"./%s\"}}}\n",
					mem.Name, entry, entry, entry)
				_ = os.WriteFile(pkgJSON, []byte(content), 0o644)
			}
			cached++
			continue
		}

		outDirRel := mem.OutDir
		if outDirRel == "" {
			outDirRel = "dist"
		}
		outDir := filepath.Join(pkgDir, outDirRel)
		stampPath := filepath.Join(outDir, ".nixpm-ws-hash")
		if existing, err := os.ReadFile(stampPath); err == nil && strings.TrimSpace(string(existing)) == fp {
			cached++
			continue
		}

		// Link workspace package's node_modules -> app's isolated node_modules so tsc sees external + sibling deps
		wsNM := filepath.Join(pkgDir, "node_modules")
		if fi, err := os.Lstat(wsNM); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(wsNM)
		}
		if _, err := os.Lstat(wsNM); err != nil {
			if relNM, err := filepath.Rel(pkgDir, nmDir); err == nil {
				_ = os.Symlink(relNM, wsNM)
			}
		}

		_ = os.RemoveAll(outDir)
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			return 0, 0, err
		}

		entry := mem.Entry
		if entry == "" {
			if _, err := os.Stat(filepath.Join(pkgDir, "src", "index.ts")); err == nil {
				entry = "src/index.ts"
			} else {
				entry = "index.ts"
			}
		}
		tsconfig := filepath.Join(pkgDir, "tsconfig.json")
		var cmd *exec.Cmd
		if _, err := os.Stat(tsconfig); err == nil {
			cmd = exec.Command(tscBin, "-p", tsconfig)
		} else {
			cmd = exec.Command(tscBin,
				"--target", "ES2022",
				"--module", "ESNext",
				"--moduleResolution", "bundler",
				"--declaration",
				"--strict",
				"--skipLibCheck",
				"--outDir", outDir,
				filepath.Join(pkgDir, entry),
			)
		}
		cmd.Dir = pkgDir
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		if err := cmd.Run(); err != nil {
			return 0, 0, fmt.Errorf("[workspace.js] compiling %s (%s): %w", mem.Name, mem.Path, err)
		}

		// Write package.json inside outDir with "types" FIRST so tsc & node resolve cleanly!
		baseJS := strings.TrimSuffix(filepath.Base(entry), ".ts") + ".js"
		baseDTS := strings.TrimSuffix(filepath.Base(entry), ".ts") + ".d.ts"
		pkgJSON := fmt.Sprintf("{\"name\":%q,\"type\":\"module\",\"main\":\"./%s\",\"types\":\"./%s\",\"exports\":{\".\":{\"types\":\"./%s\",\"import\":\"./%s\",\"default\":\"./%s\"}}}\n",
			mem.Name, baseJS, baseDTS, baseDTS, baseJS, baseJS)
		if err := os.WriteFile(filepath.Join(outDir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
			return 0, 0, err
		}
		_ = os.WriteFile(stampPath, []byte(fp+"\n"), 0o644)
		rebuilt++
	}
	return rebuilt, cached, nil
}

func topoSortJSWorkspace(members []manifest.JSWorkspaceMember) ([]manifest.JSWorkspaceMember, error) {
	byName := make(map[string]manifest.JSWorkspaceMember, len(members))
	for _, m := range members {
		byName[m.Name] = m
	}
	state := make(map[string]int, len(members))
	var out []manifest.JSWorkspaceMember
	var visit func(name string) error
	visit = func(name string) error {
		switch state[name] {
		case 2:
			return nil
		case 1:
			return fmt.Errorf("[workspace.js]: cyclic package dependency involving %q", name)
		}
		state[name] = 1
		mem := byName[name]
		for _, dep := range mem.Deps {
			if _, ok := byName[dep]; !ok {
				return fmt.Errorf("[workspace.js].%s depends on unknown JS workspace package %q", name, dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		state[name] = 2
		out = append(out, mem)
		return nil
	}
	for _, m := range members {
		if err := visit(m.Name); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func loadGoCgoMeta(nixpmDir string) shim.GoCgoMeta {
	var meta shim.GoCgoMeta
	if data, err := os.ReadFile(filepath.Join(nixpmDir, "go", "cgo.json")); err == nil {
		_ = json.Unmarshal(data, &meta)
	}
	return meta
}

func resolveGoCgoSettings(nixpmDir string, cfg manifest.GoBuildConfig) (bool, string, string) {
	meta := loadGoCgoMeta(nixpmDir)
	useCgo := cfg.CgoEnabled || meta.HasCgoDep
	if !useCgo {
		return false, "", ""
	}
	cc := ""
	for _, cand := range []string{
		filepath.Join(nixpmDir, "bin", "go-cc"),
		filepath.Join(nixpmDir, "bin", "cc"),
	} {
		if fileExists(cand) {
			if realCC, err := filepath.EvalSymlinks(cand); err == nil {
				cc = realCC
			} else {
				cc = cand
			}
			break
		}
	}
	var ldParts []string
	for _, d := range meta.NativeLibDirs {
		ldParts = append(ldParts, "-L"+d, "-Wl,-rpath,"+d)
	}
	for _, l := range meta.NativeLibs {
		ldParts = append(ldParts, "-l"+l)
	}
	return true, cc, strings.Join(ldParts, " ")
}

func selectGoImportCfg(nixpmDir string, useCgo bool) string {
	if useCgo {
		cgoCfg := filepath.Join(nixpmDir, "go", "importcfg.cgo.compile")
		if fileExists(cgoCfg) {
			return cgoCfg
		}
	}
	return filepath.Join(nixpmDir, "go", "importcfg.compile")
}

func buildGoWith(projectDir, workDir, nixpmDir, defaultBinName string, cfg manifest.GoBuildConfig, wsMembers []manifest.GoWorkspaceMember, appLabel string) error {
	start := time.Now()
	goBin := filepath.Join(nixpmDir, "bin", "go")
	goCompileBin := filepath.Join(nixpmDir, "bin", "nixpm-go-compile")

	useCgo, cgoCC, cgoExtLdFlags := resolveGoCgoSettings(nixpmDir, cfg)
	compileCfg := selectGoImportCfg(nixpmDir, useCgo)
	linkCfg := compileCfg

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

	cgoVal := "0"
	if useCgo {
		cgoVal = "1"
	}
	env := append(os.Environ(), "GOPROXY=off", "CGO_ENABLED="+cgoVal)
	if useCgo && cgoCC != "" {
		env = append(env, "CC="+cgoCC)
	}

	// Compile ONLY the local [workspace.go] submodules needed by this target in topological order!
	activeCompileCfg := compileCfg
	activeLinkCfg := linkCfg
	var rootSkipDirs []string
	wsRebuilt, wsCached := 0, 0
	if len(wsMembers) > 0 {
		var err error
		activeCompileCfg, rootSkipDirs, wsRebuilt, wsCached, err = buildGoWorkspace(projectDir, workDir, nixpmDir, goBin, goCompileBin, compileCfg, wsMembers, env)
		if err != nil {
			return err
		}
		activeLinkCfg = activeCompileCfg
	}

	linkFlags := "-s -w"
	if strings.TrimSpace(cfg.LDFlags) != "" {
		linkFlags = "-s -w " + strings.TrimSpace(cfg.LDFlags)
	}

	// Multi-package Go build IN-PROCESS (invokes GOROOT/pkg/tool/{compile,asm,pack,link}
	// directly — zero `nixpm-go-compile` subprocess and zero `go` driver spawns!).
	// Prunes discovery & compilation strictly to `cfg.Entry`'s reachable import closure,
	// caches compiled local `.a` archives by content hash in `.nixpm/go/pkg-cache`, and
	// uses a per-target link stamp so warm no-op builds skip linking in ~5ms even in
	// large multi-hundred-package single-module Go monorepos!
	if cfg.Module != "" {
		var stats gocompile.Stats
		pkgCacheDir := filepath.Join(nixpmDir, "go", "pkg-cache")
		linkStamp := filepath.Join(nixpmDir, "build-stamps", "go-"+safeCacheKey(outRel+"__"+cfg.Entry)+".hash")
		if _, err := gocompile.Run(gocompile.Options{
			GoBin:           goBin,
			Module:          cfg.Module,
			SrcDir:          workDir,
			OutLibDir:       objDir,
			BaseImportCfg:   activeCompileCfg,
			Skip:            rootSkipDirs,
			BuildTags:       cfg.Tags,
			LinkMain:        cfg.Entry,
			LinkOut:         outPath,
			LinkFlags:       linkFlags,
			CacheDir:        pkgCacheDir,
			LinkStampPath:   linkStamp,
			Stats:           &stats,
			EmitDwarf:       false,
			AllowIncomplete: true,
			CgoEnabled:      useCgo,
			CC:              cgoCC,
			ExtLdFlags:      cgoExtLdFlags,
		}); err != nil {
			hint := ""
			if idx := strings.Index(err.Error(), "missing imports: ["); idx >= 0 {
				rest := err.Error()[idx+len("missing imports: ["):]
				if end := strings.IndexByte(rest, ']'); end > 0 {
					hint = formatGoClusterHint(nixpmDir, strings.Fields(rest[:end]))
				}
			}
			return fmt.Errorf("go build failed: %w%s", err, hint)
		}
		wsNote := formatWSCacheNote(wsRebuilt, wsCached, "workspace modules")
		if stats.LinkSkipped && wsRebuilt == 0 {
			fmt.Printf("nixpm build [%s]: up to date -> %s (100%% cached) in %s%s\n",
				tag, outRel, time.Since(start).Round(time.Millisecond), wsNote)
			return nil
		}
		localNote := ""
		if stats.Cached > 0 {
			localNote = fmt.Sprintf(", %d local compiled, %d local cached", stats.Compiled, stats.Cached)
		}
		fmt.Printf("nixpm build [%s]: compiled & linked -> %s in %s (0 external deps recompiled%s)%s\n",
			tag, outRel, time.Since(start).Round(time.Millisecond), localNote, wsNote)
		return nil
	}

	// Incremental stamp for single-file/no-module Go builds
	goReal, _ := filepath.EvalSymlinks(goBin)
	goStampPath := filepath.Join(nixpmDir, "build-stamps", "go-"+safeCacheKey(outRel+"__"+cfg.Entry)+".hash")
	goAppFP, goFPErr := computeWorkspaceFingerprint(workDir,
		"go="+goReal,
		"mod="+cfg.Module,
		"entry="+cfg.Entry,
		"out="+outPath,
		"tags="+strings.Join(cfg.Tags, ","),
		"ldflags="+linkFlags,
		"cgo="+cgoVal,
		"cfg="+hashFileBytes(activeCompileCfg),
		"skip="+strings.Join(rootSkipDirs, ","),
	)
	if goFPErr == nil && wsRebuilt == 0 {
		if _, statErr := os.Stat(outPath); statErr == nil {
			if prev, err := os.ReadFile(goStampPath); err == nil && strings.TrimSpace(string(prev)) == goAppFP {
				wsNote := formatWSCacheNote(wsRebuilt, wsCached, "workspace modules")
				fmt.Printf("nixpm build [%s]: up to date -> %s (100%% cached) in %s%s\n",
					tag, outRel, time.Since(start).Round(time.Millisecond), wsNote)
				return nil
			}
		}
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

	linkCmdArgs := []string{"tool", "link", "-buildid=", "-importcfg", activeLinkCfg}
	for _, f := range gocompile.SplitShellArgs(linkFlags) {
		linkCmdArgs = append(linkCmdArgs, f)
	}
	if useCgo {
		if cgoCC != "" {
			linkCmdArgs = append(linkCmdArgs, "-extld", cgoCC)
		}
		if cgoExtLdFlags != "" {
			linkCmdArgs = append(linkCmdArgs, "-extldflags", cgoExtLdFlags)
		}
	}
	linkCmdArgs = append(linkCmdArgs, "-o", outPath, mainObj)
	c2 := exec.Command(goBin, linkCmdArgs...)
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
// using the content-hashed `.nixpm/ws-cache/go/` incremental cache so unchanged local
// modules skip recompilation completely!
func buildGoWorkspace(
	projectDir, workDir, nixpmDir, goBin, goCompileBin, baseImportCfg string,
	members []manifest.GoWorkspaceMember,
	env []string,
) (string, []string, int, int, error) {
	ordered, err := topoSortGoWorkspace(members)
	if err != nil {
		return "", nil, 0, 0, err
	}

	wsRoot := filepath.Join(nixpmDir, "go", "workspace")
	if err := os.MkdirAll(wsRoot, 0o755); err != nil {
		return "", nil, 0, 0, err
	}

	baseBytes, err := os.ReadFile(baseImportCfg)
	if err != nil {
		return "", nil, 0, 0, err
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
		return "", nil, 0, 0, err
	}

	goRealPath, _ := filepath.EvalSymlinks(goBin)
	rebuilt, cached := 0, 0
	var rootSkipDirs []string

	for _, mem := range ordered {
		modDir := mem.Path
		if !filepath.IsAbs(modDir) {
			modDir = filepath.Join(projectDir, modDir)
		}
		relFromWork, relErr := filepath.Rel(workDir, modDir)
		if relErr == nil && !strings.HasPrefix(relFromWork, "..") && relFromWork != "." {
			rootSkipDirs = append(rootSkipDirs, filepath.ToSlash(relFromWork))
		}

		cfgHash := hashFileBytes(workCfgPath)
		fp, err := computeWorkspaceFingerprint(modDir,
			"mod="+mem.Module,
			"skip="+strings.Join(mem.Skip, ","),
			"go="+goRealPath,
			"cfg="+cfgHash,
		)
		if err != nil {
			return "", nil, 0, 0, fmt.Errorf("[workspace.go].%s fingerprint: %w", mem.Module, err)
		}

		outLib := wsCacheEntryDir(projectDir, "go", mem.Module, fp)
		unlock := lockWSCacheEntry(outLib)
		cachedCfgPath := filepath.Join(outLib, "importcfg")
		if _, err := os.Stat(cachedCfgPath); err == nil {
			cached++
		} else {
			_ = os.RemoveAll(outLib)
			if err := os.MkdirAll(outLib, 0o755); err != nil {
				unlock()
				return "", nil, 0, 0, err
			}
			if _, err := gocompile.Run(gocompile.Options{
				GoBin:           goBin,
				Module:          mem.Module,
				SrcDir:          modDir,
				OutLibDir:       outLib,
				BaseImportCfg:   workCfgPath,
				Skip:            mem.Skip,
				EmitDwarf:       false,
				AllowIncomplete: true,
			}); err != nil {
				_ = os.RemoveAll(outLib)
				unlock()
				return "", nil, 0, 0, fmt.Errorf("[workspace.go] building %s (%s): %w", mem.Module, mem.Path, err)
			}
			rebuilt++
		}
		unlock()

		modCfg, err := os.ReadFile(cachedCfgPath)
		if err != nil {
			return "", nil, 0, 0, fmt.Errorf("[workspace.go] reading compiled importcfg for %s: %w", mem.Module, err)
		}
		f, err := os.OpenFile(workCfgPath, os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return "", nil, 0, 0, err
		}
		_, wErr := f.Write(modCfg)
		_ = f.Close()
		if wErr != nil {
			return "", nil, 0, 0, wErr
		}
	}

	return workCfgPath, rootSkipDirs, rebuilt, cached, nil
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
	wsRebuilt, wsCached := 0, 0
	if len(wsMembers) > 0 {
		wsArgs, rebuilt, cached, err := buildRustWorkspace(projectDir, nixpmDir, rustcBin, argsFile, edition, cfg.OptLevel, wsMembers)
		if err != nil {
			return err
		}
		wsRebuilt, wsCached = rebuilt, cached
		rustcArgs = append(rustcArgs, wsArgs...)
	}

	if cfg.OptLevel != "" {
		rustcArgs = append(rustcArgs, "-C", "opt-level="+cfg.OptLevel)
	}
	if cfg.CrateName != "" {
		rustcArgs = append(rustcArgs, "--crate-name", cfg.CrateName)
	}
	rustcArgs = append(rustcArgs, filepath.Join(workDir, cfg.Entry), "-o", outPath)

	// Incremental root Rust build stamp: skip recompiling & relinking when sources + args are unchanged!
	rustcReal, _ := filepath.EvalSymlinks(rustcBin)
	rsStampPath := filepath.Join(nixpmDir, "build-stamps", "rust.hash")
	rsAppFP, rsFPErr := computeWorkspaceFingerprint(workDir,
		"rustc="+rustcReal,
		"args="+hashFileBytes(argsFile),
		"flags="+strings.Join(rustcArgs, "\x00"),
	)
	if rsFPErr == nil && wsRebuilt == 0 {
		if _, statErr := os.Stat(outPath); statErr == nil {
			if prev, err := os.ReadFile(rsStampPath); err == nil && strings.TrimSpace(string(prev)) == rsAppFP {
				wsNote := formatWSCacheNote(wsRebuilt, wsCached, "workspace crates")
				fmt.Printf("nixpm build [%s]: up to date -> %s (100%% cached) in %s%s\n",
					tag, outRel, time.Since(start).Round(time.Millisecond), wsNote)
				return nil
			}
		}
	}

	cmd := exec.Command(rustcBin, rustcArgs...)
	cmd.Dir = workDir
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("rustc build failed: %w", err)
	}
	if rsFPErr == nil {
		_ = os.MkdirAll(filepath.Dir(rsStampPath), 0o755)
		_ = os.WriteFile(rsStampPath, []byte(rsAppFP+"\n"), 0o644)
	}

	wsNote := formatWSCacheNote(wsRebuilt, wsCached, "workspace crates")
	fmt.Printf("nixpm build [%s]: compiled & linked -> %s in %s (0 external crates recompiled)%s\n",
		tag, outRel, time.Since(start).Round(time.Millisecond), wsNote)
	return nil
}

// buildRustWorkspace compiles local Rust library/proc-macro crates declared under
// [workspace.rust] in topological order using the content-hashed `.nixpm/ws-cache/rust/`
// incremental cache, returning the extra rustc flags for downstream targets.
func buildRustWorkspace(
	projectDir, nixpmDir, rustcBin, baseArgsFile, defaultEdition, defaultOptLevel string,
	members []manifest.RustWorkspaceMember,
) ([]string, int, int, error) {
	ordered, err := topoSortRustWorkspace(members)
	if err != nil {
		return nil, 0, 0, err
	}

	wsDir := filepath.Join(nixpmDir, "rust", "workspace")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		return nil, 0, 0, err
	}

	rustcReal, _ := filepath.EvalSymlinks(rustcBin)
	baseArgsHash := hashFileBytes(baseArgsFile)

	artifacts := make(map[string]string, len(ordered))
	depHashes := make(map[string]string, len(ordered))
	rebuilt, cached := 0, 0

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
		crateDir := filepath.Join(projectDir, mem.Path)
		entryPath := filepath.Join(crateDir, entry)

		ext := ".rlib"
		if ct == "proc-macro" {
			ext = ".so"
		}

		extra := []string{
			"crate=" + crateIdent,
			"type=" + ct,
			"ed=" + ed,
			"opt=" + defaultOptLevel,
			"feats=" + strings.Join(mem.Features, ","),
			"rustc=" + rustcReal,
			"args=" + baseArgsHash,
		}
		for _, dep := range mem.Deps {
			depIdent := strings.ReplaceAll(dep, "-", "_")
			extra = append(extra, "dep:"+depIdent+"="+depHashes[depIdent])
		}
		fp, err := computeWorkspaceFingerprint(crateDir, extra...)
		if err != nil {
			return nil, 0, 0, fmt.Errorf("[workspace.rust].%s fingerprint: %w", mem.Name, err)
		}
		depHashes[crateIdent] = fp

		cacheDir := wsCacheEntryDir(projectDir, "rust", crateIdent, fp)
		unlock := lockWSCacheEntry(cacheDir)
		cachedArt := filepath.Join(cacheDir, "lib"+crateIdent+ext)
		wsArt := filepath.Join(wsDir, "lib"+crateIdent+ext)

		if _, err := os.Stat(cachedArt); err == nil {
			cached++
		} else {
			_ = os.RemoveAll(cacheDir)
			if err := os.MkdirAll(cacheDir, 0o755); err != nil {
				unlock()
				return nil, 0, 0, err
			}
			args := []string{
				"@" + baseArgsFile,
				"--crate-name", crateIdent,
				"--crate-type", ct,
				"--edition", ed,
				"-L", "dependency=" + wsDir,
				"--out-dir", cacheDir,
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
					unlock()
					return nil, 0, 0, fmt.Errorf("[workspace.rust].%s: missing compiled artifact for workspace dep %q", mem.Name, dep)
				}
				args = append(args, "--extern", fmt.Sprintf("%s=%s", depIdent, art))
			}
			args = append(args, entryPath)

			cmd := exec.Command(rustcBin, args...)
			cmd.Dir = projectDir
			cmd.Stdout = os.Stdout
			cmd.Stderr = os.Stderr
			if err := cmd.Run(); err != nil {
				_ = os.RemoveAll(cacheDir)
				unlock()
				return nil, 0, 0, fmt.Errorf("[workspace.rust] compiling %s (%s): %w", mem.Name, entryPath, err)
			}
			if _, err := os.Stat(cachedArt); err != nil {
				unlock()
				return nil, 0, 0, fmt.Errorf("[workspace.rust] expected compiled artifact %s not found: %w", cachedArt, err)
			}
			rebuilt++
		}
		unlock()

		// Zero-copy symlink from wsDir -> content-addressed cache artifact!
		_ = os.Remove(wsArt)
		if err := os.Symlink(cachedArt, wsArt); err != nil {
			return nil, 0, 0, err
		}
		artifacts[crateIdent] = wsArt
	}

	extraArgs := []string{"-L", "dependency=" + wsDir}
	for _, mem := range ordered {
		crateIdent := strings.ReplaceAll(mem.Name, "-", "_")
		extraArgs = append(extraArgs, "--extern", fmt.Sprintf("%s=%s", crateIdent, artifacts[crateIdent]))
	}
	return extraArgs, rebuilt, cached, nil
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
		jws, err := m.JSWorkspaceForApp(app)
		if err != nil {
			return err
		}
		if buildCfg.JS.TypeScript || len(jws) > 0 {
			if err := buildJSWith(projectDir, workDir, nixpmDir, buildCfg.JS, jws, appLabel); err != nil {
				return err
			}
			if buildCfg.JS.TypeScript {
				outDir := buildCfg.JS.OutDir
				if outDir == "" {
					outDir = "dist"
				}
				base := strings.TrimSuffix(filepath.Base(buildCfg.JS.Entry), ".ts") + ".js"
				entry = filepath.Join(workDir, outDir, base)
			}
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
	env := buildShimEnv(nixpmDir)
	argv := append([]string{binary}, args...)
	return replaceProcessWithExec(dir, binary, argv, env)
}

func buildShimEnv(nixpmDir string) []string {
	env := os.Environ()
	binDir := filepath.Join(nixpmDir, "bin")
	loaderPath := filepath.Join(nixpmDir, "js", "nixpm-loader.mjs")
	v8CacheDir := shim.DefaultV8CacheDir(nixpmDir)
	useJSFastLoader := false
	if os.Getenv("NIXPM_NO_FAST_LOADER") != "1" {
		if _, err := os.Stat(loaderPath); err == nil {
			useJSFastLoader = true
			_ = os.MkdirAll(v8CacheDir, 0o755)
		}
	}
	importFlag := "--import=file://" + filepath.ToSlash(loaderPath)

	updated := make([]string, 0, len(env)+10)
	pathSet := false
	nodeOptsSet := false
	compileCacheSet := false
	ccSet := false
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "PATH="):
			updated = append(updated, "PATH="+binDir+":"+strings.TrimPrefix(kv, "PATH="))
			pathSet = true
		case useJSFastLoader && strings.HasPrefix(kv, "NODE_OPTIONS="):
			cur := strings.TrimPrefix(kv, "NODE_OPTIONS=")
			if !strings.Contains(cur, importFlag) {
				if cur != "" {
					cur = cur + " " + importFlag
				} else {
					cur = importFlag
				}
			}
			updated = append(updated, "NODE_OPTIONS="+cur)
			nodeOptsSet = true
		case strings.HasPrefix(kv, "NODE_COMPILE_CACHE="):
			updated = append(updated, kv)
			compileCacheSet = true
		case strings.HasPrefix(kv, "CC="):
			updated = append(updated, kv)
			ccSet = true
		default:
			updated = append(updated, kv)
		}
	}
	if !pathSet {
		updated = append(updated, "PATH="+binDir)
	}
	if useJSFastLoader {
		if !nodeOptsSet {
			updated = append(updated, "NODE_OPTIONS="+importFlag)
		}
		if !compileCacheSet {
			updated = append(updated, "NODE_COMPILE_CACHE="+v8CacheDir)
		}
	}
	cgoVal := "0"
	if loadGoCgoMeta(nixpmDir).HasCgoDep || fileExists(filepath.Join(nixpmDir, "go", "importcfg.cgo.compile")) {
		cgoVal = "1"
	}
	if !ccSet {
		goCCPath := filepath.Join(binDir, "go-cc")
		if fileExists(goCCPath) {
			updated = append(updated, "CC="+goCCPath)
		}
	}
	updated = append(updated,
		"NIXPM_ROOT="+nixpmDir,
		"GOPROXY=off",
		"GOWORK=off",
		"CGO_ENABLED="+cgoVal,
		"NIXPM_RUSTC_ARGS="+filepath.Join(nixpmDir, "rust", "rustc.args"),
		"NIXPM_GO_IMPORTCFG="+filepath.Join(nixpmDir, "go", "importcfg.compile"),
		"NIXPM_GO_LINKCFG="+filepath.Join(nixpmDir, "go", "importcfg.link"),
	)
	if synthMod := resolveGoVendorModfile(nixpmDir); synthMod != "" {
		goFlagsSet := false
		for i, kv := range updated {
			if strings.HasPrefix(kv, "GOFLAGS=") {
				cur := strings.TrimPrefix(kv, "GOFLAGS=")
				if !strings.Contains(cur, "-modfile=") {
					if cur != "" {
						cur += " "
					}
					cur += "-modfile=" + synthMod
				}
				updated[i] = "GOFLAGS=" + cur
				goFlagsSet = true
				break
			}
		}
		if !goFlagsSet {
			updated = append(updated, "GOFLAGS=-modfile="+synthMod)
		}
	}
	return updated
}

// resolveGoVendorModfile returns `.nixpm/.../go/go.mod` when the Go project has both a
// root `go.mod` and a vendored `vendor/modules.txt`, so offline `-mod=vendor` commands
// (`go vet`, `go test -race`) stay consistent with all transitive vendored dependencies.
func resolveGoVendorModfile(nixpmDir string) string {
	synthMod := filepath.Join(nixpmDir, "go", "go.mod")
	if !fileExists(synthMod) {
		return ""
	}
	workDir := filepath.Dir(nixpmDir)
	if wdBytes, err := os.ReadFile(filepath.Join(nixpmDir, "go", "go.workdir")); err == nil {
		if s := strings.TrimSpace(string(wdBytes)); s != "" {
			workDir = s
		}
	}
	if !fileExists(filepath.Join(workDir, "go.mod")) {
		return ""
	}
	if !fileExists(filepath.Join(workDir, "vendor", "modules.txt")) {
		return ""
	}
	return synthMod
}
