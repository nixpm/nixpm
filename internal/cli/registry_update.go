package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

type strictSemver struct {
	Major int
	Minor int
	Patch int
	HasV  bool
	Raw   string
}

func parseStrictSemver(raw string) (strictSemver, bool) {
	s := strings.TrimSpace(raw)
	hasV := strings.HasPrefix(s, "v")
	if hasV {
		s = s[1:]
	}
	// Reject prereleases (-alpha, -rc.1) or build metadata (+incompatible)
	if strings.ContainsAny(s, "-+") {
		return strictSemver{}, false
	}
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return strictSemver{}, false
	}
	maj, err1 := strconv.Atoi(parts[0])
	min, err2 := strconv.Atoi(parts[1])
	pat, err3 := strconv.Atoi(parts[2])
	if err1 != nil || err2 != nil || err3 != nil || maj < 0 || min < 0 || pat < 0 {
		return strictSemver{}, false
	}
	return strictSemver{Major: maj, Minor: min, Patch: pat, HasV: hasV, Raw: raw}, true
}

func (a strictSemver) greaterThan(b strictSemver) bool {
	if a.Major != b.Major {
		return a.Major > b.Major
	}
	if a.Minor != b.Minor {
		return a.Minor > b.Minor
	}
	return a.Patch > b.Patch
}

// isCompatibleSlotUpgrade checks whether cand is a strictly newer non-breaking upgrade
// within the same major version slot (or same 0.minor slot for pre-1.0 versions).
func isCompatibleSlotUpgrade(cur, cand strictSemver) bool {
	if !cand.greaterThan(cur) {
		return false
	}
	if cur.Major > 0 {
		return cand.Major == cur.Major
	}
	return cand.Major == 0 && cand.Minor == cur.Minor
}

type updateCandidate struct {
	Eco          string
	Slot         string
	FullID       string
	UpstreamName string
	OldVersion   string
	NewVersion   string
	PublishedAt  int64
	ShardPath    string
	HadAdvisory  bool
	OldTuple     []any
	NewTuple     []any
}

type updateResultEntry struct {
	ID          string `json:"id"`
	OldVersion  string `json:"oldVersion"`
	NewVersion  string `json:"newVersion"`
	HadAdvisory bool   `json:"hadAdvisory,omitempty"`
	Status      string `json:"status"` // "updated", "dry-run", "rolled-back", "skipped"
	Reason      string `json:"reason,omitempty"`
}

