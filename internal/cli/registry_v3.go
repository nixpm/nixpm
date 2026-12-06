package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	reGoMajorVer = regexp.MustCompile(`^v[0-9]+$`)
	reSRIHash    = regexp.MustCompile(`^sha256-[A-Za-z0-9+/]+=*$`)
)

// stripVersionSlot removes a trailing `@<slot>` version suffix or `#<cluster>` Go cluster suffix
// while preserving npm `@scope/`.
func stripVersionSlot(name string) string {
	if hash := strings.IndexByte(name, '#'); hash >= 0 {
		name = name[:hash]
	}
	if strings.HasPrefix(name, "@") {
		slash := strings.IndexByte(name, '/')
		if slash < 0 {
			return name
		}
		scope := name[:slash]
		rest := name[slash+1:]
		if at := strings.IndexByte(rest, '@'); at >= 0 {
			rest = rest[:at]
		}
		return scope + "/" + rest
	}
	if at := strings.IndexByte(name, '@'); at >= 0 {
		return name[:at]
	}
	return name
}

func bucket2(s string) string {
	repl := strings.NewReplacer(".", "_", "-", "_", "_", "_", "/", "_", "@", "_", "+", "_", ":", "_")
	clean := repl.Replace(strings.ToLower(s))
	switch len(clean) {
	case 0:
		return "__"
	case 1:
		return clean + "_"
	default:
		return clean[:2]
	}
}

// shardPartsFor computes the exact deterministic v3 2-level shard pair (d1, d2)
// matching `registry/lib/registry.nix#shardPartsFor` byte-for-byte!
func shardPartsFor(name string) (string, string) {
	base := stripVersionSlot(name)
	if strings.HasPrefix(base, "@") && strings.Contains(base, "/") {
		slash := strings.IndexByte(base, '/')
		scope := strings.TrimPrefix(base[:slash], "@")
		pkg := base[slash+1:]
		return "@" + bucket2(scope), bucket2(pkg)
	}
	parts := strings.Split(base, "/")
	if len(parts) >= 2 && strings.Contains(parts[0], ".") {
		segs := parts[1:]
		org := segs[0]
		if len(segs) == 1 {
			rest := ""
			if len(org) > 2 {
				rest = org[2:]
			}
			return bucket2(org), bucket2(rest)
		}
		var nonVer []string
		for _, s := range segs[1:] {
			if !reGoMajorVer.MatchString(s) {
				nonVer = append(nonVer, s)
			}
		}
		sub := segs[1]
		if len(nonVer) > 0 {
			sub = nonVer[len(nonVer)-1]
		}
		return bucket2(org), bucket2(sub)
	}
	rest := ""
	if len(base) > 2 {
		rest = base[2:]
	}
	return bucket2(base), bucket2(rest)
}

func shardRelPathFor(eco, name string) string {
	d1, d2 := shardPartsFor(name)
	return filepath.Join("pkg", eco, d1, d2+".json")
}

// regenerateRegistryIndex scans all v3 shards + standalone overrides under absReg/pkg/
// and writes the deterministic sorted `index.json` used for O(deps) lazy Nix evaluation.
func regenerateRegistryIndex(absReg string) (int, error) {
	data, total, err := buildCanonicalIndexBytes(absReg)
	if err != nil {
		return 0, err
	}
	if err := os.WriteFile(filepath.Join(absReg, "index.json"), data, 0o644); err != nil {
		return 0, err
	}
	if _, err := regenerateGoClustersIndex(absReg); err != nil {
		return 0, fmt.Errorf("updating %s: %w", goClustersFilename, err)
	}
	return total, nil
}

