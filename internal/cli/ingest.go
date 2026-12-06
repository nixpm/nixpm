package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"go/build"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

const ingestUserAgent = "nixpm/0.1 (+https://github.com/nixpm/nixpm)"

// cmdIngest automates onboarding or updating upstream packages from npm, Go module proxy,
// or crates.io directly into the ultra-compact nixpm/registry v3 2-level JSON shards.
// Supports `--recursive` to ingest an entire missing transitive dependency closure in one pass!
// Uses pure Go stdlib + `nix hash path --sri` (zero npm, zero Cargo, zero `go get`, zero Python!).
func cmdIngest(args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	regDir := fs.String("registry", "", "Path to local checkout of nixpm/registry (required)")
	customName := fs.String("name", "", "Optional registry package name override (e.g. version slot like hookified@1)")
	depsCSV := fs.String("deps", "", "Explicit comma-separated registry dependency names (overrides auto-detection)")
	buildDepsCSV := fs.String("build-deps", "", "Optional comma-separated Rust build.rs dependency names")
	featuresCSV := fs.String("features", "", "Optional comma-separated Rust crate features")
	nativeCSV := fs.String("native", "", "Optional comma-separated nixpkgs native C deps (e.g. zlib,openssl)")
	libsCSV := fs.String("libs", "", "Optional comma-separated C linker libs for -l (e.g. z,ssl)")
	goPkgsCSV := fs.String("pkgs", "", "Optional comma-separated Go subpackage dirs to compile (automatically includes internal deps & prunes unrelated fan-out)")
	goSkipCSV := fs.String("skip", "", "Optional comma-separated Go subpackage dirs to skip (e.g. contrib,cmd,examples)")
	goSplit := fs.Bool("split", false, "Split Go aggregator/cyclic module into lean core + isolated optional extra.clusters")
	goCorePkgsCSV := fs.String("core-pkgs", "", "Optional comma-separated Go core subpackage dirs/prefixes when using --split")
	recursive := fs.Bool("recursive", false, "Recursively ingest all missing transitive dependencies in topological order")
	maxDepth := fs.Int("max-depth", 8, "Maximum recursion depth for --recursive")
	minAgeFlag := fs.String("min-age", "0", "Optional minimum upstream release age before ingestion (default 0; release age policy is enforced client-side on install)")
	allowYoung := fs.Bool("allow-young", false, "Override explicit --min-age check")
	excludeMinAgeCSV := fs.String("exclude-min-age", "", "Comma-separated package names exempt from --min-age")
	verify := fs.Bool("verify", true, "Hermetically build and verify nixpm.pkg/v1 ABI via Nix after writing shard")
	dryRun := fs.Bool("dry-run", false, "Print the generated compact JSON tuple without modifying registry files")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"verify": true, "dry-run": true, "recursive": true, "allow-young": true, "split": true})); err != nil {
		return err
	}

	ingestSec := manifest.SecurityConfig{
		MinReleaseAgeExclude: splitCSV(*excludeMinAgeCSV),
	}
	minAgeDur, minAgeLabel, err := ingestSec.EffectiveMinReleaseAge(*minAgeFlag, *allowYoung)
	if err != nil {
		return fmt.Errorf("--min-age: %w", err)
	}

	if fs.NArg() != 1 || (*regDir == "" && !*dryRun) {
		return fmt.Errorf("usage: nixpm ingest --registry <dir> <npm:pkg[@ver] | gomod:mod[@ver] | crate:name[@ver]> [--recursive] [flags]")
	}
	rawSpec := fs.Arg(0)

	var absReg string
	if *regDir != "" {
		var err error
		absReg, err = filepath.Abs(*regDir)
		if err != nil {
			return err
		}
	}

	colon := strings.IndexByte(rawSpec, ':')
	if colon <= 0 {
		return fmt.Errorf("invalid spec %q (expected npm:pkg[@ver], gomod:mod[@ver], or crate:name[@ver])", rawSpec)
	}
	scheme := rawSpec[:colon]
	body := rawSpec[colon+1:]

	eco := ""
	switch scheme {
	case "npm":
		eco = "js"
	case "gomod":
		eco = "go"
	case "crate":
		eco = "rust"
	default:
		return fmt.Errorf("unsupported ingest scheme %q (supported: npm:, gomod:, crate:)", scheme)
	}

	existing := map[string]bool{}
	if absReg != "" {
		existing = listExistingRegistryPackages(absReg, eco)
	}

	inProgress := map[string]bool{}
	ingestedCount := 0

	var ingestOne func(specBody string, depth int, isRoot bool) (string, error)
	ingestOne = func(specBody string, depth int, isRoot bool) (string, error) {
		var res *ingestedPkg
		var err error
		switch scheme {
		case "npm":
			res, err = ingestNPM(specBody)
		case "gomod":
			var pkgsFilter, skipFilter, corePkgsFilter []string
			splitMode := false
			if isRoot {
				pkgsFilter = splitCSV(*goPkgsCSV)
				skipFilter = splitCSV(*goSkipCSV)
				splitMode = *goSplit
				corePkgsFilter = splitCSV(*goCorePkgsCSV)
			}
			res, err = ingestGoMod(specBody, pkgsFilter, skipFilter, splitMode, corePkgsFilter, existing)
		case "crate":
			res, err = ingestCrate(specBody)
		}
		if err != nil {
			return "", err
		}

		pkgName := res.DefaultName
		if isRoot && *customName != "" {
			pkgName = *customName
			if res.Ecosystem == "js" && pkgName != res.DefaultName {
				res.Extra["pkg"] = res.DefaultName
			}
		}

		// Enforce minimum release age policy (default 5d) before adopting upstream release!
		if minAgeDur > 0 && res.PublishedAt > 0 && !ingestSec.IsExcludedFromMinAge(res.Ecosystem, pkgName, res.Version) {
			pubTime := time.Unix(res.PublishedAt, 0).UTC()
			age := time.Since(pubTime)
			if age < minAgeDur {
				return "", fmt.Errorf(
					"refusing to ingest %s/%s@%s: published %s ago (%s), younger than minimum release age %s (override with --allow-young or --min-age 0 for urgent CVE patches)",
					res.Ecosystem, pkgName, res.Version, formatHumanAge(age), pubTime.Format(time.RFC3339), minAgeLabel,
				)
			}
		}

		// Recursively ingest missing transitive dependencies first (post-order!)
		if *recursive && !*dryRun && depth < *maxDepth {
			for _, dep := range res.DetectedDeps {
				if existing[dep.Name] || inProgress[dep.Name] {
					continue
				}
				inProgress[dep.Name] = true
				childSpec := dep.Name
				if dep.VersionHint != "" {
					childSpec = dep.Name + "@" + dep.VersionHint
				}
				fmt.Printf("  [recursive depth=%d] ingesting missing dependency %s:%s...\n", depth+1, scheme, childSpec)
				if _, err := ingestOne(childSpec, depth+1, false); err != nil {
					fmt.Printf("  [warn] skipped recursive dep %s: %v\n", dep.Name, err)
				}
			}
			for _, bdep := range res.DetectedBuildDeps {
				if existing[bdep.Name] || inProgress[bdep.Name] {
					continue
				}
				inProgress[bdep.Name] = true
				fmt.Printf("  [recursive depth=%d] ingesting missing build-dep %s:%s...\n", depth+1, scheme, bdep.Name)
				if _, err := ingestOne(bdep.Name, depth+1, false); err != nil {
					fmt.Printf("  [warn] skipped recursive build-dep %s: %v\n", bdep.Name, err)
				}
			}
		}

		// Determine final dependency list
		var deps []string
		var missingDeps []string
		if isRoot && strings.TrimSpace(*depsCSV) != "" {
			deps = splitCSV(*depsCSV)
		} else if len(res.DetectedDeps) > 0 && absReg != "" {
			seen := map[string]bool{}
			for _, d := range res.DetectedDeps {
				if seen[d.Name] {
					continue
				}
				seen[d.Name] = true
				if existing[d.Name] {
					deps = append(deps, d.Name)
				} else {
					missingDeps = append(missingDeps, d.Name)
				}
			}
			sort.Strings(deps)
			sort.Strings(missingDeps)
		}

		// Auto-wire detected Rust buildDeps when present in registry
		if isRoot && strings.TrimSpace(*buildDepsCSV) != "" {
			res.Extra["buildDeps"] = splitCSV(*buildDepsCSV)
		} else if len(res.DetectedBuildDeps) > 0 && absReg != "" {
			var bdeps []string
			for _, bd := range res.DetectedBuildDeps {
				if existing[bd.Name] {
					bdeps = append(bdeps, bd.Name)
				}
			}
			sort.Strings(bdeps)
			if len(bdeps) > 0 {
				res.Extra["buildDeps"] = bdeps
			}
		}

		if isRoot {
			if feats := splitCSV(*featuresCSV); len(feats) > 0 {
				res.Extra["features"] = feats
			}
			if native := splitCSV(*nativeCSV); len(native) > 0 {
				res.Extra["native"] = native
			}
			if libs := splitCSV(*libsCSV); len(libs) > 0 {
				res.Extra["libs"] = libs
			}
		}

		// Build compact 1-line JSON tuple: [version, srcSpec, hash, deps?, extra?]
		tuple := []any{res.Version, res.SrcSpec, res.Hash, res.PublishedAt}
		if len(deps) > 0 || len(res.Extra) > 0 {
			if len(deps) == 0 {
				tuple = append(tuple, []string{})
			} else {
				tuple = append(tuple, deps)
			}
		}
		if len(res.Extra) > 0 {
			tuple = append(tuple, res.Extra)
		}

		encoded, err := json.Marshal(tuple)
		if err != nil {
			return "", err
		}
		fmt.Printf("Ingested %s/%s@%s:\n  %q: %s\n", res.Ecosystem, pkgName, res.Version, pkgName, string(encoded))
		if len(missingDeps) > 0 {
			fmt.Printf("  Note: %d upstream deps not yet in registry (%s) — re-run with --recursive or pass --deps\n",
				len(missingDeps), strings.Join(missingDeps, ", "))
		}

		if *dryRun {
			return pkgName, nil
		}

		shardRel := shardRelPathFor(res.Ecosystem, pkgName)
		shardPath := filepath.Join(absReg, shardRel)
		if err := upsertShardEntry(shardPath, pkgName, tuple); err != nil {
			return "", err
		}
		existing[pkgName] = true
		ingestedCount++
		fmt.Printf("Updated v3 shard %s\n", shardPath)
		return pkgName, nil
	}

	rootName, err := ingestOne(body, 0, true)
	if err != nil {
		return err
	}
	if *dryRun {
		return nil
	}

	if _, err := regenerateRegistryIndex(absReg); err != nil {
		return fmt.Errorf("updating index.json: %w", err)
	}
	if ingestedCount > 1 {
		fmt.Printf("Recursive ingest complete: wrote %d packages and updated %s\n", ingestedCount, filepath.Join(absReg, "index.json"))
	}

	if *verify {
		runner := nix.NewRunner(nil, nil)
		system, err := runner.CurrentSystem()
		if err != nil {
			return err
		}
		installable := fmt.Sprintf("path:%s#packages.%s.\"%s/%s\"", absReg, system, eco, rootName)
		fmt.Printf("Verifying hermetic Nix build: %s...\n", installable)
		outPaths, err := runner.BuildInstallables([]string{installable})
		if err != nil {
			return fmt.Errorf("hermetic verification failed: %w", err)
		}
		pm, err := nix.LoadPkgManifest(outPaths[0])
		if err != nil {
			return fmt.Errorf("ABI v1 check failed: %w", err)
		}
		fmt.Printf("Verified ABI %s: %s -> %s (artifact=%s)\n", pm.Schema, pm.ID, pm.StorePath, pm.Artifacts.Lib)
	}
	return nil
}

