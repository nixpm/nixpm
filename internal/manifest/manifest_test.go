package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
ansi2 = "ansi-colors@2"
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
		Registry: LockedRegistry{
			URL: "path:./registry",
		},
		Toolchains: map[string]LockedToolchains{
			"x86_64-linux": {
				Rustc: "/nix/store/aaa-rustc/bin/rustc",
			},
		},
		Packages: []LockedPackage{
			{
				ID: "rust/slugify@1.2.0", Ecosystem: "rust", Name: "slugify", Version: "1.2.0", Direct: true,
				Platforms: map[string]LockedPlatformArtifact{
					"x86_64-linux": {StorePath: "/nix/store/bbb-slugify"},
				},
			},
			{
				ID: "go/strutil@1.0.0", Ecosystem: "go", Name: "strutil", Version: "1.0.0", Direct: false,
				Platforms: map[string]LockedPlatformArtifact{
					"x86_64-linux": {StorePath: "/nix/store/aaa-strutil"},
				},
			},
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
	if loaded.Packages[0].StorePathFor("x86_64-linux") != "/nix/store/aaa-strutil" {
		t.Fatalf("unexpected store path: %+v", loaded.Packages[0])
	}

	// Verify multi-system merge preserves x86_64-linux while adding aarch64-darwin
	darwinLF := &Lockfile{
		Registry: LockedRegistry{URL: "path:./registry"},
		Toolchains: map[string]LockedToolchains{
			"aarch64-darwin": {Rustc: "/nix/store/ddd-rustc/bin/rustc"},
		},
		Packages: []LockedPackage{
			{
				ID: "go/strutil@1.0.0", Ecosystem: "go", Name: "strutil", Version: "1.0.0",
				Platforms: map[string]LockedPlatformArtifact{
					"aarch64-darwin": {StorePath: "/nix/store/ddd-strutil"},
				},
			},
		},
	}
	darwinLF.MergePreservedSystems(loaded, "aarch64-darwin")
	if !darwinLF.HasSystem("x86_64-linux") || !darwinLF.HasSystem("aarch64-darwin") {
		t.Fatalf("expected both systems preserved after merge, got %v", darwinLF.Systems())
	}
	if darwinLF.Packages[0].StorePathFor("x86_64-linux") != "/nix/store/aaa-strutil" {
		t.Fatalf("expected x86_64-linux storePath preserved, got %+v", darwinLF.Packages[0].Platforms)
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

func TestMultiAppMonorepoManifestAndScoping(t *testing.T) {
	raw := `
[project]
name = "acme-mono"
version = "0.1.0"

[registry]
url = "path:./registry"

[workspace.go]
"example.com/acme/base" = { path = "libs/base", external = ["strutil"] }
"example.com/acme/auth" = { path = "libs/auth", deps = ["example.com/acme/base"] }
"example.com/acme/unused" = "libs/unused"

[workspace.rust]
core_lib = { path = "crates/core", external = ["hexutil"] }
search_lib = { path = "crates/search", deps = ["core_lib"] }
unused_crate = "crates/unused"

[apps.web]
dir = "apps/web"
entry = "src/index.ts"
typescript = true
out_dir = "dist"

[apps.web.deps.js]
logfmt = "*"

[apps.api]
dir = "services/api"
module = "example.com/acme/api"
entry = "cmd/api"
output = "bin/api"
workspace = ["example.com/acme/auth"]

[apps.api.deps.go]
logger = "*"

[apps.worker]
dir = "workers/search"
entry = "src/main.rs"
edition = "2021"
output = "bin/worker"
workspace = ["search_lib"]

[apps.worker.deps.rust]
slugify = "*"
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if !m.HasApps() || len(m.Apps) != 3 {
		t.Fatalf("expected 3 apps, got %+v", m.Apps)
	}

	// Verify inferred langs and minimal active ecosystems per app
	web, _ := m.GetApp("web")
	api, _ := m.GetApp("api")
	worker, _ := m.GetApp("worker")
	if web.Lang != "js" || api.Lang != "go" || worker.Lang != "rust" {
		t.Fatalf("unexpected inferred langs: web=%q api=%q worker=%q", web.Lang, api.Lang, worker.Lang)
	}
	if got := strings.Join(m.ActiveEcosystemsForApp(web), ","); got != "js" {
		t.Fatalf("web active ecosystems = %q, want js", got)
	}

	// Verify workspace subgraph pruning: api gets base+auth (NOT unused), worker gets core_lib+search_lib (NOT unused_crate)
	apiWS, err := m.GoWorkspaceForApp(api)
	if err != nil || len(apiWS) != 2 {
		t.Fatalf("api GoWorkspaceForApp = %+v, err=%v (want 2 pruned modules)", apiWS, err)
	}
	workerWS, err := m.RustWorkspaceForApp(worker)
	if err != nil || len(workerWS) != 2 {
		t.Fatalf("worker RustWorkspaceForApp = %+v, err=%v (want 2 pruned crates)", workerWS, err)
	}

	// Verify workspace `external` deps automatically flow into app effective deps!
	apiDeps, err := m.EffectiveDepsForApp(api)
	if err != nil || len(apiDeps["go"]) != 2 || len(apiDeps["js"]) != 0 || len(apiDeps["rust"]) != 0 {
		t.Fatalf("unexpected api effective deps: %+v, err=%v", apiDeps, err)
	}
	workerDeps, err := m.EffectiveDepsForApp(worker)
	if err != nil || len(workerDeps["rust"]) != 2 || len(workerDeps["go"]) != 0 {
		t.Fatalf("unexpected worker effective deps: %+v, err=%v", workerDeps, err)
	}

	// Verify CWD auto-detection
	root := t.TempDir()
	if got := m.DetectAppForDir(root, filepath.Join(root, "services", "api", "cmd")); got != "api" {
		t.Fatalf("DetectAppForDir(services/api/cmd) = %q, want api", got)
	}
	if got := m.DetectAppForDir(root, root); got != "" {
		t.Fatalf("DetectAppForDir(root) = %q, want empty", got)
	}

	// Round-trip Save/Load preserves [apps.*] & workspace external deps
	if err := m.Save(root); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(root)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if len(reloaded.Apps) != 3 || reloaded.Apps["api"].Workspace[0] != "example.com/acme/auth" {
		t.Fatalf("unexpected reloaded apps: %+v", reloaded.Apps)
	}
}

func TestSplitIncludeManifestsJSWorkspaceAndTasks(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "apps", "web"), 0o755)
	_ = os.MkdirAll(filepath.Join(root, "services", "api"), 0o755)

	rootToml := `
[project]
name = "split-mono"
version = "0.1.0"
include = ["apps/*/nixpm.toml", "services/*/nixpm.toml"]

[registry]
url = "path:./registry"

[workspace.js]
"@acme/types" = { path = "packages/types", typescript = true }
"@acme/ui" = { path = "packages/ui", typescript = true, deps = ["@acme/types"], external = ["logfmt"] }

[tasks]
hello = "echo hi"
`
	webToml := `
[app]
name = "web"
entry = "src/index.ts"
typescript = true
workspace = ["@acme/ui"]

[deps.js]
validate = "*"

[tasks]
lint = "echo lint-web"
`
	apiToml := `
[app]
module = "example.com/split/api"
entry = "cmd/api"

[deps.go]
logger = "*"
`
	_ = os.WriteFile(filepath.Join(root, "nixpm.toml"), []byte(rootToml), 0o644)
	_ = os.WriteFile(filepath.Join(root, "apps", "web", "nixpm.toml"), []byte(webToml), 0o644)
	_ = os.WriteFile(filepath.Join(root, "services", "api", "nixpm.toml"), []byte(apiToml), 0o644)

	if !IsChildAppManifest(filepath.Join(root, "apps", "web", "nixpm.toml")) {
		t.Fatalf("expected apps/web/nixpm.toml to be detected as child app manifest")
	}
	if IsChildAppManifest(filepath.Join(root, "nixpm.toml")) {
		t.Fatalf("root nixpm.toml must NOT be detected as child app manifest")
	}

	m, err := Load(root)
	if err != nil {
		t.Fatalf("Load split monorepo failed: %v", err)
	}
	if len(m.Apps) != 2 {
		t.Fatalf("expected 2 included apps, got %+v", m.Apps)
	}
	web, ok := m.GetApp("web")
	if !ok || web.Dir != "apps/web" || web.SourceFile != "apps/web/nixpm.toml" || web.Tasks["lint"] != "echo lint-web" {
		t.Fatalf("unexpected web app: %+v", web)
	}
	api, ok := m.GetApp("api")
	if !ok || api.Dir != "services/api" || api.Lang != "go" {
		t.Fatalf("unexpected api app (name defaulted from dir): %+v", api)
	}

	// Verify [workspace.js] transitive pruning + external dep propagation
	jws, err := m.JSWorkspaceForApp(web)
	if err != nil || len(jws) != 2 {
		t.Fatalf("expected 2 pruned JS workspace pkgs for web, got %+v, err=%v", jws, err)
	}
	webDeps, err := m.EffectiveDepsForApp(web)
	if err != nil || len(webDeps["js"]) != 2 {
		t.Fatalf("expected 2 effective JS deps (validate + logfmt from @acme/ui), got %+v, err=%v", webDeps, err)
	}

	// Mutating child app & Save must write back to apps/web/nixpm.toml without inlining into root!
	if err := m.AddAppDepWithRegistry("web", "js", "cli-banner", "cli-banner", "", ""); err != nil {
		t.Fatalf("AddAppDep failed: %v", err)
	}
	if err := m.Save(root); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	rootBytes, _ := os.ReadFile(filepath.Join(root, "nixpm.toml"))
	if strings.Contains(string(rootBytes), "[apps.web]") {
		t.Fatalf("root nixpm.toml should not inline included child app:\n%s", string(rootBytes))
	}
	childBytes, _ := os.ReadFile(filepath.Join(root, "apps", "web", "nixpm.toml"))
	if !strings.Contains(string(childBytes), "cli-banner") {
		t.Fatalf("child apps/web/nixpm.toml missing added dep:\n%s", string(childBytes))
	}
}

func TestPrivateDepsRoundTripAndValidation(t *testing.T) {
	raw := `
[project]
name = "priv-consumer"
version = "0.1.0"

[registry]
url = "path:./registry"

[deps.js]
"@acme/auth" = { path = "../acme-auth" }
logfmt = "*"

[deps.go]
"github.com/acme/vault" = { git = "git+ssh://git@github.com/acme/vault.git", rev = "0123456789abcdef", subdir = "pkg/vault" }

[deps.rust]
acme-core = { git = "file:///tmp/acme-core", ref = "main" }
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if !m.HasPrivateDeps() {
		t.Fatalf("expected HasPrivateDeps() == true")
	}

	tmp := t.TempDir()
	if err := m.Save(tmp); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !reloaded.HasPrivateDeps() {
		t.Fatalf("expected HasPrivateDeps() == true after reload")
	}

	var foundJS, foundGo, foundRust bool
	for _, d := range reloaded.Deps["js"] {
		if d.Key == "@acme/auth" && d.Path == "../acme-auth" && d.IsPrivate() {
			foundJS = true
		}
	}
	for _, d := range reloaded.Deps["go"] {
		if d.Key == "github.com/acme/vault" && d.Git == "git+ssh://git@github.com/acme/vault.git" && d.Rev == "0123456789abcdef" && d.Subdir == "pkg/vault" && d.IsPrivate() {
			foundGo = true
		}
	}
	for _, d := range reloaded.Deps["rust"] {
		if d.Key == "acme-core" && d.Git == "file:///tmp/acme-core" && d.Ref == "main" && d.IsPrivate() {
			foundRust = true
		}
	}
	if !foundJS || !foundGo || !foundRust {
		t.Fatalf("private deps did not round-trip cleanly: js=%v go=%v rust=%v (deps=%+v)", foundJS, foundGo, foundRust, reloaded.Deps)
	}

	// Reject conflicting path + git
	bad := `
[project]
name = "bad"
[registry]
url = "path:./reg"
[deps.js]
foo = { path = "../foo", git = "https://example.com/foo.git" }
`
	if _, err := ParseManifest(bad); err == nil {
		t.Fatalf("expected error when both path and git are specified")
	}
}

func TestSecurityMinReleaseAgeParsingAndRoundTrip(t *testing.T) {
	// Default is 5 days
	if d, err := ParseAgeDuration(""); err != nil || d != 5*24*time.Hour {
		t.Fatalf("ParseAgeDuration(\"\") = %v, %v (want 5d)", d, err)
	}
	cases := map[string]time.Duration{
		"5d":    5 * 24 * time.Hour,
		"2w":    14 * 24 * time.Hour,
		"72h":   72 * time.Hour,
		"1d12h": 36 * time.Hour,
		"30m":   30 * time.Minute,
		"0":     0,
		"0d":    0,
		"off":   0,
		"false": 0,
	}
	for in, want := range cases {
		got, err := ParseAgeDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseAgeDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"-5d", "abc", "5x"} {
		if _, err := ParseAgeDuration(bad); err == nil {
			t.Errorf("ParseAgeDuration(%q) expected error, got nil", bad)
		}
	}

	raw := `
[project]
name = "sec-app"
version = "0.1.0"

[registry]
url = "path:./registry"

[security]
min_release_age = "7d"
min_release_age_exclude = ["rust/hexutil", "js/ms@2.1.3"]
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if m.Security.MinReleaseAge != "7d" || len(m.Security.MinReleaseAgeExclude) != 2 {
		t.Fatalf("unexpected security config: %+v", m.Security)
	}
	if !m.Security.IsExcludedFromMinAge("rust", "hexutil", "1.0.1") {
		t.Fatalf("expected rust/hexutil to be excluded")
	}
	if !m.Security.IsExcludedFromMinAge("js", "ms", "2.1.3") || m.Security.IsExcludedFromMinAge("js", "ms", "2.1.4") {
		t.Fatalf("version-pinned exclusion check failed")
	}

	tmp := t.TempDir()
	if err := m.Save(tmp); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if reloaded.Security.MinReleaseAge != "7d" || len(reloaded.Security.MinReleaseAgeExclude) != 2 {
		t.Fatalf("security config did not round-trip: %+v", reloaded.Security)
	}
}

func TestCacheUsePublicCacheParsingAndRoundTrip(t *testing.T) {
	// Default when omitted is true
	mDefault, err := ParseManifest("[project]\nname = \"a\"\n[registry]\nurl = \"path:./reg\"\n")
	if err != nil {
		t.Fatalf("ParseManifest default failed: %v", err)
	}
	if !mDefault.Cache.UsePublicCacheEnabled() {
		t.Fatalf("expected UsePublicCacheEnabled() == true by default")
	}

	raw := `
[project]
name = "airgap-app"
version = "0.1.0"

[registry]
url = "path:./registry"

[cache]
substituters = ["https://internal-cache.corp"]
use_public_cache = false
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if m.Cache.UsePublicCacheEnabled() {
		t.Fatalf("expected UsePublicCacheEnabled() == false when use_public_cache = false")
	}
	tmp := t.TempDir()
	if err := m.Save(tmp); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if reloaded.Cache.UsePublicCacheEnabled() {
		t.Fatalf("use_public_cache = false did not round-trip")
	}
}

func TestGoBuildAndOCIConfigRoundTrip(t *testing.T) {
	raw := `
[project]
name = "svc"
version = "1.2.3"

[registry]
url = "path:./registry"

[build.go]
module = "example.com/svc"
entry = "./cmd/svc"
output = "bin/svc"
generate_vendor = true
tags = ["prod", "netgo"]
ldflags = "-X main.version=1.2.3"
cgo_enabled = true

[oci]
image_name = "ghcr.io/example/svc"
tag = "v1.2.3"
entrypoint = ["/bin/svc", "--serve"]
cmd = ["--port", "8080"]
env = ["LOG_LEVEL=info"]
exposed_ports = ["8080/tcp", "9090/tcp"]
extra_packages = ["ca-certificates", "tzdata"]
target_system = "x86_64-linux"
user = "65532:65532"
working_dir = "/app"

[oci.labels]
"org.opencontainers.image.title" = "svc"

[oci.extra_binaries]
worker = "./cmd/worker"
`
	m, err := ParseManifest(raw)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if !m.Build.Go.GenerateVendor || !m.Build.Go.CgoEnabled || m.Build.Go.LDFlags != "-X main.version=1.2.3" || len(m.Build.Go.Tags) != 2 {
		t.Fatalf("unexpected GoBuildConfig: %+v", m.Build.Go)
	}
	if m.OCI.ImageName != "ghcr.io/example/svc" || m.OCI.TargetSystem != "x86_64-linux" ||
		len(m.OCI.ExposedPorts) != 2 || len(m.OCI.ExtraPackages) != 2 ||
		m.OCI.Labels["org.opencontainers.image.title"] != "svc" ||
		m.OCI.ExtraBinaries["worker"] != "./cmd/worker" {
		t.Fatalf("unexpected OCIConfig: %+v", m.OCI)
	}
	tmp := t.TempDir()
	if err := m.Save(tmp); err != nil {
		t.Fatalf("Save failed: %v", err)
	}
	reloaded, err := Load(tmp)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !reloaded.Build.Go.CgoEnabled || reloaded.Build.Go.LDFlags != "-X main.version=1.2.3" || len(reloaded.Build.Go.Tags) != 2 {
		t.Fatalf("GoBuildConfig did not round-trip: %+v", reloaded.Build.Go)
	}
	if reloaded.OCI.TargetSystem != "x86_64-linux" || reloaded.OCI.ExtraBinaries["worker"] != "./cmd/worker" || reloaded.OCI.User != "65532:65532" {
		t.Fatalf("OCIConfig did not round-trip: %+v", reloaded.OCI)
	}
}

func TestGoLibraryOnlyActiveEcosystemAndLDFlagsTypes(t *testing.T) {
	// Library-only Go module: [build.go] with module only, no entry, no [deps.go]
	libManifest := `
[project]
name = "mylib"
version = "0.1.0"

[registry]
url = "path:./registry"

[build.go]
module = "example.com/mylib"
ldflags = ["-X main.Version=v9.9.9", "-s"]
`
	m, err := ParseManifest(libManifest)
	if err != nil {
		t.Fatalf("ParseManifest failed: %v", err)
	}
	if got := strings.Join(m.ActiveEcosystems(), ","); got != "go" {
		t.Fatalf("expected library-only Go manifest ActiveEcosystems=go, got %q", got)
	}
	if m.Build.Go.LDFlags != "-X main.Version=v9.9.9 -s" {
		t.Fatalf("unexpected array ldflags parsing: %q", m.Build.Go.LDFlags)
	}

	// Invalid TOML type for ldflags (integer) must return an error, not silently ignore
	badManifest := `
[project]
name = "bad"
version = "0.1.0"

[registry]
url = "path:./registry"

[build.go]
module = "example.com/bad"
ldflags = 42
`
	if _, err := ParseManifest(badManifest); err == nil {
		t.Fatalf("expected parse error for integer [build.go].ldflags, got nil")
	}
}

func TestOCIEnvTableAndStrictTyping(t *testing.T) {
	// 1. [oci.env] subtable syntax (and [apps.<name>.oci.env])
	tableManifest := `
[project]
name = "ocitable"
version = "0.1.0"

[registry]
url = "path:./registry"

[oci]
exposed_ports = ["8080/tcp"]

[oci.env]
PORT = "8080"
APP_MODE = "prod"
`
	m, err := ParseManifest(tableManifest)
	if err != nil {
		t.Fatalf("ParseManifest [oci.env] failed: %v", err)
	}
	want := "APP_MODE=prod,PORT=8080"
	if got := strings.Join(m.OCI.Env, ","); got != want {
		t.Fatalf("expected OCI.Env=%q, got %q", want, got)
	}

	// 2. Inline table `env = { ... }` under [oci]
	inlineManifest := `
[project]
name = "ociinline"
version = "0.1.0"

[registry]
url = "path:./registry"

[oci]
env = { Z_VAR = "last", A_VAR = "first" }
`
	m2, err := ParseManifest(inlineManifest)
	if err != nil {
		t.Fatalf("ParseManifest inline [oci].env table failed: %v", err)
	}
	if got := strings.Join(m2.OCI.Env, ","); got != "A_VAR=first,Z_VAR=last" {
		t.Fatalf("expected inline OCI.Env sorted, got %q", got)
	}

	// 3. Invalid TOML type under [oci.env] (integer value) must return an error
	badTable := `
[project]
name = "ocibad"
version = "0.1.0"

[registry]
url = "path:./registry"

[oci.env]
PORT = 8080
`
	if _, err := ParseManifest(badTable); err == nil {
		t.Fatalf("expected parse error for non-string [oci.env].PORT = 8080, got nil")
	}

	// 4. Invalid TOML type for [oci].env (bare string instead of array/table) must return an error
	badScalar := `
[project]
name = "ocibad2"
version = "0.1.0"

[registry]
url = "path:./registry"

[oci]
env = "PORT=8080"
`
	if _, err := ParseManifest(badScalar); err == nil {
		t.Fatalf("expected parse error for scalar [oci].env string, got nil")
	}
}
