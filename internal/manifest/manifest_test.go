package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseTOMLAndRoundTripManifest(t *testing.T) {
	raw := `
# Sample nixpm.toml
[project]
name = "demo"
version = "1.2.3"

[registry]
url = "path:../../registry"

[cache]
substituters = ["file:///tmp/cache", "https://cache.nixos.org"]

[deps.js]
logfmt = "*"
ansi2 = "ansi-colors_2"
custom = { pkg = "pretty-table", alias = "pt" }

[deps.go]
logger = "*"

[deps.rust]
slugify = "*"
zlib-ffi = "*"

[build.js]
entry = "src/index.ts"
typescript = true
out_dir = "dist"

[build.go]
module = "example.com/demo"
entry = "cmd/app"
output = "bin/app"

[build.rust]
entry = "src/main.rs"
edition = "2021"
output = "bin/rs-app"
opt_level = "2"
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if m.Project.Name != "demo" || m.Project.Version != "1.2.3" {
		t.Fatalf("unexpected project: %+v", m.Project)
	}
	if len(m.Cache.Substituters) != 2 || m.Cache.Substituters[0] != "file:///tmp/cache" {
		t.Fatalf("unexpected substituters: %+v", m.Cache.Substituters)
	}
	if len(m.Deps["js"]) != 3 {
		t.Fatalf("expected 3 js deps, got %d: %+v", len(m.Deps["js"]), m.Deps["js"])
	}
	if !m.Build.JS.TypeScript || m.Build.JS.OutDir != "dist" {
		t.Fatalf("unexpected js build config: %+v", m.Build.JS)
	}

	// Verify AddDep / RemoveDep / Save / Load round-trip
	m.AddDep("rust", "badge", "badge", "")
	if !m.RemoveDep("js", "ansi2") {
		t.Fatalf("expected RemoveDep to find ansi2")
	}

	tmp := t.TempDir()
	if err := m.Save(tmp); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(reloaded.Deps["js"]) != 2 {
		t.Fatalf("expected 2 js deps after remove, got %+v", reloaded.Deps["js"])
	}
	if len(reloaded.Deps["rust"]) != 3 {
		t.Fatalf("expected 3 rust deps after add, got %+v", reloaded.Deps["rust"])
	}
	if reloaded.Build.Rust.OptLevel != "2" {
		t.Fatalf("expected opt_level=2 after round-trip, got %q", reloaded.Build.Rust.OptLevel)
	}
}

func TestResolveRegistryRef(t *testing.T) {
	tmp := t.TempDir()
	m := NewDefault("app", "path:../reg")
	ref, err := m.ResolveRegistryRef(tmp)
	if err != nil {
		t.Fatalf("ResolveRegistryRef failed: %v", err)
	}
	want := "path:" + filepath.Clean(filepath.Join(tmp, "../reg"))
	if ref != want {
		t.Fatalf("got %q, want %q", ref, want)
	}

	m2 := NewDefault("app", "github:nixpm/registry")
	ref2, err := m2.ResolveRegistryRef(tmp)
	if err != nil || ref2 != "github:nixpm/registry" {
		t.Fatalf("unexpected remote ref: %q, err=%v", ref2, err)
	}
}

func TestLockfileRoundTripDeterministicOrder(t *testing.T) {
	tmp := t.TempDir()
	lf := &Lockfile{
		System: "x86_64-linux",
		Registry: LockedRegistry{
			URL: "path:./registry",
		},
		Toolchains: LockedToolchains{
			Rustc: "/nix/store/aaa-rustc/bin/rustc",
		},
		Packages: []LockedPackage{
			{ID: "rust/slugify@1.2.0", Ecosystem: "rust", Name: "slugify", Version: "1.2.0", StorePath: "/nix/store/bbb-slugify", Direct: true},
			{ID: "go/strutil@1.0.0", Ecosystem: "go", Name: "strutil", Version: "1.0.0", StorePath: "/nix/store/aaa-strutil", Direct: false},
		},
	}
	if err := lf.Save(tmp); err != nil {
		t.Fatalf("Save lockfile failed: %v", err)
	}
	loaded, err := LoadLockfile(tmp)
	if err != nil {
		t.Fatalf("LoadLockfile failed: %v", err)
	}
	if len(loaded.Packages) != 2 || loaded.Packages[0].Ecosystem != "go" || loaded.Packages[1].Ecosystem != "rust" {
		t.Fatalf("expected deterministic ecosystem sort, got %+v", loaded.Packages)
	}

	// Reject wrong schema
	bad := filepath.Join(tmp, LockfileFilename)
	data, _ := os.ReadFile(bad)
	_ = os.WriteFile(bad, []byte(strings.ReplaceAll(string(data), LockfileSchema, "wrong/v99")), 0o644)
	if _, err := LoadLockfile(tmp); err == nil {
		t.Fatalf("expected schema validation error")
	}
}

func TestMultiRegistriesAndOverridesRoundTrip(t *testing.T) {
	raw := `
[project]
name = "sec-patch-demo"
version = "0.1.0"

[registries]
default = "github:nixpm/registry/release-26.05"
hotfix = "github:nixpm/registry/sec-2026-11"

[deps.rust]
slugify = "*"
badge = { pkg = "badge", registry = "hotfix" }

[overrides.rust]
hexutil = { registry = "hotfix" }
strcase = { path = "./patches/strcase" }
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	regs := m.AllRegistries()
	if len(regs) != 2 || regs["default"] != "github:nixpm/registry/release-26.05" || regs["hotfix"] != "github:nixpm/registry/sec-2026-11" {
		t.Fatalf("unexpected registries: %+v", regs)
	}
	if !m.HasOverrides() || len(m.Overrides["rust"]) != 2 {
		t.Fatalf("expected 2 rust overrides, got %+v", m.Overrides["rust"])
	}

	// Find badge dep and verify registry pin
	var foundBadge bool
	for _, d := range m.Deps["rust"] {
		if d.Key == "badge" {
			foundBadge = true
			if d.Registry != "hotfix" {
				t.Fatalf("expected badge registry=hotfix, got %q", d.Registry)
			}
		}
	}
	if !foundBadge {
		t.Fatalf("badge dep missing")
	}

	// Mutate via helpers and round-trip Save/Load
	m.SetRegistry("corp", "path:../corp-reg")
	m.SetOverride("js", OverrideSpec{Target: "ansi-colors", Registry: "hotfix", Package: "ansi-colors"})
	if !m.RemoveOverride("rust", "strcase") {
		t.Fatalf("expected RemoveOverride(rust, strcase) to succeed")
	}

	tmp := t.TempDir()
	if err := m.Save(tmp); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(reloaded.AllRegistries()) != 3 {
		t.Fatalf("expected 3 registries after round-trip, got %+v", reloaded.AllRegistries())
	}
	if len(reloaded.Overrides["rust"]) != 1 || reloaded.Overrides["rust"][0].Target != "hexutil" {
		t.Fatalf("unexpected rust overrides after round-trip: %+v", reloaded.Overrides["rust"])
	}
	if len(reloaded.Overrides["js"]) != 1 || reloaded.Overrides["js"][0].Registry != "hotfix" {
		t.Fatalf("unexpected js overrides after round-trip: %+v", reloaded.Overrides["js"])
	}
}

