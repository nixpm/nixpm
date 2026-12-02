package cli

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

const defaultOSVBaseURL = "https://api.osv.dev"

type osvPackage struct {
	Name      string `json:"name"`
	Ecosystem string `json:"ecosystem"`
}

type osvQuery struct {
	Package osvPackage `json:"package"`
	Version string     `json:"version"`
}

type osvBatchReq struct {
	Queries []osvQuery `json:"queries"`
}

type osvBatchVulnRef struct {
	ID       string `json:"id"`
	Modified string `json:"modified,omitempty"`
}

type osvBatchResult struct {
	Vulns []osvBatchVulnRef `json:"vulns"`
}

type osvBatchResp struct {
	Results []osvBatchResult `json:"results"`
}

type osvVulnDetail struct {
	ID               string         `json:"id"`
	Summary          string         `json:"summary"`
	Details          string         `json:"details"`
	Aliases          []string       `json:"aliases"`
	Withdrawn        string         `json:"withdrawn"`
	DatabaseSpecific map[string]any `json:"database_specific"`
}

type auditTarget struct {
	Eco          string
	Slot         string
	FullID       string
	UpstreamName string
	Version      string
	OSVEco       string
	OSVVersion   string
	ShardPath    string
	ExistingInsec []string
}

type auditPkgChange struct {
	ID      string   `json:"id"`
	Version string   `json:"version"`
	Action  string   `json:"action"` // "flagged", "updated", "cleared"
	Before  []string `json:"before,omitempty"`
	After   []string `json:"after,omitempty"`
}

type auditReport struct {
	Scanned        int              `json:"scanned"`
	Vulnerable     int              `json:"vulnerable"`
	NewlyFlagged   int              `json:"newlyFlagged"`
	Updated        int              `json:"updated"`
	Cleared        int              `json:"cleared"`
	ByEcosystem    map[string]int   `json:"byEcosystem"`
	Changes        []auditPkgChange `json:"changes,omitempty"`
	VulnerableList []auditPkgChange `json:"vulnerablePackages,omitempty"`
}

func osvEcosystemFor(eco string) string {
	switch eco {
	case "js":
		return "npm"
	case "go":
		return "Go"
	case "rust":
		return "crates.io"
	default:
		return ""
	}
}

func osvVersionFor(eco, ver string) string {
	if eco == "go" {
		return strings.TrimPrefix(ver, "v")
	}
	return ver
}

func upstreamNameFromTuple(eco, slot string, tuple []any) string {
	if eco == "js" {
		if len(tuple) >= 6 {
			if extra, ok := tuple[5].(map[string]any); ok {
				if p, ok := extra["pkg"].(string); ok && p != "" {
					return p
				}
			}
		}
		return stripVersionSlot(slot)
	}
	if eco == "rust" {
		return stripVersionSlot(slot)
	}
	return slot
}

