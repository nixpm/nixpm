package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nixpm.dev/nixpm/internal/manifest"
)

func TestExpandGoClusterReqsImportAndExplicitSubpkgs(t *testing.T) {
	regDir := t.TempDir()
	gcJSON := `{
  "github.com/golang-migrate/migrate/v4": {
    "database/pgx/v5": "database/pgx/v5",
    "database/postgres": "database/postgres",
    "database/spanner": "database/spanner"
  }
}`
	if err := os.WriteFile(filepath.Join(regDir, goClustersFilename), []byte(gcJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	projDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(projDir, "cmd"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Main code imports pgx/v5; test file imports postgres; spanner is NOT imported!
	if err := os.WriteFile(filepath.Join(projDir, "cmd", "main.go"), []byte(`package main
import _ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
func main() {}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(projDir, "cmd", "main_test.go"), []byte(`package main
import (
	"testing"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
)
func TestX(t *testing.T) {}
`), 0o644); err != nil {
		t.Fatal(err)
	}

	baseReqs := []directReq{{
		eco: "go",
		spec: manifest.DepSpec{
			Key:     "github.com/golang-migrate/migrate/v4",
			Package: "github.com/golang-migrate/migrate/v4",
		},
		registry: "default",
	}}
	expanded, regClusters, _ := expandGoClusterReqs(projDir, baseReqs, map[string]string{"default": regDir})

	got := make(map[string]bool)
	for _, r := range expanded {
		got[r.spec.Package] = true
	}
	if !got["github.com/golang-migrate/migrate/v4"] {
		t.Fatalf("expected base module in expanded reqs, got %v", got)
	}
	if !got["github.com/golang-migrate/migrate/v4#database/pgx/v5"] {
		t.Fatalf("expected #database/pgx/v5 auto-detected from main.go, got %v", got)
	}
	if !got["github.com/golang-migrate/migrate/v4#database/postgres"] {
		t.Fatalf("expected #database/postgres auto-detected from main_test.go, got %v", got)
	}
	if got["github.com/golang-migrate/migrate/v4#database/spanner"] {
		t.Fatalf("did NOT expect unimported #database/spanner to be added, got %v", got)
	}

	// Explicit subpkgs = ["*"] selects all clusters even with an empty workDir
	emptyDir := t.TempDir()
	allReqs := []directReq{{
		eco: "go",
		spec: manifest.DepSpec{
			Key:     "github.com/golang-migrate/migrate/v4",
			Package: "github.com/golang-migrate/migrate/v4",
			Subpkgs: []string{"*"},
		},
		registry: "default",
	}}
	expandedAll, _, _ := expandGoClusterReqs(emptyDir, allReqs, map[string]string{"default": regDir})
	if len(expandedAll) != 4 {
		t.Fatalf("expected 1 base + 3 clusters for subpkgs=['*'], got %d", len(expandedAll))
	}

	// Build hint should point directly to the cluster when a missing import matches
	shimDir := t.TempDir()
	writeShimGoClustersIndex(shimDir, regClusters)
	hint := formatGoClusterHint(shimDir, []string{"github.com/golang-migrate/migrate/v4/database/spanner"})
	if !strings.Contains(hint, "github.com/golang-migrate/migrate/v4#database/spanner") || !strings.Contains(hint, "nixpm install") {
		t.Fatalf("unexpected cluster hint: %q", hint)
	}
}

func TestBuildShimEnvExportsGoCC(t *testing.T) {
	nixpmDir := t.TempDir()
	binDir := filepath.Join(nixpmDir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	goCC := filepath.Join(binDir, "go-cc")
	if err := os.WriteFile(goCC, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. When CC is unset, buildShimEnv automatically exports CC=<nixpmDir>/bin/go-cc
	t.Setenv("CC", "")
	// os.Unsetenv so CC= is completely absent
	origCC, hadCC := os.LookupEnv("CC")
	_ = os.Unsetenv("CC")
	t.Cleanup(func() {
		if hadCC {
			_ = os.Setenv("CC", origCC)
		} else {
			_ = os.Unsetenv("CC")
		}
	})

	env := buildShimEnv(nixpmDir)
	foundCC := ""
	for _, kv := range env {
		if strings.HasPrefix(kv, "CC=") {
			foundCC = strings.TrimPrefix(kv, "CC=")
		}
	}
	if foundCC != goCC {
		t.Fatalf("expected CC=%q in buildShimEnv, got %q", goCC, foundCC)
	}

	// 2. When caller explicitly sets CC, preserve caller's override
	_ = os.Setenv("CC", "/custom/clang")
	env2 := buildShimEnv(nixpmDir)
	foundCC2 := ""
	for _, kv := range env2 {
		if strings.HasPrefix(kv, "CC=") {
			foundCC2 = strings.TrimPrefix(kv, "CC=")
		}
	}
	if foundCC2 != "/custom/clang" {
		t.Fatalf("expected caller CC=/custom/clang to be preserved, got %q", foundCC2)
	}
}