type detectedDep struct {
	Name        string
	VersionHint string // optional exact version hint (e.g. from go.mod require)
}

type ingestedPkg struct {
	Ecosystem         string
	DefaultName       string
	Version           string
	SrcSpec           string
	Hash              string
	PublishedAt       int64
	DetectedDeps      []detectedDep
	DetectedBuildDeps []detectedDep
	Extra             map[string]any
}

func splitSpecVersion(body string) (string, string) {
	// Split on the LAST '@' so scoped npm names like @eslint/core@1.2.1 work cleanly!
	idx := strings.LastIndexByte(body, '@')
	if idx <= 0 {
		return body, ""
	}
	return body[:idx], body[idx+1:]
}

func httpGetBytes(url string) ([]byte, error) {
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ingestUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func nixHashPathSRI(dir string) (string, error) {
	cmd := exec.Command("nix", "hash", "path", "--sri", dir)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("nix hash path --sri failed: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func ingestNPM(body string) (*ingestedPkg, error) {
	name, ver := splitSpecVersion(body)
	if name == "" {
		return nil, fmt.Errorf("empty npm package name")
	}
	var publishedAt int64
	if metaBytes, err := httpGetBytes("https://registry.npmjs.org/" + name); err == nil {
		var meta struct {
			DistTags map[string]string `json:"dist-tags"`
			Time     map[string]string `json:"time"`
		}
		if err := json.Unmarshal(metaBytes, &meta); err == nil {
			if ver == "" {
				ver = meta.DistTags["latest"]
			}
			if ts, ok := meta.Time[ver]; ok && ts != "" {
				if parsed, err := parsePublishedAtValue(ts); err == nil {
					publishedAt = parsed
				}
			}
		}
	}
	if ver == "" {
		metaBytes, err := httpGetBytes("https://registry.npmjs.org/" + name + "/latest")
		if err != nil {
			return nil, fmt.Errorf("resolving latest npm version for %s: %w", name, err)
		}
		var meta struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(metaBytes, &meta); err != nil || meta.Version == "" {
			return nil, fmt.Errorf("could not parse latest npm version for %s", name)
		}
		ver = meta.Version
	}

	tarBase := name
	if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
		tarBase = name[slash+1:]
	}
	tarURL := fmt.Sprintf("https://registry.npmjs.org/%s/-/%s-%s.tgz", name, tarBase, ver)
	raw, err := httpGetBytes(tarURL)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", tarURL, err)
	}

	tmp, err := os.MkdirTemp("", "nixpm-ingest-npm-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	unpacked, err := unpackTarGzStripRoot(raw, tmp)
	if err != nil {
		return nil, fmt.Errorf("unpacking npm tarball: %w", err)
	}
	hash, err := nixHashPathSRI(unpacked)
	if err != nil {
		return nil, err
	}

	extra := map[string]any{}
	var deps []detectedDep
	if pkgBytes, err := os.ReadFile(filepath.Join(unpacked, "package.json")); err == nil {
		var pj struct {
			Description  string            `json:"description"`
			License      any               `json:"license"`
			Bin          any               `json:"bin"`
			Dependencies map[string]string `json:"dependencies"`
		}
		if err := json.Unmarshal(pkgBytes, &pj); err == nil {
			if pj.Description != "" {
				extra["desc"] = pj.Description
			}
			if lic, ok := pj.License.(string); ok && lic != "" {
				extra["license"] = lic
			}
			switch b := pj.Bin.(type) {
			case string:
				if b != "" {
					extra["bin"] = map[string]string{tarBase: strings.TrimPrefix(b, "./")}
				}
			case map[string]any:
				bins := make(map[string]string, len(b))
				for k, v := range b {
					if s, ok := v.(string); ok && s != "" {
						bins[k] = strings.TrimPrefix(s, "./")
					}
				}
				if len(bins) > 0 {
					extra["bin"] = bins
				}
			}
			for d := range pj.Dependencies {
				deps = append(deps, detectedDep{Name: d})
			}
		}
	}

	return &ingestedPkg{
		Ecosystem:    "js",
		DefaultName:  name,
		Version:      ver,
		SrcSpec:      fmt.Sprintf("npm:%s@%s", name, ver),
		Hash:         hash,
		PublishedAt:  publishedAt,
		DetectedDeps: deps,
		Extra:        extra,
	}, nil
}

func escapeGoModPath(mod string) string {
	var b strings.Builder
	for i := 0; i < len(mod); i++ {
		c := mod[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func ingestGoMod(body string, pkgsFilter, skipFilter []string, splitMode bool, corePkgsFilter []string, existingMods map[string]bool) (*ingestedPkg, error) {
	modPath, ver := splitSpecVersion(body)
	if modPath == "" {
		return nil, fmt.Errorf("empty Go module path")
	}
	escaped := escapeGoModPath(modPath)
	var publishedAt int64
	if ver == "" {
		metaBytes, err := httpGetBytes(fmt.Sprintf("https://proxy.golang.org/%s/@latest", escaped))
		if err != nil {
			return nil, fmt.Errorf("resolving latest Go module version for %s: %w", modPath, err)
		}
		var meta struct {
			Version string `json:"Version"`
			Time    string `json:"Time"`
		}
		if err := json.Unmarshal(metaBytes, &meta); err != nil || meta.Version == "" {
			return nil, fmt.Errorf("could not parse latest version for %s", modPath)
		}
		ver = meta.Version
		if parsed, err := parsePublishedAtValue(meta.Time); err == nil {
			publishedAt = parsed
		}
	} else {
		if infoBytes, err := httpGetBytes(fmt.Sprintf("https://proxy.golang.org/%s/@v/%s.info", escaped, ver)); err == nil {
			var info struct {
				Time string `json:"Time"`
			}
			if err := json.Unmarshal(infoBytes, &info); err == nil {
				if parsed, err := parsePublishedAtValue(info.Time); err == nil {
					publishedAt = parsed
				}
			}
		}
	}

	zipURL := fmt.Sprintf("https://proxy.golang.org/%s/@v/%s.zip", escaped, ver)
	raw, err := httpGetBytes(zipURL)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", zipURL, err)
	}

	tmp, err := os.MkdirTemp("", "nixpm-ingest-go-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	// Matches registry.nix `pkgs.fetchzip { stripRoot = false; }`!
	if err := unpackZip(raw, tmp); err != nil {
		return nil, fmt.Errorf("unpacking Go module zip: %w", err)
	}
	hash, err := nixHashPathSRI(tmp)
	if err != nil {
		return nil, err
	}

	modRoot := filepath.Join(tmp, filepath.FromSlash(modPath+"@"+ver))
	goModReqs := map[string]string{} // module -> versionHint (includes direct + indirect for import resolution)
	if gmBytes, err := os.ReadFile(filepath.Join(modRoot, "go.mod")); err == nil {
		for _, d := range parseGoModAllRequires(string(gmBytes)) {
			goModReqs[d.Name] = d.VersionHint
		}
	}

	if splitMode {
		splitRes := splitGoModuleClusters(modRoot, modPath, corePkgsFilter, skipFilter, goModReqs, existingMods)
		extra := map[string]any{}
		if splitRes.CoreUsesCgo {
			extra["cgo"] = true
		}
		if len(splitRes.CorePkgs) > 0 {
			extra["pkgs"] = splitRes.CorePkgs
		} else if len(splitRes.CoreSkip) > 0 {
			extra["skip"] = splitRes.CoreSkip
		}
		if len(splitRes.Clusters) > 0 {
			extra["clusters"] = splitRes.Clusters
		}
		fmt.Printf("Go --split analysis for %s@%s: core deps=%d, clusters=%d, unbuilt-optional=%d\n",
			modPath, ver, len(splitRes.CoreDeps), len(splitRes.Clusters), len(splitRes.UnbuiltPkgs))
		if len(splitRes.Clusters) > 0 {
			cnames := make([]string, 0, len(splitRes.Clusters))
			for cn := range splitRes.Clusters {
				cnames = append(cnames, cn)
			}
			sort.Strings(cnames)
			for _, cn := range cnames {
				cs := splitRes.Clusters[cn]
				fmt.Printf("  + cluster #%s (pkgs=%v, deps=%v, cgo=%v)\n", cn, cs.Pkgs, cs.Deps, cs.Cgo)
			}
		}
		if len(splitRes.UnbuiltPkgs) > 0 {
			urels := make([]string, 0, len(splitRes.UnbuiltPkgs))
			for r := range splitRes.UnbuiltPkgs {
				urels = append(urels, r)
			}
			sort.Strings(urels)
			fmt.Printf("  - %d optional subpackage(s) omitted (missing upstream deps in registry):\n", len(urels))
			for _, r := range urels {
				fmt.Printf("      %s (needs: %s)\n", r, strings.Join(splitRes.UnbuiltPkgs[r], ", "))
			}
		}
		return &ingestedPkg{
			Ecosystem:    "go",
			DefaultName:  modPath,
			Version:      ver,
			SrcSpec:      fmt.Sprintf("gomod:%s@%s", modPath, ver),
			Hash:         hash,
			PublishedAt:  publishedAt,
			DetectedDeps: splitRes.CoreDeps,
			Extra:        extra,
		}, nil
	}

	// Package-level AST import scan:
	// - Works even for `+incompatible` modules with no `go.mod` (e.g. github.com/docker/cli)
	// - Auto-detects `import "C"` -> sets `extra.cgo = true`
	// - When `--pkgs` is given, computes exact intra-module dependency closure and ONLY
	//   declares third-party deps actually imported by those subpackages (zero aggregator fan-out!)
	// - Excludes test-only requires and `--skip` subtrees!
	scanRes := scanGoModulePackages(modRoot, modPath, pkgsFilter, skipFilter, goModReqs, existingMods)

	extra := map[string]any{}
	if scanRes.UsesCgo {
		extra["cgo"] = true
	}
	if len(scanRes.EffectivePkgs) > 0 {
		extra["pkgs"] = scanRes.EffectivePkgs
	}
	if len(skipFilter) > 0 {
		sortedSkip := append([]string(nil), skipFilter...)
		sort.Strings(sortedSkip)
		extra["skip"] = sortedSkip
	}

	return &ingestedPkg{
		Ecosystem:    "go",
		DefaultName:  modPath,
		Version:      ver,
		SrcSpec:      fmt.Sprintf("gomod:%s@%s", modPath, ver),
		Hash:         hash,
		PublishedAt:  publishedAt,
		DetectedDeps: scanRes.Deps,
		Extra:        extra,
	}, nil
}

type goModuleScanResult struct {
	Deps          []detectedDep
	UsesCgo       bool
	EffectivePkgs []string // non-empty when pkgsFilter was passed (includes intra-module closure)
}

func scanGoModulePackages(modRoot, modPath string, pkgsFilter, skipFilter []string, goModReqs map[string]string, existingMods map[string]bool) goModuleScanResult {
	skipSet := make(map[string]bool, len(skipFilter))
	for _, s := range skipFilter {
		s = strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(s)), "./")
		if s != "" {
			skipSet[s] = true
		}
	}

	// Discover every non-main Go package under modRoot with build-tag evaluation (linux/amd64, cgo=true)
	ctx := build.Default
	ctx.GOOS = "linux"
	ctx.GOARCH = "amd64"
	ctx.CgoEnabled = true
	ctx.GOPATH = ""
	ctx.UseAllFiles = false

	type scannedPkg struct {
		rel      string
		imp      string
		isCgo    bool
		imports  []string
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
			if _, err := os.Stat(filepath.Join(p, "go.mod")); err == nil && len(pkgsFilter) == 0 {
				return filepath.SkipDir
			}
		}
		if skipSet[relSlash] {
			return filepath.SkipDir
		}

		bpkg, err := ctx.ImportDir(p, 0)
		if err != nil {
			// Fallback to direct AST import scan if build.ImportDir hit e.g. missing Cgo tools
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

	// Determine active package set: either full module or transitive intra-module closure of pkgsFilter
	activeRels := make(map[string]bool)
	if len(pkgsFilter) > 0 {
		var queue []string
		for _, raw := range pkgsFilter {
			r := strings.TrimPrefix(filepath.ToSlash(strings.TrimSpace(raw)), "./")
			if r == "" {
				r = "."
			}
			if !activeRels[r] {
				activeRels[r] = true
				queue = append(queue, r)
			}
		}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			sp, ok := pkgsByRel[cur]
			if !ok {
				continue
			}
			for _, imp := range sp.imports {
				if subRel, ok := relByImp[imp]; ok && !activeRels[subRel] {
					activeRels[subRel] = true
					queue = append(queue, subRel)
				}
			}
		}
	} else {
		for r := range pkgsByRel {
			activeRels[r] = true
		}
	}

	var res goModuleScanResult
	if len(pkgsFilter) > 0 {
		for r := range activeRels {
			res.EffectivePkgs = append(res.EffectivePkgs, r)
		}
		sort.Strings(res.EffectivePkgs)
	}

	depMap := make(map[string]string) // moduleName -> versionHint
	for r := range activeRels {
		sp, ok := pkgsByRel[r]
		if !ok {
			continue
		}
		if sp.isCgo {
			res.UsesCgo = true
		}
		for _, imp := range sp.imports {
			if imp == "C" {
				res.UsesCgo = true
				continue
			}
			if imp == modPath || strings.HasPrefix(imp, modPath+"/") {
				continue
			}
			// Skip Go stdlib packages (first path component has no dot)
			firstSeg := imp
			if slash := strings.IndexByte(imp, '/'); slash >= 0 {
				firstSeg = imp[:slash]
			}
			if !strings.Contains(firstSeg, ".") {
				continue
			}
			mod, verHint := mapImportToGoModule(imp, goModReqs, existingMods)
			if mod != "" && mod != modPath {
				if _, exists := depMap[mod]; !exists || depMap[mod] == "" {
					depMap[mod] = verHint
				}
			}
		}
	}

	for mod, verHint := range depMap {
		res.Deps = append(res.Deps, detectedDep{Name: mod, VersionHint: verHint})
	}
	sort.Slice(res.Deps, func(i, j int) bool { return res.Deps[i].Name < res.Deps[j].Name })
	return res
}

func mapImportToGoModule(imp string, goModReqs map[string]string, existingMods map[string]bool) (string, string) {
	parts := strings.Split(imp, "/")
	// 1. Exact longest-prefix match in go.mod requires (gives exact version hint!)
	for i := len(parts); i >= 1; i-- {
		cand := strings.Join(parts[:i], "/")
		if ver, ok := goModReqs[cand]; ok {
			return cand, ver
		}
	}
	// 2. Fallback for `+incompatible` / vendored modules: longest-prefix match in existing registry!
	for i := len(parts); i >= 1; i-- {
		cand := strings.Join(parts[:i], "/")
		if existingMods[cand] {
			return cand, ""
		}
	}
	// 3. Heuristic module root extraction for unknown upstream imports
	if len(parts) >= 3 {
		switch parts[0] {
		case "github.com", "gitlab.com", "bitbucket.org":
			// Preserve /vN major version suffix if present
			if len(parts) >= 4 && len(parts[3]) >= 2 && parts[3][0] == 'v' && parts[3][1] >= '2' && parts[3][1] <= '9' {
				return strings.Join(parts[:4], "/"), ""
			}
			return strings.Join(parts[:3], "/"), ""
		case "golang.org":
			return strings.Join(parts[:3], "/"), ""
		}
	}
	if len(parts) >= 2 {
		return strings.Join(parts[:2], "/"), ""
	}
	return imp, ""
}

func parseGoModAllRequires(content string) []detectedDep {
	var deps []detectedDep
	inBlock := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.HasPrefix(line, "require (") {
			inBlock = true
			continue
		}
		if inBlock && line == ")" {
			inBlock = false
			continue
		}
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if strings.HasPrefix(line, "require ") && !inBlock {
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			if len(fields) >= 2 {
				deps = append(deps, detectedDep{Name: fields[0], VersionHint: fields[1]})
			}
		} else if inBlock {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				deps = append(deps, detectedDep{Name: fields[0], VersionHint: fields[1]})
			}
		}
	}
	return deps
}