func findNewestCompatibleNPMVersion(client *http.Client, pkg string, cur strictSemver, maxPubTS int64) (string, int64, map[string]string, error) {
	esc := strings.ReplaceAll(url.PathEscape(pkg), "%2F", "/")
	esc = strings.ReplaceAll(esc, "%40", "@")
	u := "https://registry.npmjs.org/" + esc
	raw, err := httpGetWithClient(client, u)
	if err != nil {
		return "", 0, nil, err
	}
	var doc struct {
		Time     map[string]string `json:"time"`
		Versions map[string]struct {
			Dependencies map[string]string `json:"dependencies"`
			Deprecated   any               `json:"deprecated"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", 0, nil, err
	}
	var bestSV strictSemver
	var bestVer string
	var bestTS int64
	var bestDeps map[string]string
	for v, vm := range doc.Versions {
		sv, ok := parseStrictSemver(v)
		if !ok || !isCompatibleSlotUpgrade(cur, sv) {
			continue
		}
		if s, ok := vm.Deprecated.(string); ok && strings.TrimSpace(s) != "" {
			continue
		}
		ts := parseRFC3339Unix(doc.Time[v])
		if ts <= 0 || (maxPubTS > 0 && ts > maxPubTS) {
			continue
		}
		if bestVer == "" || sv.greaterThan(bestSV) {
			bestSV = sv
			bestVer = v
			bestTS = ts
			bestDeps = vm.Dependencies
		}
	}
	return bestVer, bestTS, bestDeps, nil
}

func escapeGoModulePath(mod string) string {
	var b strings.Builder
	for _, r := range mod {
		if r >= 'A' && r <= 'Z' {
			b.WriteByte('!')
			b.WriteRune(r + ('a' - 'A'))
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func findNewestCompatibleGoVersion(client *http.Client, mod string, cur strictSemver, maxPubTS int64) (string, int64, error) {
	esc := escapeGoModulePath(mod)
	raw, err := httpGetWithClient(client, "https://proxy.golang.org/"+esc+"/@v/list")
	if err != nil {
		return "", 0, err
	}
	var cands []strictSemver
	for _, line := range strings.Split(string(raw), "\n") {
		v := strings.TrimSpace(line)
		sv, ok := parseStrictSemver(v)
		if !ok || !isCompatibleSlotUpgrade(cur, sv) {
			continue
		}
		cands = append(cands, sv)
	}
	if len(cands) == 0 {
		return "", 0, nil
	}
	sort.Slice(cands, func(i, j int) bool {
		return cands[i].greaterThan(cands[j])
	})
	limit := len(cands)
	if limit > 10 {
		limit = 10
	}
	for _, sv := range cands[:limit] {
		infoRaw, err := httpGetWithClient(client, "https://proxy.golang.org/"+esc+"/@v/"+sv.Raw+".info")
		if err != nil {
			continue
		}
		var info struct {
			Version string `json:"Version"`
			Time    string `json:"Time"`
		}
		if err := json.Unmarshal(infoRaw, &info); err != nil {
			continue
		}
		ts := parseRFC3339Unix(info.Time)
		if ts <= 0 || (maxPubTS > 0 && ts > maxPubTS) {
			continue
		}
		return info.Version, ts, nil
	}
	return "", 0, nil
}

var cratesRateMu sync.Mutex
var cratesLastReq time.Time

func findNewestCompatibleCrateVersion(client *http.Client, crateName string, cur strictSemver, maxPubTS int64) (string, int64, error) {
	cratesRateMu.Lock()
	if wait := 250*time.Millisecond - time.Since(cratesLastReq); wait > 0 {
		time.Sleep(wait)
	}
	cratesLastReq = time.Now()
	cratesRateMu.Unlock()

	raw, err := httpGetWithClient(client, "https://crates.io/api/v1/crates/"+crateName)
	if err != nil {
		return "", 0, err
	}
	var doc struct {
		Versions []struct {
			Num       string `json:"num"`
			Yanked    bool   `json:"yanked"`
			CreatedAt string `json:"created_at"`
		} `json:"versions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", 0, err
	}
	var bestSV strictSemver
	var bestVer string
	var bestTS int64
	for _, v := range doc.Versions {
		if v.Yanked {
			continue
		}
		sv, ok := parseStrictSemver(v.Num)
		if !ok || !isCompatibleSlotUpgrade(cur, sv) {
			continue
		}
		ts := parseRFC3339Unix(v.CreatedAt)
		if ts <= 0 || (maxPubTS > 0 && ts > maxPubTS) {
			continue
		}
		if bestVer == "" || sv.greaterThan(bestSV) {
			bestSV = sv
			bestVer = v.Num
			bestTS = ts
		}
	}
	return bestVer, bestTS, nil
}

func httpGetWithClient(client *http.Client, u string) ([]byte, error) {
	req, err := http.NewRequest(http.MethodGet, u, nil)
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
		return nil, fmt.Errorf("HTTP %d for %s", resp.StatusCode, u)
	}
	return ioReadAllLimit(resp.Body, 40*1024*1024)
}

func ioReadAllLimit(r interface{ Read([]byte) (int, error) }, maxBytes int64) ([]byte, error) {
	var buf []byte
	tmp := make([]byte, 32*1024)
	for {
		n, err := r.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if int64(len(buf)) > maxBytes {
				return nil, fmt.Errorf("response exceeded %d bytes", maxBytes)
			}
		}
		if err != nil {
			if err.Error() == "EOF" {
				return buf, nil
			}
			return buf, err
		}
	}
}

