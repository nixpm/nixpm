package nix

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadPkgManifestAndGraph(t *testing.T) {
	tmp := t.TempDir()
	depDir := filepath.Join(tmp, "dep-base")
	topDir := filepath.Join(tmp, "top-pkg")
	if err := os.MkdirAll(depDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(topDir, 0o755); err != nil {
		t.Fatal(err)
	}

	writeManifest := func(dir string, m PkgManifest) {
		b, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "nixpm-pkg.json"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	writeManifest(depDir, PkgManifest{
		Schema:    PkgABISchema,
		ID:        "rust/strcase@1.0.0",
		Ecosystem: "rust",
		Name:      "strcase",
		Version:   "1.0.0",
		StorePath: depDir,
		Artifacts: PkgArtifacts{Lib: "lib/libstrcase-11111111.rlib"},
		EcosystemMeta: map[string]any{
			"crateName": "strcase",
			"crateType": "rlib",
			"edition":   "2021",
		},
	})

	writeManifest(topDir, PkgManifest{
		Schema:    PkgABISchema,
		ID:        "rust/slugify@1.2.0",
		Ecosystem: "rust",
		Name:      "slugify",
		Version:   "1.2.0",
		StorePath: topDir,
		Artifacts: PkgArtifacts{Lib: "lib/libslugify-22222222.rlib"},
		EcosystemMeta: map[string]any{
			"crateName": "slugify",
			"crateType": "rlib",
			"edition":   "2021",
		},
		Deps: []PkgDepRef{
			{Name: "strcase", ID: "rust/strcase@1.0.0", StorePath: depDir, Alias: "strcase"},
		},
		TransitiveClosure: []string{depDir},
	})

	top, err := LoadPkgManifest(topDir)
	if err != nil {
		t.Fatalf("LoadPkgManifest failed: %v", err)
	}
	graph, err := LoadGraph([]DirectSelection{{Ecosystem: "rust", Manifest: top}})
	if err != nil {
		t.Fatalf("LoadGraph failed: %v", err)
	}
	if len(graph.Ordered) != 2 {
		t.Fatalf("expected 2 packages in transitive graph, got %d", len(graph.Ordered))
	}
	if _, ok := graph.ByPath[depDir]; !ok {
		t.Fatalf("expected transitive dep %s in graph", depDir)
	}
}
