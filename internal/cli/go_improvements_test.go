package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRewriteMainFuncASTPreservesCommentsAndStrings(t *testing.T) {
	tmp := t.TempDir()
	src := `package main

// Example: func main() should NOT be touched in comments!
const doc = "func main() inside a string literal"

func main() {
	println(doc)
}
`
	inFile := filepath.Join(tmp, "main.go")
	if err := os.WriteFile(inFile, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	outFile, err := rewriteMainFuncAST(inFile, tmp)
	if err != nil {
		t.Fatalf("rewriteMainFuncAST failed: %v", err)
	}
	gotBytes, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatal(err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "// Example: func main() should NOT be touched") {
		t.Fatalf("comment was corrupted:\n%s", got)
	}
	if !strings.Contains(got, `const doc = "func main() inside a string literal"`) {
		t.Fatalf("string literal was corrupted:\n%s", got)
	}
	if !strings.Contains(got, "func _nixpm_orig_main() {") {
		t.Fatalf("top-level func main() was not renamed:\n%s", got)
	}
}

func TestScanGoModulePackagesScopedPkgsCgoAndIncompatible(t *testing.T) {
	tmp := t.TempDir()
	// Synthetic aggregator module with NO go.mod (+incompatible style):
	// - core/ imports internal/helper and github.com/example/coredep
	// - contrib/gin/ imports github.com/gin-gonic/gin (should be pruned by --pkgs core!)
	// - cgomod/ imports "C"
	writeFile := func(rel, content string) {
		p := filepath.Join(tmp, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("internal/helper/helper.go", "package helper\nfunc Help() int { return 1 }\n")
	writeFile("core/core.go", "package core\nimport (\n\t\"example.com/agg/internal/helper\"\n\t\"github.com/example/coredep/sub\"\n)\nvar _ = helper.Help\nvar _ = sub.X\n")
	writeFile("contrib/gin/gin.go", "package gin\nimport \"github.com/gin-gonic/gin\"\nvar _ = gin.New\n")
	writeFile("cgomod/cgo.go", "package cgomod\nimport \"C\"\nfunc Cgo() {}\n")

	existing := map[string]bool{
		"github.com/example/coredep": true,
		"github.com/gin-gonic/gin":   true,
	}

	// 1. Scoped --pkgs core should pull internal/helper + github.com/example/coredep ONLY (zero gin, zero cgo!)
	scoped := scanGoModulePackages(tmp, "example.com/agg", []string{"core"}, nil, map[string]string{}, existing)
	if scoped.UsesCgo {
		t.Fatalf("scoped core scan should not detect CGO")
	}
	if len(scoped.Deps) != 1 || scoped.Deps[0].Name != "github.com/example/coredep" {
		t.Fatalf("expected only coredep in scoped scan, got %+v", scoped.Deps)
	}
	if strings.Join(scoped.EffectivePkgs, ",") != "core,internal/helper" {
		t.Fatalf("expected transitive intra-module closure [core, internal/helper], got %v", scoped.EffectivePkgs)
	}

	// 2. Full scan detects CGO and resolves +incompatible imports via existing registry map
	full := scanGoModulePackages(tmp, "example.com/agg", nil, nil, map[string]string{}, existing)
	if !full.UsesCgo {
		t.Fatalf("expected full scan to detect import \"C\" (cgo=true)")
	}
	if len(full.Deps) != 2 {
		t.Fatalf("expected 2 deps in full scan, got %+v", full.Deps)
	}
}
