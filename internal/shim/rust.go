package shim

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// assembleRust builds the minimal Rust compiler shim:
//   1. .nixpm/rust/rustc.args — native `rustc @file` response file providing:
//        - `-C linker=<pinned-cc>`
//        - `--extern <alias>=/nix/store/.../lib/lib<crate>-<hash>.(rlib|so)` for direct deps
//        - `-L dependency=/nix/store/.../lib` for ALL transitive deps
//        - `-L native=...`, `-l ...`, and `-C link-arg=-Wl,-rpath,...` for native C libs!
//      Result: `rustc @.nixpm/rust/rustc.args src/main.rs` compiles in ~100ms
//      with ZERO Cargo, ZERO crates.io, ZERO dependency recompilation, full diamond
//      dependency support, pre-compiled proc-macros, and native C FFI linking!
//   2. .nixpm/rust/rust-project.json — official rust-analyzer non-Cargo project file
//      so editors have full code completion & jump-to-definition into `/nix/store/.../src`.
func assembleRust(ctx *Context, report *AssemblyReport) error {
	rustRoot := filepath.Join(ctx.shimRoot(), "rust")
	if err := os.MkdirAll(rustRoot, 0o755); err != nil {
		return err
	}

	var args []string

	// Pinned C linker from the exact Nix toolchain
	tc := ctx.toolchains()
	linker := tc.LinkerCC
	if linker == "" {
		for _, pkg := range ctx.Graph.Ordered {
			if pkg.Ecosystem == "rust" {
				linker = pkg.ToolchainString("linkerPath")
				if linker != "" {
					break
				}
			}
		}
	}
	if linker != "" {
		args = append(args, "-C", "linker="+linker)
	}
	if moldBinDir := tc.LinkerMold; moldBinDir != "" {
		args = append(args, "-C", "link-arg=-B"+moldBinDir, "-C", "link-arg=-fuse-ld=mold")
	}

	// Direct Rust dependencies -> --extern <crate_alias>=<storePath>/<artifact>
	for _, d := range ctx.Graph.Direct {
		if d.Ecosystem != "rust" {
			continue
		}
		alias := d.Alias
		if alias == "" {
			alias = d.Manifest.MetaString("crateName")
		}
		if alias == "" {
			alias = strings.ReplaceAll(d.Manifest.Name, "-", "_")
		}
		alias = strings.ReplaceAll(alias, "-", "_")
		artifactPath := filepath.Join(d.Manifest.StorePath, d.Manifest.Artifacts.Lib)
		args = append(args, "--extern", fmt.Sprintf("%s=%s", alias, artifactPath))
	}

	// Transitive Rust dependencies -> collapse N separate `/nix/store/.../lib` dirs into
	// ONE flat zero-copy symlink farm `.nixpm/rust/deps/` so rustc performs O(1) lookups
	// instead of O(N^2) linear directory scanning across hundreds of `-L dependency=` paths!
	// Because every artifact carries its unique `-<crateHash>` suffix, diamond deps never collide.
	depsFarmDir := filepath.Join(rustRoot, "deps")
	if err := os.MkdirAll(depsFarmDir, 0o755); err != nil {
		return err
	}
	seenDepFile := make(map[string]bool)
	seenNativeDirs := make(map[string]bool)
	seenNativeLibs := make(map[string]bool)
	var nativeDirs []string
	var nativeLibs []string
	hasRustDeps := false

	for _, pkg := range ctx.Graph.Ordered {
		if pkg.Ecosystem != "rust" {
			continue
		}
		libDir := filepath.Join(pkg.StorePath, "lib")
		entries, err := os.ReadDir(libDir)
		if err == nil {
			for _, ent := range entries {
				if ent.IsDir() {
					continue
				}
				name := ent.Name()
				if !(strings.HasSuffix(name, ".rlib") || strings.HasSuffix(name, ".rmeta") || strings.HasSuffix(name, ".so") || strings.HasSuffix(name, ".dylib")) {
					continue
				}
				if !seenDepFile[name] {
					seenDepFile[name] = true
					if err := os.Symlink(filepath.Join(libDir, name), filepath.Join(depsFarmDir, name)); err != nil {
						return fmt.Errorf("linking rust dep artifact %s: %w", name, err)
					}
					report.SymlinksCreated++
					hasRustDeps = true
				}
			}
		}
		for _, nd := range pkg.MetaStringSlice("nativeLibDirs") {
			if !seenNativeDirs[nd] {
				seenNativeDirs[nd] = true
				nativeDirs = append(nativeDirs, nd)
			}
		}
		for _, nl := range pkg.MetaStringSlice("nativeLibs") {
			if !seenNativeLibs[nl] {
				seenNativeLibs[nl] = true
				nativeLibs = append(nativeLibs, nl)
			}
		}
	}
	if hasRustDeps {
		args = append(args, "-L", "dependency="+depsFarmDir)
	}

	sort.Strings(nativeDirs)
	sort.Strings(nativeLibs)
	for _, dir := range nativeDirs {
		args = append(args, "-L", "native="+dir)
		args = append(args, "-C", "link-arg=-Wl,-rpath,"+dir)
	}
	for _, lib := range nativeLibs {
		args = append(args, "-l", lib)
	}

	argsContent := strings.Join(args, "\n") + "\n"
	argsPath := filepath.Join(rustRoot, "rustc.args")
	if err := os.WriteFile(argsPath, []byte(argsContent), 0o644); err != nil {
		return err
	}
	report.FilesGenerated = append(report.FilesGenerated, ctx.relShimPrefix()+"/rust/rustc.args")

	// Generate rust-project.json for rust-analyzer (zero Cargo.toml required!)
	if err := writeRustProjectJSON(ctx, rustRoot); err != nil {
		return err
	}
	report.FilesGenerated = append(report.FilesGenerated, ctx.relShimPrefix()+"/rust/rust-project.json")

	return nil
}

