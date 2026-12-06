package shim

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// GoVendorModule describes one Go module (or cluster slot) to materialize into a vendor tree.
type GoVendorModule struct {
	ImportPath string   `json:"importPath"`
	Version    string   `json:"version"`
	SrcDir     string   `json:"source,omitempty"`
	OutDir     string   `json:"out,omitempty"`
	Packages   []string `json:"packages,omitempty"`
}

// GoVendorOptions configures BuildGoVendorTree for both `nixpm install` and standalone `nixpm go-vendor`.
type GoVendorOptions struct {
	OutDir     string           // Output directory where `vendor/` and `go.mod` will be written
	Modules    []GoVendorModule // Locked Go modules (duplicate ImportPaths such as clusters are merged)
	ModulePath string           // Synthetic go.mod `module <path>` (optional if SrcGoMod provides one)
	SrcGoMod   string           // Optional path to project's go.mod (preserves module path & local replace directives)
	GoVersion  string           // Go minor version (e.g. "1.27"; auto-detected from GoBin if empty)
	GoBin      string           // Optional path to Go binary for version auto-detection
}

// GoVendorResult summarizes a materialized vendor tree.
type GoVendorResult struct {
	ModulesCount    int
	SymlinksCreated int
	VendorDir       string
	ModulesTxtPath  string
	GoModPath       string
}