func ingestCrate(body string) (*ingestedPkg, error) {
	name, ver := splitSpecVersion(body)
	if name == "" {
		return nil, fmt.Errorf("empty Rust crate name")
	}

	var apiDesc string
	var publishedAt int64
	if ver == "" {
		metaBytes, err := httpGetBytes("https://crates.io/api/v1/crates/" + name)
		if err != nil {
			return nil, fmt.Errorf("resolving latest crates.io version for %s: %w", name, err)
		}
		var resp struct {
			Crate struct {
				MaxStableVersion string `json:"max_stable_version"`
				NewestVersion    string `json:"newest_version"`
				Description      string `json:"description"`
			} `json:"crate"`
			Versions []struct {
				Num       string `json:"num"`
				CreatedAt string `json:"created_at"`
			} `json:"versions"`
		}
		if err := json.Unmarshal(metaBytes, &resp); err != nil {
			return nil, fmt.Errorf("parsing crates.io metadata for %s: %w", name, err)
		}
		ver = resp.Crate.MaxStableVersion
		if ver == "" {
			ver = resp.Crate.NewestVersion
		}
		if ver == "" {
			return nil, fmt.Errorf("could not resolve version for crate %s", name)
		}
		apiDesc = strings.TrimSpace(resp.Crate.Description)
		for _, v := range resp.Versions {
			if v.Num == ver {
				if parsed, err := parsePublishedAtValue(v.CreatedAt); err == nil {
					publishedAt = parsed
				}
				break
			}
		}
	} else {
		if verBytes, err := httpGetBytes(fmt.Sprintf("https://crates.io/api/v1/crates/%s/%s", name, ver)); err == nil {
			var vResp struct {
				Version struct {
					CreatedAt string `json:"created_at"`
				} `json:"version"`
			}
			if err := json.Unmarshal(verBytes, &vResp); err == nil {
				if parsed, err := parsePublishedAtValue(vResp.Version.CreatedAt); err == nil {
					publishedAt = parsed
				}
			}
		}
	}

	crateURL := fmt.Sprintf("https://static.crates.io/crates/%s/%s-%s.crate", name, name, ver)
	raw, err := httpGetBytes(crateURL)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", crateURL, err)
	}

	tmp, err := os.MkdirTemp("", "nixpm-ingest-crate-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	unpacked, err := unpackTarGzStripRoot(raw, tmp)
	if err != nil {
		return nil, fmt.Errorf("unpacking crate tarball: %w", err)
	}
	hash, err := nixHashPathSRI(unpacked)
	if err != nil {
		return nil, err
	}

	extra := map[string]any{}
	var deps []detectedDep
	var buildDeps []detectedDep
	if ctBytes, err := os.ReadFile(filepath.Join(unpacked, "Cargo.toml")); err == nil {
		parsed := parseCargoTomlMetadata(string(ctBytes))
		if parsed.Edition != "" && parsed.Edition != "2021" {
			extra["edition"] = parsed.Edition
		}
		if parsed.IsProcMacro {
			extra["type"] = "proc-macro"
		}
		if parsed.LibName != "" && parsed.LibName != strings.ReplaceAll(name, "-", "_") {
			extra["crate"] = parsed.LibName
		}
		if parsed.LibPath != "" && parsed.LibPath != "src/lib.rs" {
			extra["entry"] = parsed.LibPath
		}
		if parsed.BuildDisabled {
			extra["build"] = false
		} else if parsed.BuildScript != "" && parsed.BuildScript != "build.rs" {
			extra["buildScript"] = parsed.BuildScript
		}
		if len(parsed.DefaultFeatures) > 0 {
			extra["features"] = parsed.DefaultFeatures
		}
		if parsed.Description != "" {
			extra["desc"] = parsed.Description
		} else if apiDesc != "" {
			extra["desc"] = apiDesc
		}
		if parsed.License != "" {
			extra["license"] = parsed.License
		}
		for _, d := range parsed.Deps {
			deps = append(deps, detectedDep{Name: d})
		}
		for _, bd := range parsed.BuildDeps {
			buildDeps = append(buildDeps, detectedDep{Name: bd})
		}
	}

	return &ingestedPkg{
		Ecosystem:         "rust",
		DefaultName:       name,
		Version:           ver,
		SrcSpec:           fmt.Sprintf("crate:%s@%s", name, ver),
		Hash:              hash,
		PublishedAt:       publishedAt,
		DetectedDeps:      deps,
		DetectedBuildDeps: buildDeps,
		Extra:             extra,
	}, nil
}