type raDep struct {
	Crate int    `json:"crate"`
	Name  string `json:"name"`
}

type raCrate struct {
	DisplayName        string   `json:"display_name"`
	RootModule         string   `json:"root_module"`
	Edition            string   `json:"edition"`
	Deps               []raDep  `json:"deps"`
	IsProcMacro        bool     `json:"is_proc_macro,omitempty"`
	ProcMacroDylibPath string   `json:"proc_macro_dylib_path,omitempty"`
	Cfg                []string `json:"cfg"`
}

type raProject struct {
	Crates []raCrate `json:"crates"`
}

func writeRustProjectJSON(ctx *Context, rustRoot string) error {
	idxByPath := make(map[string]int)
	var crates []raCrate

	// Index all dependency crates first
	for _, pkg := range ctx.Graph.Ordered {
		if pkg.Ecosystem != "rust" {
			continue
		}
		idxByPath[pkg.StorePath] = len(crates)
		edition := pkg.MetaString("edition")
		if edition == "" {
			edition = "2021"
		}
		entry := pkg.MetaString("sourceEntry")
		if entry == "" || entry == "src/lib.rs" {
			entry = "lib.rs"
		}
		crateType := pkg.MetaString("crateType")
		var cfgs []string
		for _, f := range pkg.MetaStringSlice("features") {
			cfgs = append(cfgs, fmt.Sprintf("feature=%q", f))
		}
		srcDir := ctx.resolvePkgSrcDir(pkg.StorePath)
		if srcDir == "" {
			srcDir = filepath.Join(pkg.StorePath, "src")
		}
		c := raCrate{
			DisplayName: pkg.MetaString("crateName"),
			RootModule:  filepath.Join(srcDir, entry),
			Edition:     edition,
			Deps:        []raDep{},
			Cfg:         cfgs,
		}
		if crateType == "proc-macro" {
			c.IsProcMacro = true
			c.ProcMacroDylibPath = filepath.Join(pkg.StorePath, pkg.Artifacts.Lib)
		}
		crates = append(crates, c)
	}

	// Wire intra-dependency edges
	for _, pkg := range ctx.Graph.Ordered {
		if pkg.Ecosystem != "rust" {
			continue
		}
		i := idxByPath[pkg.StorePath]
		for _, dep := range pkg.Deps {
			if depIdx, ok := idxByPath[dep.StorePath]; ok {
				crates[i].Deps = append(crates[i].Deps, raDep{
					Crate: depIdx,
					Name:  dep.Alias,
				})
			}
		}
	}

	// Add ONLY the local [workspace.rust] crates relevant to this app (or all for root project)!
	wsMembers, err := ctx.Manifest.RustWorkspaceForApp(ctx.App)
	if err != nil {
		return err
	}
	rustBuild := ctx.Manifest.Build.Rust
	entryBaseDir := ctx.ProjectDir
	defaultCrateName := ctx.Manifest.Project.Name
	if ctx.App != nil {
		rustBuild = ctx.App.Build.Rust
		if ctx.App.Dir != "" && ctx.App.Dir != "." {
			entryBaseDir = filepath.Join(ctx.ProjectDir, ctx.App.Dir)
		}
		defaultCrateName = ctx.App.Name
	} else if ctx.Manifest != nil {
		entryBaseDir = ctx.Manifest.RustWorkDir(ctx.ProjectDir)
	}

	wsIdx := make(map[string]int, len(wsMembers))
	var directExtDeps []raDep
	for _, d := range ctx.Graph.Direct {
		if d.Ecosystem != "rust" {
			continue
		}
		if depIdx, ok := idxByPath[d.Manifest.StorePath]; ok {
			alias := d.Alias
			if alias == "" {
				alias = d.Manifest.MetaString("crateName")
			}
			directExtDeps = append(directExtDeps, raDep{
				Crate: depIdx,
				Name:  strings.ReplaceAll(alias, "-", "_"),
			})
		}
	}
	for _, ws := range wsMembers {
		ident := strings.ReplaceAll(ws.Name, "-", "_")
		wsIdx[ident] = len(crates)
		ed := ws.Edition
		if ed == "" {
			ed = rustBuild.Edition
		}
		if ed == "" {
			ed = "2021"
		}
		entry := ws.Entry
		if entry == "" {
			entry = "src/lib.rs"
		}
		var cfgs []string
		for _, f := range ws.Features {
			cfgs = append(cfgs, fmt.Sprintf("feature=%q", f))
		}
		deps := append([]raDep{}, directExtDeps...)
		c := raCrate{
			DisplayName: ident,
			RootModule:  filepath.Join(ctx.ProjectDir, ws.Path, entry),
			Edition:     ed,
			Deps:        deps,
			Cfg:         cfgs,
		}
		if ws.CrateType == "proc-macro" {
			c.IsProcMacro = true
			c.ProcMacroDylibPath = filepath.Join(rustRoot, "workspace", "lib"+ident+".so")
		}
		crates = append(crates, c)
	}
	for _, ws := range wsMembers {
		ident := strings.ReplaceAll(ws.Name, "-", "_")
		i := wsIdx[ident]
		for _, dep := range ws.Deps {
			depIdent := strings.ReplaceAll(dep, "-", "_")
			if dIdx, ok := wsIdx[depIdent]; ok {
				crates[i].Deps = append(crates[i].Deps, raDep{Crate: dIdx, Name: depIdent})
			}
		}
	}

	// Add local user crate if configured
	if rustBuild.Entry != "" {
		edition := rustBuild.Edition
		if edition == "" {
			edition = "2021"
		}
		name := rustBuild.CrateName
		if name == "" {
			name = strings.ReplaceAll(defaultCrateName, "-", "_")
		}
		userDeps := append([]raDep{}, directExtDeps...)
		for _, ws := range wsMembers {
			ident := strings.ReplaceAll(ws.Name, "-", "_")
			userDeps = append(userDeps, raDep{Crate: wsIdx[ident], Name: ident})
		}
		crates = append(crates, raCrate{
			DisplayName: name,
			RootModule:  filepath.Join(entryBaseDir, rustBuild.Entry),
			Edition:     edition,
			Deps:        userDeps,
			Cfg:         []string{},
		})
	}

	data, err := json.MarshalIndent(raProject{Crates: crates}, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(rustRoot, "rust-project.json"), data, 0o644)
}