// BuildGoVendorTree creates a zero-copy symlinked Go vendor/ tree, vendor/modules.txt,
// and matching synthetic go.mod. It is shared verbatim between `nixpm install` (imperative
// local workflows) and `nixpm go-vendor` / `nixpm.lib.go.mkEnv.vendor` (pure-Nix CI),
// guaranteeing byte-for-byte parity.
func BuildGoVendorTree(opts GoVendorOptions) (*GoVendorResult, error) {
	if opts.OutDir == "" {
		return nil, fmt.Errorf("go vendor output directory is required")
	}
	if err := os.MkdirAll(opts.OutDir, 0o755); err != nil {
		return nil, err
	}

	goVersion := normalizeGoMinorVersion(opts.GoVersion)
	if goVersion == "" {
		goVersion = detectGoVersionFromBin(opts.GoBin)
	}
	if goVersion == "" {
		goVersion = "1.24"
	}

	// Merge duplicate importPaths (e.g., cluster slots `<mod>#<cluster>` or `@base` cycle-breakers
	// sharing one canonical Go module importPath).
	type mergedVendorMod struct {
		importPath string
		version    string
		srcDir     string
		pkgs       map[string]bool
	}
	mergedMap := make(map[string]*mergedVendorMod, len(opts.Modules))
	for _, gm := range opts.Modules {
		imp := strings.TrimSpace(gm.ImportPath)
		if imp == "" {
			continue
		}
		// Strip any accidental `#cluster` suffix if a caller passed package name directly.
		if idx := strings.IndexByte(imp, '#'); idx > 0 {
			imp = imp[:idx]
		}
		srcDir := gm.SrcDir
		if srcDir == "" && gm.OutDir != "" {
			cand := filepath.Join(gm.OutDir, "source")
			if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
				srcDir = cand
			}
		}

		subPkgs := append([]string(nil), gm.Packages...)
		if len(subPkgs) == 0 && gm.OutDir != "" {
			subPkgs = readPackagesFromImportCfg(filepath.Join(gm.OutDir, "lib", "importcfg"))
		}

		entry, exists := mergedMap[imp]
		if !exists {
			entry = &mergedVendorMod{
				importPath: imp,
				version:    normalizeGoModVersion(gm.Version),
				srcDir:     srcDir,
				pkgs:       make(map[string]bool),
			}
			mergedMap[imp] = entry
		} else if entry.srcDir == "" && srcDir != "" {
			entry.srcDir = srcDir
		}
		for _, sp := range subPkgs {
			if sp != "" {
				entry.pkgs[sp] = true
			}
		}
	}

	vendorMods := make([]*mergedVendorMod, 0, len(mergedMap))
	for _, vm := range mergedMap {
		if vm.srcDir != "" {
			vendorMods = append(vendorMods, vm)
		}
	}
	// Sort by importPath (shallowest ancestor first) so nested modules merge cleanly!
	sort.Slice(vendorMods, func(i, j int) bool { return vendorMods[i].importPath < vendorMods[j].importPath })

	// Detect ancestor modules that have nested child modules beneath them at ANY depth
	// (e.g. `google.golang.org/genproto` -> `googleapis/api`, `googleapis/rpc`) so
	// intermediate directories are materialized as real directories instead of read-only symlinks!
	nestedChildRels := make(map[string][]string)
	for i := range vendorMods {
		prefix := vendorMods[i].importPath + "/"
		for j := i + 1; j < len(vendorMods); j++ {
			if strings.HasPrefix(vendorMods[j].importPath, prefix) {
				rel := strings.TrimPrefix(vendorMods[j].importPath, prefix)
				nestedChildRels[vendorMods[i].importPath] = append(nestedChildRels[vendorMods[i].importPath], rel)
			}
		}
	}

	vendorRoot := filepath.Join(opts.OutDir, "vendor")
	if err := os.MkdirAll(vendorRoot, 0o755); err != nil {
		return nil, err
	}

	report := &AssemblyReport{}
	linkedMods := make([]*mergedVendorMod, 0, len(vendorMods))
	for _, vm := range vendorMods {
		linkTarget := filepath.Join(vendorRoot, filepath.FromSlash(vm.importPath))
		if err := linkVendorModule(vm.srcDir, linkTarget, nestedChildRels[vm.importPath], report); err != nil {
			return nil, fmt.Errorf("linking Go vendor module %s: %w", vm.importPath, err)
		}
		linkedMods = append(linkedMods, vm)
	}

	var modulesTxt strings.Builder
	for _, vm := range linkedMods {
		fmt.Fprintf(&modulesTxt, "# %s %s\n## explicit; go %s\n", vm.importPath, vm.version, goVersion)
		pkgList := make([]string, 0, len(vm.pkgs))
		for p := range vm.pkgs {
			pkgList = append(pkgList, p)
		}
		if len(pkgList) == 0 {
			pkgList = append(pkgList, vm.importPath)
		}
		sort.Strings(pkgList)
		for _, p := range pkgList {
			fmt.Fprintf(&modulesTxt, "%s\n", p)
		}
	}

	modulesTxtPath := filepath.Join(vendorRoot, "modules.txt")
	if err := os.WriteFile(modulesTxtPath, []byte(modulesTxt.String()), 0o644); err != nil {
		return nil, err
	}

	// Emit a matching synthetic `go.mod` listing every vendored module at its exact
	// `vendor/modules.txt` version (preserving local `replace` directives from SrcGoMod).
	var srcModPath string
	var localReplaces []string
	if opts.SrcGoMod != "" {
		srcModPath, localReplaces = parseGoModHeaderAndReplaces(opts.SrcGoMod)
	}
	modPath := opts.ModulePath
	if modPath == "" {
		modPath = srcModPath
	}
	if modPath == "" {
		modPath = "nixpm.local/module"
	}

	var synthMod strings.Builder
	fmt.Fprintf(&synthMod, "// Generated by nixpm — matches vendor/modules.txt for offline -mod=vendor tools\n")
	fmt.Fprintf(&synthMod, "module %s\n\ngo %s\n", modPath, goVersion)
	if len(linkedMods) > 0 {
		synthMod.WriteString("\nrequire (\n")
		for _, vm := range linkedMods {
			fmt.Fprintf(&synthMod, "\t%s %s\n", vm.importPath, vm.version)
		}
		synthMod.WriteString(")\n")
	}
	for _, rep := range localReplaces {
		fmt.Fprintf(&synthMod, "%s\n", rep)
	}
	goModPath := filepath.Join(opts.OutDir, "go.mod")
	if err := os.WriteFile(goModPath, []byte(synthMod.String()), 0o644); err != nil {
		return nil, err
	}

	return &GoVendorResult{
		ModulesCount:    len(linkedMods),
		SymlinksCreated: report.SymlinksCreated,
		VendorDir:       vendorRoot,
		ModulesTxtPath:  modulesTxtPath,
		GoModPath:       goModPath,
	}, nil
}

func readPackagesFromImportCfg(importCfgPath string) []string {
	data, err := os.ReadFile(importCfgPath)
	if err != nil {
		return nil
	}
	seen := make(map[string]bool)
	var pkgs []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "packagefile ") {
			continue
		}
		rest := strings.TrimPrefix(line, "packagefile ")
		if eq := strings.IndexByte(rest, '='); eq > 0 {
			pkgImp := rest[:eq]
			if !seen[pkgImp] {
				seen[pkgImp] = true
				pkgs = append(pkgs, pkgImp)
			}
		}
	}
	sort.Strings(pkgs)
	return pkgs
}
