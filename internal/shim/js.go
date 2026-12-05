package shim

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// assembleJS builds the minimal JavaScript/TypeScript shim:
//   - Zero files copied! Creates ONLY direct-dependency symlinks in
//     .nixpm/js/node_modules/<packageName> -> /nix/store/.../lib
//   - Links ./node_modules -> .nixpm/js/node_modules so standard `node`, `tsc`,
//     and editors resolve bare imports natively with ZERO npm/yarn/pnpm.
//   - Because every Nix store package already carries its own isolated
//     $out/lib/node_modules/ for its direct deps, transitive diamond dependencies
//     coexist cleanly and phantom dependencies are strictly blocked!
func assembleJS(ctx *Context, report *AssemblyReport) error {
	jsRoot := filepath.Join(ctx.shimRoot(), "js")
	nmDir := filepath.Join(jsRoot, "node_modules")
	if err := os.MkdirAll(nmDir, 0o755); err != nil {
		return err
	}

	var directEntries []JSDirectEntry

	for _, d := range ctx.Graph.Direct {
		if d.Ecosystem != "js" {
			continue
		}
		importName := d.Alias
		if importName == "" {
			importName = d.Manifest.MetaString("packageName")
		}
		if importName == "" {
			importName = d.Manifest.Name
		}

		linkPath := filepath.Join(nmDir, filepath.FromSlash(importName))
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
			return err
		}
		target := filepath.Join(d.Manifest.StorePath, d.Manifest.Artifacts.Lib)
		typesStore := ""
		if ctx.TypesPaths != nil {
			typesStore = ctx.TypesPaths[d.Manifest.StorePath]
		}
		if typesStore != "" {
			typesLib := filepath.Join(typesStore, "lib")
			if dirHasDeclFiles(typesLib) {
				if err := mergeDirSymlinks(target, typesLib, linkPath, &report.SymlinksCreated); err != nil {
					return fmt.Errorf("merging JS runtime + types for %q: %w", importName, err)
				}
			} else {
				if err := os.Symlink(target, linkPath); err != nil {
					return fmt.Errorf("linking JS package %q -> %s: %w", importName, target, err)
				}
				report.SymlinksCreated++
			}
		} else {
			if err := os.Symlink(target, linkPath); err != nil {
				return fmt.Errorf("linking JS package %q -> %s: %w", importName, target, err)
			}
			report.SymlinksCreated++
		}
		directEntries = append(directEntries, JSDirectEntry{
			ImportName: importName,
			LibDir:     target,
			Immutable:  true,
		})
	}

	// Link ONLY this app's pruned [workspace.js] local packages into <shimRoot>/js/node_modules!
	jsWS, err := ctx.Manifest.JSWorkspaceForApp(ctx.App)
	if err != nil {
		return err
	}
	for _, ws := range jsWS {
		linkPath := filepath.Join(nmDir, filepath.FromSlash(ws.Name))
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
			return err
		}
		_ = os.Remove(linkPath)
		wsTarget := filepath.Join(ctx.ProjectDir, ws.Path)
		if ws.TypeScript {
			outDir := ws.OutDir
			if outDir == "" {
				outDir = "dist"
			}
			wsTarget = filepath.Join(wsTarget, outDir)
			_ = os.MkdirAll(wsTarget, 0o755)
		}
		if err := os.Symlink(wsTarget, linkPath); err != nil {
			return fmt.Errorf("linking JS workspace package %q -> %s: %w", ws.Name, wsTarget, err)
		}
		report.SymlinksCreated++
		directEntries = append(directEntries, JSDirectEntry{
			ImportName: ws.Name,
			LibDir:     wsTarget,
			Immutable:  false,
		})
	}

	// Maintain node_modules symlink inside the app's directory (or project root)
	// pointing cleanly to <shimRoot>/js/node_modules so each app ONLY sees its own direct deps!
	nmParent := ctx.nodeModulesLinkDir()
	if err := os.MkdirAll(nmParent, 0o755); err != nil {
		return err
	}
	topNM := filepath.Join(nmParent, "node_modules")
	if fi, err := os.Lstat(topNM); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(topNM)
		} else {
			return fmt.Errorf("refusing to overwrite non-symlink directory %s (remove it or migrate to nixpm)", topNM)
		}
	}
	relTarget, err := filepath.Rel(nmParent, nmDir)
	if err != nil {
		relTarget = nmDir
	}
	if err := os.Symlink(relTarget, topNM); err != nil {
		return fmt.Errorf("creating node_modules symlink: %w", err)
	}
	report.SymlinksCreated++

	// Emit base TypeScript configuration for zero-config `tsc` integration
	tsCfg := map[string]any{
		"compilerOptions": map[string]any{
			"target":           "ES2022",
			"module":           "NodeNext",
			"moduleResolution": "NodeNext",
			"strict":           true,
			"skipLibCheck":     true,
			"esModuleInterop":  true,
		},
	}
	tsData, err := json.MarshalIndent(tsCfg, "", "  ")
	if err != nil {
		return err
	}
	tsData = append(tsData, '\n')
	tsPath := filepath.Join(jsRoot, "tsconfig.nixpm.json")
	if err := os.WriteFile(tsPath, tsData, 0o644); err != nil {
		return err
	}
	report.FilesGenerated = append(report.FilesGenerated, ctx.relShimPrefix()+"/js/tsconfig.nixpm.json")

	// Emit precomputed Nix-immutable JS resolve map + Node 24 synchronous module.registerHooks()
	// loader + writable V8 bytecode compile cache directory (zero-ENOENT O(1) module resolution!).
	resolveMap, err := BuildJSResolveMap(nmParent, directEntries, ctx.Graph.Ordered)
	if err != nil {
		return fmt.Errorf("building JS resolve map: %w", err)
	}
	rmData, err := json.Marshal(resolveMap)
	if err != nil {
		return err
	}
	rmData = append(rmData, '\n')
	if err := os.WriteFile(filepath.Join(jsRoot, "resolve-map.json"), rmData, 0o644); err != nil {
		return err
	}
	report.FilesGenerated = append(report.FilesGenerated, ctx.relShimPrefix()+"/js/resolve-map.json")

	if err := os.WriteFile(filepath.Join(jsRoot, "nixpm-loader.mjs"), []byte(RenderNixpmJSLoaderMJS(rmData)), 0o644); err != nil {
		return err
	}
	report.FilesGenerated = append(report.FilesGenerated, ctx.relShimPrefix()+"/js/nixpm-loader.mjs")

	if err := os.MkdirAll(filepath.Join(jsRoot, "v8-cache"), 0o755); err != nil {
		return err
	}

	// Emit direct JS CLI entrypoint index (.nixpm/js/bins.json) so `nixpm exec` can
	// syscall.Exec() node directly in 1 execve (zero /bin/sh, zero dirname fork),
	// and replace the generic $out/bin wrapper in .nixpm/bin/ with a direct exec shim!
	jsBins := make(map[string]string)
	nodeBin := ctx.Lockfile.Toolchains.NodeJS
	for _, d := range ctx.Graph.Direct {
		if d.Ecosystem != "js" {
			continue
		}
		for binName := range d.Manifest.Artifacts.Binaries {
			jsEntry := ResolveJSBinEntry(d.Manifest.StorePath, binName)
			if jsEntry == "" {
				continue
			}
			jsBins[binName] = jsEntry
			if nodeBin != "" {
				dst := filepath.Join(ctx.shimRoot(), "bin", binName)
				_ = os.Remove(dst)
				wrapper := fmt.Sprintf("#!/bin/sh\nexec %q %q \"$@\"\n", nodeBin, jsEntry)
				if err := os.WriteFile(dst, []byte(wrapper), 0o755); err != nil {
					return fmt.Errorf("writing direct JS bin shim %s: %w", binName, err)
				}
			}
		}
	}
	if len(jsBins) > 0 {
		binsData, err := json.Marshal(jsBins)
		if err != nil {
			return err
		}
		binsData = append(binsData, '\n')
		if err := os.WriteFile(filepath.Join(jsRoot, "bins.json"), binsData, 0o644); err != nil {
			return err
		}
		report.FilesGenerated = append(report.FilesGenerated, ctx.relShimPrefix()+"/js/bins.json")
	}
	return nil
}

