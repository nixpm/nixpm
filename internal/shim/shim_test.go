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

	// Fake JS scoped package with conditional exports
	jsPkg := filepath.Join(fakeStore, "nixpm-js-validate-1.0.0")
	_ = os.MkdirAll(filepath.Join(jsPkg, "lib"), 0o755)
	_ = os.WriteFile(filepath.Join(jsPkg, "lib", "index.mjs"), []byte("export const ok = true;\n"), 0o644)
	_ = os.WriteFile(filepath.Join(jsPkg, "lib", "index.cjs"), []byte("module.exports = { ok: true };\n"), 0o644)
	_ = os.WriteFile(filepath.Join(jsPkg, "lib", "package.json"), []byte(`{"name":"@nixpm/validate","exports":{".":{"import":"./index.mjs","require":"./index.cjs","default":"./index.mjs"}}}`), 0o644)
	jsMan := &nix.PkgManifest{
		Schema:        nix.PkgABISchema,
		ID:            "js/validate@1.0.0",
		Ecosystem:     "js",
		Name:          "validate",
		Version:       "1.0.0",
		StorePath:     jsPkg,
		Artifacts:     nix.PkgArtifacts{Lib: "lib", Entry: "lib/index.mjs"},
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
	_ = os.WriteFile(filepath.Join(rsPkg, "lib", "libzlib_ffi-12345678.rlib"), []byte("fake-rlib"), 0o644)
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
		Toolchains: map[string]manifest.LockedToolchains{
			"x86_64-linux": {
				GoStdlibCache: stdlibDir,
				LinkerCC:      "/fake/bin/cc",
			},
		},
	}

	report, err := AssembleAll(&Context{
		ProjectDir: projDir,
		System:     "x86_64-linux",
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

	// Verify JS precomputed resolve-map.json + nixpm-loader.mjs + v8-cache
	rmBytes, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "js", "resolve-map.json"))
	if err != nil {
		t.Fatalf("missing resolve-map.json: %v", err)
	}
	var rm JSResolveMap
	if err := json.Unmarshal(rmBytes, &rm); err != nil {
		t.Fatalf("invalid resolve-map.json: %v", err)
	}
	jsLib := filepath.Join(jsPkg, "lib")
	if got := rm.Scopes["__root__"].Deps["@nixpm/validate"]; got != jsLib {
		t.Fatalf("resolve-map __root__ dep=%q, want %q", got, jsLib)
	}
	if got := rm.Packages[jsLib].ESM["."]; got != filepath.Join(jsLib, "index.mjs") {
		t.Fatalf("resolve-map ESM entry=%q, want index.mjs", got)
	}
	if got := rm.Packages[jsLib].CJS["."]; got != filepath.Join(jsLib, "index.cjs") {
		t.Fatalf("resolve-map CJS entry=%q, want index.cjs", got)
	}
	if _, err := os.Stat(filepath.Join(projDir, ".nixpm", "js", "nixpm-loader.mjs")); err != nil {
		t.Fatalf("missing nixpm-loader.mjs: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(projDir, ".nixpm", "js", "v8-cache")); err != nil || !fi.IsDir() {
		t.Fatalf("missing v8-cache dir: %v", err)
	}

	// Verify env.sh exports NODE_COMPILE_CACHE and --import=.../nixpm-loader.mjs
	envShBytes, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "env.sh"))
	if err != nil {
		t.Fatalf("missing env.sh: %v", err)
	}
	if !strings.Contains(string(envShBytes), "NODE_COMPILE_CACHE") || !strings.Contains(string(envShBytes), "nixpm-loader.mjs") {
		t.Fatalf("env.sh missing JS fast loader exports:\n%s", string(envShBytes))
	}

	// Verify Go importcfg.compile contains stdlib + packagefile
	goCfg, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "go", "importcfg.compile"))
	if err != nil {
		t.Fatalf("missing go importcfg: %v", err)
	}
	if !strings.Contains(string(goCfg), "packagefile nixpm.dev/strutil="+filepath.Join(goPkg, "lib", "pkg.a")) {
		t.Fatalf("unexpected go importcfg:\n%s", string(goCfg))
	}

	// Verify Rust rustc.args collapses transitive deps into flat .nixpm/rust/deps farm
	rsArgsBytes, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "rust", "rustc.args"))
	if err != nil {
		t.Fatalf("missing rustc.args: %v", err)
	}
	rsArgs := string(rsArgsBytes)
	rsDepsFarm := filepath.Join(projDir, ".nixpm", "rust", "deps")
	if got, err := os.Readlink(filepath.Join(rsDepsFarm, "libzlib_ffi-12345678.rlib")); err != nil || got != filepath.Join(rsPkg, "lib", "libzlib_ffi-12345678.rlib") {
		t.Fatalf("flat rust deps symlink=%q err=%v", got, err)
	}
	for _, needle := range []string{
		"linker=/fake/bin/cc",
		"zlib_ffi=" + filepath.Join(rsPkg, "lib", "libzlib_ffi-12345678.rlib"),
		"dependency=" + rsDepsFarm,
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

func TestGoVendorModulesTxtAndGenerateVendor(t *testing.T) {
	tmp := t.TempDir()
	fakeStore := filepath.Join(tmp, "fake-store")
	projDir := filepath.Join(tmp, "project")
	_ = os.MkdirAll(projDir, 0o755)

	stdlibDir := filepath.Join(fakeStore, "go-stdlib")
	_ = os.MkdirAll(stdlibDir, 0o755)
	_ = os.WriteFile(filepath.Join(stdlibDir, "stdlib.importcfg"), []byte("packagefile fmt=/fake/fmt.a\n"), 0o644)

	// Go module whose version ALREADY starts with "v" and exports multiple subpackages
	goPkg := filepath.Join(fakeStore, "nixpm-go-connect-v1.21.1")
	goSrc := filepath.Join(fakeStore, "nixpm-go-connect-v1.21.1-source")
	_ = os.MkdirAll(filepath.Join(goPkg, "lib"), 0o755)
	_ = os.MkdirAll(goSrc, 0o755)
	_ = os.WriteFile(filepath.Join(goPkg, "lib", "importcfg"), []byte(
		"packagefile connectrpc.com/connect="+filepath.Join(goPkg, "lib", "root.a")+"\n"+
			"packagefile connectrpc.com/connect/internal/gen="+filepath.Join(goPkg, "lib", "gen.a")+"\n",
	), 0o644)

	goMan := &nix.PkgManifest{
		Schema:    nix.PkgABISchema,
		ID:        "go/connectrpc.com/connect@v1.21.1",
		Ecosystem: "go",
		Name:      "connectrpc.com/connect",
		Version:   "v1.21.1",
		StorePath: goPkg,
		Toolchain: map[string]any{"compiler": "go", "version": "1.27.3", "abi": "linux/amd64"},
		Artifacts: nix.PkgArtifacts{Lib: "lib/importcfg"},
		EcosystemMeta: map[string]any{
			"importPath": "connectrpc.com/connect",
		},
	}

	graph := &nix.ResolvedGraph{
		Direct:  []nix.DirectSelection{{Ecosystem: "go", Manifest: goMan}},
		ByPath:  map[string]*nix.PkgManifest{goPkg: goMan},
		Ordered: []*nix.PkgManifest{goMan},
	}

	m := manifest.NewDefault("go-vendor-test", "path:./registry")
	m.Build.Go.Module = "example.com/app"
	m.Build.Go.GenerateVendor = true

	lf := &manifest.Lockfile{
		Schema: manifest.LockfileSchema,
		Toolchains: map[string]manifest.LockedToolchains{
			"x86_64-linux": {GoStdlibCache: stdlibDir},
		},
	}

	_, err := AssembleAll(&Context{
		ProjectDir: projDir,
		System:     "x86_64-linux",
		Manifest:   m,
		Lockfile:   lf,
		Graph:      graph,
		SrcPaths:   map[string]string{goPkg: goSrc},
	})
	if err != nil {
		t.Fatalf("AssembleAll failed: %v", err)
	}

	modTxtBytes, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "go", "vendor", "modules.txt"))
	if err != nil {
		t.Fatalf("missing modules.txt: %v", err)
	}
	modTxt := string(modTxtBytes)
	if strings.Contains(modTxt, "vv1.21.1") {
		t.Fatalf("double-v bug in modules.txt:\n%s", modTxt)
	}
	for _, want := range []string{
		"# connectrpc.com/connect v1.21.1",
		"## explicit; go 1.27",
		"connectrpc.com/connect\n",
		"connectrpc.com/connect/internal/gen\n",
	} {
		if !strings.Contains(modTxt, want) {
			t.Fatalf("modules.txt missing %q:\n%s", want, modTxt)
		}
	}

	// Verify generate_vendor = true created top-level ./vendor symlink
	vLink, err := os.Readlink(filepath.Join(projDir, "vendor"))
	if err != nil {
		t.Fatalf("expected ./vendor symlink when generate_vendor=true: %v", err)
	}
	if !strings.Contains(vLink, ".nixpm/go/vendor") {
		t.Fatalf("unexpected ./vendor link target: %q", vLink)
	}

	// Verify matching synthetic `.nixpm/go/go.mod` is emitted alongside `vendor/modules.txt`
	synthModBytes, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "go", "go.mod"))
	if err != nil {
		t.Fatalf("expected synthetic .nixpm/go/go.mod: %v", err)
	}
	synthMod := string(synthModBytes)
	if !strings.Contains(synthMod, "module example.com/app") || !strings.Contains(synthMod, "connectrpc.com/connect v1.21.1") {
		t.Fatalf("unexpected synthetic .nixpm/go/go.mod:\n%s", synthMod)
	}
}

