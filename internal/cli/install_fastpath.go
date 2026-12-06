package cli

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/shim"
)

const installStateSchema = "nixpm.install-state/v1"

type installState struct {
	Schema     string   `json:"schema"`
	Digest     string   `json:"digest"`
	Ecosystems []string `json:"ecosystems"`
	TotalPkgs  int      `json:"totalPkgs"`
	DirectPkgs int      `json:"directPkgs"`
	Symlinks   int      `json:"symlinks"`
	Binaries   []string `json:"binaries,omitempty"`
}

func installStatePath(projectDir string) string {
	return filepath.Join(projectDir, shim.NixpmDir, "install-state.json")
}

// computeInstallInputDigest hashes every input that determines a local `nixpm install`
// outcome (nixpm.toml, includes, nixpm.lock, local path: registries' flake/meta/index/lib/shards,
// local overrides, and local private path deps). Returns ("", false) if any input is a
// floating remote reference that should be checked via Nix.
func computeInstallInputDigest(
	projectDir, system string,
	m *manifest.Manifest,
	resolvedRefs map[string]string,
	lf *manifest.Lockfile,
	opts InstallOptions,
) (string, bool) {
	h := sha256.New()
	writeKV := func(k, v string) {
		_, _ = io.WriteString(h, k)
		_, _ = io.WriteString(h, "=")
		_, _ = io.WriteString(h, v)
		_, _ = io.WriteString(h, "\n")
	}

	writeKV("schema", installStateSchema)
	writeKV("system", system)
	writeKV("systems", strings.Join(opts.Systems, ","))
	writeKV("withSrc", fmt.Sprintf("%v", opts.WithSrc || m.Build.Go.GenerateVendor))
	writeKV("needJSTypes", fmt.Sprintf("%v", projectNeedsJSTypes(projectDir, m)))
	writeKV("minAge", opts.MinAge)
	writeKV("ignoreMinAge", fmt.Sprintf("%v", opts.IgnoreMinAge))

	// Hash nixpm.toml + all included manifest fragments
	if !hashFileInto(h, filepath.Join(projectDir, manifest.ManifestFilename)) {
		return "", false
	}
	for _, pat := range m.Project.Include {
		fullPat := pat
		if !filepath.IsAbs(fullPat) {
			fullPat = filepath.Join(projectDir, fullPat)
		}
		matches, _ := filepath.Glob(fullPat)
		sort.Strings(matches)
		for _, match := range matches {
			if !hashFileInto(h, match) {
				return "", false
			}
		}
	}

	// Hash nixpm.lock itself (if missing/modified, warm fast-path misses)
	if !hashFileInto(h, filepath.Join(projectDir, manifest.LockfileFilename)) {
		return "", false
	}

	// Check & hash all named registries (must be local path: registries for zero-nix fast-path)
	regNames := make([]string, 0, len(resolvedRefs))
	for k := range resolvedRefs {
		regNames = append(regNames, k)
	}
	sort.Strings(regNames)

	for _, name := range regNames {
		ref := resolvedRefs[name]
		if !strings.HasPrefix(ref, "path:") {
			return "", false
		}
		regDir := strings.TrimPrefix(ref, "path:")
		writeKV("reg:"+name, regDir)
		for _, top := range []string{"flake.nix", "flake.lock", "meta.json", "index.json", goClustersFilename} {
			p := filepath.Join(regDir, top)
			if _, err := os.Stat(p); err == nil {
				if !hashFileInto(h, p) {
					return "", false
				}
			}
		}
		// Hash all builder files under lib/
		libDir := filepath.Join(regDir, "lib")
		if fi, err := os.Stat(libDir); err == nil && fi.IsDir() {
			if !hashDirInto(h, libDir) {
				return "", false
			}
		}
		// Hash legacy packages/ dir if present (small hotfix/custom registries)
		legacyPkgs := filepath.Join(regDir, "packages")
		if fi, err := os.Stat(legacyPkgs); err == nil && fi.IsDir() {
			if !hashDirInto(h, legacyPkgs) {
				return "", false
			}
		}
		// Pre-index existing local src/<eco> entries once (eliminates N stat ENOENTs for remote pkgs!)
		localSrcIndex := make(map[string]map[string]bool)
		for _, eco := range []string{"js", "go", "rust"} {
			if ents, err := os.ReadDir(filepath.Join(regDir, "src", eco)); err == nil {
				mset := make(map[string]bool, len(ents))
				for _, e := range ents {
					mset[e.Name()] = true
				}
				localSrcIndex[eco] = mset
			}
		}
		// Hash exact v3 shard files & local src/ dirs for every package in lockfile + direct deps
		shardSeen := make(map[string]bool)
		hashPkgShard := func(eco, pkgName string) bool {
			sp := filepath.Join(regDir, filepath.FromSlash(shardRelPathFor(eco, pkgName)))
			if !shardSeen[sp] {
				shardSeen[sp] = true
				if _, err := os.Stat(sp); err == nil {
					if !hashFileInto(h, sp) {
						return false
					}
				}
			}
			// Only stat regDir/src/<eco>/<pkgName> if its top-level name exists in regDir/src/<eco>
			topPart := strings.SplitN(pkgName, "/", 2)[0]
			if localSrcIndex[eco][topPart] {
				srcP := filepath.Join(regDir, "src", eco, filepath.FromSlash(pkgName))
				if fi, err := os.Stat(srcP); err == nil && fi.IsDir() {
					if !hashDirInto(h, srcP) {
						return false
					}
				}
			}
			return true
		}
		if lf != nil {
			for _, lp := range lf.Packages {
				if !hashPkgShard(lp.Ecosystem, lp.Name) {
					return "", false
				}
			}
		}
		for _, eco := range []string{"js", "go", "rust"} {
			for _, dep := range m.Deps[eco] {
				if dep.Path != "" {
					depDir := dep.Path
					if !filepath.IsAbs(depDir) {
						depDir = filepath.Join(projectDir, depDir)
					}
					if !hashDirInto(h, depDir) {
						return "", false
					}
				} else if dep.Git != "" {
					// Floating or git private deps should re-check via Nix unless rev is pinned
					if len(dep.Rev) < 40 {
						return "", false
					}
					writeKV("privgit:"+eco+"/"+dep.Package, dep.Git+"@"+dep.Rev)
				} else {
					if !hashPkgShard(eco, dep.Package) {
						return "", false
					}
				}
			}
			for _, ov := range m.Overrides[eco] {
				if ov.Path != "" {
					ovDir := ov.Path
					if !filepath.IsAbs(ovDir) {
						ovDir = filepath.Join(projectDir, ovDir)
					}
					if !hashDirInto(h, ovDir) {
						return "", false
					}
				}
			}
		}
	}

	// If any local registry defines Go subpackage clusters and the project has Go deps,
	// include the resolved cluster IDs in the digest so adding a new cluster import
	// invalidates the warm fast-path while normal edits still hit in ~2ms!
	if len(m.Deps["go"]) > 0 {
		localRegPaths := make(map[string]string, len(resolvedRefs))
		for k, ref := range resolvedRefs {
			if strings.HasPrefix(ref, "path:") {
				localRegPaths[k] = strings.TrimPrefix(ref, "path:")
			}
		}
		var goReqs []directReq
		for _, dep := range m.Deps["go"] {
			regName := dep.Registry
			if regName == "" {
				regName = "default"
			}
			goReqs = append(goReqs, directReq{eco: "go", spec: dep, registry: regName})
		}
		expanded, _, _ := expandGoClusterReqs(m.GoWorkDir(projectDir), goReqs, localRegPaths)
		if len(expanded) > len(goReqs) {
			var cids []string
			for _, r := range expanded[len(goReqs):] {
				cids = append(cids, r.registry+"/"+r.spec.Package)
			}
			sort.Strings(cids)
			writeKV("goClusters", strings.Join(cids, ","))
		}
	}

	return hex.EncodeToString(h.Sum(nil)), true
}

