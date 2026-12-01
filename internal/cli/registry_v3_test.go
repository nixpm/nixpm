package cli

import (
	"path/filepath"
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
	if err := cmdRegistryCheck([]string{"--registry", regDir}); err != nil {
		t.Fatalf("cmdRegistryCheck on repo registry failed: %v", err)
	}
}