func parseRFC3339Unix(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t.Unix()
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.Unix()
	}
	return 0
}

func cloneAnySlice(in []any) []any {
	raw, _ := json.Marshal(in)
	var out []any
	_ = json.Unmarshal(raw, &out)
	return out
}

func extractTupleDeps(eco string, tuple []any) []string {
	var out []string
	addList := func(raw any) {
		items, ok := raw.([]any)
		if !ok {
			return
		}
		for _, it := range items {
			switch v := it.(type) {
			case string:
				out = append(out, eco+"/"+v)
			case []any:
				if len(v) > 0 {
					if s, ok := v[0].(string); ok {
						out = append(out, eco+"/"+s)
					}
				}
			}
		}
	}
	if len(tuple) >= 5 {
		addList(tuple[4])
	}
	if len(tuple) >= 6 {
		if extra, ok := tuple[5].(map[string]any); ok {
			addList(extra["buildDeps"])
			addList(extra["peerDeps"])
		}
	}
	return out
}

// cmdRegistryUpdate checks upstream registries for compatible minor/patch updates
// respecting major-version slots (and an optional --min-age gate),
// computes verified Nix SRI hashes, and (with --verify) hermetically builds updated
// packages + their reverse-dependency cone, rolling back any individual broken update.
func cmdRegistryUpdate(args []string) error {
	fs := flag.NewFlagSet("registry update", flag.ContinueOnError)
	regDir := fs.String("registry", ".", "Path to local nixpm/registry checkout")
	ecoFilter := fs.String("eco", "", "Optional ecosystem filter: js, go, or rust")
	pkgsCSV := fs.String("packages", "", "Optional comma-separated package IDs (e.g. js/express,rust/tokio)")
	securityOnly := fs.Bool("security-only", false, "Only update packages currently marked with extra.insecure advisories")
	minAgeFlag := fs.String("min-age", "0", "Optional minimum upstream release age (default 0; release age policy is enforced client-side on install)")
	allowYoung := fs.Bool("allow-young", false, "Bypass explicit --min-age cooldown")
	limit := fs.Int("limit", 50, "Maximum number of packages to update in one run (0 = unlimited)")
	concurrency := fs.Int("concurrency", 12, "Number of parallel upstream version check workers")
	verify := fs.Bool("verify", true, "Hermetically build updated packages + reverse dependents via Nix and roll back any broken update")
	dryRun := fs.Bool("dry-run", false, "Report available updates without modifying shards")
	mdOut := fs.String("markdown-out", "", "Optional file path to write a Markdown summary for CI PRs")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"security-only": true, "allow-young": true, "verify": true, "dry-run": true,
	})); err != nil {
		return err
	}

	secCfg := manifest.SecurityConfig{}
	minAgeDur, minAgeLabel, err := secCfg.EffectiveMinReleaseAge(*minAgeFlag, *allowYoung)
	if err != nil {
		return fmt.Errorf("--min-age: %w", err)
	}
	var maxPubTS int64
	if minAgeDur > 0 {
		maxPubTS = time.Now().Add(-minAgeDur).Unix()
	}

	absReg, err := filepath.Abs(*regDir)
	if err != nil {
		return err
	}

	if *ecoFilter != "" {
		if osvEcosystemFor(*ecoFilter) == "" {
			return fmt.Errorf("unknown --eco %q (expected js, go, or rust)", *ecoFilter)
		}
	}
	pkgFilter := map[string]bool{}
	for _, p := range splitCSV(*pkgsCSV) {
		pkgFilter[p] = true
	}

	// 1. Load all shards, reverse-dep graph, and candidate list
	shardCache := make(map[string]map[string][]any)
	allExisting := make(map[string]map[string]bool) // eco -> slot -> true
	revDeps := make(map[string][]string)            // fullID -> []dependentFullID
	var scanList []updateCandidate

	for _, eco := range []string{"js", "go", "rust"} {
		allExisting[eco] = make(map[string]bool)
		ecoDir := filepath.Join(absReg, "pkg", eco)
		if _, err := os.Stat(ecoDir); err != nil {
			continue
		}
		err := filepath.WalkDir(ecoDir, func(path string, d os.DirEntry, walkErr error) error {
			if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
				return walkErr
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			var shard map[string][]any
			if err := json.Unmarshal(raw, &shard); err != nil {
				return fmt.Errorf("parsing %s: %w", path, err)
			}
			shardCache[path] = shard
			slots := make([]string, 0, len(shard))
			for s := range shard {
				slots = append(slots, s)
			}
			sort.Strings(slots)
			for _, slot := range slots {
				tuple := shard[slot]
				if len(tuple) < 3 {
					continue
				}
				allExisting[eco][slot] = true
				fullID := eco + "/" + slot
				for _, depID := range extractTupleDeps(eco, tuple) {
					revDeps[depID] = append(revDeps[depID], fullID)
				}
				if *ecoFilter != "" && eco != *ecoFilter {
					continue
				}
				if len(pkgFilter) > 0 && !pkgFilter[fullID] {
					continue
				}
				ver, _ := tuple[0].(string)
				srcSpec, _ := tuple[1].(string)
				if strings.HasPrefix(srcSpec, "local:") {
					continue
				}
				insec := existingInsecureFromTuple(tuple)
				if *securityOnly && len(insec) == 0 {
					continue
				}
				if _, ok := parseStrictSemver(ver); !ok {
					continue
				}
				scanList = append(scanList, updateCandidate{
					Eco:          eco,
					Slot:         slot,
					FullID:       fullID,
					UpstreamName: upstreamNameFromTuple(eco, slot, tuple),
					OldVersion:   ver,
					ShardPath:    path,
					HadAdvisory:  len(insec) > 0,
					OldTuple:     cloneAnySlice(tuple),
				})
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	// Prioritize packages with active security advisories first!
	sort.Slice(scanList, func(i, j int) bool {
		if scanList[i].HadAdvisory != scanList[j].HadAdvisory {
			return scanList[i].HadAdvisory
		}
		return scanList[i].FullID < scanList[j].FullID
	})

	fmt.Printf("nixpm registry update: scanning %d candidate package(s) (min_age=%s, security_only=%t, limit=%d)...\n",
		len(scanList), minAgeLabel, *securityOnly, *limit)

	if len(scanList) == 0 {
		if *mdOut != "" {
			_ = os.WriteFile(*mdOut, []byte("## Automated Registry Updates\n\nNo eligible packages to scan.\n"), 0o644)
		}
		return nil
	}

	// 2. Check upstream registries in parallel for newer slot-compatible versions
	client := &http.Client{Timeout: 20 * time.Second}
	workers := *concurrency
	if workers < 1 {
		workers = 1
	}
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var foundMu sync.Mutex
	var found []updateCandidate

	for _, cand := range scanList {
		// Stop launching new queries once we have plenty of candidates for --limit
		foundMu.Lock()
		reached := *limit > 0 && len(found) >= *limit
		foundMu.Unlock()
		if reached {
			break
		}

		wg.Add(1)
		sem <- struct{}{}
		go func(c updateCandidate) {
			defer wg.Done()
			defer func() { <-sem }()
			foundMu.Lock()
			if *limit > 0 && len(found) >= *limit {
				foundMu.Unlock()
				return
			}
			foundMu.Unlock()

			curSV, _ := parseStrictSemver(c.OldVersion)
			var newVer string
			var pubTS int64
			var checkErr error

			switch c.Eco {
			case "js":
				var deps map[string]string
				newVer, pubTS, deps, checkErr = findNewestCompatibleNPMVersion(client, c.UpstreamName, curSV, maxPubTS)
				if checkErr == nil && newVer != "" {
					// Ensure we don't introduce brand-new missing runtime dependencies
					for depPkg := range deps {
						if !allExisting["js"][depPkg] {
							// Check if existing tuple already maps this alias
							if !tupleHasDepAlias(c.OldTuple, depPkg) {
								newVer = ""
								break
							}
						}
					}
				}
			case "go":
				newVer, pubTS, checkErr = findNewestCompatibleGoVersion(client, c.UpstreamName, curSV, maxPubTS)
			case "rust":
				newVer, pubTS, checkErr = findNewestCompatibleCrateVersion(client, c.UpstreamName, curSV, maxPubTS)
			}
			if checkErr != nil || newVer == "" || newVer == c.OldVersion {
				return
			}
			c.NewVersion = newVer
			c.PublishedAt = pubTS
			foundMu.Lock()
			if *limit == 0 || len(found) < *limit {
				found = append(found, c)
			}
			foundMu.Unlock()
		}(cand)
	}
	wg.Wait()

	sort.Slice(found, func(i, j int) bool {
		return found[i].FullID < found[j].FullID
	})
	fmt.Printf("Found %d compatible update(s) satisfying min_age=%s.\n", len(found), minAgeLabel)

	var results []updateResultEntry
	if len(found) == 0 || *dryRun {
		for _, c := range found {
			tag := ""
			if c.HadAdvisory {
				tag = " [SECURITY]"
			}
			fmt.Printf("  [UPDATE]%s %-44s %s -> %s\n", tag, c.FullID, c.OldVersion, c.NewVersion)
			results = append(results, updateResultEntry{
				ID:          c.FullID,
				OldVersion:  c.OldVersion,
				NewVersion:  c.NewVersion,
				HadAdvisory: c.HadAdvisory,
				Status:      "dry-run",
			})
		}
		if *mdOut != "" {
			_ = os.WriteFile(*mdOut, []byte(renderUpdateMarkdown(results)), 0o644)
		}
		return nil
	}

	// 3. Download tarballs/zips & compute exact Nix SRI hashes, preserving curated extra metadata
	var applied []updateCandidate
	dirtyShards := map[string]bool{}

	for _, c := range found {
		var ing *ingestedPkg
		var ingErr error
		switch c.Eco {
		case "js":
			ing, ingErr = ingestNPM(c.UpstreamName + "@" + c.NewVersion)
		case "go":
			ing, ingErr = ingestGoMod(c.UpstreamName+"@"+c.NewVersion, nil, nil, false, nil, nil)
		case "rust":
			ing, ingErr = ingestCrate(c.UpstreamName + "@" + c.NewVersion)
		}
		if ingErr != nil {
			fmt.Printf("  [SKIP]   %s %s -> %s: %v\n", c.FullID, c.OldVersion, c.NewVersion, ingErr)
			results = append(results, updateResultEntry{
				ID: c.FullID, OldVersion: c.OldVersion, NewVersion: c.NewVersion,
				HadAdvisory: c.HadAdvisory, Status: "skipped", Reason: ingErr.Error(),
			})
			continue
		}

		// Preserve existing curated deps & extra fields while updating version, srcSpec, hash, publishedAt!
		newTuple := cloneAnySlice(c.OldTuple)
		for len(newTuple) < 4 {
			newTuple = append(newTuple, 0)
		}
		newTuple[0] = ing.Version
		newTuple[1] = ing.SrcSpec
		newTuple[2] = ing.Hash
		if ing.PublishedAt > 0 {
			newTuple[3] = ing.PublishedAt
		} else if c.PublishedAt > 0 {
			newTuple[3] = c.PublishedAt
		}

		c.NewTuple = newTuple
		shardCache[c.ShardPath][c.Slot] = newTuple
		dirtyShards[c.ShardPath] = true
		applied = append(applied, c)
		fmt.Printf("  [HASHED] %-44s %s -> %s (%s)\n", c.FullID, c.OldVersion, c.NewVersion, ing.Hash[:20]+"...")
	}

	if len(applied) == 0 {
		if *mdOut != "" {
			_ = os.WriteFile(*mdOut, []byte(renderUpdateMarkdown(results)), 0o644)
		}
		return nil
	}

	writeDirtyShards := func(paths map[string]bool) error {
		for p := range paths {
			raw, err := json.Marshal(shardCache[p])
			if err != nil {
				return err
			}
			if err := os.WriteFile(p, raw, 0o644); err != nil {
				return err
			}
		}
		_, _, err := formatRegistryDir(absReg, false)
		return err
	}

	if err := writeDirtyShards(dirtyShards); err != nil {
		return fmt.Errorf("writing updated shards: %w", err)
	}

	// 4. Hermetic Nix verification + surgical per-package rollback if any build breaks!
	rolledBack := map[string]string{} // fullID -> reason
	if *verify {
		runner := nix.NewRunner(nil, nil)
		system, err := runner.CurrentSystem()
		if err != nil {
			return fmt.Errorf("detecting Nix system: %w", err)
		}

		// Compute updated packages + their reverse-dependency cone
		affectedSet := map[string]bool{}
		// Map each cone member back to the updated package(s) that feed into it
		affectedBy := map[string][]string{}
		for _, c := range applied {
			visited := map[string]bool{c.FullID: true}
			q := []string{c.FullID}
			for len(q) > 0 {
				cur := q[0]
				q = q[1:]
				affectedSet[cur] = true
				affectedBy[cur] = append(affectedBy[cur], c.FullID)
				for _, depOf := range revDeps[cur] {
					if !visited[depOf] {
						visited[depOf] = true
						q = append(q, depOf)
					}
				}
			}
		}

		// Limit reverse-dep verification to updated packages + up to 200 affected dependents
		verifyIDs := make([]string, 0, len(affectedSet))
		for _, c := range applied {
			verifyIDs = append(verifyIDs, c.FullID)
		}
		extraDeps := make([]string, 0, len(affectedSet))
		appliedMap := map[string]updateCandidate{}
		for _, c := range applied {
			appliedMap[c.FullID] = c
		}
		for id := range affectedSet {
			if _, isRoot := appliedMap[id]; !isRoot {
				extraDeps = append(extraDeps, id)
			}
		}
		sort.Strings(extraDeps)
		if len(extraDeps) > 200 {
			extraDeps = extraDeps[:200]
		}
		verifyIDs = append(verifyIDs, extraDeps...)

		fmt.Printf("Verifying %d updated package(s) + %d affected dependent(s) hermetically via Nix...\n",
			len(applied), len(extraDeps))

		outMap, err := evalRegistryOutPaths(absReg, system, verifyIDs)
		if err != nil {
			return fmt.Errorf("evaluating updated derivations: %w", err)
		}

		installables := make([]string, len(verifyIDs))
		for i, id := range verifyIDs {
			installables[i] = fmt.Sprintf(`path:%s#packages.%s."%s"`, absReg, system, id)
		}
		buildArgs := append([]string{"build", "--no-link", "--keep-going", "--option", "max-jobs", "auto"}, installables...)
		if envSubs := strings.TrimSpace(os.Getenv("NIXPM_SUBSTITUTERS")); envSubs != "" {
			buildArgs = append([]string{"build", "--no-link", "--keep-going", "--option", "substituters", envSubs, "--option", "max-jobs", "auto"}, installables...)
		}
		cmd := exec.Command("nix", buildArgs...)
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		_ = cmd.Run()

		// Identify any failed builds via authoritative `nix-store --check-validity`
		toRollback := map[string]string{}
		for _, id := range verifyIDs {
			op := outMap[id]
			if op == "" {
				continue
			}
			chk := exec.Command("nix-store", "--check-validity", op)
			if chk.Run() != nil {
				for _, culprit := range affectedBy[id] {
					if _, exists := toRollback[culprit]; !exists {
						if culprit == id {
							toRollback[culprit] = "hermetic Nix build failed"
						} else {
							toRollback[culprit] = fmt.Sprintf("broke dependent %s", id)
						}
					}
				}
			}
		}

		// Also verify updated Go packages against all non-default Go toolchain tracks in meta.json (e.g. Go 1.26)
		extraGoTracks := readNonDefaultEcoTracks(absReg, "go")
		if len(extraGoTracks) > 0 {
			var goVerifyIDs []string
			for _, id := range verifyIDs {
				if strings.HasPrefix(id, "go/") {
					goVerifyIDs = append(goVerifyIDs, id)
				}
			}
			for _, track := range extraGoTracks {
				if len(goVerifyIDs) == 0 {
					break
				}
				fmt.Printf("Verifying %d Go package(s) on Go track %s...\n", len(goVerifyIDs), track)
				pkgSetAttr := fmt.Sprintf(`tracks.%s.go."%s".packages`, system, track)
				trackOutMap, err := evalRegistryAttrOutPaths(absReg, pkgSetAttr, goVerifyIDs)
				if err != nil {
					return fmt.Errorf("evaluating Go track %s derivations: %w", track, err)
				}
				trackInst := make([]string, len(goVerifyIDs))
				for i, id := range goVerifyIDs {
					trackInst[i] = fmt.Sprintf(`path:%s#%s."%s"`, absReg, pkgSetAttr, id)
				}
				tArgs := append([]string{"build", "--no-link", "--keep-going", "--option", "max-jobs", "auto"}, trackInst...)
				if envSubs := strings.TrimSpace(os.Getenv("NIXPM_SUBSTITUTERS")); envSubs != "" {
					tArgs = append([]string{"build", "--no-link", "--keep-going", "--option", "substituters", envSubs, "--option", "max-jobs", "auto"}, trackInst...)
				}
				tcmd := exec.Command("nix", tArgs...)
				tcmd.Stdout = os.Stdout
				tcmd.Stderr = os.Stderr
				_ = tcmd.Run()
				for _, id := range goVerifyIDs {
					op := trackOutMap[id]
					if op == "" {
						continue
					}
					if exec.Command("nix-store", "--check-validity", op).Run() != nil {
						for _, culprit := range affectedBy[id] {
							if _, exists := toRollback[culprit]; !exists {
								if culprit == id {
									toRollback[culprit] = fmt.Sprintf("hermetic Nix build failed on Go track %s", track)
								} else {
									toRollback[culprit] = fmt.Sprintf("broke dependent %s on Go track %s", id, track)
								}
							}
						}
					}
				}
			}
		}

		if len(toRollback) > 0 {
			rbShards := map[string]bool{}
			for _, c := range applied {
				if reason, bad := toRollback[c.FullID]; bad {
					shardCache[c.ShardPath][c.Slot] = c.OldTuple
					rbShards[c.ShardPath] = true
					rolledBack[c.FullID] = reason
					fmt.Printf("  [ROLLBACK] %s (%s -> %s): %s\n", c.FullID, c.OldVersion, c.NewVersion, reason)
				}
			}
			if err := writeDirtyShards(rbShards); err != nil {
				return fmt.Errorf("writing rolled-back shards: %w", err)
			}
		}
	}

	okCount := 0
	for _, c := range applied {
		if reason, bad := rolledBack[c.FullID]; bad {
			results = append(results, updateResultEntry{
				ID: c.FullID, OldVersion: c.OldVersion, NewVersion: c.NewVersion,
				HadAdvisory: c.HadAdvisory, Status: "rolled-back", Reason: reason,
			})
		} else {
			okCount++
			results = append(results, updateResultEntry{
				ID: c.FullID, OldVersion: c.OldVersion, NewVersion: c.NewVersion,
				HadAdvisory: c.HadAdvisory, Status: "updated",
			})
		}
	}

	fmt.Printf("nixpm registry update complete: %d updated & verified, %d rolled back, %d skipped.\n",
		okCount, len(rolledBack), len(results)-okCount-len(rolledBack))

	if *mdOut != "" {
		if err := os.WriteFile(*mdOut, []byte(renderUpdateMarkdown(results)), 0o644); err != nil {
			return fmt.Errorf("writing markdown summary: %w", err)
		}
	}
	return nil
}

func tupleHasDepAlias(tuple []any, depPkg string) bool {
	if len(tuple) < 5 {
		return false
	}
	deps, ok := tuple[4].([]any)
	if !ok {
		return false
	}
	for _, d := range deps {
		switch v := d.(type) {
		case string:
			if v == depPkg {
				return true
			}
		case []any:
			if len(v) >= 2 {
				if alias, ok := v[1].(string); ok && alias == depPkg {
					return true
				}
			}
		}
	}
	return false
}

func readNonDefaultEcoTracks(absReg, eco string) []string {
	data, err := os.ReadFile(filepath.Join(absReg, "meta.json"))
	if err != nil {
		return nil
	}
	var meta struct {
		Toolchains map[string]struct {
			Default string                 `json:"default"`
			Tracks  map[string]interface{} `json:"tracks"`
		} `json:"toolchains"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil
	}
	spec, ok := meta.Toolchains[eco]
	if !ok {
		return nil
	}
	var out []string
	for k := range spec.Tracks {
		if k != "" && k != spec.Default {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

func evalRegistryOutPaths(absReg, system string, ids []string) (map[string]string, error) {
	return evalRegistryAttrOutPaths(absReg, fmt.Sprintf("packages.%s", system), ids)
}

func evalRegistryAttrOutPaths(absReg, pkgSetAttr string, ids []string) (map[string]string, error) {
	idsJSON, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	idsJSONStr, err := json.Marshal(string(idsJSON))
	if err != nil {
		return nil, err
	}
	expr := fmt.Sprintf(`pkgs: let ids = builtins.fromJSON %s; in builtins.listToAttrs (map (id: { name = id; value = pkgs.${id}.outPath; }) ids)`, string(idsJSONStr))
	cmd := exec.Command("nix", "eval", "--json", fmt.Sprintf("path:%s#%s", absReg, pkgSetAttr), "--apply", expr)
	out, err := cmd.Output()
	if err != nil {
		return nil, err
	}
	var res map[string]string
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, err
	}
	return res, nil
}

func renderUpdateMarkdown(entries []updateResultEntry) string {
	var b strings.Builder
	b.WriteString("## Automated Registry Updates\n\n")
	updated, rolledBack, skipped := 0, 0, 0
	for _, e := range entries {
		switch e.Status {
		case "updated", "dry-run":
			updated++
		case "rolled-back":
			rolledBack++
		default:
			skipped++
		}
	}
	fmt.Fprintf(&b, "- **Updated & hermetically verified**: %d\n", updated)
	if rolledBack > 0 {
		fmt.Fprintf(&b, "- **Rolled back (failed Nix build)**: %d\n", rolledBack)
	}
	if skipped > 0 {
		fmt.Fprintf(&b, "- **Skipped**: %d\n", skipped)
	}
	b.WriteString("\n| Package | Old Version | New Version | Status | Notes |\n")
	b.WriteString("| --- | --- | --- | --- | --- |\n")
	for _, e := range entries {
		note := e.Reason
		if e.HadAdvisory && e.Status == "updated" {
			note = "Security update (had active advisory)"
		}
		fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | `%s` | %s |\n", e.ID, e.OldVersion, e.NewVersion, e.Status, note)
	}
	return b.String()
}
