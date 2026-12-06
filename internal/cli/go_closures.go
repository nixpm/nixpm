package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"go/build"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
)

const goClosuresSchema = "nixpm.go-closures/v1"

// GoClosuresGraph is written by `nixpm go-closures` and consumed by `nixpm.lib.go.scopeSrc`
// so each service binary in a Go monorepo only depends on its own reachable local packages
// and //go:embed assets in Nix CI.
type GoClosuresGraph struct {
	Schema    string              `json:"schema"`
	Module    string              `json:"module"`
	Targets   map[string][]string `json:"targets"`
	EmbedDirs map[string][]string `json:"embedDirs,omitempty"`
}

func cmdGoClosures(args []string) error {
	fsFlag := flag.NewFlagSet("go-closures", flag.ContinueOnError)
	srcFlag := fsFlag.String("src", "", "Go module root directory (defaults to [build.go].dir / [go].dir or '.')")
	modFlag := fsFlag.String("module", "", "Go module import path (auto-detected from <src>/go.mod if omitted)")
	tagsFlag := fsFlag.String("tags", "", "Additional Go build tags to include (comma- or space-separated)")
	outFlag := fsFlag.String("out", "", "Output JSON file path (prints to stdout if omitted)")
	checkFlag := fsFlag.Bool("check", false, "Verify -out file is up to date without modifying it (for CI drift checks)")
	includeTest := fsFlag.Bool("include-tests", false, "Also include local packages imported only by *_test.go files")
	if err := fsFlag.Parse(reorderFlags(args, map[string]bool{
		"check": true, "include-tests": true,
	})); err != nil {
		return err
	}

	srcDir := strings.TrimSpace(*srcFlag)
	modPath := strings.TrimSpace(*modFlag)
	if srcDir == "" {
		if projDir, err := findProjectDir(); err == nil {
			if m, err := manifest.Load(projDir); err == nil {
				srcDir = m.GoWorkDir(projDir)
				if modPath == "" {
					modPath = m.Build.Go.Module
				}
			}
		}
		if srcDir == "" {
			srcDir = "."
		}
	}

	graph, err := ComputeGoClosures(srcDir, modPath, splitTagsFlag(*tagsFlag), fsFlag.Args(), *includeTest)
	if err != nil {
		return err
	}

	formatted, err := marshalGoClosuresJSON(graph)
	if err != nil {
		return err
	}

	if *checkFlag {
		if *outFlag == "" {
			return fmt.Errorf("--check requires -out <path>")
		}
		existing, err := os.ReadFile(*outFlag)
		if err != nil {
			return fmt.Errorf("reading %s: %w (run 'nixpm go-closures -src %s -out %s')", *outFlag, err, srcDir, *outFlag)
		}
		if !bytes.Equal(existing, formatted) {
			return fmt.Errorf("%s is out of date — regenerate with: nixpm go-closures -src %s -out %s", *outFlag, srcDir, *outFlag)
		}
		fmt.Printf("nixpm go-closures: OK (%s is up to date: %d target(s))\n", *outFlag, len(graph.Targets))
		return nil
	}

	if *outFlag == "" {
		_, err = os.Stdout.Write(formatted)
		return err
	}
	if err := os.MkdirAll(filepath.Dir(*outFlag), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(*outFlag, formatted, 0o644); err != nil {
		return err
	}
	fmt.Printf("nixpm go-closures: wrote %d target closure(s) -> %s\n", len(graph.Targets), *outFlag)
	return nil
}

// ComputeGoClosures computes exact transitive local package closures and //go:embed
// asset directories across all 4 supported Nix platforms (linux/darwin x amd64/arm64)
// so one generated JSON file accurately serves both native macOS and Linux container builds.
func ComputeGoClosures(srcDir, modPath string, extraTags, explicitTargets []string, includeTests bool) (*GoClosuresGraph, error) {
	absSrc, err := filepath.Abs(srcDir)
	if err != nil {
		return nil, fmt.Errorf("abs src: %w", err)
	}
	if modPath == "" {
		modPath = readModulePathFromGoMod(absSrc)
	}
	if modPath == "" {
		return nil, fmt.Errorf("could not determine Go module path from %s/go.mod (pass -module)", absSrc)
	}

	type pkgInfo struct {
		relDir    string
		isMain    bool
		localDeps map[string]bool
		embedDirs map[string]bool
	}

	pkgs := make(map[string]*pkgInfo)

	// Union imports & embed patterns across all 4 supported Nix target platforms (both CGO=1 and CGO=0)
	// so platform-specific local packages (e.g. *_linux.go vs *_darwin.go) are never missed!
	platforms := [][2]string{
		{"linux", "amd64"},
		{"linux", "arm64"},
		{"darwin", "amd64"},
		{"darwin", "arm64"},
	}

	modPrefix := strings.TrimSuffix(modPath, "/") + "/"
	toLocalRel := func(imp string) (string, bool) {
		if imp == modPath {
			return ".", true
		}
		if strings.HasPrefix(imp, modPrefix) {
			rel := strings.TrimPrefix(imp, modPrefix)
			rel = filepath.ToSlash(filepath.Clean(rel))
			if rel != "" && rel != ".." && !strings.HasPrefix(rel, "../") {
				return rel, true
			}
		}
		return "", false
	}

	err = filepath.WalkDir(absSrc, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return nil
		}
		if !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(absSrc, p)
		if err != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		base := d.Name()
		if relSlash != "." {
			switch base {
			case ".git", ".nixpm", "vendor", "node_modules", "testdata":
				return filepath.SkipDir
			}
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") {
				return filepath.SkipDir
			}
			// Stop at nested Go submodules
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}

		var info *pkgInfo
		for _, plat := range platforms {
			for _, cgo := range []bool{true, false} {
				ctx := build.Default
				ctx.GOOS = plat[0]
				ctx.GOARCH = plat[1]
				ctx.CgoEnabled = cgo
				ctx.GOPATH = ""
				ctx.BuildTags = extraTags
				bpkg, err := ctx.ImportDir(p, 0)
				if err != nil {
					continue
				}
				if len(bpkg.GoFiles) == 0 && len(bpkg.CgoFiles) == 0 && (!includeTests || (len(bpkg.TestGoFiles) == 0 && len(bpkg.XTestGoFiles) == 0)) {
					continue
				}
				if info == nil {
					info = &pkgInfo{
						relDir:    relSlash,
						localDeps: make(map[string]bool),
						embedDirs: make(map[string]bool),
					}
					pkgs[relSlash] = info
				}
				if bpkg.Name == "main" {
					info.isMain = true
				}
				for _, imp := range bpkg.Imports {
					if depRel, ok := toLocalRel(imp); ok {
						info.localDeps[depRel] = true
					}
				}
				if includeTests {
					for _, imp := range append(append([]string(nil), bpkg.TestImports...), bpkg.XTestImports...) {
						if depRel, ok := toLocalRel(imp); ok {
							info.localDeps[depRel] = true
						}
					}
				}
				patterns := append([]string(nil), bpkg.EmbedPatterns...)
				if includeTests {
					patterns = append(patterns, bpkg.TestEmbedPatterns...)
					patterns = append(patterns, bpkg.XTestEmbedPatterns...)
				}
				for _, pat := range patterns {
					for _, ed := range resolveEmbedDirsForPkg(absSrc, p, pat) {
						if ed != relSlash {
							info.embedDirs[ed] = true
						}
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Determine target roots (explicit CLI args, or every discovered `main` package)
	var roots []string
	if len(explicitTargets) > 0 {
		for _, t := range explicitTargets {
			clean := filepath.ToSlash(filepath.Clean(strings.TrimPrefix(strings.TrimSpace(t), "./")))
			if clean == "" {
				clean = "."
			}
			if _, ok := pkgs[clean]; !ok {
				return nil, fmt.Errorf("target package %q not found under %s", t, absSrc)
			}
			roots = append(roots, clean)
		}
	} else {
		for rel, info := range pkgs {
			if info.isMain {
				roots = append(roots, rel)
			}
		}
	}
	sort.Strings(roots)

	targets := make(map[string][]string, len(roots))
	embedDirsOut := make(map[string][]string)

	for _, root := range roots {
		visited := make(map[string]bool)
		queue := []string{root}
		visited[root] = true
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			info := pkgs[cur]
			if info == nil {
				continue
			}
			for dep := range info.localDeps {
				if !visited[dep] {
					if _, exists := pkgs[dep]; exists {
						visited[dep] = true
						queue = append(queue, dep)
					}
				}
			}
		}
		dirs := make([]string, 0, len(visited))
		for d := range visited {
			dirs = append(dirs, d)
			if info := pkgs[d]; info != nil && len(info.embedDirs) > 0 {
				if _, already := embedDirsOut[d]; !already {
					eds := make([]string, 0, len(info.embedDirs))
					for ed := range info.embedDirs {
						eds = append(eds, ed)
					}
					sort.Strings(eds)
					embedDirsOut[d] = eds
				}
			}
		}
		sort.Strings(dirs)
		targets[root] = dirs
	}

	return &GoClosuresGraph{
		Schema:    goClosuresSchema,
		Module:    modPath,
		Targets:   targets,
		EmbedDirs: embedDirsOut,
	}, nil
}

// resolveEmbedDirsForPkg resolves a //go:embed pattern relative to pkgDir and returns
// all relative directories (relative to absSrc) containing matched embedded files.
func resolveEmbedDirsForPkg(absSrc, pkgDir, pattern string) []string {
	cleanPat := strings.TrimPrefix(pattern, "all:")
	matches, err := filepath.Glob(filepath.Join(pkgDir, filepath.FromSlash(cleanPat)))
	if err != nil {
		return nil
	}
	dirSet := make(map[string]bool)
	addDir := func(absDir string) {
		rel, err := filepath.Rel(absSrc, absDir)
		if err != nil {
			return
		}
		relSlash := filepath.ToSlash(filepath.Clean(rel))
		if relSlash != "" && !strings.HasPrefix(relSlash, "..") {
			dirSet[relSlash] = true
		}
	}
	for _, m := range matches {
		fi, err := os.Stat(m)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			addDir(m)
			_ = filepath.WalkDir(m, func(p string, d fs.DirEntry, wErr error) error {
				if wErr == nil && d.IsDir() {
					addDir(p)
				}
				return nil
			})
		} else {
			addDir(filepath.Dir(m))
		}
	}
	out := make([]string, 0, len(dirSet))
	for d := range dirSet {
		out = append(out, d)
	}
	sort.Strings(out)
	return out
}

func marshalGoClosuresJSON(g *GoClosuresGraph) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString("{\n")
	fmt.Fprintf(&out, "  \"schema\": %q,\n", g.Schema)
	fmt.Fprintf(&out, "  \"module\": %q,\n", g.Module)

	// targets (1 compact line per target!)
	targetKeys := make([]string, 0, len(g.Targets))
	for k := range g.Targets {
		targetKeys = append(targetKeys, k)
	}
	sort.Strings(targetKeys)
	out.WriteString("  \"targets\": {")
	if len(targetKeys) > 0 {
		out.WriteByte('\n')
		for i, k := range targetKeys {
			kb, _ := json.Marshal(k)
			vb, _ := json.Marshal(g.Targets[k])
			out.WriteString("    ")
			out.Write(kb)
			out.WriteString(": ")
			out.Write(vb)
			if i < len(targetKeys)-1 {
				out.WriteByte(',')
			}
			out.WriteByte('\n')
		}
		out.WriteString("  }")
	} else {
		out.WriteByte('}')
	}

	if len(g.EmbedDirs) > 0 {
		embedKeys := make([]string, 0, len(g.EmbedDirs))
		for k := range g.EmbedDirs {
			embedKeys = append(embedKeys, k)
		}
		sort.Strings(embedKeys)
		out.WriteString(",\n  \"embedDirs\": {\n")
		for i, k := range embedKeys {
			kb, _ := json.Marshal(k)
			vb, _ := json.Marshal(g.EmbedDirs[k])
			out.WriteString("    ")
			out.Write(kb)
			out.WriteString(": ")
			out.Write(vb)
			if i < len(embedKeys)-1 {
				out.WriteByte(',')
			}
			out.WriteByte('\n')
		}
		out.WriteString("  }")
	}

	out.WriteString("\n}\n")
	return out.Bytes(), nil
}
