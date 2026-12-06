package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
)

const goClustersFilename = "go-clusters.json"

// GoClusterIndex maps Go module import path -> (relative subpackage dir -> cluster name).
// Example:
//
//	"github.com/golang-migrate/migrate/v4": {
//	  "database/pgx/v5": "database/pgx/v5",
//	  "database/postgres": "database/postgres",
//	}
type GoClusterIndex map[string]map[string]string

// GoClusterSpec describes one optional subpackage cluster inside a Go module's extra.clusters map.
type GoClusterSpec struct {
	Pkgs            []string `json:"pkgs"`
	Deps            []string `json:"deps,omitempty"`
	Cgo             bool     `json:"cgo,omitempty"`
	NoCore          bool     `json:"noCore,omitempty"`
	Native          []string `json:"native,omitempty"`
	Libs            []string `json:"libs,omitempty"`
	AllowIncomplete bool     `json:"allowIncomplete,omitempty"`
	SourceOnly      bool     `json:"sourceOnly,omitempty"`
}

// splitGoClusterID splits "<mod>#<cluster>" into (mod, cluster, true), or (name, "", false).
func splitGoClusterID(name string) (string, string, bool) {
	if idx := strings.IndexByte(name, '#'); idx > 0 {
		return name[:idx], name[idx+1:], true
	}
	return name, "", false
}

// buildCanonicalGoClustersBytes scans all pkg/go/**/*.json shards under absReg and returns
// canonical formatted JSON bytes for go-clusters.json (plus the number of split modules).
// When 0 modules define extra.clusters, returns (nil, 0, nil).
func buildCanonicalGoClustersBytes(absReg string) ([]byte, int, error) {
	ecoDir := filepath.Join(absReg, "pkg", "go")
	if _, err := os.Stat(ecoDir); err != nil {
		return nil, 0, nil
	}
	idx := make(GoClusterIndex)
	var walkErr error
	_ = filepath.Walk(ecoDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".json") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			walkErr = err
			return err
		}
		var shard map[string][]json.RawMessage
		if err := json.Unmarshal(data, &shard); err != nil {
			walkErr = fmt.Errorf("parsing %s: %w", path, err)
			return walkErr
		}
		for modName, tuple := range shard {
			if len(tuple) < 6 || string(tuple[5]) == "null" {
				continue
			}
			var extra struct {
				Imp      string                   `json:"imp"`
				Clusters map[string]GoClusterSpec `json:"clusters"`
			}
			if err := json.Unmarshal(tuple[5], &extra); err != nil || len(extra.Clusters) == 0 {
				continue
			}
			modKey := modName
			subMap := idx[modKey]
			if subMap == nil {
				subMap = make(map[string]string)
				idx[modKey] = subMap
			}
			for cname, cspec := range extra.Clusters {
				for _, pkgRel := range cspec.Pkgs {
					pkgRel = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(pkgRel)), "./")
					if pkgRel == "" {
						pkgRel = "."
					}
					subMap[pkgRel] = cname
				}
			}
		}
		return nil
	})
	if walkErr != nil {
		return nil, 0, walkErr
	}
	if len(idx) == 0 {
		return nil, 0, nil
	}
	b, err := marshalIndentNoEscape(idx)
	if err != nil {
		return nil, 0, err
	}
	return b, len(idx), nil
}

// regenerateGoClustersIndex writes or removes go-clusters.json in absReg to stay in sync with pkg/go shards.
func regenerateGoClustersIndex(absReg string) (int, error) {
	p := filepath.Join(absReg, goClustersFilename)
	data, count, err := buildCanonicalGoClustersBytes(absReg)
	if err != nil {
		return 0, err
	}
	if count == 0 {
		_ = os.Remove(p)
		return 0, nil
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		return 0, err
	}
	return count, nil
}

