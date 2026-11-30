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
	jsRoot := filepath.Join(ctx.ProjectDir, NixpmDir, "js")
	nmDir := filepath.Join(jsRoot, "node_modules")
	if err := os.MkdirAll(nmDir, 0o755); err != nil {
		return err
	}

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
	}

	// Maintain top-level node_modules symlink pointing to .nixpm/js/node_modules
	topNM := filepath.Join(ctx.ProjectDir, "node_modules")
	if fi, err := os.Lstat(topNM); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			_ = os.Remove(topNM)
		} else {
			return fmt.Errorf("refusing to overwrite non-symlink directory %s (remove it or migrate to nixpm)", topNM)
		}
	}
	if err := os.Symlink(filepath.Join(NixpmDir, "js", "node_modules"), topNM); err != nil {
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
	report.FilesGenerated = append(report.FilesGenerated, ".nixpm/js/tsconfig.nixpm.json", "node_modules -> .nixpm/js/node_modules")
	return nil
}
