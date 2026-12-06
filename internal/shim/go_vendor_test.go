package shim

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildGoVendorTreeNestedAndClusters(t *testing.T) {
	tmp := t.TempDir()

	// Create fake module source trees including multi-level nested submodules
	mkFile := func(rel, content string) {
		full := filepath.Join(tmp, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Ancestor module google.golang.org/genproto
	mkFile("src/genproto/genproto.go", "package genproto\n")
	mkFile("src/genproto/googleapis/extra/extra.go", "package extra\n")
	// Nested child modules two levels deep
	mkFile("src/genproto-api/api.go", "package api\n")
	mkFile("src/genproto-rpc/rpc.go", "package rpc\n")
	// Split-cluster module: core + #pgx sharing one importPath
	mkFile("src/migrate/migrate.go", "package migrate\n")
	mkFile("src/migrate/database/pgx/v5/pgx.go", "package pgx\n")
	mkFile("out/migrate/lib/importcfg", "packagefile github.com/golang-migrate/migrate/v4=/nix/store/aaa/lib/core.a\n")
	mkFile("out/migrate-pgx/lib/importcfg", "packagefile github.com/golang-migrate/migrate/v4/database/pgx/v5=/nix/store/bbb/lib/pgx.a\n")

	// Source go.mod with local replace directive
	srcGoMod := filepath.Join(tmp, "proj", "go.mod")
	mkFile("proj/go.mod", "module example.com/myrepo\n\ngo 1.24\n\nreplace example.com/local => ./local\n")

	outDir := filepath.Join(tmp, "out-vendor")
	res, err := BuildGoVendorTree(GoVendorOptions{
		OutDir:    outDir,
		SrcGoMod:  srcGoMod,
		GoVersion: "1.27.3",
		Modules: []GoVendorModule{
			{
				ImportPath: "google.golang.org/genproto",
				Version:    "0.0.0-20250101",
				SrcDir:     filepath.Join(tmp, "src/genproto"),
				Packages:   []string{"google.golang.org/genproto", "google.golang.org/genproto/googleapis/extra"},
			},
			{
				ImportPath: "google.golang.org/genproto/googleapis/api",
				Version:    "v0.0.0-20250102",
				SrcDir:     filepath.Join(tmp, "src/genproto-api"),
				Packages:   []string{"google.golang.org/genproto/googleapis/api"},
			},
			{
				ImportPath: "google.golang.org/genproto/googleapis/rpc",
				Version:    "v0.0.0-20250103",
				SrcDir:     filepath.Join(tmp, "src/genproto-rpc"),
				Packages:   []string{"google.golang.org/genproto/googleapis/rpc"},
			},
			{
				ImportPath: "github.com/golang-migrate/migrate/v4",
				Version:    "v4.20.1",
				SrcDir:     filepath.Join(tmp, "src/migrate"),
				OutDir:     filepath.Join(tmp, "out/migrate"),
			},
			{
				ImportPath: "github.com/golang-migrate/migrate/v4#pgx",
				Version:    "v4.20.1",
				SrcDir:     filepath.Join(tmp, "src/migrate"),
				OutDir:     filepath.Join(tmp, "out/migrate-pgx"),
			},
		},
	})
	if err != nil {
		t.Fatalf("BuildGoVendorTree failed: %v", err)
	}
	if res.ModulesCount != 4 {
		t.Fatalf("expected 4 merged modules (clusters deduplicated), got %d", res.ModulesCount)
	}

	// Verify multi-level nested symlinks coexist cleanly
	for _, check := range []string{
		"vendor/google.golang.org/genproto/genproto.go",
		"vendor/google.golang.org/genproto/googleapis/extra/extra.go",
		"vendor/google.golang.org/genproto/googleapis/api/api.go",
		"vendor/google.golang.org/genproto/googleapis/rpc/rpc.go",
		"vendor/github.com/golang-migrate/migrate/v4/database/pgx/v5/pgx.go",
	} {
		if _, err := os.Stat(filepath.Join(outDir, check)); err != nil {
			t.Errorf("expected vendored file %s to exist: %v", check, err)
		}
	}

	// Verify modules.txt contains merged cluster packages and normalized Go minor version
	modTxtBytes, err := os.ReadFile(res.ModulesTxtPath)
	if err != nil {
		t.Fatal(err)
	}
	modTxt := string(modTxtBytes)
	for _, want := range []string{
		"# github.com/golang-migrate/migrate/v4 v4.20.1\n## explicit; go 1.27\n",
		"github.com/golang-migrate/migrate/v4\n",
		"github.com/golang-migrate/migrate/v4/database/pgx/v5\n",
		"# google.golang.org/genproto v0.0.0-20250101\n",
		"# google.golang.org/genproto/googleapis/api v0.0.0-20250102\n",
		"# google.golang.org/genproto/googleapis/rpc v0.0.0-20250103\n",
	} {
		if !strings.Contains(modTxt, want) {
			t.Errorf("modules.txt missing %q:\n%s", want, modTxt)
		}
	}

	// Verify synthetic go.mod preserves module path, require versions, and replace directive
	goModBytes, err := os.ReadFile(res.GoModPath)
	if err != nil {
		t.Fatal(err)
	}
	goMod := string(goModBytes)
	for _, want := range []string{
		"module example.com/myrepo\n",
		"go 1.27\n",
		"\tgithub.com/golang-migrate/migrate/v4 v4.20.1\n",
		"\tgoogle.golang.org/genproto v0.0.0-20250101\n",
		"replace example.com/local => ./local\n",
	} {
		if !strings.Contains(goMod, want) {
			t.Errorf("synthetic go.mod missing %q:\n%s", want, goMod)
		}
	}
}