// cmdRegistryCheck validates a nixpm/registry checkout for schema v3 compliance,
// canonical 2-level shard placement, valid SRI hashes, canonical compact formatting,
// zero duplicate JSON keys, forward-compatible extra types, index.json sync,
// zero dangling dependencies, and zero dependency cycles.
func cmdRegistryCheck(args []string) error {
	fs := flag.NewFlagSet("registry check", flag.ContinueOnError)
	regDir := fs.String("registry", ".", "Path to local nixpm/registry checkout")
	fixIndex := fs.Bool("fix-index", false, "Regenerate index.json before validating")
	fixAll := fs.Bool("fix", false, "Auto-format all JSON files and regenerate index.json before validating")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"fix-index": true, "fix": true})); err != nil {
		return err
	}
	absReg, err := filepath.Abs(*regDir)
	if err != nil {
		return err
	}
	if *fixAll {
		changed, _, err := formatRegistryDir(absReg, false)
		if err != nil {
			return err
		}
		if len(changed) > 0 {
			fmt.Printf("Formatted %d registry JSON file(s)\n", len(changed))
		}
	} else if *fixIndex {
		n, err := regenerateRegistryIndex(absReg)
		if err != nil {
			return err
		}
		fmt.Printf("Regenerated %s (%d packages)\n", filepath.Join(absReg, "index.json"), n)
	}

	var errs []string
	var warns []string
	addErr := func(format string, a ...any) {
		errs = append(errs, fmt.Sprintf(format, a...))
	}
	addWarn := func(format string, a ...any) {
		warns = append(warns, fmt.Sprintf(format, a...))
	}

	// 1. Verify meta.json (schemaVersion >= 3; future schemaVersion > 3 warns instead of failing!)
	schemaVersion := 3
	metaBytes, err := os.ReadFile(filepath.Join(absReg, "meta.json"))
	if err != nil {
		addErr("missing meta.json: %v", err)
	} else {
		if err := checkNoDuplicateJSONKeys(metaBytes); err != nil {
			addErr("meta.json: %v", err)
		}
		var meta struct {
			SchemaVersion int    `json:"schemaVersion"`
			Sharding      string `json:"sharding"`
		}
		if err := json.Unmarshal(metaBytes, &meta); err != nil {
			addErr("invalid meta.json: %v", err)
		} else {
			schemaVersion = meta.SchemaVersion
			if meta.SchemaVersion < 3 {
				addErr("meta.json schemaVersion=%d, expected >= 3", meta.SchemaVersion)
			} else if meta.SchemaVersion > 3 {
				addWarn("meta.json schemaVersion=%d is newer than this nixpm CLI (supports up to v3); validating compatible subset", meta.SchemaVersion)
			}
			if canonMeta, err := formatMetaJSON(metaBytes); err == nil && !bytes.Equal(metaBytes, canonMeta) {
				addErr("meta.json is not canonically formatted (run 'nixpm registry fmt --registry %s')", *regDir)
			}
		}
	}

	// 2. Walk every ecosystem shard, validate shard placement, tuple schema, SRI hashes, and collect graph
	pkgsByEco := map[string]map[string][]string{
		"js":   {},
		"go":   {},
		"rust": {},
	}
	totalPkgs := 0
	totalShards := 0

	for _, eco := range []string{"js", "go", "rust"} {
		ecoDir := filepath.Join(absReg, "pkg", eco)
		if _, err := os.Stat(ecoDir); err != nil {
			continue
		}
		_ = filepath.Walk(ecoDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(absReg, path)
			relSlash := filepath.ToSlash(rel)
			if strings.Contains(relSlash, "/overrides/") {
				if strings.HasSuffix(relSlash, ".nix") {
					base := strings.TrimSuffix(filepath.Base(path), ".nix")
					name := strings.ReplaceAll(base, "__", "/")
					if _, exists := pkgsByEco[eco][name]; !exists {
						pkgsByEco[eco][name] = nil
					}
				}
				return nil
			}
			if !strings.HasSuffix(info.Name(), ".json") {
				return nil
			}
			totalShards++

			data, err := os.ReadFile(path)
			if err != nil {
				addErr("reading %s: %v", relSlash, err)
				return nil
			}
			if err := checkNoDuplicateJSONKeys(data); err != nil {
				addErr("%s: %v", relSlash, err)
				return nil
			}
			var raw map[string][]json.RawMessage
			if err := json.Unmarshal(data, &raw); err != nil {
				addErr("invalid JSON in %s: %v", relSlash, err)
				return nil
			}
			if canon, err := formatShardJSON(data); err == nil && !bytes.Equal(data, canon) {
				addErr("%s is not canonically compact formatted (run 'nixpm registry fmt --registry %s')", relSlash, *regDir)
			}
			for name, tuple := range raw {
				totalPkgs++
				wantRel := filepath.ToSlash(shardRelPathFor(eco, name))
				if relSlash != wantRel {
					addErr("%s/%s lives in %s, must be in canonical v3 shard %s", eco, name, relSlash, wantRel)
				}
				if len(tuple) < 4 || len(tuple) > 6 {
					addErr("%s/%s: tuple must have 4..6 elements [version,srcSpec,hash,publishedAt,deps?,extra?], got %d", eco, name, len(tuple))
					continue
				}
				var ver, srcSpec, hash string
				var publishedAt int64
				if err := json.Unmarshal(tuple[0], &ver); err != nil || ver == "" {
					addErr("%s/%s: invalid version", eco, name)
				}
				if err := json.Unmarshal(tuple[1], &srcSpec); err != nil || srcSpec == "" {
					addErr("%s/%s: invalid srcSpec", eco, name)
				}
				if err := json.Unmarshal(tuple[2], &hash); err != nil {
					addErr("%s/%s: invalid hash", eco, name)
				}
				if err := json.Unmarshal(tuple[3], &publishedAt); err != nil || publishedAt < 0 {
					addErr("%s/%s: publishedAt (tuple[3]) must be a non-negative Unix timestamp integer (use 0 if unknown)", eco, name)
				}
				if !strings.HasPrefix(srcSpec, "local:") && !reSRIHash.MatchString(hash) {
					addErr("%s/%s: remote srcSpec %q requires valid SRI sha256-... hash, got %q", eco, name, srcSpec, hash)
				}

				var allDeps []string
				if len(tuple) >= 5 && string(tuple[4]) != "null" {
					allDeps = append(allDeps, extractDepNamesFromRaw(tuple[4])...)
				}
				if len(tuple) >= 6 && string(tuple[5]) != "null" {
					var extra map[string]json.RawMessage
					if err := json.Unmarshal(tuple[5], &extra); err != nil {
						addErr("%s/%s: extra (tuple[5]) must be a JSON object", eco, name)
					} else {
						for _, e := range lintKnownExtraTypes(eco, name, extra) {
							addErr("%s", e)
						}
						if bd, ok := extra["buildDeps"]; ok {
							allDeps = append(allDeps, extractDepNamesFromRaw(bd)...)
						}
						if dbp, ok := extra["depsByPlatform"]; ok {
							var platMap map[string]json.RawMessage
							if err := json.Unmarshal(dbp, &platMap); err == nil {
								for _, listRaw := range platMap {
									allDeps = append(allDeps, extractDepNamesFromRaw(listRaw)...)
								}
							}
						}
						if eco == "go" {
							if clRaw, ok := extra["clusters"]; ok {
								var clMap map[string]GoClusterSpec
								if err := json.Unmarshal(clRaw, &clMap); err == nil {
									for cname, cspec := range clMap {
										cid := name + "#" + cname
										var cdeps []string
										if !cspec.NoCore {
											cdeps = append(cdeps, name)
										}
										cdeps = append(cdeps, cspec.Deps...)
										pkgsByEco[eco][cid] = cdeps
									}
								}
							}
						}
					}
				}
				pkgsByEco[eco][name] = allDeps
			}
			return nil
		})
	}

	// 3. Validate zero dangling dependency references and zero dependency cycles!
	for _, eco := range []string{"js", "go", "rust"} {
		graph := pkgsByEco[eco]
		for name, deps := range graph {
			for _, dep := range deps {
				if _, ok := graph[dep]; !ok {
					addErr("%s/%s references unknown/dangling dependency %s/%s", eco, name, eco, dep)
				}
			}
		}
		state := make(map[string]int, len(graph))
		var visit func(n string) bool
		visit = func(n string) bool {
			switch state[n] {
			case 2:
				return false
			case 1:
				return true
			}
			state[n] = 1
			for _, d := range graph[n] {
				if _, ok := graph[d]; ok && visit(d) {
					addErr("%s dependency cycle involving %s -> %s", eco, n, d)
					state[n] = 2
					return false
				}
			}
			state[n] = 2
			return false
		}
		names := make([]string, 0, len(graph))
		for n := range graph {
			names = append(names, n)
		}
		sort.Strings(names)
		for _, n := range names {
			visit(n)
		}
	}

	// 4. Validate index.json matches exact canonical discovered package set (and formatting)
	idxBytes, err := os.ReadFile(filepath.Join(absReg, "index.json"))
	if err != nil {
		addErr("missing index.json (run 'nixpm registry fmt --registry %s')", *regDir)
	} else {
		if err := checkNoDuplicateJSONKeys(idxBytes); err != nil {
			addErr("index.json: %v", err)
		}
		var idx map[string][]string
		if err := json.Unmarshal(idxBytes, &idx); err != nil {
			addErr("invalid index.json: %v", err)
		} else {
			outOfSync := false
			for _, eco := range []string{"js", "go", "rust"} {
				want := make([]string, 0, len(pkgsByEco[eco]))
				for n := range pkgsByEco[eco] {
					want = append(want, n)
				}
				sort.Strings(want)
				got := append([]string{}, idx[eco]...)
				sort.Strings(got)
				if strings.Join(want, "\n") != strings.Join(got, "\n") {
					outOfSync = true
					addErr("index.json out of sync for %s (%d indexed vs %d in shards — run with --fix-index)", eco, len(got), len(want))
				}
			}
			if !outOfSync {
				if wantBytes, _, err := buildCanonicalIndexBytes(absReg); err == nil && !bytes.Equal(idxBytes, wantBytes) {
					addErr("index.json is not canonically formatted (run 'nixpm registry fmt --registry %s')", *regDir)
				}
			}
		}
	}

	// 5. Validate go-clusters.json is in sync whenever Go modules declare extra.clusters
	if wantGC, gcCount, err := buildCanonicalGoClustersBytes(absReg); err != nil {
		addErr("building canonical %s: %v", goClustersFilename, err)
	} else if gcCount > 0 {
		gcBytes, err := os.ReadFile(filepath.Join(absReg, goClustersFilename))
		if err != nil {
			addErr("missing %s (run 'nixpm registry fmt --registry %s')", goClustersFilename, *regDir)
		} else if !bytes.Equal(gcBytes, wantGC) {
			addErr("%s is out of sync or not canonically formatted (run 'nixpm registry fmt --registry %s')", goClustersFilename, *regDir)
		}
	}

	for _, w := range warns {
		fmt.Printf("  [WARN] %s\n", w)
	}
	if len(errs) > 0 {
		fmt.Printf("nixpm registry check FAILED with %d issue(s):\n", len(errs))
		for _, e := range errs {
			fmt.Printf("  - %s\n", e)
		}
		return fmt.Errorf("registry check failed (%d issue(s))", len(errs))
	}

	fmt.Printf("nixpm registry check: OK (schema v%d, %d packages across %d two-level shards, canonical compact JSON, 0 dangling deps, 0 cycles, index.json in sync)\n",
		schemaVersion, totalPkgs, totalShards)
	return nil
}