func TestWorkspaceAndFeatureOverridesRoundTrip(t *testing.T) {
	raw := `
[project]
name = "mono-ws"
version = "0.2.0"

[registry]
url = "path:./registry"

[overrides.rust]
simdutf8 = { features = ["public_imp", "std"] }
bstr = { registry = "hotfix", features = ["alloc", "std", "unicode"] }

[workspace.go]
"github.com/acme/mono/public" = "public"
"github.com/acme/mono/shared" = { path = "shared", deps = ["github.com/acme/mono/public"], skip = ["tools"] }

[workspace.rust]
core_lib = "crates/core"
fmt_lib = { path = "crates/fmt", entry = "src/lib.rs", deps = ["core_lib"], features = ["color"] }

[build.go]
module = "github.com/acme/mono"
entry = "cmd/server"

[build.rust]
entry = "src/main.rs"
edition = "2021"
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if len(m.Overrides["rust"]) != 2 {
		t.Fatalf("expected 2 rust overrides, got %+v", m.Overrides["rust"])
	}
	if len(m.Workspace.Go) != 2 || len(m.Workspace.Rust) != 2 {
		t.Fatalf("expected 2 go and 2 rust workspace members, got go=%+v rust=%+v", m.Workspace.Go, m.Workspace.Rust)
	}

	tmp := t.TempDir()
	if err := m.Save(tmp); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(reloaded.Overrides["rust"]) != 2 || len(reloaded.Overrides["rust"][1].Features) != 2 {
		t.Fatalf("unexpected reloaded rust overrides: %+v", reloaded.Overrides["rust"])
	}
	if len(reloaded.Workspace.Go) != 2 || len(reloaded.Workspace.Go[1].Deps) != 1 || reloaded.Workspace.Go[1].Skip[0] != "tools" {
		t.Fatalf("unexpected reloaded go workspace: %+v", reloaded.Workspace.Go)
	}
	if len(reloaded.Workspace.Rust) != 2 || len(reloaded.Workspace.Rust[1].Deps) != 1 || reloaded.Workspace.Rust[1].Features[0] != "color" {
		t.Fatalf("unexpected reloaded rust workspace: %+v", reloaded.Workspace.Rust)
	}
}