type cargoTomlMeta struct {
	Edition         string
	Description     string
	License         string
	IsProcMacro     bool
	LibName         string
	LibPath         string
	BuildScript     string
	BuildDisabled   bool
	DefaultFeatures []string
	Deps            []string
	BuildDeps       []string
}

func parseCargoTomlMetadata(content string) cargoTomlMeta {
	var out cargoTomlMeta
	section := ""
	seenDep := map[string]bool{}
	seenBuildDep := map[string]bool{}
	featureDefs := map[string][]string{}
	optionalDeps := map[string]bool{}

	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:eq])
		v := strings.TrimSpace(line[eq+1:])
		unq := strings.Trim(v, `"'`)

		switch section {
		case "package":
			switch k {
			case "edition":
				out.Edition = unq
			case "description":
				out.Description = unq
			case "license":
				out.License = unq
			case "build":
				if v == "false" {
					out.BuildDisabled = true
				} else if unq != "" && unq != "true" {
					out.BuildScript = unq
				}
			}
		case "lib":
			switch k {
			case "proc-macro":
				if v == "true" {
					out.IsProcMacro = true
				}
			case "name":
				out.LibName = unq
			case "path":
				out.LibPath = unq
			}
		case "features":
			if strings.HasPrefix(v, "[") && strings.HasSuffix(v, "]") {
				inner := strings.TrimSpace(v[1 : len(v)-1])
				var items []string
				for _, part := range strings.Split(inner, ",") {
					item := strings.Trim(strings.TrimSpace(part), `"'`)
					if item != "" {
						items = append(items, item)
					}
				}
				featureDefs[k] = items
			}
		case "dependencies":
			if strings.Contains(v, "optional = true") || strings.Contains(v, "optional=true") {
				optionalDeps[k] = true
				continue
			}
			if !seenDep[k] {
				seenDep[k] = true
				out.Deps = append(out.Deps, k)
			}
		case "build-dependencies":
			if strings.Contains(v, "optional = true") || strings.Contains(v, "optional=true") {
				continue
			}
			if !seenBuildDep[k] {
				seenBuildDep[k] = true
				out.BuildDeps = append(out.BuildDeps, k)
			}
		}
		if strings.HasPrefix(section, "dependencies.") {
			depName := strings.TrimPrefix(section, "dependencies.")
			if !strings.Contains(depName, ".") {
				if k == "optional" && v == "true" {
					optionalDeps[depName] = true
				} else if !seenDep[depName] && !optionalDeps[depName] {
					seenDep[depName] = true
					out.Deps = append(out.Deps, depName)
				}
			}
		} else if strings.HasPrefix(section, "build-dependencies.") {
			depName := strings.TrimPrefix(section, "build-dependencies.")
			if !strings.Contains(depName, ".") && !seenBuildDep[depName] && k != "optional" {
				seenBuildDep[depName] = true
				out.BuildDeps = append(out.BuildDeps, depName)
			}
		}
	}

	// Remove deps marked optional in table form
	if len(optionalDeps) > 0 {
		filtered := out.Deps[:0]
		for _, d := range out.Deps {
			if !optionalDeps[d] {
				filtered = append(filtered, d)
			}
		}
		out.Deps = filtered
	}

	// Expand [features] default = [...] (including any optional deps activated by default!)
	if defFeats, ok := featureDefs["default"]; ok && len(defFeats) > 0 {
		featSet := map[string]bool{}
		var expand func(f string)
		expand = func(f string) {
			f = strings.TrimPrefix(f, "dep:")
			if idx := strings.IndexByte(f, '/'); idx >= 0 {
				dep := strings.TrimSuffix(f[:idx], "?")
				if optionalDeps[dep] && !seenDep[dep] {
					seenDep[dep] = true
					out.Deps = append(out.Deps, dep)
				}
				return
			}
			if optionalDeps[f] {
				if !seenDep[f] {
					seenDep[f] = true
					out.Deps = append(out.Deps, f)
				}
				featSet[f] = true
				return
			}
			if featSet[f] {
				return
			}
			featSet[f] = true
			for _, sub := range featureDefs[f] {
				expand(sub)
			}
		}
		for _, f := range defFeats {
			expand(f)
		}
		for f := range featSet {
			out.DefaultFeatures = append(out.DefaultFeatures, f)
		}
		sort.Strings(out.DefaultFeatures)
	}

	return out
}