// cmdRegistryAffected computes the exact changed packages + reverse-dependency cone
// for a registry PR (so CI builds ONLY affected packages instead of all 100k!).
func cmdRegistryAffected(args []string) error {
	fs := flag.NewFlagSet("registry affected", flag.ContinueOnError)
	regDir := fs.String("registry", ".", "Path to local nixpm/registry checkout")
	baseRef := fs.String("base", "HEAD~1", "Git base ref to diff against")
	if err := fs.Parse(args); err != nil {
		return err
	}
	absReg, err := filepath.Abs(*regDir)
	if err != nil {
		return err
	}

	// Compare baseRef against working tree (covers both PR commits vs origin/main AND local edits vs HEAD)
	var changedFiles []string
	if out, err := exec.Command("git", "-C", absReg, "diff", "--name-only", *baseRef).Output(); err == nil {
		changedFiles = append(changedFiles, strings.Split(strings.TrimSpace(string(out)), "\n")...)
	} else if out2, err2 := exec.Command("git", "-C", absReg, "diff", "--name-only", *baseRef+"...HEAD").Output(); err2 == nil {
		changedFiles = append(changedFiles, strings.Split(strings.TrimSpace(string(out2)), "\n")...)
	} else {
		return fmt.Errorf("git diff against %q failed: %w", *baseRef, err)
	}
	if untracked, err := exec.Command("git", "-C", absReg, "ls-files", "--others", "--exclude-standard").Output(); err == nil {
		changedFiles = append(changedFiles, strings.Split(strings.TrimSpace(string(untracked)), "\n")...)
	}
	changedShards := map[string]bool{}
	rebuildAll := false
	for _, f := range changedFiles {
		f = filepath.ToSlash(strings.TrimSpace(f))
		if f == "" {
			continue
		}
		if strings.HasPrefix(f, "lib/") || f == "flake.nix" || f == "flake.lock" {
			rebuildAll = true
		}
		if strings.HasPrefix(f, "pkg/") && strings.HasSuffix(f, ".json") {
			changedShards[f] = true
		}
	}

	// Build reverse dependency graph across changed ecosystems
	revDeps := map[string][]string{}
	seeds := map[string]bool{}
	allIDs := []string{}
	for _, eco := range []string{"js", "go", "rust"} {
		ecoDir := filepath.Join(absReg, "pkg", eco)
		_ = filepath.Walk(ecoDir, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(info.Name(), ".json") {
				return nil
			}
			rel, _ := filepath.Rel(absReg, path)
			relSlash := filepath.ToSlash(rel)
			data, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			var raw map[string][]json.RawMessage
			if err := json.Unmarshal(data, &raw); err != nil {
				return nil
			}
			for name, tuple := range raw {
				id := eco + "/" + name
				allIDs = append(allIDs, id)
				if changedShards[relSlash] {
					seeds[id] = true
				}
				if len(tuple) >= 5 && string(tuple[4]) != "null" {
					for _, dep := range extractDepNamesFromRaw(tuple[4]) {
						depID := eco + "/" + dep
						revDeps[depID] = append(revDeps[depID], id)
					}
				}
				if eco == "go" && len(tuple) >= 6 && string(tuple[5]) != "null" {
					var ex struct {
						Clusters map[string]GoClusterSpec `json:"clusters"`
					}
					if err := json.Unmarshal(tuple[5], &ex); err == nil {
						for cname, cspec := range ex.Clusters {
							cid := eco + "/" + name + "#" + cname
							allIDs = append(allIDs, cid)
							if changedShards[relSlash] {
								seeds[cid] = true
							}
							if !cspec.NoCore {
								revDeps[id] = append(revDeps[id], cid)
							}
							for _, dep := range cspec.Deps {
								depID := eco + "/" + dep
								revDeps[depID] = append(revDeps[depID], cid)
							}
						}
					}
				}
			}
			return nil
		})
	}

	var affected []string
	if rebuildAll {
		sort.Strings(allIDs)
		affected = allIDs
	} else {
		visited := map[string]bool{}
		queue := make([]string, 0, len(seeds))
		for id := range seeds {
			visited[id] = true
			queue = append(queue, id)
		}
		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]
			affected = append(affected, cur)
			for _, parent := range revDeps[cur] {
				if !visited[parent] {
					visited[parent] = true
					queue = append(queue, parent)
				}
			}
		}
		sort.Strings(affected)
	}

	for _, id := range affected {
		fmt.Println(id)
	}
	return nil
}

func extractDepNamesFromRaw(raw json.RawMessage) []string {
	var list []json.RawMessage
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil
	}
	var out []string
	for _, item := range list {
		var s string
		if err := json.Unmarshal(item, &s); err == nil && s != "" {
			out = append(out, s)
			continue
		}
		var pair []string
		if err := json.Unmarshal(item, &pair); err == nil && len(pair) >= 1 && pair[0] != "" {
			out = append(out, pair[0])
		}
	}
	return out
}
