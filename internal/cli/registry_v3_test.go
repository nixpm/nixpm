package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	wantBeta := "{\n  \"beta\": [\"1.0.0\",\"local:rust/beta\",\"\"]\n}\n"
	if string(betaBytes) != wantBeta {
		t.Fatalf("beta.json mismatch:\ngot:\n%s\nwant:\n%s", string(betaBytes), wantBeta)
	}

	alphaBytes, _ := os.ReadFile(filepath.Join(tmp, "pkg", "rust", "al", "ph.json"))
	wantAlpha := "{\n  \"alpha\": [\"2.0.0\",\"local:rust/alpha\",\"\",[\"beta\"],{\"desc\":\"A & B <test>\",\"futureField\":{\"a\":2,\"z\":1},\"license\":\"MIT\"}]\n}\n"
	if string(alphaBytes) != wantAlpha {
		t.Fatalf("alpha.json mismatch:\ngot:\n%s\nwant:\n%s", string(alphaBytes), wantAlpha)
	}

	// Reject duplicate JSON keys
	dupPath := filepath.Join(tmp, "pkg", "rust", "be", "ta.json")
	_ = os.WriteFile(dupPath, []byte("{\n  \"beta\": [\"1.0.0\",\"local:rust/beta\",\"\"],\n  \"beta\": [\"1.0.1\",\"local:rust/beta\",\"\"]\n}\n"), 0o644)
	if err := cmdRegistryCheck([]string{"--registry", tmp}); err == nil || !strings.Contains(err.Error(), "registry check failed") {
		t.Fatalf("expected registry check to reject duplicate JSON keys, got: %v", err)
	}

	// Reject wrong type on a KNOWN extra key (e.g. build = "yes" instead of bool)
	_ = os.WriteFile(dupPath, []byte("{\n  \"beta\": [\"1.0.0\",\"local:rust/beta\",\"\",[],{\"build\":\"yes\"}]\n}\n"), 0o644)
	if err := cmdRegistryCheck([]string{"--registry", tmp}); err == nil {
		t.Fatalf("expected registry check to reject non-bool extra.build")
	}
}

func TestRegistryBackwardCompatV2AndForwardCompatV4(t *testing.T) {
	// 1. Legacy v2 flat-shard registry (no meta.json, no index.json, flat pkg/<eco>/<xx>.json, _2 slots)
	v2 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(v2, "pkg", "rust"), 0o755)
	_ = os.WriteFile(filepath.Join(v2, "pkg", "rust", "st.json"), []byte(`{
  "strcase": ["1.0.0", "local:rust/strcase", ""],
  "strcase_2": ["2.0.0", "local:rust/strcase_2", ""]
}
`), 0o644)
	_ = os.WriteFile(filepath.Join(v2, "pkg", "rust", "sl.json"), []byte(`{
  "slugify": ["1.2.0", "local:rust/slugify", "", ["strcase"]]
}
`), 0o644)

	schema := detectRegistrySchema(v2)
	if schema.Version != 2 || schema.Sharding != "flat-v2" || schema.HasIndex {
		t.Fatalf("expected v2 flat-shard schema, got %+v", schema)
	}
	if err := cmdRegistryFmt([]string{"--registry", v2}); err != nil {
		t.Fatalf("fmt on v2 registry failed: %v", err)
	}
	// fmt MUST NOT pollute a v2 registry with meta.json or index.json!
	if _, err := os.Stat(filepath.Join(v2, "meta.json")); err == nil {
		t.Fatalf("fmt unexpectedly created meta.json in legacy v2 registry")
	}
	if _, err := os.Stat(filepath.Join(v2, "index.json")); err == nil {
		t.Fatalf("fmt unexpectedly created index.json in legacy v2 registry")
	}
	if err := cmdRegistryCheck([]string{"--registry", v2}); err != nil {
		t.Fatalf("check on legacy v2 registry failed: %v", err)
	}
	if got := filepath.ToSlash(shardRelPathForSchema(schema, "rust", "hexutil")); got != "pkg/rust/he.json" {
		t.Fatalf("v2 shard path = %q, want pkg/rust/he.json", got)
	}

	// 2. Future v4 registry (schemaVersion=4 with unknown extra field) must validate cleanly with warning!
	v4 := t.TempDir()
	_ = os.MkdirAll(filepath.Join(v4, "pkg", "js", "ms"), 0o755)
	_ = os.WriteFile(filepath.Join(v4, "meta.json"), []byte(`{"schemaVersion":4,"sharding":"two-level-v3","futureMetaFlag":true}`), 0o644)
	_ = os.WriteFile(filepath.Join(v4, "pkg", "js", "ms", "__.json"), []byte(`{"ms":["2.1.3","local:js/ms","",[],{"futureKey":"ok"}]}`), 0o644)
	if err := cmdRegistryFmt([]string{"--registry", v4}); err != nil {
		t.Fatalf("fmt on future v4 registry failed: %v", err)
	}
	if err := cmdRegistryCheck([]string{"--registry", v4}); err != nil {
		t.Fatalf("check on future v4 registry failed: %v", err)
	}
}