func listExistingRegistryPackages(absReg, eco string) map[string]bool {
	out := make(map[string]bool)
	ecoDir := filepath.Join(absReg, "pkg", eco)
	_ = filepath.Walk(ecoDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".json") {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(data, &m); err == nil {
			for k := range m {
				out[k] = true
			}
		}
		return nil
	})
	return out
}

func unpackTarGzStripRoot(raw []byte, dst string) (string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	extractRoot := filepath.Join(dst, "extract")
	if err := os.MkdirAll(extractRoot, 0o755); err != nil {
		return "", err
	}

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		clean := filepath.Clean(hdr.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		target := filepath.Join(extractRoot, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return "", err
			}
			_, cpErr := io.Copy(f, tr)
			_ = f.Close()
			if cpErr != nil {
				return "", cpErr
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return "", err
			}
		}
	}

	// Match Nix `fetchzip` stripRoot = true: if extractRoot has a single top-level directory, return it!
	entries, err := os.ReadDir(extractRoot)
	if err != nil {
		return "", err
	}
	if len(entries) == 1 && entries[0].IsDir() {
		return filepath.Join(extractRoot, entries[0].Name()), nil
	}
	return extractRoot, nil
}

func unpackZip(raw []byte, dst string) error {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		clean := filepath.Clean(f.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		target := filepath.Join(dst, clean)
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode() & 0o777
		if mode == 0 {
			mode = 0o644
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			_ = rc.Close()
			return err
		}
		_, cpErr := io.Copy(out, rc)
		_ = out.Close()
		_ = rc.Close()
		if cpErr != nil {
			return cpErr
		}
	}
	return nil
}