// dirHasDeclFiles reports whether dir contains any TypeScript declaration files
// (*.d.ts, *.d.mts, *.d.cts), stopping at the very first match.
func dirHasDeclFiles(dir string) bool {
	found := false
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != dir && d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		name := d.Name()
		if strings.HasSuffix(name, ".d.ts") || strings.HasSuffix(name, ".d.mts") || strings.HasSuffix(name, ".d.cts") {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found
}

// mergeDirSymlinks exposes both runtime ($out/lib) and split TypeScript declarations
// ($types/lib) inside a direct dependency's node_modules/<pkg> directory with zero
// file copying: entries exclusive to either side become 1 symlink; only subdirectories
// that exist in BOTH sides are recursed. Transitive deps never need merging because
// realpaths inside $out/lib follow $out/lib/node_modules and realpaths inside $types/lib
// follow $types/lib/node_modules natively!
func mergeDirSymlinks(outDir, typesDir, dstDir string, symlinks *int) error {
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	outEntries, err := os.ReadDir(outDir)
	if err != nil {
		return err
	}
	typesEntries, _ := os.ReadDir(typesDir)
	typesByName := make(map[string]os.DirEntry, len(typesEntries))
	for _, te := range typesEntries {
		typesByName[te.Name()] = te
	}
	seen := make(map[string]bool, len(outEntries))
	for _, oe := range outEntries {
		name := oe.Name()
		seen[name] = true
		outChild := filepath.Join(outDir, name)
		dstChild := filepath.Join(dstDir, name)
		te, inTypes := typesByName[name]
		if name != "node_modules" && inTypes && oe.IsDir() && te.IsDir() {
			if err := mergeDirSymlinks(outChild, filepath.Join(typesDir, name), dstChild, symlinks); err != nil {
				return err
			}
			continue
		}
		if err := os.Symlink(outChild, dstChild); err != nil {
			return err
		}
		*symlinks++
	}
	for _, te := range typesEntries {
		name := te.Name()
		if name == "node_modules" || seen[name] {
			continue
		}
		if err := os.Symlink(filepath.Join(typesDir, name), filepath.Join(dstDir, name)); err != nil {
			return err
		}
		*symlinks++
	}
	return nil
}