func existingInsecureFromTuple(tuple []any) []string {
	if len(tuple) < 6 {
		return nil
	}
	extra, ok := tuple[5].(map[string]any)
	if !ok {
		return nil
	}
	raw, ok := extra["insecure"].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, it := range raw {
		if s, ok := it.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

func setInsecureOnTuple(tuple []any, advisories []string) []any {
	// Ensure tuple has at least 4 elements [ver, srcSpec, hash, publishedAt]
	out := make([]any, len(tuple))
	copy(out, tuple)

	if len(advisories) == 0 {
		if len(out) >= 6 {
			if extra, ok := out[5].(map[string]any); ok {
				delete(extra, "insecure")
				if len(extra) == 0 {
					out = out[:5]
					// Also trim trailing empty deps if present
					if len(out) == 5 {
						if deps, ok := out[4].([]any); ok && len(deps) == 0 {
							out = out[:4]
						}
					}
				}
			}
		}
		return out
	}

	// Ensure deps slot (index 4) and extra map (index 5) exist
	for len(out) < 4 {
		out = append(out, 0)
	}
	if len(out) == 4 {
		out = append(out, []any{})
	}
	if len(out) == 5 {
		out = append(out, map[string]any{})
	}
	extra, ok := out[5].(map[string]any)
	if !ok {
		extra = map[string]any{}
		out[5] = extra
	}
	insecAny := make([]any, len(advisories))
	for i, a := range advisories {
		insecAny[i] = a
	}
	extra["insecure"] = insecAny
	return out
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// isInformationalOSVVuln detects non-security RustSec/OSV notices (e.g. unmaintained, notice).
func isInformationalOSVVuln(v *osvVulnDetail) bool {
	if v == nil {
		return false
	}
	if v.DatabaseSpecific != nil {
		if info, ok := v.DatabaseSpecific["informational"].(string); ok && info != "" {
			return true
		}
		if cats, ok := v.DatabaseSpecific["categories"].([]any); ok {
			for _, c := range cats {
				if s, ok := c.(string); ok && (s == "unmaintained" || s == "notice") {
					return true
				}
			}
		}
	}
	return false
}

// deduplicateOSVVulns collapses overlapping advisories (e.g. GHSA + GO/RUSTSEC sharing aliases)
// into crisp, canonical advisory strings sorted deterministically.
func deduplicateOSVVulns(eco string, details []*osvVulnDetail, includeInfo bool) []string {
	// Filter active, non-withdrawn security advisories
	var active []*osvVulnDetail
	for _, v := range details {
		if v == nil || strings.TrimSpace(v.Withdrawn) != "" {
			continue
		}
		if !includeInfo && isInformationalOSVVuln(v) {
			continue
		}
		active = append(active, v)
	}
	if len(active) == 0 {
		return nil
	}

	// Build union-find over active advisories sharing any ID/alias
	parent := make([]int, len(active))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(x int) int {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}

	idToIdx := make(map[string]int)
	for i, v := range active {
		keys := append([]string{v.ID}, v.Aliases...)
		for _, k := range keys {
			k = strings.TrimSpace(k)
			if k == "" {
				continue
			}
			if prev, exists := idToIdx[k]; exists {
				union(i, prev)
			} else {
				idToIdx[k] = i
			}
		}
	}

	groups := make(map[int][]*osvVulnDetail)
	for i, v := range active {
		r := find(i)
		groups[r] = append(groups[r], v)
	}

	scoreID := func(id string) int {
		switch eco {
		case "go":
			if strings.HasPrefix(id, "GO-") {
				return 100
			}
		case "rust":
			if strings.HasPrefix(id, "RUSTSEC-") {
				return 100
			}
		case "js":
			if strings.HasPrefix(id, "GHSA-") {
				return 100
			}
		}
		if strings.HasPrefix(id, "GHSA-") {
			return 80
		}
		if strings.HasPrefix(id, "CVE-") {
			return 60
		}
		return 10
	}

	var out []string
	for _, grp := range groups {
		// Pick best primary advisory record in this equivalence class
		sort.Slice(grp, func(i, j int) bool {
			si, sj := scoreID(grp[i].ID), scoreID(grp[j].ID)
			if si != sj {
				return si > sj
			}
			return grp[i].ID < grp[j].ID
		})
		best := grp[0]

		// Collect primary CVE alias if any
		var cves []string
		seenCVE := map[string]bool{}
		for _, v := range grp {
			for _, id := range append([]string{v.ID}, v.Aliases...) {
				if strings.HasPrefix(id, "CVE-") && !seenCVE[id] {
					seenCVE[id] = true
					cves = append(cves, id)
				}
			}
		}
		sort.Strings(cves)

		// Pick best non-empty summary
		summary := ""
		for _, v := range grp {
			s := strings.Join(strings.Fields(strings.TrimSpace(v.Summary)), " ")
			if s != "" {
				summary = s
				break
			}
		}
		if len(summary) > 120 {
			summary = strings.TrimSpace(summary[:117]) + "..."
		}

		label := best.ID
		if len(cves) > 0 && !strings.HasPrefix(best.ID, "CVE-") {
			label = fmt.Sprintf("%s (%s)", best.ID, cves[0])
		}
		if summary != "" {
			label = fmt.Sprintf("%s: %s", label, summary)
		}
		out = append(out, label)
	}
	sort.Strings(out)
	return out
}

func osvPostBatch(client *http.Client, baseURL string, queries []osvQuery) (*osvBatchResp, error) {
	bodyBytes, err := json.Marshal(osvBatchReq{Queries: queries})
	if err != nil {
		return nil, err
	}
	url := strings.TrimRight(baseURL, "/") + "/v1/querybatch"
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(bodyBytes))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", ingestUserAgent)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * 750 * time.Millisecond)
			continue
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			time.Sleep(time.Duration(attempt+1) * 750 * time.Millisecond)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("OSV querybatch HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
			time.Sleep(time.Duration(attempt+1) * time.Second)
			continue
		}
		var out osvBatchResp
		if err := json.Unmarshal(raw, &out); err != nil {
			return nil, fmt.Errorf("parsing OSV querybatch response: %w", err)
		}
		return &out, nil
	}
	return nil, lastErr
}

func osvFetchVuln(client *http.Client, baseURL, vulnID string) (*osvVulnDetail, error) {
	url := strings.TrimRight(baseURL, "/") + "/v1/vulns/" + vulnID
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		req, err := http.NewRequest(http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", ingestUserAgent)
		resp, err := client.Do(req)
		if err != nil {
			lastErr = err
			time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
			continue
		}
		raw, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode != http.StatusOK {
			lastErr = fmt.Errorf("OSV vuln %s HTTP %d", vulnID, resp.StatusCode)
			time.Sleep(time.Duration(attempt+1) * 500 * time.Millisecond)
			continue
		}
		var d osvVulnDetail
		if err := json.Unmarshal(raw, &d); err != nil {
			return nil, err
		}
		return &d, nil
	}
	return nil, lastErr
}

// cmdRegistryAuditSecurity queries OSV.dev (npm, Go, crates.io) across every package
// in a nixpm/registry checkout and optionally writes/clears `extra.insecure` in v3 shards.
func cmdRegistryAuditSecurity(args []string) error {
	fs := flag.NewFlagSet("registry audit-security", flag.ContinueOnError)
	regDir := fs.String("registry", ".", "Path to local nixpm/registry checkout")
	ecoFilter := fs.String("eco", "", "Optional ecosystem filter: js, go, or rust")
	writeChanges := fs.Bool("write", false, "Update extra.insecure in registry shards and reformat canonically")
	includeInfo := fs.Bool("include-informational", false, "Also flag informational/unmaintained RustSec notices as insecure")
	osvURL := fs.String("osv-url", defaultOSVBaseURL, "OSV API base URL")
	jsonOut := fs.Bool("json", false, "Output audit report as JSON")
	mdOut := fs.String("markdown-out", "", "Optional file path to write a Markdown summary for CI PRs")
	failOnVulns := fs.Bool("fail-on-vulns", false, "Exit non-zero if any vulnerable packages are found")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"write": true, "include-informational": true, "json": true, "fail-on-vulns": true,
	})); err != nil {
		return err
	}

	absReg, err := filepath.Abs(*regDir)
	if err != nil {
		return err
	}

	ecos := []string{"js", "go", "rust"}
	if *ecoFilter != "" {
		if osvEcosystemFor(*ecoFilter) == "" {
			return fmt.Errorf("unknown --eco %q (expected js, go, or rust)", *ecoFilter)
		}
		ecos = []string{*ecoFilter}
	}

	// 1. Load all remote packages from v3 shards
	var targets []auditTarget
	shardDataCache := make(map[string]map[string][]any)
	for _, eco := range ecos {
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
				return fmt.Errorf("parsing shard %s: %w", path, err)
			}
			shardDataCache[path] = shard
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
				ver, _ := tuple[0].(string)
				srcSpec, _ := tuple[1].(string)
				// Skip self-contained local fixtures
				if strings.HasPrefix(srcSpec, "local:") {
					continue
				}
				targets = append(targets, auditTarget{
					Eco:           eco,
					Slot:          slot,
					FullID:        eco + "/" + slot,
					UpstreamName:  upstreamNameFromTuple(eco, slot, tuple),
					Version:       ver,
					OSVEco:        osvEcosystemFor(eco),
					OSVVersion:    osvVersionFor(eco, ver),
					ShardPath:     path,
					ExistingInsec: existingInsecureFromTuple(tuple),
				})
			}
			return nil
		})
		if err != nil {
			return err
		}
	}

	// 2. Query OSV.dev in batches of 500
	client := &http.Client{Timeout: 30 * time.Second}
	matchedIDs := make([][]string, len(targets))
	uniqueVulns := make(map[string]bool)
	const batchSize = 500

	for start := 0; start < len(targets); start += batchSize {
		end := start + batchSize
		if end > len(targets) {
			end = len(targets)
		}
		queries := make([]osvQuery, end-start)
		for i, t := range targets[start:end] {
			queries[i] = osvQuery{
				Package: osvPackage{Name: t.UpstreamName, Ecosystem: t.OSVEco},
				Version: t.OSVVersion,
			}
		}
		resp, err := osvPostBatch(client, *osvURL, queries)
		if err != nil {
			return fmt.Errorf("querying OSV batch [%d:%d]: %w", start, end, err)
		}
		if len(resp.Results) != len(queries) {
			return fmt.Errorf("OSV querybatch returned %d results for %d queries", len(resp.Results), len(queries))
		}
		for i, r := range resp.Results {
			for _, v := range r.Vulns {
				if v.ID != "" {
					matchedIDs[start+i] = append(matchedIDs[start+i], v.ID)
					uniqueVulns[v.ID] = true
				}
			}
		}
	}

	// 3. Fetch full advisory details for all unique matched vuln IDs in parallel
	vulnDetails := make(map[string]*osvVulnDetail, len(uniqueVulns))
	var detailMu sync.Mutex
	vulnList := make([]string, 0, len(uniqueVulns))
	for id := range uniqueVulns {
		vulnList = append(vulnList, id)
	}
	sort.Strings(vulnList)

	if len(vulnList) > 0 {
		sem := make(chan struct{}, 16)
		var wg sync.WaitGroup
		var fetchErr error
		for _, vid := range vulnList {
			wg.Add(1)
			sem <- struct{}{}
			go func(id string) {
				defer wg.Done()
				defer func() { <-sem }()
				d, err := osvFetchVuln(client, *osvURL, id)
				detailMu.Lock()
				defer detailMu.Unlock()
				if err != nil {
					if fetchErr == nil {
						fetchErr = err
					}
					return
				}
				vulnDetails[id] = d
			}(vid)
		}
		wg.Wait()
		if fetchErr != nil {
			return fmt.Errorf("fetching OSV advisory details: %w", fetchErr)
		}
	}

	// 4. Compute canonical deduplicated advisories & diff against current shards
	report := auditReport{
		Scanned:     len(targets),
		ByEcosystem: map[string]int{"js": 0, "go": 0, "rust": 0},
	}
	dirtyShards := make(map[string]bool)

	for i, t := range targets {
		var details []*osvVulnDetail
		for _, vid := range matchedIDs[i] {
			if d := vulnDetails[vid]; d != nil {
				details = append(details, d)
			}
		}
		advisories := deduplicateOSVVulns(t.Eco, details, *includeInfo)
		if len(advisories) > 0 {
			report.Vulnerable++
			report.ByEcosystem[t.Eco]++
			report.VulnerableList = append(report.VulnerableList, auditPkgChange{
				ID:      t.FullID,
				Version: t.Version,
				Action:  "vulnerable",
				After:   advisories,
			})
		}

		if !slicesEqual(t.ExistingInsec, advisories) {
			action := "updated"
			if len(t.ExistingInsec) == 0 && len(advisories) > 0 {
				action = "flagged"
				report.NewlyFlagged++
			} else if len(t.ExistingInsec) > 0 && len(advisories) == 0 {
				action = "cleared"
				report.Cleared++
			} else {
				report.Updated++
			}
			report.Changes = append(report.Changes, auditPkgChange{
				ID:      t.FullID,
				Version: t.Version,
				Action:  action,
				Before:  t.ExistingInsec,
				After:   advisories,
			})
			if *writeChanges {
				shard := shardDataCache[t.ShardPath]
				shard[t.Slot] = setInsecureOnTuple(shard[t.Slot], advisories)
				dirtyShards[t.ShardPath] = true
			}
		}
	}

	// 5. Persist updated shards and run canonical formatting
	if *writeChanges && len(dirtyShards) > 0 {
		for path := range dirtyShards {
			raw, err := json.Marshal(shardDataCache[path])
			if err != nil {
				return err
			}
			if err := os.WriteFile(path, raw, 0o644); err != nil {
				return err
			}
		}
		if _, _, err := formatRegistryDir(absReg, false); err != nil {
			return fmt.Errorf("formatting updated shards: %w", err)
		}
	}

	if *mdOut != "" {
		if err := os.WriteFile(*mdOut, []byte(renderAuditMarkdown(report)), 0o644); err != nil {
			return fmt.Errorf("writing markdown summary: %w", err)
		}
	}

	if *jsonOut {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		enc.SetEscapeHTML(false)
		if err := enc.Encode(report); err != nil {
			return err
		}
	} else {
		mode := "dry-run"
		if *writeChanges {
			mode = "written"
		}
		fmt.Printf("nixpm registry audit-security (%s): scanned %d packages via OSV.dev\n", mode, report.Scanned)
		fmt.Printf("  Vulnerable packages: %d (js=%d, go=%d, rust=%d)\n",
			report.Vulnerable, report.ByEcosystem["js"], report.ByEcosystem["go"], report.ByEcosystem["rust"])
		fmt.Printf("  Changes: +%d newly flagged, ~%d updated, -%d cleared (across %d shard files)\n",
			report.NewlyFlagged, report.Updated, report.Cleared, len(dirtyShards))
		shown := 0
		for _, ch := range report.Changes {
			if shown >= 25 {
				fmt.Printf("  ... and %d more change(s)\n", len(report.Changes)-shown)
				break
			}
			switch ch.Action {
			case "flagged":
				fmt.Printf("  [FLAG]  %s@%s -> %s\n", ch.ID, ch.Version, strings.Join(ch.After, "; "))
			case "cleared":
				fmt.Printf("  [CLEAR] %s@%s (all advisories resolved)\n", ch.ID, ch.Version)
			default:
				fmt.Printf("  [UPD]   %s@%s -> %s\n", ch.ID, ch.Version, strings.Join(ch.After, "; "))
			}
			shown++
		}
	}

	if *failOnVulns && report.Vulnerable > 0 {
		return fmt.Errorf("security audit found %d vulnerable package(s)", report.Vulnerable)
	}
	return nil
}

