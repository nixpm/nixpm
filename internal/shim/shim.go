package shim

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

const NixpmDir = ".nixpm"

type AssemblyReport struct {
	Ecosystems      []string
	SymlinksCreated int
	FilesGenerated  []string
	BinariesLinked  []string
	StorePathsUsed  int
}

type Context struct {
	ProjectDir string
	Manifest   *manifest.Manifest
	Lockfile   *manifest.Lockfile
	Graph      *nix.ResolvedGraph
	// Optional map of package $out storePath -> realized $src output storePath (populated by `nixpm install --with-src`)
	SrcPaths map[string]string
}

// resolvePkgSrcDir returns the canonical source directory for a package if realized
// (either via multi-output `$src` in ctx.SrcPaths or legacy `$out/src`), or "" if absent.
func (c *Context) resolvePkgSrcDir(storePath string) string {
	if c.SrcPaths != nil {
		if sp := c.SrcPaths[storePath]; sp != "" {
			if fi, err := os.Stat(sp); err == nil && fi.IsDir() {
				return sp
			}
		}
	}
	legacy := filepath.Join(storePath, "src")
	if fi, err := os.Stat(legacy); err == nil && fi.IsDir() {
		return legacy
	}
	return ""
}

// AssembleAll runs the universal shared setup (.nixpm/bin, .nixpm/env.sh, store links)
// plus the minimal ecosystem shim for every active ecosystem in the project.
func AssembleAll(ctx *Context) (*AssemblyReport, error) {
	nixpmRoot := filepath.Join(ctx.ProjectDir, NixpmDir)
	if err := os.RemoveAll(nixpmRoot); err != nil {
		return nil, fmt.Errorf("cleaning %s: %w", nixpmRoot, err)
	}
	if err := os.MkdirAll(filepath.Join(nixpmRoot, "bin"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(nixpmRoot, "store"), 0o755); err != nil {
		return nil, err
	}

	report := &AssemblyReport{
		StorePathsUsed: len(ctx.Graph.Ordered),
	}

	// 1. Symlink every resolved package store path into .nixpm/store/ (zero-copy inspection + GC visibility)
	for _, pkg := range ctx.Graph.Ordered {
		safeName := strings.NewReplacer("/", "__", "@", "_").Replace(pkg.Name)
		linkName := fmt.Sprintf("%s-%s-%s", pkg.Ecosystem, safeName, pkg.Version)
		target := filepath.Join(nixpmRoot, "store", linkName)
		if err := os.Symlink(pkg.StorePath, target); err != nil {
			return nil, fmt.Errorf("symlinking store path %s: %w", pkg.StorePath, err)
		}
		report.SymlinksCreated++
	}

	// 2. Link pinned toolchain binaries into .nixpm/bin/ so every compiler matches the binary cache ABI!
	tcBins := map[string]string{
		"node":             ctx.Lockfile.Toolchains.NodeJS,
		"tsc":              ctx.Lockfile.Toolchains.TypeScript,
		"go":               ctx.Lockfile.Toolchains.Go,
		"nixpm-go-compile": ctx.Lockfile.Toolchains.GoCompile,
		"rustc":            ctx.Lockfile.Toolchains.Rustc,
		"cc":               ctx.Lockfile.Toolchains.LinkerCC,
	}
	for name, binPath := range tcBins {
		if binPath == "" {
			continue
		}
		if _, err := os.Stat(binPath); err != nil {
			continue
		}
		dst := filepath.Join(nixpmRoot, "bin", name)
		if err := os.Symlink(binPath, dst); err != nil {
			return nil, fmt.Errorf("linking toolchain bin %s: %w", name, err)
		}
		report.SymlinksCreated++
	}

	// 3. Link binaries exposed by direct dependencies into .nixpm/bin/
	for _, d := range ctx.Graph.Direct {
		for binName, relPath := range d.Manifest.Artifacts.Binaries {
			src := filepath.Join(d.Manifest.StorePath, relPath)
			dst := filepath.Join(nixpmRoot, "bin", binName)
			_ = os.Remove(dst)
			if err := os.Symlink(src, dst); err != nil {
				return nil, fmt.Errorf("linking package binary %s: %w", binName, err)
			}
			report.SymlinksCreated++
			report.BinariesLinked = append(report.BinariesLinked, binName)
		}
	}
	sort.Strings(report.BinariesLinked)

	// 4. Assemble minimal ecosystem-specific shims
	hasJS := hasEcosystem(ctx, "js")
	hasGo := hasEcosystem(ctx, "go")
	hasRust := hasEcosystem(ctx, "rust")

	if hasJS {
		if err := assembleJS(ctx, report); err != nil {
			return nil, fmt.Errorf("js shim: %w", err)
		}
		report.Ecosystems = append(report.Ecosystems, "js")
	}
	if hasGo {
		if err := assembleGo(ctx, report); err != nil {
			return nil, fmt.Errorf("go shim: %w", err)
		}
		report.Ecosystems = append(report.Ecosystems, "go")
	}
	if hasRust {
		if err := assembleRust(ctx, report); err != nil {
			return nil, fmt.Errorf("rust shim: %w", err)
		}
		report.Ecosystems = append(report.Ecosystems, "rust")
	}

	// 5. Write sourceable shell env script (.nixpm/env.sh)
	if err := writeEnvScript(ctx, nixpmRoot, hasJS, hasGo, hasRust); err != nil {
		return nil, err
	}
	report.FilesGenerated = append(report.FilesGenerated, ".nixpm/env.sh")

	return report, nil
}

func hasEcosystem(ctx *Context, eco string) bool {
	for _, d := range ctx.Graph.Direct {
		if d.Ecosystem == eco {
			return true
		}
	}
	for _, active := range ctx.Manifest.ActiveEcosystems() {
		if active == eco {
			return true
		}
	}
	return false
}

func writeEnvScript(ctx *Context, nixpmRoot string, hasJS, hasGo, hasRust bool) error {
	var b strings.Builder
	b.WriteString("# Generated by nixpm — source this file to use pinned toolchains and assembled shims\n")
	fmt.Fprintf(&b, "export NIXPM_ROOT=%q\n", nixpmRoot)
	fmt.Fprintf(&b, "export PATH=%q:\"$PATH\"\n", filepath.Join(nixpmRoot, "bin"))
	if hasJS {
		fmt.Fprintf(&b, "export NIXPM_NODE_MODULES=%q\n", filepath.Join(nixpmRoot, "js", "node_modules"))
	}
	if hasGo {
		fmt.Fprintf(&b, "export GOPROXY=off\n")
		fmt.Fprintf(&b, "export CGO_ENABLED=0\n")
		fmt.Fprintf(&b, "export NIXPM_GO_IMPORTCFG=%q\n", filepath.Join(nixpmRoot, "go", "importcfg.compile"))
		fmt.Fprintf(&b, "export NIXPM_GO_LINKCFG=%q\n", filepath.Join(nixpmRoot, "go", "importcfg.link"))
	}
	if hasRust {
		fmt.Fprintf(&b, "export NIXPM_RUSTC_ARGS=%q\n", filepath.Join(nixpmRoot, "rust", "rustc.args"))
	}
	return os.WriteFile(filepath.Join(nixpmRoot, "env.sh"), []byte(b.String()), 0o644)
}