// loadGoClusterIndex reads go-clusters.json from a local registry directory (or flake store path).
// Missing files return an empty index without error so older/custom registries work seamlessly.
func loadGoClusterIndex(regDir string) GoClusterIndex {
	if regDir == "" {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(regDir, goClustersFilename))
	if err != nil {
		return nil
	}
	var idx GoClusterIndex
	if err := json.Unmarshal(data, &idx); err != nil {
		return nil
	}
	return idx
}

// scanLocalGoImports walks rootDir and extracts all unique third-party Go import paths
// from every .go file (including *_test.go) using fast parser.ImportsOnly AST parsing.
func scanLocalGoImports(rootDir string) []string {
	if rootDir == "" {
		return nil
	}
	fset := token.NewFileSet()
	seen := make(map[string]bool)
	_ = filepath.WalkDir(rootDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != rootDir {
				name := d.Name()
				if strings.HasPrefix(name, ".") || name == "vendor" || name == "node_modules" || name == "testdata" || name == "target" || name == "dist" {
					return filepath.SkipDir
				}
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			return nil
		}
		for _, imp := range f.Imports {
			pathVal, err := strconv.Unquote(imp.Path.Value)
			if err != nil || pathVal == "" || pathVal == "C" {
				continue
			}
			// Only third-party / domain-qualified imports (stdlib has no dot in first segment)
			first := pathVal
			if slash := strings.IndexByte(first, '/'); slash > 0 {
				first = first[:slash]
			}
			if !strings.Contains(first, ".") {
				continue
			}
			seen[pathVal] = true
		}
		return nil
	})
	out := make([]string, 0, len(seen))
	for imp := range seen {
		out = append(out, imp)
	}
	sort.Strings(out)
	return out
}

// matchImportsToGoClusters checks localImports against regClusters for the given allowed
// modules (modName -> regName) and returns deduplicated (modName, clusterName, regName) triples.
type matchedGoCluster struct {
	Module   string
	Cluster  string
	Registry string
}

