package shim

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"nixpm.dev/nixpm/internal/manifest"
	"nixpm.dev/nixpm/internal/nix"
)

func TestAssembleAllShims(t *testing.T) {
	tmp := t.TempDir()
	fakeStore := filepath.Join(tmp, "fake-store")
	projDir := filepath.Join(tmp, "project")
	_ = os.MkdirAll(projDir, 0o755)

	// Fake Go stdlib cache
	stdlibDir := filepath.Join(fakeStore, "go-stdlib")
	_ = os.MkdirAll(stdlibDir, 0o755)
	_ = os.WriteFile(filepath.Join(stdlibDir, "stdlib.importcfg"), []byte("packagefile fmt=/fake/fmt.a\n"), 0o644)

	// Fake JS scoped package
	jsPkg := filepath.Join(fakeStore, "nixpm-js-validate-1.0.0")
	_ = os.MkdirAll(filepath.Join(jsPkg, "lib"), 0o755)
	jsMan := &nix.PkgManifest{
		Schema:        nix.PkgABISchema,
		ID:            "js/validate@1.0.0",
		Ecosystem:     "js",
		Name:          "validate",
		Version:       "1.0.0",
		StorePath:     jsPkg,
		Artifacts:     nix.PkgArtifacts{Lib: "lib", Entry: "lib/index.js"},
		EcosystemMeta: map[string]any{"packageName": "@nixpm/validate"},
	}

	// Fake Go package
	goPkg := filepath.Join(fakeStore, "nixpm-go-strutil-1.0.0")
	_ = os.MkdirAll(filepath.Join(goPkg, "lib"), 0o755)
	_ = os.MkdirAll(filepath.Join(goPkg, "src"), 0o755)
	goMan := &nix.PkgManifest{
		Schema:        nix.PkgABISchema,
		ID:            "go/strutil@1.0.0",
		Ecosystem:     "go",
		Name:          "strutil",
		Version:       "1.0.0",
		StorePath:     goPkg,
		Artifacts:     nix.PkgArtifacts{Lib: "lib/pkg.a"},
		EcosystemMeta: map[string]any{"importPath": "nixpm.dev/strutil", "stdlibCache": stdlibDir},
	}

	// Fake Rust package with native C lib + proc-macro
	rsPkg := filepath.Join(fakeStore, "nixpm-rust-zlib-ffi-1.0.0")
	_ = os.MkdirAll(filepath.Join(rsPkg, "lib"), 0o755)
	_ = os.MkdirAll(filepath.Join(rsPkg, "src"), 0o755)
	rsMan := &nix.PkgManifest{
		Schema:    nix.PkgABISchema,
		ID:        "rust/zlib-ffi@1.0.0",
		Ecosystem: "rust",
		Name:      "zlib-ffi",
		Version:   "1.0.0",
		StorePath: rsPkg,
		Artifacts: nix.PkgArtifacts{Lib: "lib/libzlib_ffi-12345678.rlib"},
		EcosystemMeta: map[string]any{
			"crateName":     "zlib_ffi",
			"crateType":     "rlib",
			"edition":       "2021",
			"sourceEntry":   "lib.rs",
			"nativeLibDirs": []any{"/fake/zlib/lib"},
			"nativeLibs":    []any{"z"},
		},
	}

	graph := &nix.ResolvedGraph{
		Direct: []nix.DirectSelection{
			{Ecosystem: "js", Manifest: jsMan},
			{Ecosystem: "go", Manifest: goMan},
			{Ecosystem: "rust", Manifest: rsMan},
		},
		ByPath: map[string]*nix.PkgManifest{
			jsPkg: jsMan,
			goPkg: goMan,
			rsPkg: rsMan,
		},
		Ordered: []*nix.PkgManifest{goMan, jsMan, rsMan},
	}

	m := manifest.NewDefault("poly-test", "path:./registry")
	m.Build.Rust.Entry = "src/main.rs"
	lf := &manifest.Lockfile{
		Schema: manifest.LockfileSchema,
		System: "x86_64-linux",
		Toolchains: manifest.LockedToolchains{
			GoStdlibCache: stdlibDir,
			LinkerCC:      "/fake/bin/cc",
		},
	}

	report, err := AssembleAll(&Context{
		ProjectDir: projDir,
		Manifest:   m,
		Lockfile:   lf,
		Graph:      graph,
	})
	if err != nil {
		t.Fatalf("AssembleAll failed: %v", err)
	}
	if len(report.Ecosystems) != 3 {
		t.Fatalf("expected 3 ecosystems assembled, got %v", report.Ecosystems)
	}

	// Verify JS scoped symlink: node_modules/@nixpm/validate -> jsPkg/lib
	jsLink, err := os.Readlink(filepath.Join(projDir, "node_modules", "@nixpm", "validate"))
	if err != nil {
		t.Fatalf("missing scoped JS symlink: %v", err)
	}
	if jsLink != filepath.Join(jsPkg, "lib") {
		t.Fatalf("JS symlink target=%q, want %q", jsLink, filepath.Join(jsPkg, "lib"))
	}

	// Verify Go importcfg.compile contains stdlib + packagefile
	goCfg, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "go", "importcfg.compile"))
	if err != nil {
		t.Fatalf("missing go importcfg: %v", err)
	}
	if !strings.Contains(string(goCfg), "packagefile nixpm.dev/strutil="+filepath.Join(goPkg, "lib", "pkg.a")) {
		t.Fatalf("unexpected go importcfg:\n%s", string(goCfg))
	}

	// Verify Rust rustc.args contains --extern, -L dependency=, -L native=, -l z, -Wl,-rpath
	rsArgsBytes, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "rust", "rustc.args"))
	if err != nil {
		t.Fatalf("missing rustc.args: %v", err)
	}
	rsArgs := string(rsArgsBytes)
	for _, needle := range []string{
		"linker=/fake/bin/cc",
		"zlib_ffi=" + filepath.Join(rsPkg, "lib", "libzlib_ffi-12345678.rlib"),
		"dependency=" + filepath.Join(rsPkg, "lib"),
		"native=/fake/zlib/lib",
		"link-arg=-Wl,-rpath,/fake/zlib/lib",
		"-l\nz",
	} {
		if !strings.Contains(rsArgs, needle) {
			t.Fatalf("rustc.args missing %q:\n%s", needle, rsArgs)
		}
	}

	// Verify rust-project.json parses cleanly
	rpBytes, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "rust", "rust-project.json"))
	if err != nil {
		t.Fatalf("missing rust-project.json: %v", err)
	}
	var rp raProject
	if err := json.Unmarshal(rpBytes, &rp); err != nil {
		t.Fatalf("invalid rust-project.json: %v", err)
	}
	if len(rp.Crates) != 2 {
		t.Fatalf("expected 2 crates in rust-project.json (dep + local bin), got %d", len(rp.Crates))
	}
}
