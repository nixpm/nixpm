package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

func TestRegistryV3ShardingAndSlots(t *testing.T) {
	cases := []struct {
		eco  string
		name string
		want string
	}{
		{"js", "ms", "pkg/js/ms/__.json"},
		{"js", "ansi-colors@2", "pkg/js/an/si.json"},
		{"js", "@types/node", "pkg/js/@ty/no.json"},
		{"js", "@eslint/js@9", "pkg/js/@es/js.json"},
		{"go", "hashutil", "pkg/go/ha/sh.json"},
		{"go", "github.com/aws/aws-sdk-go-v2", "pkg/go/aw/aw.json"},
		{"go", "github.com/google/uuid", "pkg/go/go/uu.json"},
		{"go", "golang.org/x/sys", "pkg/go/x_/sy.json"},
		{"go", "gopkg.in/yaml.v3", "pkg/go/ya/ml.json"},
		{"go", "github.com/mattermost/go-i18n/v2", "pkg/go/ma/go.json"},
		{"rust", "hexutil", "pkg/rust/he/xu.json"},
		{"rust", "strcase@2", "pkg/rust/st/rc.json"},
		{"rust", "fnv", "pkg/rust/fn/v_.json"},
	}

	for _, tc := range cases {
		got := filepath.ToSlash(shardRelPathFor(tc.eco, tc.name))
		if got != tc.want {
			t.Errorf("shardRelPathFor(%q, %q) = %q, want %q", tc.eco, tc.name, got, tc.want)
		}
	}

	if got := stripVersionSlot("@scope/pkg@2"); got != "@scope/pkg" {
		t.Errorf("stripVersionSlot(@scope/pkg@2) = %q, want @scope/pkg", got)
	}
	if got := stripVersionSlot("ansi-colors@2"); got != "ansi-colors" {
		t.Errorf("stripVersionSlot(ansi-colors@2) = %q, want ansi-colors", got)
	}
}

func TestRegistryCheckPassesOnRepoRegistry(t *testing.T) {
	regDir := filepath.Join("..", "..", "registry")
	if err := cmdRegistryFmt([]string{"--registry", regDir, "--check"}); err != nil {
		t.Fatalf("cmdRegistryFmt --check on repo registry failed: %v", err)
	}
	if err := cmdRegistryCheck([]string{"--registry", regDir}); err != nil {
		t.Fatalf("cmdRegistryCheck on repo registry failed: %v", err)
	}
}

func TestRegistryFmtCanonicalForwardCompatAndDuplicateRejection(t *testing.T) {
	tmp := t.TempDir()
	_ = os.MkdirAll(filepath.Join(tmp, "pkg", "rust", "al"), 0o755)
	_ = os.MkdirAll(filepath.Join(tmp, "pkg", "rust", "be"), 0o755)

	_ = os.WriteFile(filepath.Join(tmp, "meta.json"), []byte(`{"versionSlotSeparator":"@","schemaVersion":3,"sharding":"two-level-v3"}`), 0o644)
	// Deliberately multi-line, unsorted deps, trailing empty extra, HTML chars, AND unknown future extra key!
	_ = os.WriteFile(filepath.Join(tmp, "pkg", "rust", "be", "ta.json"), []byte(`{
  "beta": [
    "1.0.0",
    "local:rust/beta",
    "",
    0,
    [],
    {}
  ]
}
`), 0o644)
	_ = os.WriteFile(filepath.Join(tmp, "pkg", "rust", "al", "ph.json"), []byte(`{
  "alpha": [
    "2.0.0",
    "local:rust/alpha",
    "",
    1763640000,
    ["beta", "beta"],
    {
      "futureField": {"z": 1, "a": 2},
      "license": "MIT",
      "desc": "A & B <test>"
    }
  ]
}
`), 0o644)

	// Unformatted registry must fail --check and registry check
	if err := cmdRegistryFmt([]string{"--registry", tmp, "--check"}); err == nil {
		t.Fatalf("expected fmt --check to fail on unformatted shards")
	}
	if err := cmdRegistryCheck([]string{"--registry", tmp}); err == nil {
		t.Fatalf("expected registry check to fail on unformatted shards")
	}

	// Format canonically -> both fmt --check and registry check must pass (including unknown futureField!)
	if err := cmdRegistryFmt([]string{"--registry", tmp}); err != nil {
		t.Fatalf("cmdRegistryFmt failed: %v", err)
	}
	if err := cmdRegistryFmt([]string{"--registry", tmp, "--check"}); err != nil {
		t.Fatalf("cmdRegistryFmt --check failed after fmt: %v", err)
	}
	if err := cmdRegistryCheck([]string{"--registry", tmp}); err != nil {
		t.Fatalf("cmdRegistryCheck failed after fmt (future extra key should be allowed!): %v", err)
	}

	betaBytes, _ := os.ReadFile(filepath.Join(tmp, "pkg", "rust", "be", "ta.json"))
	wantBeta := "{\n  \"beta\": [\"1.0.0\",\"local:rust/beta\",\"\",0]\n}\n"
	if string(betaBytes) != wantBeta {
		t.Fatalf("beta.json mismatch:\ngot:\n%s\nwant:\n%s", string(betaBytes), wantBeta)
	}

	alphaBytes, _ := os.ReadFile(filepath.Join(tmp, "pkg", "rust", "al", "ph.json"))
	wantAlpha := "{\n  \"alpha\": [\"2.0.0\",\"local:rust/alpha\",\"\",1763640000,[\"beta\"],{\"desc\":\"A & B <test>\",\"futureField\":{\"a\":2,\"z\":1},\"license\":\"MIT\"}]\n}\n"
	if string(alphaBytes) != wantAlpha {
		t.Fatalf("alpha.json mismatch:\ngot:\n%s\nwant:\n%s", string(alphaBytes), wantAlpha)
	}

	// Reject duplicate JSON keys
	dupPath := filepath.Join(tmp, "pkg", "rust", "be", "ta.json")
	_ = os.WriteFile(dupPath, []byte("{\n  \"beta\": [\"1.0.0\",\"local:rust/beta\",\"\",0],\n  \"beta\": [\"1.0.1\",\"local:rust/beta\",\"\",0]\n}\n"), 0o644)
	if err := cmdRegistryCheck([]string{"--registry", tmp}); err == nil || !strings.Contains(err.Error(), "registry check failed") {
		t.Fatalf("expected registry check to reject duplicate JSON keys, got: %v", err)
	}

	// Reject wrong type on a KNOWN extra key (e.g. build = "yes" instead of bool)
	_ = os.WriteFile(dupPath, []byte("{\n  \"beta\": [\"1.0.0\",\"local:rust/beta\",\"\",0,[],{\"build\":\"yes\"}]\n}\n"), 0o644)
	if err := cmdRegistryCheck([]string{"--registry", tmp}); err == nil {
		t.Fatalf("expected registry check to reject non-bool extra.build")
	}
}