func matchImportsToGoClusters(
	localImports []string,
	modRegs map[string]string,
	regClusters map[string]GoClusterIndex,
) []matchedGoCluster {
	if len(localImports) == 0 || len(modRegs) == 0 {
		return nil
	}
	seen := make(map[string]bool)
	var out []matchedGoCluster
	for _, imp := range localImports {
		for mod, regName := range modRegs {
			idx := regClusters[regName]
			if len(idx) == 0 {
				continue
			}
			subMap := idx[mod]
			if len(subMap) == 0 {
				continue
			}
			var rel string
			if imp == mod {
				rel = "."
			} else if strings.HasPrefix(imp, mod+"/") {
				rel = strings.TrimPrefix(imp, mod+"/")
			} else {
				continue
			}
			if cname, ok := subMap[rel]; ok && cname != "" {
				key := regName + "|" + mod + "#" + cname
				if !seen[key] {
					seen[key] = true
					out = append(out, matchedGoCluster{
						Module:   mod,
						Cluster:  cname,
						Registry: regName,
					})
				}
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Registry != out[j].Registry {
			return out[i].Registry < out[j].Registry
		}
		if out[i].Module != out[j].Module {
			return out[i].Module < out[j].Module
		}
		return out[i].Cluster < out[j].Cluster
	})
	return out
}

// expandGoClusterReqs inspects direct Go dependency specs against each referenced registry's
// go-clusters.json and appends any required optional subpackage cluster requests (`<mod>#<cluster>`)
// based on:
//  1. Explicit `subpkgs = [...]` (or `["*"]`) on `[deps.go]` in nixpm.toml
//  2. Fast AST import scan of local `.go` and `*_test.go` files under workDir
//
// Returns the expanded directReqs, the loaded per-registry cluster indices, and the local imports
// (cached so callers don't need to re-scan workDir for transitive cluster checks).
func expandGoClusterReqs(
	workDir string,
	directReqs []directReq,
	regPaths map[string]string,
) ([]directReq, map[string]GoClusterIndex, []string) {
	regClusters := make(map[string]GoClusterIndex, len(regPaths))
	hasAnyClusters := false
	for regName, regDir := range regPaths {
		if idx := loadGoClusterIndex(regDir); len(idx) > 0 {
			regClusters[regName] = idx
			hasAnyClusters = true
		}
	}
	if !hasAnyClusters {
		return directReqs, regClusters, nil
	}

	existing := make(map[string]bool, len(directReqs))
	directGoModRegs := make(map[string]string)
	hasDirectSplitMod := false
	for _, r := range directReqs {
		if r.eco != "go" || r.spec.IsPrivate() {
			continue
		}
		pkg := r.spec.Package
		if pkg == "" {
			pkg = r.spec.Key
		}
		existing[r.registry+"|"+pkg] = true
		if _, _, isCluster := splitGoClusterID(pkg); !isCluster {
			directGoModRegs[pkg] = r.registry
			if idx := regClusters[r.registry]; len(idx[pkg]) > 0 {
				hasDirectSplitMod = true
			}
		}
	}

	expanded := append([]directReq(nil), directReqs...)
	addCluster := func(mod, cname, regName string) {
		cid := mod + "#" + cname
		key := regName + "|" + cid
		if existing[key] {
			return
		}
		existing[key] = true
		expanded = append(expanded, directReq{
			eco: "go",
			spec: manifest.DepSpec{
				Key:      cid,
				Package:  cid,
				Registry: regName,
			},
			registry: regName,
		})
	}

	// 1. Honor explicit `subpkgs = [...]` in nixpm.toml
	for _, r := range directReqs {
		if r.eco != "go" || r.spec.IsPrivate() || len(r.spec.Subpkgs) == 0 {
			continue
		}
		mod := r.spec.Package
		if mod == "" {
			mod = r.spec.Key
		}
		subMap := regClusters[r.registry][mod]
		if len(subMap) == 0 {
			continue
		}
		allClusterNames := make(map[string]bool)
		for _, cn := range subMap {
			allClusterNames[cn] = true
		}
		for _, want := range r.spec.Subpkgs {
			want = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(want)), "./")
			if want == "*" {
				names := make([]string, 0, len(allClusterNames))
				for cn := range allClusterNames {
					names = append(names, cn)
				}
				sort.Strings(names)
				for _, cn := range names {
					addCluster(mod, cn, r.registry)
				}
				continue
			}
			if allClusterNames[want] {
				addCluster(mod, want, r.registry)
			} else if cn, ok := subMap[want]; ok {
				addCluster(mod, cn, r.registry)
			}
		}
	}

	// 2. Auto-detect clusters imported by local .go / *_test.go files
	var localImports []string
	if hasDirectSplitMod || len(directGoModRegs) > 0 {
		localImports = scanLocalGoImports(workDir)
		for _, hit := range matchImportsToGoClusters(localImports, directGoModRegs, regClusters) {
			addCluster(hit.Module, hit.Cluster, hit.Registry)
		}
	}

	return expanded, regClusters, localImports
}

// writeShimGoClustersIndex saves the merged go-clusters.json into .nixpm/.../go/go-clusters.json
// so `nixpm build` / `nixpm test` can provide actionable hints when a developer adds an import
// of a previously unrealized optional Go subpackage cluster.
func writeShimGoClustersIndex(shimRoot string, regClusters map[string]GoClusterIndex) {
	if len(regClusters) == 0 {
		return
	}
	merged := make(GoClusterIndex)
	for _, idx := range regClusters {
		for mod, subMap := range idx {
			dst := merged[mod]
			if dst == nil {
				dst = make(map[string]string, len(subMap))
				merged[mod] = dst
			}
			for rel, cname := range subMap {
				dst[rel] = cname
			}
		}
	}
	if len(merged) == 0 {
		return
	}
	data, err := marshalIndentNoEscape(merged)
	if err != nil {
		return
	}
	goDir := filepath.Join(shimRoot, "go")
	_ = os.MkdirAll(goDir, 0o755)
	_ = os.WriteFile(filepath.Join(goDir, goClustersFilename), data, 0o644)
}