func hashFileInto(h io.Writer, path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	_, _ = io.WriteString(h, "F:"+filepath.ToSlash(path)+"\x00")
	_, _ = h.Write(data)
	_, _ = io.WriteString(h, "\n")
	return true
}

func hashDirInto(h io.Writer, root string) bool {
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			name := d.Name()
			if p != root && (name == ".git" || name == ".nixpm" || name == "node_modules" || name == "dist" || name == "target") {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Type().IsRegular() {
			files = append(files, p)
		}
		return nil
	})
	if err != nil {
		return false
	}
	sort.Strings(files)
	for _, f := range files {
		if !hashFileInto(h, f) {
			return false
		}
	}
	return true
}

// tryWarmInstallFastPath checks if the project's .nixpm shims and nixpm.lock are
// already 100% up-to-date for all inputs, avoiding any Nix subprocess invocation!
func tryWarmInstallFastPath(
	projectDir, system string,
	m *manifest.Manifest,
	resolvedRefs map[string]string,
	opts InstallOptions,
	start time.Time,
) bool {
	stateBytes, err := os.ReadFile(installStatePath(projectDir))
	if err != nil {
		return false
	}
	var st installState
	if err := json.Unmarshal(stateBytes, &st); err != nil || st.Schema != installStateSchema || st.Digest == "" {
		return false
	}
	lf, err := manifest.LoadLockfile(projectDir)
	if err != nil {
		return false
	}
	if !lf.HasSystem(system) {
		manifest.HydrateStorePathsFromIndex(projectDir, lf, system)
	}
	if !lf.HasSystem(system) {
		return false
	}
	for _, extraSys := range opts.Systems {
		if !lf.HasSystem(extraSys) {
			return false
		}
	}
	digest, ok := computeInstallInputDigest(projectDir, system, m, resolvedRefs, lf, opts)
	if !ok || digest != st.Digest {
		return false
	}

	// Verify all locked store paths, toolchains, and key shim files still exist on disk
	nixpmDir := filepath.Join(projectDir, shim.NixpmDir)
	if _, err := os.Stat(filepath.Join(nixpmDir, "env.sh")); err != nil {
		return false
	}
	needSrc := opts.WithSrc || m.Build.Go.GenerateVendor
	for _, lp := range lf.Packages {
		art, ok := lp.ArtifactFor(system)
		if !ok {
			return false
		}
		if _, err := os.Stat(art.StorePath); err != nil {
			return false
		}
		if needSrc && (art.SrcPath == "" || func() bool { _, e := os.Stat(art.SrcPath); return e != nil }()) {
			return false
		}
		if art.TypesPath != "" {
			if _, err := os.Stat(art.TypesPath); err != nil {
				return false
			}
		}
	}
	for _, p := range lf.ToolchainsFor(system).AllPaths() {
		if _, err := os.Stat(p); err != nil {
			return false
		}
	}
	for _, eco := range st.Ecosystems {
		switch eco {
		case "js":
			if _, err := os.Lstat(filepath.Join(projectDir, "node_modules")); err != nil {
				return false
			}
			if _, err := os.Stat(filepath.Join(nixpmDir, "js", "nixpm-loader.mjs")); err != nil {
				return false
			}
		case "go":
			if _, err := os.Stat(filepath.Join(nixpmDir, "go", "importcfg.compile")); err != nil {
				return false
			}
		case "rust":
			if _, err := os.Stat(filepath.Join(nixpmDir, "rust", "rustc.args")); err != nil {
				return false
			}
		}
	}

	ecoStr := strings.Join(st.Ecosystems, ", ")
	if ecoStr == "" {
		ecoStr = "none"
	}
	transCount := st.TotalPkgs - st.DirectPkgs
	fmt.Printf("nixpm: up to date — %d packages (%d direct, %d transitive) across [%s] in %s (0 nix evals, 0 builds)\n",
		st.TotalPkgs, st.DirectPkgs, transCount, ecoStr, time.Since(start).Round(time.Millisecond))
	return true
}

func saveInstallState(
	projectDir, system string,
	m *manifest.Manifest,
	resolvedRefs map[string]string,
	lf *manifest.Lockfile,
	opts InstallOptions,
	report *shim.AssemblyReport,
	directCount int,
) {
	digest, ok := computeInstallInputDigest(projectDir, system, m, resolvedRefs, lf, opts)
	if !ok {
		return
	}
	st := installState{
		Schema:     installStateSchema,
		Digest:     digest,
		Ecosystems: report.Ecosystems,
		TotalPkgs:  len(lf.Packages),
		DirectPkgs: directCount,
		Symlinks:   report.SymlinksCreated,
		Binaries:   report.BinariesLinked,
	}
	data, err := json.Marshal(st)
	if err != nil {
		return
	}
	data = append(data, '\n')
	_ = os.WriteFile(installStatePath(projectDir), data, 0o644)
}