func TestGoVendorMultiLevelNestedSubmodules(t *testing.T) {
	tmp := t.TempDir()
	fakeStore := filepath.Join(tmp, "fake-store")
	projDir := filepath.Join(tmp, "project")
	_ = os.MkdirAll(projDir, 0o755)

	stdlibDir := filepath.Join(fakeStore, "go-stdlib")
	_ = os.MkdirAll(stdlibDir, 0o755)
	_ = os.WriteFile(filepath.Join(stdlibDir, "stdlib.importcfg"), []byte("packagefile fmt=/fake/fmt.a\n"), 0o644)

	mkMod := func(dirName, imp, ver string, subPkgs []string, files map[string]string) (*nix.PkgManifest, string) {
		pkgDir := filepath.Join(fakeStore, dirName)
		srcDir := filepath.Join(fakeStore, dirName+"-source")
		_ = os.MkdirAll(filepath.Join(pkgDir, "lib"), 0o755)
		_ = os.MkdirAll(srcDir, 0o755)
		var cfg strings.Builder
		for _, sp := range subPkgs {
			cfg.WriteString("packagefile " + sp + "=" + filepath.Join(pkgDir, "lib", "pkg.a") + "\n")
		}
		_ = os.WriteFile(filepath.Join(pkgDir, "lib", "importcfg"), []byte(cfg.String()), 0o644)
		for rel, content := range files {
			full := filepath.Join(srcDir, filepath.FromSlash(rel))
			_ = os.MkdirAll(filepath.Dir(full), 0o755)
			_ = os.WriteFile(full, []byte(content), 0o644)
		}
		pm := &nix.PkgManifest{
			Schema:        nix.PkgABISchema,
			ID:            "go/" + imp + "@" + ver,
			Ecosystem:     "go",
			Name:          imp,
			Version:       ver,
			StorePath:     pkgDir,
			Toolchain:     map[string]any{"compiler": "go", "version": "1.27.3", "abi": "linux/amd64"},
			Artifacts:     nix.PkgArtifacts{Lib: "lib/importcfg"},
			EcosystemMeta: map[string]any{"importPath": imp},
		}
		return pm, srcDir
	}

	parentPM, parentSrc := mkMod(
		"genproto", "google.golang.org/genproto", "v0.0.0-20260319",
		[]string{"google.golang.org/genproto/googleapis/cloud/audit"},
		map[string]string{
			"googleapis/cloud/audit/audit.go": "package audit\n",
			"googleapis/api/placeholder.txt":  "should be shadowed by child module\n",
		},
	)
	apiPM, apiSrc := mkMod(
		"genproto-api", "google.golang.org/genproto/googleapis/api", "v0.0.0-20260511",
		[]string{"google.golang.org/genproto/googleapis/api/annotations"},
		map[string]string{"annotations/annotations.go": "package annotations\n"},
	)
	rpcPM, rpcSrc := mkMod(
		"genproto-rpc", "google.golang.org/genproto/googleapis/rpc", "v0.0.0-20261026",
		[]string{"google.golang.org/genproto/googleapis/rpc/status"},
		map[string]string{"status/status.go": "package status\n"},
	)

	// Make parent source dir read-only (0555) like /nix/store to prove intermediate dirs
	// are materialized as real writable directories rather than read-only symlinks!
	_ = os.Chmod(filepath.Join(parentSrc, "googleapis"), 0o555)
	_ = os.Chmod(parentSrc, 0o555)
	t.Cleanup(func() {
		_ = os.Chmod(parentSrc, 0o755)
		_ = os.Chmod(filepath.Join(parentSrc, "googleapis"), 0o755)
	})

	graph := &nix.ResolvedGraph{
		Direct: []nix.DirectSelection{{Ecosystem: "go", Manifest: parentPM}},
		ByPath: map[string]*nix.PkgManifest{
			parentPM.StorePath: parentPM,
			apiPM.StorePath:    apiPM,
			rpcPM.StorePath:    rpcPM,
		},
		Ordered: []*nix.PkgManifest{parentPM, apiPM, rpcPM},
	}

	m := manifest.NewDefault("nested-vendor", "path:./registry")
	m.Build.Go.Module = "example.com/nested"
	m.Build.Go.GenerateVendor = true
	lf := &manifest.Lockfile{
		Schema: manifest.LockfileSchema,
		Toolchains: map[string]manifest.LockedToolchains{
			"x86_64-linux": {GoStdlibCache: stdlibDir},
		},
	}

	_, err := AssembleAll(&Context{
		ProjectDir: projDir,
		System:     "x86_64-linux",
		Manifest:   m,
		Lockfile:   lf,
		Graph:      graph,
		SrcPaths: map[string]string{
			parentPM.StorePath: parentSrc,
			apiPM.StorePath:    apiSrc,
			rpcPM.StorePath:    rpcSrc,
		},
	})
	if err != nil {
		t.Fatalf("AssembleAll failed on multi-level nested submodules: %v", err)
	}

	vendorBase := filepath.Join(projDir, ".nixpm", "go", "vendor", "google.golang.org", "genproto", "googleapis")
	fi, err := os.Lstat(vendorBase)
	if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		t.Fatalf("expected %s to be a real directory, got fi=%v err=%v", vendorBase, fi, err)
	}
	for _, rel := range []string{
		"cloud/audit/audit.go",
		"api/annotations/annotations.go",
		"rpc/status/status.go",
	} {
		if _, err := os.Stat(filepath.Join(vendorBase, filepath.FromSlash(rel))); err != nil {
			t.Fatalf("expected vendored file %s to exist: %v", rel, err)
		}
	}

	modTxtBytes, err := os.ReadFile(filepath.Join(projDir, ".nixpm", "go", "vendor", "modules.txt"))
	if err != nil {
		t.Fatalf("reading modules.txt: %v", err)
	}
	modTxt := string(modTxtBytes)
	for _, want := range []string{
		"# google.golang.org/genproto v0.0.0-20260319",
		"# google.golang.org/genproto/googleapis/api v0.0.0-20260511",
		"google.golang.org/genproto/googleapis/api/annotations",
		"# google.golang.org/genproto/googleapis/rpc v0.0.0-20261026",
		"google.golang.org/genproto/googleapis/rpc/status",
	} {
		if !strings.Contains(modTxt, want) {
			t.Fatalf("modules.txt missing %q:\n%s", want, modTxt)
		}
	}
}