func renderAuditMarkdown(r auditReport) string {
	var b strings.Builder
	b.WriteString("## Automated Security Advisory Audit (OSV.dev)\n\n")
	fmt.Fprintf(&b, "- **Packages scanned**: %d\n", r.Scanned)
	fmt.Fprintf(&b, "- **Currently flagged insecure**: %d (`js`: %d, `go`: %d, `rust`: %d)\n",
		r.Vulnerable, r.ByEcosystem["js"], r.ByEcosystem["go"], r.ByEcosystem["rust"])
	fmt.Fprintf(&b, "- **Changes in this sync**: **+%d** newly flagged, **~%d** updated, **-%d** cleared\n\n",
		r.NewlyFlagged, r.Updated, r.Cleared)
	if len(r.Changes) > 0 {
		b.WriteString("| Action | Package | Version | Advisories |\n")
		b.WriteString("| --- | --- | --- | --- |\n")
		limit := len(r.Changes)
		if limit > 100 {
			limit = 100
		}
		for _, ch := range r.Changes[:limit] {
			adv := "*(cleared)*"
			if len(ch.After) > 0 {
				adv = strings.ReplaceAll(strings.Join(ch.After, "; "), "|", "\\|")
			}
			fmt.Fprintf(&b, "| `%s` | `%s` | `%s` | %s |\n", ch.Action, ch.ID, ch.Version, adv)
		}
		if len(r.Changes) > limit {
			fmt.Fprintf(&b, "\n*...and %d additional changes omitted from summary table.*\n", len(r.Changes)-limit)
		}
	}
	return b.String()
}