func TestRegistryForwardCompatFutureSchemaAndExtraFields(t *testing.T) {
	// Future schemaVersion > 3 with unknown meta.json fields & unknown package extra fields
	// must format cleanly, preserve all unknown keys, and pass check with a non-fatal warning.
	v4 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(v4, "pkg", "js", "ms"), 0o755)
	_ = os.WriteFile(filepath.Join(v4, "meta.json"), []byte(`{"schemaVersion":4,"sharding":"two-level-v3","futureMetaFlag":true}`), 0o644)
	_ = os.WriteFile(filepath.Join(v4, "pkg", "js", "ms", "__.json"), []byte(`{"ms":["2.1.3","local:js/ms","",1700000000,[],{"futureKey":{"b":2,"a":1}}]}`), 0o644)
	if err := cmdRegistryFmt([]string{"--registry", v4}); err != nil {
		t.Fatalf("fmt on future v4 registry failed: %v", err)
	}
	if err := cmdRegistryCheck([]string{"--registry", v4}); err != nil {
		t.Fatalf("check on future v4 registry failed: %v", err)
	}
	shardBytes, _ := os.ReadFile(filepath.Join(v4, "pkg", "js", "ms", "__.json"))
	if !strings.Contains(string(shardBytes), `"futureKey":{"a":1,"b":2}`) {
		t.Fatalf("expected unknown futureKey preserved and sorted, got:\n%s", string(shardBytes))
	}
}

func TestEnforceMinReleaseAgePolicy(t *testing.T) {
	now := time.Unix(1770000000, 0).UTC()
	oldPkg := &nix.PkgManifest{ID: "rust/old@1.0.0", Ecosystem: "rust", Name: "old", Version: "1.0.0", Meta: nix.PkgMeta{PublishedAt: now.Add(-6 * 24 * time.Hour).Unix()}}
	youngPkg := &nix.PkgManifest{ID: "rust/fresh@1.0.1", Ecosystem: "rust", Name: "fresh", Version: "1.0.1", Meta: nix.PkgMeta{PublishedAt: now.Add(-2 * time.Hour).Unix()}}
	localPkg := &nix.PkgManifest{ID: "rust/local@0.1.0", Ecosystem: "rust", Name: "local", Version: "0.1.0", Meta: nix.PkgMeta{PublishedAt: 0}}

	// Default 5d policy allows old & local(0) packages
	if err := enforceMinReleaseAge([]*nix.PkgManifest{oldPkg, localPkg}, manifest.SecurityConfig{}, "", false, now); err != nil {
		t.Fatalf("expected old + local packages to pass default 5d policy, got: %v", err)
	}
	// Default 5d policy blocks 2h-old package
	if err := enforceMinReleaseAge([]*nix.PkgManifest{oldPkg, youngPkg}, manifest.SecurityConfig{}, "", false, now); err == nil {
		t.Fatalf("expected 2h-old package to be blocked by default 5d policy")
	}
	// Exclusion list allows it
	if err := enforceMinReleaseAge([]*nix.PkgManifest{youngPkg}, manifest.SecurityConfig{MinReleaseAgeExclude: []string{"rust/fresh"}}, "", false, now); err != nil {
		t.Fatalf("expected excluded package to pass, got: %v", err)
	}
	// --min-age 1h allows 2h-old package
	if err := enforceMinReleaseAge([]*nix.PkgManifest{youngPkg}, manifest.SecurityConfig{}, "1h", false, now); err != nil {
		t.Fatalf("expected --min-age 1h to allow 2h-old package, got: %v", err)
	}
	// --ignore-min-age bypasses policy
	if err := enforceMinReleaseAge([]*nix.PkgManifest{youngPkg}, manifest.SecurityConfig{}, "", true, now); err != nil {
		t.Fatalf("expected --ignore-min-age to bypass policy, got: %v", err)
	}
}
