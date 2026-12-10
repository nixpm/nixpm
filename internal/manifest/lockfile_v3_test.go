package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLockfileV3CompactRoundTripAndV2Compat(t *testing.T) {
	tmp := t.TempDir()
	lf := &Lockfile{
		Registry: LockedRegistry{
			URL:     "github:nixpm/registry",
			Rev:     "a65df5b900000000000000000000000000000000",
			NarHash: "sha256-test123",
		},
		Toolchains: map[string]LockedToolchains{
			"x86_64-linux": {
				Go:            "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-go-1.27.3/bin/go",
				GoStdlibCache: "/nix/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-go-stdlib-cache",
			},
		},
		Packages: []LockedPackage{
			{
				ID:        "go/github.com/golang-migrate/migrate/v4#pgx@v4.20.1",
				Ecosystem: "go",
				Name:      "github.com/golang-migrate/migrate/v4#pgx",
				Version:   "v4.20.1",
				Direct:    true,
				Registry:  "default",
				Deps:      []string{"go/github.com/jackc/pgx/v5@v5.7.0"},
				Platforms: map[string]LockedPlatformArtifact{
					"x86_64-linux": {
						StorePath: "/nix/store/11111111111111111111111111111111-nixpm-go-migrate-pgx-v4.20.1",
						SrcPath:   "/nix/store/22222222222222222222222222222222-nixpm-go-migrate-pgx-v4.20.1-source",
					},
				},
			},
			{
				ID:        "js/@types/node@22.0.0",
				Ecosystem: "js",
				Name:      "@types/node",
				Version:   "22.0.0",
				Direct:    false,
				Registry:  "default",
				Platforms: map[string]LockedPlatformArtifact{
					"x86_64-linux": {
						StorePath: "/nix/store/33333333333333333333333333333333-nixpm-js-types-node-22.0.0",
						SrcPath:   "/nix/store/44444444444444444444444444444444-nixpm-js-types-node-22.0.0-source",
						TypesPath: "/nix/store/55555555555555555555555555555555-nixpm-js-types-node-22.0.0-types",
					},
				},
			},
			{
				ID:        "rust/strcase@2@2.0.0",
				Ecosystem: "rust",
				Name:      "strcase@2",
				Version:   "2.0.0",
				Direct:    true,
				Alias:     "strcase_v2",
				Registry:  "hotfix",
				Platforms: map[string]LockedPlatformArtifact{
					"x86_64-linux": {
						StorePath: "/nix/store/66666666666666666666666666666666-nixpm-rust-strcase-2.0.0",
					},
				},
			},
		},
	}

	if err := lf.Save(tmp); err != nil {
		t.Fatalf("Save v3 failed: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(tmp, LockfileFilename))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)

	// Verify v3 compact encoding: compressed 32-char src/types hash, stripped /nix/store/, no "default" registry spam
	if !strings.Contains(text, `"schema": "nixpm.lock/v3"`) {
		t.Fatalf("expected v3 schema:\n%s", text)
	}
	if strings.Contains(text, "/nix/store/") {
		t.Fatalf("expected /nix/store/ prefix stripped in v3:\n%s", text)
	}
	if !strings.Contains(text, `"22222222222222222222222222222222"`) {
		t.Fatalf("expected srcPath compressed to 32-char hash:\n%s", text)
	}
	if !strings.Contains(text, `"55555555555555555555555555555555"`) {
		t.Fatalf("expected typesPath compressed to 32-char hash:\n%s", text)
	}

	loaded, err := LoadLockfile(tmp)
	if err != nil {
		t.Fatalf("LoadLockfile v3 failed: %v", err)
	}
	if len(loaded.Packages) != 3 {
		t.Fatalf("expected 3 packages, got %d", len(loaded.Packages))
	}
	// Check Go cluster package round-trip
	goPkg := loaded.Packages[0]
	if goPkg.Name != "github.com/golang-migrate/migrate/v4#pgx" || goPkg.Version != "v4.20.1" || !goPkg.Direct {
		t.Fatalf("unexpected Go pkg: %+v", goPkg)
	}
	if goPkg.SrcPathFor("x86_64-linux") != "/nix/store/22222222222222222222222222222222-nixpm-go-migrate-pgx-v4.20.1-source" {
		t.Fatalf("srcPath did not decompress cleanly: %q", goPkg.SrcPathFor("x86_64-linux"))
	}
	if len(goPkg.Deps) != 1 || goPkg.Deps[0] != "go/github.com/jackc/pgx/v5@v5.7.0" {
		t.Fatalf("deps did not round-trip: %+v", goPkg.Deps)
	}
	// Check JS scoped package + typesPath decompression
	jsPkg := loaded.Packages[1]
	if jsPkg.Name != "@types/node" || jsPkg.Version != "22.0.0" || jsPkg.Direct {
		t.Fatalf("unexpected JS pkg: %+v", jsPkg)
	}
	if jsPkg.TypesPathFor("x86_64-linux") != "/nix/store/55555555555555555555555555555555-nixpm-js-types-node-22.0.0-types" {
		t.Fatalf("typesPath did not decompress cleanly: %q", jsPkg.TypesPathFor("x86_64-linux"))
	}
	// Check Rust version-slotted package with custom registry + alias
	rsPkg := loaded.Packages[2]
	if rsPkg.Name != "strcase@2" || rsPkg.Version != "2.0.0" || rsPkg.Alias != "strcase_v2" || rsPkg.Registry != "hotfix" {
		t.Fatalf("unexpected Rust pkg: %+v", rsPkg)
	}

	// Verify unsupported legacy nixpm.lock/v2 schema is rejected
	v2JSON := `{"schema": "nixpm.lock/v2", "registry": {"url": "github:nixpm/registry", "rev": "abc"}, "packages": []}`
	if _, err := ParseLockfileBytes([]byte(v2JSON)); err == nil {
		t.Fatalf("expected ParseLockfileBytes to reject legacy nixpm.lock/v2 schema")
	}
}

func TestLockfileV3StorelessModeAndStoreIndexHydration(t *testing.T) {
	tmp := t.TempDir()
	cacheDir := filepath.Join(tmp, "cache")
	t.Setenv("NIXPM_CACHE_DIR", cacheDir)

	lf := &Lockfile{
		Registry: LockedRegistry{
			URL: "github:nixpm/registry",
			Rev: "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef",
		},
		Toolchains: map[string]LockedToolchains{
			"x86_64-linux": {
				Go:            "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-go-1.27.3/bin/go",
				GoStdlibCache: "/nix/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-go-stdlib-cache",
			},
		},
	}
	// Simulate 412 Go packages to verify dramatic size & line reduction
	for i := 0; i < 412; i++ {
		name := fmt.Sprintf("github.com/acme/mod-%03d", i)
		ver := "v1.2.3"
		var deps []string
		if i > 0 {
			deps = []string{fmt.Sprintf("go/github.com/acme/mod-%03d@%s", i-1, ver)}
		}
		lf.Packages = append(lf.Packages, LockedPackage{
			ID:        "go/" + name + "@" + ver,
			Ecosystem: "go",
			Name:      name,
			Version:   ver,
			Direct:    i < 50,
			Registry:  "default",
			Deps:      deps,
			Platforms: map[string]LockedPlatformArtifact{
				"x86_64-linux": {
					StorePath: fmt.Sprintf("/nix/store/%032d-nixpm-go-acme-mod-%03d-v1.2.3", i, i),
					SrcPath:   fmt.Sprintf("/nix/store/%032d-nixpm-go-acme-mod-%03d-v1.2.3-source", i+1000, i),
				},
			},
		})
	}

	// Save store index locally and write storeless lockfile
	SaveStoreIndex(tmp, lf)
	if err := lf.SaveWithOptions(tmp, LockfileSaveOptions{IncludeStorePaths: false, IncludeDeps: true}); err != nil {
		t.Fatalf("SaveWithOptions storeless failed: %v", err)
	}

	raw, err := os.ReadFile(filepath.Join(tmp, LockfileFilename))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Count(string(raw), "\n")
	if lines > 430 {
		t.Fatalf("expected <=430 lines for 412 packages, got %d", lines)
	}
	if len(raw) > 55*1024 {
		t.Fatalf("expected <55 KiB for 412 storeless packages, got %d bytes", len(raw))
	}
	if strings.Contains(string(raw), `"toolchains"`) {
		t.Fatalf("expected toolchains omitted in storeless mode")
	}

	// Reload storeless lockfile and hydrate store paths from local store-index cache
	reloaded, err := LoadLockfile(tmp)
	if err != nil {
		t.Fatalf("LoadLockfile storeless failed: %v", err)
	}
	if reloaded.HasSystem("x86_64-linux") {
		t.Fatalf("expected storeless lockfile to have no inline platforms before hydration")
	}
	if !HydrateStorePathsFromIndex(tmp, reloaded, "x86_64-linux") {
		t.Fatalf("expected HydrateStorePathsFromIndex to succeed")
	}
	if !reloaded.HasSystem("x86_64-linux") {
		t.Fatalf("expected HasSystem(x86_64-linux) true after hydration")
	}
	if reloaded.ToolchainsFor("x86_64-linux").Go != "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-go-1.27.3/bin/go" {
		t.Fatalf("unexpected hydrated Go toolchain: %+v", reloaded.ToolchainsFor("x86_64-linux"))
	}
}

func TestManifestLockfileAndGoDirConfig(t *testing.T) {
	raw := `
[project]
name = "poly"
version = "0.1.0"

[registry]
url = "github:nixpm/registry"

[lockfile]
include_store_paths = false
include_deps = false

[toolchain]
go = "1.26"
node = "26"
typescript = "7"
rust = "1.99"

[go]
go_mod = "go/go.mod"
generate_vendor = true

[rust]
cargo_toml = "rust/Cargo.toml"
edition = "2021"

[js]
package_json = "web/package.json"
typescript = true

[deps.go]
strutil = "*"
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	opts := m.Lockfile.SaveOptions()
	if opts.IncludeStorePaths || opts.IncludeDeps {
		t.Fatalf("expected both IncludeStorePaths and IncludeDeps false, got %+v", opts)
	}
	if m.Build.Go.Dir != "go" {
		t.Fatalf("expected Go dir 'go' inferred from go_mod, got %q", m.Build.Go.Dir)
	}
	if got := m.GoWorkDir("/repo"); got != "/repo/go" {
		t.Fatalf("GoWorkDir = %q, want /repo/go", got)
	}
	if m.Build.Rust.Dir != "rust" || m.Build.Rust.Edition != "2021" {
		t.Fatalf("expected Rust dir 'rust' + edition '2021', got %+v", m.Build.Rust)
	}
	if got := m.RustWorkDir("/repo"); got != "/repo/rust" {
		t.Fatalf("RustWorkDir = %q, want /repo/rust", got)
	}
	if m.Build.JS.Dir != "web" || !m.Build.JS.TypeScript {
		t.Fatalf("expected JS dir 'web' + typescript=true, got %+v", m.Build.JS)
	}
	if got := m.JSWorkDir("/repo"); got != "/repo/web" {
		t.Fatalf("JSWorkDir = %q, want /repo/web", got)
	}

	// Verify round-trip Save/Load preserves [lockfile] and [build.{go,rust,js}].dir
	tmp := t.TempDir()
	if err := m.Save(tmp); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if reloaded.Lockfile.SaveOptions() != opts ||
		reloaded.Build.Go.Dir != "go" ||
		reloaded.Build.Rust.Dir != "rust" ||
		reloaded.Build.JS.Dir != "web" ||
		reloaded.Toolchain.Go != "1.26" ||
		reloaded.Toolchain.Node != "26" ||
		reloaded.Toolchain.TypeScript != "7" ||
		reloaded.Toolchain.Rust != "1.99" {
		t.Fatalf("round-trip mismatch: lockfile=%+v toolchain=%+v goDir=%q rustDir=%q jsDir=%q",
			reloaded.Lockfile.SaveOptions(), reloaded.Toolchain, reloaded.Build.Go.Dir, reloaded.Build.Rust.Dir, reloaded.Build.JS.Dir)
	}

	// Verify lockfile v3 ToolchainTracks round-trip + RegistriesMatch track sensitivity
	lf1 := &Lockfile{
		Registry:        LockedRegistry{URL: "github:nixpm/registry", Rev: "aaaa"},
		ToolchainTracks: map[string]string{"go": "1.26", "node": "26"},
	}
	if err := lf1.SaveWithOptions(tmp, LockfileSaveOptions{IncludeStorePaths: false, IncludeDeps: false}); err != nil {
		t.Fatalf("SaveWithOptions toolchainTracks failed: %v", err)
	}
	lfLoaded, err := LoadLockfile(tmp)
	if err != nil {
		t.Fatalf("LoadLockfile toolchainTracks failed: %v", err)
	}
	if lfLoaded.ToolchainTracks["go"] != "1.26" || lfLoaded.ToolchainTracks["node"] != "26" {
		t.Fatalf("unexpected loaded ToolchainTracks: %+v", lfLoaded.ToolchainTracks)
	}
	lf2 := &Lockfile{
		Registry:        LockedRegistry{URL: "github:nixpm/registry", Rev: "aaaa"},
		ToolchainTracks: map[string]string{"go": "1.27", "node": "26"},
	}
	if lfLoaded.RegistriesMatch(lf2) {
		t.Fatalf("expected RegistriesMatch to return false when ToolchainTracks differ")
	}
}
