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
	System     string // Target host Nix system (e.g. "x86_64-linux", "aarch64-darwin")
	Manifest   *manifest.Manifest
	Lockfile   *manifest.Lockfile
	Graph      *nix.ResolvedGraph
	// Optional map of package $out storePath -> realized $src output storePath (populated by `nixpm install --with-src`)
	SrcPaths map[string]string
	// Optional map of JS package $out storePath -> realized $types output storePath (auto-populated for TypeScript projects)
	TypesPaths map[string]string
	// Optional multi-app monorepo scoping: when App != nil, shims are assembled in
	// isolation under .nixpm/apps/<App.Name>/ without wiping other apps!
	App *manifest.AppConfig
	// Optional subset of active ecosystems to assemble (defaults to all active in Manifest/Graph)
	ActiveEcosystems []string
}

func (c *Context) toolchains() manifest.LockedToolchains {
	if c.Lockfile == nil {
		return manifest.LockedToolchains{}
	}
	sys := c.System
	if sys == "" {
		sys = c.Lockfile.DefaultSystem()
	}
	return c.Lockfile.ToolchainsFor(sys)
}

// AppShimDir returns the isolated shim directory for an app inside .nixpm/apps/<name>.
func AppShimDir(projectDir, appName string) string {
	return filepath.Join(projectDir, NixpmDir, "apps", appName)
}

func (c *Context) shimRoot() string {
	if c.App != nil {
		return AppShimDir(c.ProjectDir, c.App.Name)
	}
	return filepath.Join(c.ProjectDir, NixpmDir)
}

func (c *Context) relShimPrefix() string {
	if c.App != nil {
		return filepath.ToSlash(filepath.Join(NixpmDir, "apps", c.App.Name))
	}
	return NixpmDir
}

func (c *Context) nodeModulesLinkDir() string {
	if c.App != nil && c.App.Dir != "" && c.App.Dir != "." {
		return filepath.Join(c.ProjectDir, c.App.Dir)
	}
	if c.App == nil && c.Manifest != nil {
		return c.Manifest.JSWorkDir(c.ProjectDir)
	}
	return c.ProjectDir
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
// plus the minimal ecosystem shim for every active ecosystem in the project (or isolated
// under .nixpm/apps/<name>/ when ctx.App != nil).
func AssembleAll(ctx *Context) (*AssemblyReport, error) {
	nixpmRoot := ctx.shimRoot()
	if err := os.RemoveAll(nixpmRoot); err != nil {
		return nil, fmt.Errorf("cleaning %s: %w", nixpmRoot, err)
	}
	if err := os.MkdirAll(filepath.Join(nixpmRoot, "bin"), 0o755); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(nixpmRoot, "store"), 0o755); err != nil {
		return nil, err
	}

	// Also maintain shared top-level .nixpm/store & .nixpm/bin non-destructively when assembling an app
	topNixpmRoot := filepath.Join(ctx.ProjectDir, NixpmDir)
	if ctx.App != nil {
		_ = os.MkdirAll(filepath.Join(topNixpmRoot, "bin"), 0o755)
		_ = os.MkdirAll(filepath.Join(topNixpmRoot, "store"), 0o755)
	}

	report := &AssemblyReport{
		StorePathsUsed: len(ctx.Graph.Ordered),
	}

	// 1. Symlink every resolved package store path into <shimRoot>/store/ (zero-copy inspection + GC visibility)
	for _, pkg := range ctx.Graph.Ordered {
		safeName := strings.NewReplacer("/", "__", "@", "_").Replace(pkg.Name)
		linkName := fmt.Sprintf("%s-%s-%s", pkg.Ecosystem, safeName, pkg.Version)
		target := filepath.Join(nixpmRoot, "store", linkName)
		if err := os.Symlink(pkg.StorePath, target); err != nil {
			return nil, fmt.Errorf("symlinking store path %s: %w", pkg.StorePath, err)
		}
		report.SymlinksCreated++
		if ctx.App != nil {
			sharedTarget := filepath.Join(topNixpmRoot, "store", linkName)
			_ = os.Remove(sharedTarget)
			_ = os.Symlink(pkg.StorePath, sharedTarget)
		}
	}

	hasJS := hasEcosystem(ctx, "js")
	hasGo := hasEcosystem(ctx, "go")
	hasRust := hasEcosystem(ctx, "rust")

	// 2. Link ONLY this scope's required pinned toolchain binaries into <shimRoot>/bin/
	tc := ctx.toolchains()
	tcBins := map[string]string{}
	if hasJS {
		tcBins["node"] = tc.NodeJS
		tcBins["tsc"] = tc.TypeScript
	}
	if hasGo {
		tcBins["go"] = tc.Go
		tcBins["nixpm-go-compile"] = tc.GoCompile
		if tc.GoCC != "" {
			tcBins["go-cc"] = tc.GoCC
		}
	}
	if hasRust {
		tcBins["rustc"] = tc.Rustc
		tcBins["cc"] = tc.LinkerCC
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
		if ctx.App != nil {
			sharedDst := filepath.Join(topNixpmRoot, "bin", name)
			_ = os.Remove(sharedDst)
			_ = os.Symlink(binPath, sharedDst)
		}
	}

	// 3. Link binaries exposed by direct dependencies into <shimRoot>/bin/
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

	// 5. Write sourceable shell env script (<shimRoot>/env.sh)
	if err := writeEnvScript(ctx, nixpmRoot, hasJS, hasGo, hasRust); err != nil {
		return nil, err
	}
	report.FilesGenerated = append(report.FilesGenerated, ctx.relShimPrefix()+"/env.sh")

	return report, nil
}

