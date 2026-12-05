package shim

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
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
		if err := os.Symlink(target, linkPath); err != nil {
			return fmt.Errorf("linking JS package %q -> %s: %w", importName, target, err)
		}
		report.SymlinksCreated++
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

	if err := os.WriteFile(filepath.Join(jsRoot, "nixpm-loader.mjs"), []byte(NixpmJSLoaderMJS), 0o644); err != nil {
		return err
	}
	report.FilesGenerated = append(report.FilesGenerated, ctx.relShimPrefix()+"/js/nixpm-loader.mjs")

	if err := os.MkdirAll(filepath.Join(jsRoot, "v8-cache"), 0o755); err != nil {
		return err
	}
	return nil
}