// formatGoClusterHint checks whether any missing Go import reported by build/test corresponds
// to an optional subpackage cluster in .nixpm/.../go/go-clusters.json and returns a hint string.
func formatGoClusterHint(shimRoot string, missingImports []string) string {
	if len(missingImports) == 0 {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(shimRoot, "go", goClustersFilename))
	if err != nil {
		return ""
	}
	var idx GoClusterIndex
	if err := json.Unmarshal(data, &idx); err != nil || len(idx) == 0 {
		return ""
	}
	var matched []string
	seen := make(map[string]bool)
	for _, imp := range missingImports {
		for mod, subMap := range idx {
			var rel string
			if imp == mod {
				rel = "."
			} else if strings.HasPrefix(imp, mod+"/") {
				rel = strings.TrimPrefix(imp, mod+"/")
			} else {
				continue
			}
			if cname, ok := subMap[rel]; ok && cname != "" {
				cid := mod + "#" + cname
				if !seen[cid] {
					seen[cid] = true
					matched = append(matched, fmt.Sprintf("%s (cluster %s)", imp, cid))
				}
			}
		}
	}
	if len(matched) == 0 {
		return ""
	}
	sort.Strings(matched)
	var b bytes.Buffer
	fmt.Fprintf(&b, "\nhint: %s available as optional Go subpackage cluster(s) in the registry — run 'nixpm install' to fetch from cache",
		strings.Join(matched, ", "))
	return b.String()
}

// goSplitScanResult holds the result of automatically partitioning a Go module into
// a lean core derivation + isolated per-dep-cone clusters (`extra.clusters`).
type goSplitScanResult struct {
	CoreDeps     []detectedDep
	CoreUsesCgo  bool
	CorePkgs     []string // set only when a non-core dir is an ancestor of a core pkg
	CoreSkip     []string // minimal skip dirs for core when CorePkgs is empty
	Clusters     map[string]GoClusterSpec
	UnbuiltPkgs  map[string][]string // rel -> missing external module names
}