func hasEcosystem(ctx *Context, eco string) bool {
	if len(ctx.ActiveEcosystems) > 0 {
		for _, a := range ctx.ActiveEcosystems {
			if a == eco {
				return true
			}
		}
		return false
	}
	if ctx.App != nil {
		for _, a := range ctx.Manifest.ActiveEcosystemsForApp(ctx.App) {
			if a == eco {
				return true
			}
		}
		return false
	}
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
	if ctx.App != nil {
		fmt.Fprintf(&b, "export NIXPM_APP=%q\n", ctx.App.Name)
	}
	fmt.Fprintf(&b, "export PATH=%q:\"$PATH\"\n", filepath.Join(nixpmRoot, "bin"))
	if hasJS {
		fmt.Fprintf(&b, "export NIXPM_NODE_MODULES=%q\n", filepath.Join(nixpmRoot, "js", "node_modules"))
		fmt.Fprintf(&b, "_nixpm_v8_cache=\"${XDG_CACHE_HOME:-${HOME:+$HOME/.cache}}/nixpm/v8-cache\"\n")
		fmt.Fprintf(&b, "if [ \"$_nixpm_v8_cache\" = \"/nixpm/v8-cache\" ]; then _nixpm_v8_cache=%q; fi\n", filepath.Join(nixpmRoot, "js", "v8-cache"))
		b.WriteString("export NODE_COMPILE_CACHE=\"${NODE_COMPILE_CACHE:-$_nixpm_v8_cache}\"\n")
		loaderURL := "file://" + filepath.ToSlash(filepath.Join(nixpmRoot, "js", "nixpm-loader.mjs"))
		b.WriteString("if [ \"${NIXPM_NO_FAST_LOADER:-}\" != \"1\" ]; then\n")
		fmt.Fprintf(&b, "  case \" ${NODE_OPTIONS:-} \" in\n")
		fmt.Fprintf(&b, "    *\"--import=%s\"*) ;;\n", loaderURL)
		fmt.Fprintf(&b, "    *) export NODE_OPTIONS=\"${NODE_OPTIONS:+${NODE_OPTIONS} }--import=%s\" ;;\n", loaderURL)
		b.WriteString("  esac\n")
		b.WriteString("fi\n")
	}
	if hasGo {
		fmt.Fprintf(&b, "export GOPROXY=off\n")
		fmt.Fprintf(&b, "export GOWORK=off\n")
		if ctx.toolchains().GoStdlibCacheCgo != "" {
			fmt.Fprintf(&b, "export CGO_ENABLED=1\n")
		} else {
			fmt.Fprintf(&b, "export CGO_ENABLED=0\n")
		}
		goCCBin := filepath.Join(nixpmRoot, "bin", "go-cc")
		if _, err := os.Stat(goCCBin); err == nil {
			fmt.Fprintf(&b, "export CC=\"${CC:-%s}\"\n", goCCBin)
		}
		fmt.Fprintf(&b, "export NIXPM_GO_IMPORTCFG=%q\n", filepath.Join(nixpmRoot, "go", "importcfg.compile"))
		fmt.Fprintf(&b, "export NIXPM_GO_LINKCFG=%q\n", filepath.Join(nixpmRoot, "go", "importcfg.link"))
		synthMod := filepath.Join(nixpmRoot, "go", "go.mod")
		workDir := ctx.nodeModulesLinkDir()
		if _, err := os.Stat(synthMod); err == nil {
			if _, err := os.Stat(filepath.Join(workDir, "go.mod")); err == nil {
				if _, err := os.Stat(filepath.Join(workDir, "vendor", "modules.txt")); err == nil {
					b.WriteString("case \" ${GOFLAGS:-} \" in\n")
					b.WriteString("  *\"-modfile=\"*) ;;\n")
					fmt.Fprintf(&b, "  *) export GOFLAGS=\"${GOFLAGS:+${GOFLAGS} }-modfile=%s\" ;;\n", synthMod)
					b.WriteString("esac\n")
				}
			}
		}
	}
	if hasRust {
		fmt.Fprintf(&b, "export NIXPM_RUSTC_ARGS=%q\n", filepath.Join(nixpmRoot, "rust", "rustc.args"))
	}
	return os.WriteFile(filepath.Join(nixpmRoot, "env.sh"), []byte(b.String()), 0o644)
}
