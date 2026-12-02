package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStrictSemverSlotCompatibility(t *testing.T) {
	cases := []struct {
		cur, cand string
		want      bool
	}{
		{"1.2.3", "1.2.4", true},
		{"1.2.3", "1.5.0", true},
		{"1.2.3", "2.0.0", false}, // never cross major boundary!
		{"1.2.3", "1.2.3", false}, // not strictly newer
		{"1.2.3", "1.2.2", false}, // never downgrade
		{"0.4.1", "0.4.2", true},  // pre-1.0 patch ok
		{"0.4.1", "0.5.0", false}, // pre-1.0 minor is breaking!
		{"v1.12.0", "v1.12.1", true},
		{"v1.12.0", "v2.0.0", false},
	}
	for _, tc := range cases {
		cur, ok1 := parseStrictSemver(tc.cur)
		cand, ok2 := parseStrictSemver(tc.cand)
		if !ok1 || !ok2 {
			t.Fatalf("failed to parse %q / %q", tc.cur, tc.cand)
		}
		if got := isCompatibleSlotUpgrade(cur, cand); got != tc.want {
			t.Errorf("isCompatibleSlotUpgrade(%q, %q) = %v, want %v", tc.cur, tc.cand, got, tc.want)
		}
	}
	if _, ok := parseStrictSemver("1.2.3-rc.1"); ok {
		t.Errorf("expected prerelease 1.2.3-rc.1 to be rejected")
	}
}

func TestDeduplicateOSVVulnsAndAuditSecurityWriteAndClear(t *testing.T) {
	// Mock OSV server with overlapping GHSA + GO aliases, withdrawn vuln, and RustSec informational notice
	vulnMode := "vulnerable"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/querybatch":
			var req osvBatchReq
			_ = json.NewDecoder(r.Body).Decode(&req)
			var resp osvBatchResp
			for _, q := range req.Queries {
				var res osvBatchResult
				if vulnMode == "vulnerable" && q.Package.Ecosystem == "Go" && q.Package.Name == "github.com/acme/web" {
					res.Vulns = []osvBatchVulnRef{
						{ID: "GHSA-aaaa-bbbb-cccc"},
						{ID: "GO-2026-0042"},
						{ID: "GO-2026-9999"}, // withdrawn
					}
				}
				if q.Package.Ecosystem == "crates.io" && q.Package.Name == "oldcrate" {
					res.Vulns = []osvBatchVulnRef{
						{ID: "RUSTSEC-2026-0001"}, // unmaintained informational notice -> ignored by default
					}
				}
				resp.Results = append(resp.Results, res)
			}
			_ = json.NewEncoder(w).Encode(resp)

		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v1/vulns/"):
			id := strings.TrimPrefix(r.URL.Path, "/v1/vulns/")
			var d osvVulnDetail
			switch id {
			case "GHSA-aaaa-bbbb-cccc":
				d = osvVulnDetail{ID: id, Aliases: []string{"CVE-2026-1234", "GO-2026-0042"}, Summary: "HTTP header smuggling"}
			case "GO-2026-0042":
				d = osvVulnDetail{ID: id, Aliases: []string{"CVE-2026-1234", "GHSA-aaaa-bbbb-cccc"}, Summary: "HTTP header smuggling in acme/web"}
			case "GO-2026-9999":
				d = osvVulnDetail{ID: id, Withdrawn: "2026-02-01T00:00:00Z", Summary: "False positive"}
			case "RUSTSEC-2026-0001":
				d = osvVulnDetail{ID: id, Summary: "Crate is unmaintained", DatabaseSpecific: map[string]any{"informational": "unmaintained"}}
			}
			_ = json.NewEncoder(w).Encode(d)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	// Build minimal valid v3 registry in temp dir
	tmp := t.TempDir()
	meta := `{"ecosystems":["js","go","rust"],"schemaVersion":3,"sharding":"two-level-v3","tupleFormat":"[version,srcSpec,hash,publishedAt,deps?,extra?]","versionSlotSeparator":"@"}`
	_ = os.WriteFile(filepath.Join(tmp, "meta.json"), []byte(meta), 0o644)

	goShard := filepath.Join(tmp, shardRelPathFor("go", "github.com/acme/web"))
	_ = os.MkdirAll(filepath.Dir(goShard), 0o755)
	_ = os.WriteFile(goShard, []byte(`{"github.com/acme/web":["v1.0.0","gomod:github.com/acme/web@v1.0.0","sha256-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=",1700000000]}`), 0o644)

	rsShard := filepath.Join(tmp, shardRelPathFor("rust", "oldcrate"))
	_ = os.MkdirAll(filepath.Dir(rsShard), 0o755)
	_ = os.WriteFile(rsShard, []byte(`{"oldcrate":["1.0.0","crate:oldcrate@1.0.0","sha256-BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB=",1700000000]}`), 0o644)

	if err := cmdRegistryFmt([]string{"--registry", tmp}); err != nil {
		t.Fatalf("fmt failed: %v", err)
	}

	// 1. Run audit-security --write -> should flag github.com/acme/web ONCE (deduped GO-2026-0042 + CVE-2026-1234), ignore withdrawn & informational
	mdPath := filepath.Join(tmp, "audit.md")
	if err := cmdRegistryAuditSecurity([]string{"--registry", tmp, "--write", "--osv-url", srv.URL, "--markdown-out", mdPath}); err != nil {
		t.Fatalf("audit-security --write failed: %v", err)
	}
	if err := cmdRegistryCheck([]string{"--registry", tmp}); err != nil {
		t.Fatalf("registry check failed after audit-security --write: %v", err)
	}

	rawGo, _ := os.ReadFile(goShard)
	if !strings.Contains(string(rawGo), "GO-2026-0042 (CVE-2026-1234): HTTP header smuggling in acme/web") {
		t.Fatalf("expected deduplicated GO-2026-0042 advisory in shard, got: %s", string(rawGo))
	}
	if strings.Contains(string(rawGo), "GHSA-aaaa-bbbb-cccc") || strings.Contains(string(rawGo), "GO-2026-9999") {
		t.Fatalf("expected duplicate GHSA and withdrawn advisory to be excluded, got: %s", string(rawGo))
	}
	rawRs, _ := os.ReadFile(rsShard)
	if strings.Contains(string(rawRs), "insecure") {
		t.Fatalf("expected informational RustSec notice not to mark crate insecure by default, got: %s", string(rawRs))
	}
	mdBytes, _ := os.ReadFile(mdPath)
	if !strings.Contains(string(mdBytes), "GO-2026-0042") {
		t.Fatalf("expected markdown summary to contain GO-2026-0042, got: %s", string(mdBytes))
	}

	// 2. Simulate upstream patch (OSV returns no vulns) -> audit-security --write must CLEAR extra.insecure cleanly!
	vulnMode = "clean"
	if err := cmdRegistryAuditSecurity([]string{"--registry", tmp, "--write", "--osv-url", srv.URL}); err != nil {
		t.Fatalf("second audit-security --write failed: %v", err)
	}
	if err := cmdRegistryCheck([]string{"--registry", tmp}); err != nil {
		t.Fatalf("registry check failed after clearing advisory: %v", err)
	}
	rawGo2, _ := os.ReadFile(goShard)
	if strings.Contains(string(rawGo2), "insecure") {
		t.Fatalf("expected extra.insecure to be cleared after remediation, got: %s", string(rawGo2))
	}
}