// splitGoModuleClusters analyzes every non-main Go package under modRoot and partitions the
// module into a lean core + isolated optional clusters for subpackages whose external
// dependency cone goes beyond core (or introduces CGO when core is pure-Go).
func splitGoModuleClusters(
	modRoot, modPath string,
	corePkgsFilter, skipFilter []string,
	goModReqs map[string]string,
	existingMods map[string]bool,
) goSplitScanResult {
	skipSet := make(map[string]bool, len(skipFilter))
	for _, s := range skipFilter {
		s = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(s)), "./")
		if s != "" {
			skipSet[s] = true
		}
	}

	ctx := build.Default
	ctx.GOOS = "linux"
	ctx.GOARCH = "amd64"
	ctx.CgoEnabled = true
	ctx.GOPATH = ""
	ctx.UseAllFiles = false

	type scannedPkg struct {
		rel     string
		imp     string
		isCgo   bool
		imports []string
	}
	pkgsByRel := make(map[string]*scannedPkg)
	relByImp := make(map[string]string)

	_ = filepath.WalkDir(modRoot, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(modRoot, p)
		if err != nil {
			return nil
		}
		relSlash := strings.TrimPrefix(filepath.ToSlash(rel), "./")
		if relSlash == "" {
			relSlash = "."
		}
		base := d.Name()
		if relSlash != "." {
			if strings.HasPrefix(base, ".") || strings.HasPrefix(base, "_") || base == "testdata" || base == "vendor" || base == "node_modules" {
				return filepath.SkipDir
			}
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil {
				return filepath.SkipDir
			}
		}
		if skipSet[relSlash] {
			return filepath.SkipDir
		}

		bpkg, err := ctx.ImportDir(p, 0)
		if err != nil {
			bpkg = nil
		}
		var imports []string
		isCgo := false
		if bpkg != nil {
			if bpkg.Name == "main" || (len(bpkg.GoFiles) == 0 && len(bpkg.CgoFiles) == 0) {
				return nil
			}
			isCgo = len(bpkg.CgoFiles) > 0
			imports = bpkg.Imports
		} else {
			fset := token.NewFileSet()
			entries, rerr := os.ReadDir(p)
			if rerr != nil {
				return nil
			}
			pkgName := ""
			impSeen := map[string]bool{}
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
					continue
				}
				f, perr := parser.ParseFile(fset, filepath.Join(p, e.Name()), nil, parser.ImportsOnly)
				if perr != nil {
					continue
				}
				if pkgName == "" {
					pkgName = f.Name.Name
				}
				for _, is := range f.Imports {
					val := strings.Trim(is.Path.Value, `"`)
					if val == "C" {
						isCgo = true
					}
					if !impSeen[val] {
						impSeen[val] = true
						imports = append(imports, val)
					}
				}
			}
			if pkgName == "" || pkgName == "main" {
				return nil
			}
		}
		imp := modPath
		if relSlash != "." {
			imp = path.Join(modPath, relSlash)
		}
		pkgsByRel[relSlash] = &scannedPkg{rel: relSlash, imp: imp, isCgo: isCgo, imports: imports}
		relByImp[imp] = relSlash
		return nil
	})

	// Build direct intra-module edges & direct external module deps per package
	intraAdj := make(map[string][]string, len(pkgsByRel))
	directExt := make(map[string]map[string]string, len(pkgsByRel)) // rel -> extMod -> verHint
	for rel, sp := range pkgsByRel {
		exts := make(map[string]string)
		for _, imp := range sp.imports {
			if imp == "C" {
				sp.isCgo = true
				continue
			}
			if subRel, ok := relByImp[imp]; ok {
				intraAdj[rel] = append(intraAdj[rel], subRel)
				continue
			}
			if imp == modPath || strings.HasPrefix(imp, modPath+"/") {
				continue
			}
			firstSeg := imp
			if slash := strings.IndexByte(imp, '/'); slash >= 0 {
				firstSeg = imp[:slash]
			}
			if !strings.Contains(firstSeg, ".") {
				continue
			}
			mod, verHint := mapImportToGoModule(imp, goModReqs, existingMods)
			if mod != "" && mod != modPath {
				if _, ok := exts[mod]; !ok || exts[mod] == "" {
					exts[mod] = verHint
				}
			}
		}
		directExt[rel] = exts
	}

	// Compute transitive intra-module cone, external dep cone, and transitive CGO per package
	intraCone := make(map[string]map[string]bool, len(pkgsByRel))
	extCone := make(map[string]map[string]string, len(pkgsByRel))
	cgoCone := make(map[string]bool, len(pkgsByRel))
	for start := range pkgsByRel {
		vis := map[string]bool{start: true}
		q := []string{start}
		exts := make(map[string]string)
		usesCgo := false
		for len(q) > 0 {
			cur := q[0]
			q = q[1:]
			if sp := pkgsByRel[cur]; sp != nil && sp.isCgo {
				usesCgo = true
			}
			for m, vh := range directExt[cur] {
				if _, ok := exts[m]; !ok || exts[m] == "" {
					exts[m] = vh
				}
			}
			for _, nxt := range intraAdj[cur] {
				if !vis[nxt] {
					vis[nxt] = true
					q = append(q, nxt)
				}
			}
		}
		intraCone[start] = vis
		extCone[start] = exts
		cgoCone[start] = usesCgo
	}

	// Determine core seed packages
	coreSeeds := make(map[string]bool)
	if len(corePkgsFilter) > 0 {
		for _, raw := range corePkgsFilter {
			r := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "./")
			if r == "" {
				r = "."
			}
			if _, ok := pkgsByRel[r]; ok {
				coreSeeds[r] = true
			}
			// Also allow prefix matching (e.g. "ddtrace" selects all ddtrace/* packages)
			for rel := range pkgsByRel {
				if rel == r || strings.HasPrefix(rel, r+"/") {
					coreSeeds[rel] = true
				}
			}
		}
	} else if _, hasRoot := pkgsByRel["."]; hasRoot {
		coreSeeds["."] = true
	} else {
		for rel, exts := range extCone {
			if len(exts) == 0 && !cgoCone[rel] {
				coreSeeds[rel] = true
			}
		}
	}

	coreSet := make(map[string]bool)
	coreDeps := make(map[string]string)
	coreCgo := false
	for seed := range coreSeeds {
		if cgoCone[seed] {
			coreCgo = true
		}
		for rel := range intraCone[seed] {
			coreSet[rel] = true
		}
		for m, vh := range extCone[seed] {
			if _, ok := coreDeps[m]; !ok || coreDeps[m] == "" {
				coreDeps[m] = vh
			}
		}
	}
	// Promote any other package whose transitive external deps are a subset of coreDeps (and doesn't add CGO)
	for rel, exts := range extCone {
		if coreSet[rel] {
			continue
		}
		if cgoCone[rel] && !coreCgo {
			continue
		}
		subset := true
		for m := range exts {
			if _, ok := coreDeps[m]; !ok {
				subset = false
				break
			}
		}
		if subset {
			for sub := range intraCone[rel] {
				coreSet[sub] = true
			}
		}
	}

	// Partition non-core packages into buildable clusters vs unbuilt (missing registry deps)
	type clusterBuilder struct {
		primary map[string]bool
		pkgs    map[string]bool
		deps    map[string]bool
		usesCgo bool
	}
	byKey := make(map[string]*clusterBuilder)
	pkgToGroupKey := make(map[string]string)
	unbuilt := make(map[string][]string)

	allRels := make([]string, 0, len(pkgsByRel))
	for rel := range pkgsByRel {
		allRels = append(allRels, rel)
	}
	sort.Strings(allRels)

	for _, rel := range allRels {
		if coreSet[rel] {
			continue
		}
		var missing []string
		var extraDeps []string
		for m := range extCone[rel] {
			if _, inCore := coreDeps[m]; inCore {
				continue
			}
			extraDeps = append(extraDeps, m)
			if !existingMods[m] {
				missing = append(missing, m)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			unbuilt[rel] = missing
			continue
		}
		sort.Strings(extraDeps)
		// Group key combines top-2/3 path prefix + exact extra deps so helper subpackages
		// under the same driver stay in one cluster while distinct drivers stay separate!
		segs := strings.Split(rel, "/")
		prefixKey := rel
		if len(segs) >= 2 && (segs[0] == "database" || segs[0] == "source" || segs[0] == "ext" || segs[0] == "store") {
			prefixKey = rel
		} else if len(segs) >= 3 && segs[0] == "contrib" {
			prefixKey = strings.Join(segs[:3], "/")
		} else if len(segs) >= 2 {
			prefixKey = strings.Join(segs[:2], "/")
		}
		groupKey := prefixKey + "|" + strings.Join(extraDeps, ",")
		cb := byKey[groupKey]
		if cb == nil {
			cb = &clusterBuilder{
				primary: make(map[string]bool),
				pkgs:    make(map[string]bool),
				deps:    make(map[string]bool),
			}
			byKey[groupKey] = cb
		}
		cb.primary[rel] = true
		pkgToGroupKey[rel] = groupKey
		for _, m := range extraDeps {
			cb.deps[m] = true
		}
		if cgoCone[rel] {
			cb.usesCgo = true
		}
	}

	// Assign stable unique names to each cluster from its primary packages first
	groupKeys := make([]string, 0, len(byKey))
	for k := range byKey {
		groupKeys = append(groupKeys, k)
	}
	sort.Strings(groupKeys)
	groupName := make(map[string]string, len(byKey))
	usedNames := make(map[string]bool, len(byKey))
	for _, gk := range groupKeys {
		cb := byKey[gk]
		primList := make([]string, 0, len(cb.primary))
		for p := range cb.primary {
			primList = append(primList, p)
		}
		sort.Strings(primList)
		cname := commonRelPrefix(primList)
		if cname == "" || cname == "." || usedNames[cname] {
			cname = primList[0]
		}
		usedNames[cname] = true
		groupName[gk] = cname
	}

	// Now materialize each cluster's exact pkgs and deps, linking cross-cluster intra-module
	// dependencies via "<mod>#<otherCluster>" instead of duplicating .a compilation!
	clusters := make(map[string]GoClusterSpec, len(byKey))
	for _, gk := range groupKeys {
		cb := byKey[gk]
		cname := groupName[gk]
		for p := range cb.primary {
			cb.pkgs[p] = true
			for sub := range intraCone[p] {
				if coreSet[sub] || cb.primary[sub] {
					continue
				}
				if otherGK, ok := pkgToGroupKey[sub]; ok && otherGK != gk {
					cb.deps[modPath+"#"+groupName[otherGK]] = true
				} else {
					cb.pkgs[sub] = true
				}
			}
		}
		pkgList := make([]string, 0, len(cb.pkgs))
		for p := range cb.pkgs {
			pkgList = append(pkgList, p)
		}
		sort.Strings(pkgList)
		depList := make([]string, 0, len(cb.deps))
		for d := range cb.deps {
			depList = append(depList, d)
		}
		sort.Strings(depList)
		clusters[cname] = GoClusterSpec{
			Pkgs: pkgList,
			Deps: depList,
			Cgo:  cb.usesCgo,
		}
	}

	// Compute core's skip list (or exact corePkgs if any non-core dir is an ancestor of a core pkg)
	hasNonCoreAncestorOfCore := false
	for rel := range pkgsByRel {
		if coreSet[rel] {
			continue
		}
		prefix := rel + "/"
		for crel := range coreSet {
			if strings.HasPrefix(crel, prefix) {
				hasNonCoreAncestorOfCore = true
				break
			}
		}
		if hasNonCoreAncestorOfCore {
			break
		}
	}

	var res goSplitScanResult
	res.CoreUsesCgo = coreCgo
	res.Clusters = clusters
	res.UnbuiltPkgs = unbuilt
	for m, vh := range coreDeps {
		res.CoreDeps = append(res.CoreDeps, detectedDep{Name: m, VersionHint: vh})
	}
	sort.Slice(res.CoreDeps, func(i, j int) bool { return res.CoreDeps[i].Name < res.CoreDeps[j].Name })

	if hasNonCoreAncestorOfCore {
		for crel := range coreSet {
			res.CorePkgs = append(res.CorePkgs, crel)
		}
		sort.Strings(res.CorePkgs)
	} else {
		skipAll := make(map[string]bool)
		for s := range skipSet {
			skipAll[s] = true
		}
		for rel := range pkgsByRel {
			if !coreSet[rel] {
				skipAll[rel] = true
			}
		}
		// Deduplicate redundant child skips (already covered by a skipped ancestor dir)
		rawSkips := make([]string, 0, len(skipAll))
		for s := range skipAll {
			rawSkips = append(rawSkips, s)
		}
		sort.Strings(rawSkips)
		for _, s := range rawSkips {
			covered := false
			for _, kept := range res.CoreSkip {
				if strings.HasPrefix(s, kept+"/") {
					covered = true
					break
				}
			}
			if !covered {
				res.CoreSkip = append(res.CoreSkip, s)
			}
		}
	}
	return res
}

func commonRelPrefix(rels []string) string {
	if len(rels) == 0 {
		return ""
	}
	if len(rels) == 1 {
		return rels[0]
	}
	segs := strings.Split(rels[0], "/")
	for _, r := range rels[1:] {
		other := strings.Split(r, "/")
		n := len(segs)
		if len(other) < n {
			n = len(other)
		}
		i := 0
		for i < n && segs[i] == other[i] {
			i++
		}
		segs = segs[:i]
	}
	return strings.Join(segs, "/")
}
