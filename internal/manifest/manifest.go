package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	ManifestFilename       = "nixpm.toml"
	DefaultMinReleaseAge   = 5 * 24 * time.Hour // 5 days cooldown for upstream supply-chain scanners
	DefaultMinReleaseAgeOp = "5d"
)

type SecurityConfig struct {
	// Minimum age an upstream release must have before adoption (default "5d").
	// Set to "0", "0d", "off", or "false" to disable; supports "5d", "72h", "2w", "1d12h", etc.
	MinReleaseAge string
	// Explicit per-package exemptions from min_release_age (e.g. "rust/hexutil", "js/ms@2.1.3", or "hexutil").
	MinReleaseAgeExclude []string
}

type ProjectConfig struct {
	Name    string
	Version string
	Include []string // Glob patterns for split per-app manifests (e.g. ["apps/*/nixpm.toml"])
}

type RegistryConfig struct {
	URL string
}

// ToolchainConfig selects optional compiler/runtime version tracks from the registry
// under `[toolchain]` (e.g. `go = "1.26"`, `node = "26"`, `typescript = "7"`, `rust = "1.99"`).
// Omitted fields inherit the registry's default track.
type ToolchainConfig struct {
	Go         string
	Node       string
	TypeScript string
	Rust       string
}

func (t ToolchainConfig) IsEmpty() bool {
	return t.Go == "" && t.Node == "" && t.TypeScript == "" && t.Rust == ""
}

// TracksMap returns a deterministic non-empty map of selected toolchain tracks (or nil if all default).
func (t ToolchainConfig) TracksMap() map[string]string {
	if t.IsEmpty() {
		return nil
	}
	out := make(map[string]string, 4)
	if t.Go != "" {
		out["go"] = t.Go
	}
	if t.Node != "" {
		out["node"] = t.Node
	}
	if t.TypeScript != "" {
		out["typescript"] = t.TypeScript
	}
	if t.Rust != "" {
		out["rust"] = t.Rust
	}
	return out
}

type CacheConfig struct {
	Substituters      []string
	TrustedPublicKeys []string
	// UsePublicCache controls whether the default public nixpm binary cache (https://cache.nixpm.org)
	// is automatically included. Defaults to true when omitted; set use_public_cache = false to opt out.
	UsePublicCache *bool
}

// UsePublicCacheEnabled reports whether the default public nixpm binary cache should be used.
func (c CacheConfig) UsePublicCacheEnabled() bool {
	if c.UsePublicCache == nil {
		return true
	}
	return *c.UsePublicCache
}

type DepSpec struct {
	// Key in nixpm.toml (defaults to Package name if not aliased)
	Key string
	// Registry package attribute name (e.g., "ansi-colors@2", "slugify")
	Package string
	// Optional local alias override (e.g., "ansi-colors", "my_slug")
	Alias string
	// Optional named registry pin from [registries] (defaults to "default")
	Registry string
	// Private package source fields (package stored outside public registry with nixpm-pkg.toml or package.nix)
	Path   string // Local path to private package directory
	Git    string // Git repo URL (e.g. git+ssh://..., https://..., file:///...)
	Rev    string // Exact Git commit SHA
	Ref    string // Git branch or tag ref (e.g. main, refs/tags/v1.0.0)
	Subdir string // Optional subdirectory inside Git repository
	// Optional explicit Go subpackage / cluster opt-ins (e.g. ["database/pgx/v5"] or ["*"])
	Subpkgs []string
}

// IsPrivate reports whether this dependency is sourced directly from a private user repo
// or local directory containing nixpm-pkg.toml / package.nix rather than a public registry.
func (d DepSpec) IsPrivate() bool {
	return d.Path != "" || d.Git != ""
}

// OverrideSpec defines a surgical transitive DAG override under [overrides.<eco>].
// Supports replacing from a secondary Registry, a local Path, or patching config (e.g. Rust Features).
type OverrideSpec struct {
	// Target package name in the primary registry DAG to replace or patch (e.g. "hexutil", "simdutf8")
	Target string
	// Named secondary registry from [registries] (e.g. "hotfix")
	Registry string
	// Package name inside the secondary registry (defaults to Target)
	Package string
	// Local path to a package directory (containing package.nix) or direct .nix file
	Path string
	// Optional declarative Rust crate feature override (e.g. ["alloc", "std", "unicode"])
	Features []string
}

type JSBuildConfig struct {
	Dir        string // Optional subdirectory containing the JS/TS project (e.g. "web" in a root polyglot nixpm.toml)
	Entry      string
	TypeScript bool
	OutDir     string
}

type GoBuildConfig struct {
	Dir            string // Optional subdirectory containing the Go module (e.g. "go" in a root polyglot nixpm.toml)
	Module         string
	Entry          string
	Output         string
	GenerateVendor bool
	Tags           []string
	LDFlags        string
	CgoEnabled     bool
}

// LockfileConfig configures how nixpm writes nixpm.lock under [lockfile].
type LockfileConfig struct {
	IncludeStorePaths *bool // default true; false omits per-platform Nix store paths & toolchains (uses local store-index cache)
	IncludeDeps       *bool // default true; false omits per-package transitive deps arrays
}

func (lc LockfileConfig) SaveOptions() LockfileSaveOptions {
	opts := DefaultLockfileSaveOptions()
	if lc.IncludeStorePaths != nil {
		opts.IncludeStorePaths = *lc.IncludeStorePaths
	}
	if lc.IncludeDeps != nil {
		opts.IncludeDeps = *lc.IncludeDeps
	}
	return opts
}

// OCIConfig customizes `nixpm package --oci` container image generation.
type OCIConfig struct {
	ImageName     string            // Optional default image repository name
	Tag           string            // Optional default image tag
	Entrypoint    []string          // Custom Entrypoint (defaults to ["/bin/<pkg>"])
	Cmd           []string          // Optional Cmd arguments
	Env           []string          // Additional env vars ("KEY=VALUE") merged onto PATH=/bin
	Labels        map[string]string // OCI image labels
	ExposedPorts  []string          // Exposed ports (e.g. ["8080/tcp", "9090/tcp"])
	ExtraPackages []string          // Extra nixpkgs runtime packages (e.g. ["ca-certificates", "tzdata"])
	ExtraBinaries map[string]string // Extra Go binaries to compile into /bin/<name> (name -> entry dir)
	TargetSystem  string            // Target Nix system for OCI image (e.g. "x86_64-linux" for Darwin->Linux cross-builds)
	User          string            // Optional OCI User (e.g. "65532:65532")
	WorkingDir    string            // Optional OCI WorkingDir (e.g. "/app")
}

func (o OCIConfig) IsEmpty() bool {
	return o.ImageName == "" && o.Tag == "" && len(o.Entrypoint) == 0 && len(o.Cmd) == 0 &&
		len(o.Env) == 0 && len(o.Labels) == 0 && len(o.ExposedPorts) == 0 &&
		len(o.ExtraPackages) == 0 && len(o.ExtraBinaries) == 0 &&
		o.TargetSystem == "" && o.User == "" && o.WorkingDir == ""
}

type RustBuildConfig struct {
	Dir       string // Optional subdirectory containing the Rust project/workspace (e.g. "crates" in a root polyglot nixpm.toml)
	Entry     string
	Edition   string
	Output    string
	CrateName string
	OptLevel  string
}

type BuildConfig struct {
	JS   JSBuildConfig
	Go   GoBuildConfig
	Rust RustBuildConfig
}

// JSWorkspaceMember describes a local JS/TS library package in a monorepo under [workspace.js].
type JSWorkspaceMember struct {
	Name       string   // Package import name (e.g. "@acme/ui", "utils")
	Path       string   // Relative directory path from monorepo root (e.g. "packages/ui")
	Entry      string   // Relative entry file inside Path (default "src/index.ts" if TS, else "index.mjs")
	TypeScript bool     // Compile with pinned tsc before downstream apps build
	OutDir     string   // Compiled output dir inside Path when TypeScript=true (default "dist")
	Deps       []string // Sibling [workspace.js] package names this package depends on
	External   []string // Optional external registry JS packages required by this workspace package
}

// GoWorkspaceMember describes a local Go submodule in a monorepo under [workspace.go].
type GoWorkspaceMember struct {
	Module   string   // Go import path (e.g. "github.com/myorg/repo/public")
	Path     string   // Relative directory path (e.g. "public")
	Deps     []string // Optional explicit workspace module dependencies
	External []string // Optional external registry Go packages required by this workspace module
	Skip     []string // Optional relative subdirs to skip
}

// RustWorkspaceMember describes a local Rust library/proc-macro crate under [workspace.rust].
type RustWorkspaceMember struct {
	Name      string   // Crate name (hyphens normalized to underscores at compile time)
	Path      string   // Relative directory path (e.g. "crates/math")
	Entry     string   // Relative entry file inside Path (default "src/lib.rs")
	CrateType string   // "rlib" (default) or "proc-macro"
	Edition   string   // Rust edition (defaults to [build.rust].edition or "2021")
	Deps      []string // Sibling workspace crate names this crate depends on
	External  []string // Optional external registry Rust crates required by this workspace crate
	Features  []string // Optional cargo features to enable
}

type WorkspaceConfig struct {
	JS   []JSWorkspaceMember
	Go   []GoWorkspaceMember
	Rust []RustWorkspaceMember
}

// AppConfig defines an independently installable & buildable app inside a monorepo ([apps.<name>]).
// Each app downloads and builds ONLY its own dependencies, toolchains, and workspace subset!
type AppConfig struct {
	Name       string
	Dir        string               // Relative directory inside monorepo (defaults to ".")
	Lang       string               // "js" | "go" | "rust" (inferred automatically if omitted)
	Workspace  []string             // Subset of [workspace.{js,go,rust}] members used by this app
	Deps       map[string][]DepSpec // Per-app direct deps ([apps.<name>.deps.<eco>])
	Tasks      map[string]string    // Per-app named shell tasks ([apps.<name>.tasks])
	Build      BuildConfig          // Per-app build configuration
	OCI        OCIConfig            // Per-app OCI container configuration ([apps.<name>.oci])
	SourceFile string               // Non-empty when loaded from an included child manifest (e.g. "apps/web/nixpm.toml")
}

type Manifest struct {
	Project    ProjectConfig
	Registry   RegistryConfig            // backwards-compatible single [registry] url
	Registries map[string]string         // named multi-snapshot pins under [registries]
	Cache      CacheConfig
	Toolchain  ToolchainConfig           // optional compiler/runtime tracks under [toolchain]
	Lockfile   LockfileConfig            // lockfile serialization options under [lockfile]
	Security   SecurityConfig            // supply-chain policies under [security] (min_release_age default 5d)
	Deps       map[string][]DepSpec      // ecosystem -> sorted list of DepSpec
	Overrides  map[string][]OverrideSpec // ecosystem -> sorted list of OverrideSpec
	Workspace  WorkspaceConfig           // local monorepo submodules/crates/packages
	Apps       map[string]*AppConfig     // named monorepo apps under [apps.<name>] or included child manifests
	Tasks      map[string]string         // root-level named shell tasks ([tasks])
	Build      BuildConfig
	OCI        OCIConfig // OCI container configuration ([oci])
}

func NewDefault(name, registryURL string) *Manifest {
	return &Manifest{
		Project: ProjectConfig{
			Name:    name,
			Version: "0.1.0",
		},
		Registry: RegistryConfig{
			URL: registryURL,
		},
		Registries: map[string]string{},
		Deps: map[string][]DepSpec{
			"js":     {},
			"go":     {},
			"rust":   {},
			"native": {},
		},
		Overrides: map[string][]OverrideSpec{
			"js":   {},
			"go":   {},
			"rust": {},
		},
		Apps:  map[string]*AppConfig{},
		Tasks: map[string]string{},
	}
}

// IsChildAppManifest reports whether the nixpm.toml at path is a split child app manifest
// (defines [app] without [registry]/[registries]/[project]), so findProjectDir walks up to
// the monorepo root instead of stopping in a subdirectory.
func IsChildAppManifest(path string) bool {
	data, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	doc, err := ParseTOML(string(data))
	if err != nil {
		return false
	}
	_, hasApp := doc.Sections["app"]
	_, hasReg := doc.Sections["registry"]
	_, hasRegs := doc.Sections["registries"]
	_, hasProj := doc.Sections["project"]
	return hasApp && !hasReg && !hasRegs && !hasProj
}

func Load(dir string) (*Manifest, error) {
	p := filepath.Join(dir, ManifestFilename)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", p, err)
	}
	m, err := ParseManifest(string(data))
	if err != nil {
		return nil, err
	}
	if len(m.Project.Include) > 0 {
		if err := loadIncludedApps(dir, m); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func loadIncludedApps(rootDir string, m *Manifest) error {
	seenFiles := make(map[string]bool)
	for _, pattern := range m.Project.Include {
		absPat := pattern
		if !filepath.IsAbs(absPat) {
			absPat = filepath.Join(rootDir, pattern)
		}
		matches, err := filepath.Glob(absPat)
		if err != nil {
			return fmt.Errorf("[project].include pattern %q: %w", pattern, err)
		}
		sort.Strings(matches)
		for _, match := range matches {
			relFile, err := filepath.Rel(rootDir, match)
			if err != nil {
				return err
			}
			relFile = filepath.ToSlash(filepath.Clean(relFile))
			if relFile == ManifestFilename || seenFiles[relFile] {
				continue
			}
			seenFiles[relFile] = true

			data, err := os.ReadFile(match)
			if err != nil {
				return fmt.Errorf("reading included manifest %s: %w", relFile, err)
			}
			app, err := parseChildAppManifest(string(data), relFile)
			if err != nil {
				return fmt.Errorf("parsing included manifest %s: %w", relFile, err)
			}
			if existing, dup := m.Apps[app.Name]; dup {
				return fmt.Errorf("duplicate app %q in %s (already defined in %s)", app.Name, relFile, existing.SourceFile)
			}
			m.Apps[app.Name] = app
		}
	}
	return nil
}

func parseChildAppManifest(content, relFile string) (*AppConfig, error) {
	doc, err := ParseTOML(content)
	if err != nil {
		return nil, err
	}
	appSec, ok := doc.Sections["app"]
	if !ok {
		return nil, fmt.Errorf("included manifest must contain an [app] section")
	}
	relDir := filepath.ToSlash(filepath.Dir(relFile))
	if relDir == "" {
		relDir = "."
	}
	name := asString(appSec["name"])
	if name == "" {
		name = filepath.Base(relDir)
	}
	if name == "" || name == "." {
		return nil, fmt.Errorf("[app].name is required")
	}
	app := newAppConfig(name)
	app.Dir = relDir
	app.SourceFile = relFile
	if d := asString(appSec["dir"]); d != "" {
		app.Dir = filepath.ToSlash(filepath.Join(relDir, d))
	}
	if l := asString(appSec["lang"]); l != "" {
		app.Lang = l
	}
	if ws := asStringSlice(appSec["workspace"]); len(ws) > 0 {
		app.Workspace = ws
	}

	for _, eco := range []string{"js", "go", "rust", "native"} {
		sec, ok := doc.Sections["deps."+eco]
		if !ok {
			continue
		}
		for _, k := range sortedKeys(sec) {
			spec, err := parseDepSpec(k, sec[k])
			if err != nil {
				return nil, fmt.Errorf("[deps.%s].%s: %w", eco, k, err)
			}
			app.Deps[eco] = append(app.Deps[eco], spec)
		}
	}
	if tasksSec, ok := doc.Sections["tasks"]; ok {
		for _, k := range sortedKeys(tasksSec) {
			cmd := asString(tasksSec[k])
			if cmd == "" {
				return nil, fmt.Errorf("[tasks].%s: expected non-empty command string", k)
			}
			app.Tasks[k] = cmd
		}
	}
	if bjs, ok := doc.Sections["build.js"]; ok {
		app.Build.JS.Entry = asString(bjs["entry"])
		app.Build.JS.TypeScript = asBool(bjs["typescript"])
		app.Build.JS.OutDir = asString(bjs["out_dir"])
	}
	if bgo, ok := doc.Sections["build.go"]; ok {
		if err := parseGoBuildSection(&app.Build.Go, bgo, "[build.go]"); err != nil {
			return nil, err
		}
	}
	if brs, ok := doc.Sections["build.rust"]; ok {
		app.Build.Rust.Entry = asString(brs["entry"])
		app.Build.Rust.Edition = asString(brs["edition"])
		app.Build.Rust.Output = asString(brs["output"])
		app.Build.Rust.CrateName = asString(brs["crate_name"])
		app.Build.Rust.OptLevel = asString(brs["opt_level"])
	}
	if err := parseOCISections(doc, "oci", &app.OCI); err != nil {
		return nil, err
	}
	if app.Lang == "" {
		app.Lang = inferAppLang(app, appSec)
	}
	if err := applyFlatAppBuildFields(app, appSec, "[app]"); err != nil {
		return nil, err
	}
	return app, nil
}

// IsConfigured reports whether any Go build option is set, enabling Go toolchain
// setup even for library-only Go modules that declare `module` or `dir` without `entry` or `[deps.go]`.
func (g GoBuildConfig) IsConfigured() bool {
	return g.Dir != "" || g.Module != "" || g.Entry != "" || g.Output != "" || g.GenerateVendor ||
		len(g.Tags) > 0 || g.LDFlags != "" || g.CgoEnabled
}

// GoWorkDir returns the root directory of the Go module (projectDir or projectDir/<dir>).
func (m *Manifest) GoWorkDir(projectDir string) string {
	if m != nil && m.Build.Go.Dir != "" && m.Build.Go.Dir != "." {
		return filepath.Join(projectDir, filepath.FromSlash(m.Build.Go.Dir))
	}
	return projectDir
}

// RustWorkDir returns the root directory of the Rust crate/workspace (projectDir or projectDir/<dir>).
func (m *Manifest) RustWorkDir(projectDir string) string {
	if m != nil && m.Build.Rust.Dir != "" && m.Build.Rust.Dir != "." {
		return filepath.Join(projectDir, filepath.FromSlash(m.Build.Rust.Dir))
	}
	return projectDir
}

// JSWorkDir returns the root directory of the JS/TS project (projectDir or projectDir/<dir>).
func (m *Manifest) JSWorkDir(projectDir string) string {
	if m != nil && m.Build.JS.Dir != "" && m.Build.JS.Dir != "." {
		return filepath.Join(projectDir, filepath.FromSlash(m.Build.JS.Dir))
	}
	return projectDir
}

func parseJSBuildSection(dst *JSBuildConfig, sec map[string]any) {
	if d := strings.TrimSpace(asString(sec["dir"])); d != "" {
		dst.Dir = filepath.ToSlash(filepath.Clean(d))
	} else if pj := strings.TrimSpace(asString(sec["package_json"])); pj != "" {
		dir := filepath.ToSlash(filepath.Dir(filepath.Clean(pj)))
		if dir != "." && dir != "" {
			dst.Dir = dir
		}
	}
	if entry := asString(sec["entry"]); entry != "" {
		dst.Entry = entry
	}
	if _, ok := sec["typescript"]; ok {
		dst.TypeScript = asBool(sec["typescript"])
	}
	if outDir := asString(sec["out_dir"]); outDir != "" {
		dst.OutDir = outDir
	}
}

func parseRustBuildSection(dst *RustBuildConfig, sec map[string]any) {
	if d := strings.TrimSpace(asString(sec["dir"])); d != "" {
		dst.Dir = filepath.ToSlash(filepath.Clean(d))
	} else if ct := strings.TrimSpace(asString(sec["cargo_toml"])); ct != "" {
		dir := filepath.ToSlash(filepath.Dir(filepath.Clean(ct)))
		if dir != "." && dir != "" {
			dst.Dir = dir
		}
	}
	if entry := asString(sec["entry"]); entry != "" {
		dst.Entry = entry
	}
	if ed := asString(sec["edition"]); ed != "" {
		dst.Edition = ed
	}
	if out := asString(sec["output"]); out != "" {
		dst.Output = out
	}
	if cn := asString(sec["crate_name"]); cn != "" {
		dst.CrateName = cn
	}
	if opt := asString(sec["opt_level"]); opt != "" {
		dst.OptLevel = opt
	}
}

func parseGoBuildSection(dst *GoBuildConfig, sec map[string]any, sectionLabel string) error {
	if d := strings.TrimSpace(asString(sec["dir"])); d != "" {
		dst.Dir = filepath.ToSlash(filepath.Clean(d))
	} else if gm := strings.TrimSpace(asString(sec["go_mod"])); gm != "" {
		dir := filepath.ToSlash(filepath.Dir(filepath.Clean(gm)))
		if dir != "." && dir != "" {
			dst.Dir = dir
		}
	}
	if mod := asString(sec["module"]); mod != "" {
		dst.Module = mod
	}
	if entry := asString(sec["entry"]); entry != "" {
		dst.Entry = entry
	}
	if out := asString(sec["output"]); out != "" {
		dst.Output = out
	}
	if _, ok := sec["generate_vendor"]; ok {
		dst.GenerateVendor = asBool(sec["generate_vendor"])
	}
	if tags := asStringSlice(sec["tags"]); len(tags) > 0 {
		dst.Tags = tags
	}
	if _, ok := sec["ldflags"]; ok {
		ld, err := parseGoLDFlags(sec["ldflags"], sectionLabel+".ldflags")
		if err != nil {
			return err
		}
		dst.LDFlags = ld
	}
	if _, ok := sec["cgo_enabled"]; ok {
		dst.CgoEnabled = asBool(sec["cgo_enabled"])
	}
	return nil
}

// parseGoLDFlags accepts either a shell-style string (e.g. "-X main.Version=v1")
// or an array of strings (e.g. ["-X", "main.Version=v1"] or ["-X main.Version=v1"])
// and returns a validation error for unsupported TOML types.
func parseGoLDFlags(v any, field string) (string, error) {
	if v == nil {
		return "", nil
	}
	switch t := v.(type) {
	case string:
		return t, nil
	case []any:
		parts := make([]string, 0, len(t))
		for i, item := range t {
			s, ok := item.(string)
			if !ok {
				return "", fmt.Errorf("%s[%d]: expected string, got %T", field, i, item)
			}
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			// Preserve spaces inside a single value argument (e.g. ["-X", "main.Msg=hello world"])
			// while keeping flag+value strings (e.g. ["-X main.Version=v1"]) splittable by SplitShellArgs.
			if !strings.HasPrefix(s, "-") && strings.ContainsAny(s, " \t") {
				s = fmt.Sprintf("%q", s)
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, " "), nil
	case []string:
		parts := make([]string, 0, len(t))
		for _, s := range t {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			if !strings.HasPrefix(s, "-") && strings.ContainsAny(s, " \t") {
				s = fmt.Sprintf("%q", s)
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, " "), nil
	default:
		return "", fmt.Errorf("%s: expected string or array of strings, got %T", field, v)
	}
}

func asStringMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok || len(m) == 0 {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		if s := asString(val); s != "" {
			out[k] = s
		}
	}
	return out
}

func parseOCIEnvValue(val any, ctxLabel string) ([]string, error) {
	if val == nil {
		return nil, nil
	}
	switch v := val.(type) {
	case []any:
		out := make([]string, 0, len(v))
		for i, item := range v {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("%s[%d]: expected string \"KEY=VALUE\", got %T", ctxLabel, i, item)
			}
			out = append(out, s)
		}
		return out, nil
	case []string:
		return append([]string(nil), v...), nil
	case map[string]any:
		keys := make([]string, 0, len(v))
		for k := range v {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]string, 0, len(keys))
		for _, k := range keys {
			s, ok := v[k].(string)
			if !ok {
				return nil, fmt.Errorf("%s.%s: expected string value, got %T", ctxLabel, k, v[k])
			}
			out = append(out, k+"="+s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("%s: expected array of \"KEY=VALUE\" strings or key-value table, got %T", ctxLabel, val)
	}
}

func parseOCISections(doc *Document, prefix string, dst *OCIConfig) error {
	var envList []string
	if sec, ok := doc.Sections[prefix]; ok {
		dst.ImageName = asString(sec["image_name"])
		dst.Tag = asString(sec["tag"])
		dst.Entrypoint = asStringSlice(sec["entrypoint"])
		dst.Cmd = asStringSlice(sec["cmd"])
		if rawEnv, hasEnv := sec["env"]; hasEnv {
			parsedEnv, err := parseOCIEnvValue(rawEnv, fmt.Sprintf("[%s].env", prefix))
			if err != nil {
				return err
			}
			envList = append(envList, parsedEnv...)
		}
		dst.ExposedPorts = asStringSlice(sec["exposed_ports"])
		dst.ExtraPackages = asStringSlice(sec["extra_packages"])
		dst.TargetSystem = asString(sec["target_system"])
		dst.User = asString(sec["user"])
		dst.WorkingDir = asString(sec["working_dir"])
		if lm := asStringMap(sec["labels"]); len(lm) > 0 {
			if dst.Labels == nil {
				dst.Labels = map[string]string{}
			}
			for k, v := range lm {
				dst.Labels[k] = v
			}
		}
		if eb := asStringMap(sec["extra_binaries"]); len(eb) > 0 {
			if dst.ExtraBinaries == nil {
				dst.ExtraBinaries = map[string]string{}
			}
			for k, v := range eb {
				dst.ExtraBinaries[k] = v
			}
		}
	}
	if sec, ok := doc.Sections[prefix+".env"]; ok {
		parsedEnv, err := parseOCIEnvValue(sec, fmt.Sprintf("[%s.env]", prefix))
		if err != nil {
			return err
		}
		envList = append(envList, parsedEnv...)
	}
	if len(envList) > 0 {
		dst.Env = envList
	}
	if sec, ok := doc.Sections[prefix+".labels"]; ok {
		if dst.Labels == nil {
			dst.Labels = map[string]string{}
		}
		for k, v := range sec {
			if s := asString(v); s != "" {
				dst.Labels[k] = s
			}
		}
	}
	if sec, ok := doc.Sections[prefix+".extra_binaries"]; ok {
		if dst.ExtraBinaries == nil {
			dst.ExtraBinaries = map[string]string{}
		}
		for k, v := range sec {
			if s := asString(v); s != "" {
				dst.ExtraBinaries[k] = s
			}
		}
	}
	return nil
}

func ParseManifest(content string) (*Manifest, error) {
	doc, err := ParseTOML(content)
	if err != nil {
		return nil, err
	}
	m := &Manifest{
		Registries: make(map[string]string),
		Deps: map[string][]DepSpec{
			"js":     {},
			"go":     {},
			"rust":   {},
			"native": {},
		},
		Overrides: map[string][]OverrideSpec{
			"js":   {},
			"go":   {},
			"rust": {},
		},
		Apps:  make(map[string]*AppConfig),
		Tasks: make(map[string]string),
	}

	if proj, ok := doc.Sections["project"]; ok {
		m.Project.Name = asString(proj["name"])
		m.Project.Version = asString(proj["version"])
		m.Project.Include = asStringSlice(proj["include"])
	}
	if m.Project.Version == "" {
		m.Project.Version = "0.1.0"
	}

	if reg, ok := doc.Sections["registry"]; ok {
		m.Registry.URL = asString(reg["url"])
	}
	if regs, ok := doc.Sections["registries"]; ok {
		for name, rawVal := range regs {
			url := asString(rawVal)
			if url == "" {
				return nil, fmt.Errorf("[registries].%s: expected non-empty URL string", name)
			}
			m.Registries[name] = url
		}
		if m.Registry.URL == "" && m.Registries["default"] != "" {
			m.Registry.URL = m.Registries["default"]
		}
	}

	if cache, ok := doc.Sections["cache"]; ok {
		m.Cache.Substituters = asStringSlice(cache["substituters"])
		m.Cache.TrustedPublicKeys = asStringSlice(cache["trusted_public_keys"])
		if rawUsePub, exists := cache["use_public_cache"]; exists {
			b := asBool(rawUsePub)
			m.Cache.UsePublicCache = &b
		}
	}
	if lfSec, ok := doc.Sections["lockfile"]; ok {
		if rawStore, exists := lfSec["include_store_paths"]; exists {
			b := asBool(rawStore)
			m.Lockfile.IncludeStorePaths = &b
		}
		if rawDeps, exists := lfSec["include_deps"]; exists {
			b := asBool(rawDeps)
			m.Lockfile.IncludeDeps = &b
		}
	}
	if sec, ok := doc.Sections["security"]; ok {
		m.Security.MinReleaseAge = asString(sec["min_release_age"])
		m.Security.MinReleaseAgeExclude = asStringSlice(sec["min_release_age_exclude"])
	}

	for _, eco := range []string{"js", "go", "rust", "native"} {
		sec, ok := doc.Sections["deps."+eco]
		if !ok {
			continue
		}
		keys := sortedKeys(sec)
		for _, k := range keys {
			spec, err := parseDepSpec(k, sec[k])
			if err != nil {
				return nil, fmt.Errorf("[deps.%s].%s: %w", eco, k, err)
			}
			m.Deps[eco] = append(m.Deps[eco], spec)
		}
	}

	for _, eco := range []string{"js", "go", "rust"} {
		sec, ok := doc.Sections["overrides."+eco]
		if !ok {
			continue
		}
		keys := sortedKeys(sec)
		for _, k := range keys {
			ov, err := parseOverrideSpec(k, sec[k])
			if err != nil {
				return nil, fmt.Errorf("[overrides.%s].%s: %w", eco, k, err)
			}
			m.Overrides[eco] = append(m.Overrides[eco], ov)
		}
	}

	if wsJS, ok := doc.Sections["workspace.js"]; ok {
		for _, pkgName := range sortedKeys(wsJS) {
			mem, err := parseJSWorkspaceMember(pkgName, wsJS[pkgName])
			if err != nil {
				return nil, fmt.Errorf("[workspace.js].%s: %w", pkgName, err)
			}
			m.Workspace.JS = append(m.Workspace.JS, mem)
		}
	}
	if wsGo, ok := doc.Sections["workspace.go"]; ok {
		for _, modPath := range sortedKeys(wsGo) {
			mem, err := parseGoWorkspaceMember(modPath, wsGo[modPath])
			if err != nil {
				return nil, fmt.Errorf("[workspace.go].%s: %w", modPath, err)
			}
			m.Workspace.Go = append(m.Workspace.Go, mem)
		}
	}
	if wsRust, ok := doc.Sections["workspace.rust"]; ok {
		for _, name := range sortedKeys(wsRust) {
			mem, err := parseRustWorkspaceMember(name, wsRust[name])
			if err != nil {
				return nil, fmt.Errorf("[workspace.rust].%s: %w", name, err)
			}
			m.Workspace.Rust = append(m.Workspace.Rust, mem)
		}
	}

	if tcSec, ok := doc.Sections["toolchain"]; ok {
		m.Toolchain.Go = strings.TrimSpace(asString(tcSec["go"]))
		m.Toolchain.Node = strings.TrimSpace(asString(tcSec["node"]))
		if m.Toolchain.Node == "" {
			m.Toolchain.Node = strings.TrimSpace(asString(tcSec["nodejs"]))
		}
		m.Toolchain.TypeScript = strings.TrimSpace(asString(tcSec["typescript"]))
		if m.Toolchain.TypeScript == "" {
			m.Toolchain.TypeScript = strings.TrimSpace(asString(tcSec["ts"]))
		}
		m.Toolchain.Rust = strings.TrimSpace(asString(tcSec["rust"]))
	}

	if jsSec, ok := doc.Sections["js"]; ok {
		parseJSBuildSection(&m.Build.JS, jsSec)
	}
	if bjs, ok := doc.Sections["build.js"]; ok {
		parseJSBuildSection(&m.Build.JS, bjs)
	}
	if goSec, ok := doc.Sections["go"]; ok {
		if err := parseGoBuildSection(&m.Build.Go, goSec, "[go]"); err != nil {
			return nil, err
		}
	}
	if bgo, ok := doc.Sections["build.go"]; ok {
		if err := parseGoBuildSection(&m.Build.Go, bgo, "[build.go]"); err != nil {
			return nil, err
		}
	}
	if rustSec, ok := doc.Sections["rust"]; ok {
		parseRustBuildSection(&m.Build.Rust, rustSec)
	}
	if brs, ok := doc.Sections["build.rust"]; ok {
		parseRustBuildSection(&m.Build.Rust, brs)
	}
	if err := parseOCISections(doc, "oci", &m.OCI); err != nil {
		return nil, err
	}

	if tasksSec, ok := doc.Sections["tasks"]; ok {
		for _, k := range sortedKeys(tasksSec) {
			cmd := asString(tasksSec[k])
			if cmd == "" {
				return nil, fmt.Errorf("[tasks].%s: expected non-empty command string", k)
			}
			m.Tasks[k] = cmd
		}
	}

	// Parse [apps.<name>], [apps.<name>.deps.<eco>], [apps.<name>.build.<eco>], and [apps.<name>.tasks]
	if err := parseAppsSections(doc, m); err != nil {
		return nil, err
	}

	return m, nil
}

func newAppConfig(name string) *AppConfig {
	return &AppConfig{
		Name: name,
		Dir:  ".",
		Deps: map[string][]DepSpec{
			"js":     {},
			"go":     {},
			"rust":   {},
			"native": {},
		},
		Tasks: map[string]string{},
	}
}

func parseAppsSections(doc *Document, m *Manifest) error {
	ensureApp := func(name string) *AppConfig {
		if a, ok := m.Apps[name]; ok {
			return a
		}
		a := newAppConfig(name)
		m.Apps[name] = a
		return a
	}

	// Keep section keys sorted for deterministic error reporting
	secNames := make([]string, 0, len(doc.Sections))
	for sec := range doc.Sections {
		if strings.HasPrefix(sec, "apps.") {
			secNames = append(secNames, sec)
		}
	}
	sort.Strings(secNames)

	// Store raw flat fields per app so we can apply them after deps/lang are known
	flatFields := make(map[string]map[string]any)

	for _, secName := range secNames {
		rest := strings.TrimPrefix(secName, "apps.")
		parts := strings.Split(rest, ".")
		appName := parts[0]
		if appName == "" {
			return fmt.Errorf("[%s]: empty app name", secName)
		}
		app := ensureApp(appName)
		sec := doc.Sections[secName]

		switch len(parts) {
		case 1:
			// [apps.<name>]
			if d := asString(sec["dir"]); d != "" {
				app.Dir = d
			}
			if l := asString(sec["lang"]); l != "" {
				app.Lang = l
			}
			if ws := asStringSlice(sec["workspace"]); len(ws) > 0 {
				app.Workspace = ws
			}
			flatFields[appName] = sec

		case 2:
			switch parts[1] {
			case "tasks":
				for _, k := range sortedKeys(sec) {
					cmd := asString(sec[k])
					if cmd == "" {
						return fmt.Errorf("[%s].%s: expected non-empty command string", secName, k)
					}
					app.Tasks[k] = cmd
				}
			case "oci":
				if err := parseOCISections(doc, "apps."+appName+".oci", &app.OCI); err != nil {
					return err
				}
			default:
				return fmt.Errorf("[%s]: unsupported app subsection %q", secName, parts[1])
			}

		case 3:
			switch parts[1] {
			case "oci":
				if parts[2] == "labels" || parts[2] == "extra_binaries" || parts[2] == "env" {
					if err := parseOCISections(doc, "apps."+appName+".oci", &app.OCI); err != nil {
						return err
					}
				} else {
					return fmt.Errorf("[%s]: unsupported oci subsection %q", secName, parts[2])
				}
			case "deps":
				eco := parts[2]
				switch eco {
				case "js", "go", "rust", "native":
				default:
					return fmt.Errorf("[%s]: unsupported ecosystem %q", secName, eco)
				}
				for _, k := range sortedKeys(sec) {
					spec, err := parseDepSpec(k, sec[k])
					if err != nil {
						return fmt.Errorf("[%s].%s: %w", secName, k, err)
					}
					app.Deps[eco] = append(app.Deps[eco], spec)
				}
			case "build":
				eco := parts[2]
				switch eco {
				case "js":
					app.Build.JS.Entry = asString(sec["entry"])
					app.Build.JS.TypeScript = asBool(sec["typescript"])
					app.Build.JS.OutDir = asString(sec["out_dir"])
				case "go":
					if err := parseGoBuildSection(&app.Build.Go, sec, "["+secName+"]"); err != nil {
						return err
					}
				case "rust":
					app.Build.Rust.Entry = asString(sec["entry"])
					app.Build.Rust.Edition = asString(sec["edition"])
					app.Build.Rust.Output = asString(sec["output"])
					app.Build.Rust.CrateName = asString(sec["crate_name"])
					app.Build.Rust.OptLevel = asString(sec["opt_level"])
				default:
					return fmt.Errorf("[%s]: unsupported build ecosystem %q", secName, eco)
				}
			default:
				return fmt.Errorf("[%s]: unsupported app subsection %q", secName, parts[1])
			}
		default:
			return fmt.Errorf("[%s]: unsupported section nesting under [apps]", secName)
		}
	}

	// Infer app.Lang if omitted and apply flat build fields from [apps.<name>]
	for _, appName := range m.AppNames() {
		app := m.Apps[appName]
		sec := flatFields[appName]
		if app.Lang == "" {
			app.Lang = inferAppLang(app, sec)
		}
		if err := applyFlatAppBuildFields(app, sec, "[apps."+appName+"]"); err != nil {
			return err
		}
	}
	return nil
}

func applyFlatAppBuildFields(app *AppConfig, sec map[string]any, sectionLabel string) error {
	if sec == nil {
		return nil
	}
	switch app.Lang {
	case "js":
		if app.Build.JS.Entry == "" {
			app.Build.JS.Entry = asString(sec["entry"])
		}
		if !app.Build.JS.TypeScript {
			app.Build.JS.TypeScript = asBool(sec["typescript"])
		}
		if app.Build.JS.OutDir == "" {
			app.Build.JS.OutDir = asString(sec["out_dir"])
		}
	case "go":
		if app.Build.Go.Module == "" {
			app.Build.Go.Module = asString(sec["module"])
		}
		if app.Build.Go.Entry == "" {
			app.Build.Go.Entry = asString(sec["entry"])
		}
		if app.Build.Go.Output == "" {
			app.Build.Go.Output = asString(sec["output"])
		}
		if !app.Build.Go.GenerateVendor {
			app.Build.Go.GenerateVendor = asBool(sec["generate_vendor"])
		}
		if len(app.Build.Go.Tags) == 0 {
			app.Build.Go.Tags = asStringSlice(sec["tags"])
		}
		if app.Build.Go.LDFlags == "" {
			ld, err := parseGoLDFlags(sec["ldflags"], sectionLabel+".ldflags")
			if err != nil {
				return err
			}
			app.Build.Go.LDFlags = ld
		}
		if !app.Build.Go.CgoEnabled {
			app.Build.Go.CgoEnabled = asBool(sec["cgo_enabled"])
		}
	case "rust":
		if app.Build.Rust.Entry == "" {
			app.Build.Rust.Entry = asString(sec["entry"])
		}
		if app.Build.Rust.Edition == "" {
			app.Build.Rust.Edition = asString(sec["edition"])
		}
		if app.Build.Rust.Output == "" {
			app.Build.Rust.Output = asString(sec["output"])
		}
		if app.Build.Rust.CrateName == "" {
			app.Build.Rust.CrateName = asString(sec["crate_name"])
		}
		if app.Build.Rust.OptLevel == "" {
			app.Build.Rust.OptLevel = asString(sec["opt_level"])
		}
	}
	return nil
}

func inferAppLang(app *AppConfig, sec map[string]any) string {
	if sec != nil {
		if asString(sec["module"]) != "" {
			return "go"
		}
		if asBool(sec["typescript"]) || asString(sec["out_dir"]) != "" {
			return "js"
		}
		if asString(sec["edition"]) != "" || asString(sec["crate_name"]) != "" || asString(sec["opt_level"]) != "" {
			return "rust"
		}
		entry := asString(sec["entry"])
		if strings.HasSuffix(entry, ".rs") {
			return "rust"
		}
		if strings.HasSuffix(entry, ".ts") || strings.HasSuffix(entry, ".js") || strings.HasSuffix(entry, ".mjs") || strings.HasSuffix(entry, ".cjs") {
			return "js"
		}
		if strings.HasSuffix(entry, ".go") {
			return "go"
		}
	}
	if app.Build.JS.Entry != "" && app.Build.Go.Entry == "" && app.Build.Rust.Entry == "" {
		return "js"
	}
	if app.Build.Go.Entry != "" && app.Build.JS.Entry == "" && app.Build.Rust.Entry == "" {
		return "go"
	}
	if app.Build.Rust.Entry != "" && app.Build.JS.Entry == "" && app.Build.Go.Entry == "" {
		return "rust"
	}
	var depEcos []string
	for _, eco := range []string{"js", "go", "rust"} {
		if len(app.Deps[eco]) > 0 {
			depEcos = append(depEcos, eco)
		}
	}
	if len(depEcos) == 1 {
		return depEcos[0]
	}
	return ""
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func parseDepSpec(key string, val any) (DepSpec, error) {
	switch v := val.(type) {
	case string:
		if v == "*" || v == "" || v == "latest" {
			return DepSpec{Key: key, Package: key}, nil
		}
		// String value names an explicit registry package slot (e.g. ansi = "ansi-colors@2")
		return DepSpec{Key: key, Package: v, Alias: key}, nil
	case map[string]any:
		pkg := asString(v["pkg"])
		if pkg == "" {
			pkg = asString(v["package"])
		}
		if pkg == "" {
			pkg = key
		}
		alias := asString(v["alias"])
		reg := asString(v["registry"])
		p := strings.TrimPrefix(asString(v["path"]), "path:")
		gitURL := asString(v["git"])
		rev := asString(v["rev"])
		ref := asString(v["ref"])
		subdir := asString(v["subdir"])
		subpkgs := asStringSlice(v["subpkgs"])
		if p != "" && gitURL != "" {
			return DepSpec{}, fmt.Errorf("dependency cannot specify both 'path' and 'git'")
		}
		if (p != "" || gitURL != "") && reg != "" {
			return DepSpec{}, fmt.Errorf("private dependency ('path'/'git') cannot also specify 'registry'")
		}
		if (rev != "" || ref != "" || subdir != "") && gitURL == "" {
			return DepSpec{}, fmt.Errorf("'rev', 'ref', and 'subdir' require 'git'")
		}
		return DepSpec{
			Key:      key,
			Package:  pkg,
			Alias:    alias,
			Registry: reg,
			Path:     p,
			Git:      gitURL,
			Rev:      rev,
			Ref:      ref,
			Subdir:   subdir,
			Subpkgs:  subpkgs,
		}, nil
	default:
		return DepSpec{}, fmt.Errorf("expected string or inline table, got %T", val)
	}
}

func parseOverrideSpec(target string, val any) (OverrideSpec, error) {
	switch v := val.(type) {
	case string:
		// Shorthand: `hexutil = "hotfix"` -> take hexutil from named registry "hotfix"
		if strings.HasPrefix(v, ".") || strings.HasPrefix(v, "/") || strings.HasPrefix(v, "path:") {
			return OverrideSpec{Target: target, Path: strings.TrimPrefix(v, "path:")}, nil
		}
		return OverrideSpec{Target: target, Registry: v, Package: target}, nil
	case map[string]any:
		reg := asString(v["registry"])
		pkg := asString(v["pkg"])
		if pkg == "" {
			pkg = asString(v["package"])
		}
		if pkg == "" {
			pkg = target
		}
		p := strings.TrimPrefix(asString(v["path"]), "path:")
		feats := asStringSlice(v["features"])
		if reg == "" && p == "" && len(feats) == 0 {
			return OverrideSpec{}, fmt.Errorf("override must specify 'registry', 'path', or 'features'")
		}
		if reg != "" && p != "" {
			return OverrideSpec{}, fmt.Errorf("override cannot specify both 'registry' and 'path'")
		}
		if p != "" && len(feats) > 0 {
			return OverrideSpec{}, fmt.Errorf("override cannot combine 'path' and 'features' (set features inside package.nix)")
		}
		return OverrideSpec{Target: target, Registry: reg, Package: pkg, Path: p, Features: feats}, nil
	default:
		return OverrideSpec{}, fmt.Errorf("expected string or inline table, got %T", val)
	}
}

// AllRegistries returns the effective map of named registry URLs (always including "default" if configured).
func (m *Manifest) AllRegistries() map[string]string {
	out := make(map[string]string, len(m.Registries)+1)
	for k, v := range m.Registries {
		out[k] = v
	}
	if out["default"] == "" && m.Registry.URL != "" {
		out["default"] = m.Registry.URL
	}
	return out
}

// ResolveNamedRegistryRef resolves a named registry (or "default" if empty) against projectDir.
func (m *Manifest) ResolveNamedRegistryRef(projectDir, name string) (string, error) {
	if name == "" {
		name = "default"
	}
	regs := m.AllRegistries()
	raw, ok := regs[name]
	if !ok || strings.TrimSpace(raw) == "" {
		if name == "default" {
			return "", fmt.Errorf("manifest [registry].url or [registries].default is required")
		}
		return "", fmt.Errorf("unknown registry %q (define it under [registries] in %s)", name, ManifestFilename)
	}
	return resolveFlakeRef(projectDir, raw)
}

// ResolveRegistryRef resolves the default registry reference against projectDir.
func (m *Manifest) ResolveRegistryRef(projectDir string) (string, error) {
	return m.ResolveNamedRegistryRef(projectDir, "default")
}

func resolveFlakeRef(projectDir, url string) (string, error) {
	url = strings.TrimSpace(url)
	if strings.HasPrefix(url, "path:") {
		rawPath := strings.TrimPrefix(url, "path:")
		if !filepath.IsAbs(rawPath) {
			abs, err := filepath.Abs(filepath.Join(projectDir, rawPath))
			if err != nil {
				return "", err
			}
			return "path:" + abs, nil
		}
		return url, nil
	}
	if strings.HasPrefix(url, ".") || strings.HasPrefix(url, "/") {
		abs := url
		if !filepath.IsAbs(url) {
			var err error
			abs, err = filepath.Abs(filepath.Join(projectDir, url))
			if err != nil {
				return "", err
			}
		}
		return "path:" + abs, nil
	}
	return url, nil
}

func (m *Manifest) HasOverrides() bool {
	for _, list := range m.Overrides {
		if len(list) > 0 {
			return true
		}
	}
	return false
}

func (m *Manifest) HasPrivateDeps() bool {
	for _, list := range m.Deps {
		for _, d := range list {
			if d.IsPrivate() {
				return true
			}
		}
	}
	for _, app := range m.Apps {
		for _, list := range app.Deps {
			for _, d := range list {
				if d.IsPrivate() {
					return true
				}
			}
		}
	}
	return false
}

func (m *Manifest) SetRegistry(name, url string) {
	if m.Registries == nil {
		m.Registries = make(map[string]string)
	}
	if name == "default" && len(m.Registries) == 0 {
		m.Registry.URL = url
		return
	}
	if m.Registry.URL != "" && m.Registries["default"] == "" {
		m.Registries["default"] = m.Registry.URL
	}
	m.Registries[name] = url
	if name == "default" {
		m.Registry.URL = url
	}
}

func (m *Manifest) RemoveRegistry(name string) bool {
	if name == "default" {
		return false
	}
	if _, ok := m.Registries[name]; !ok {
		return false
	}
	delete(m.Registries, name)
	return true
}

func (m *Manifest) AddDep(eco, key, pkg, alias string) {
	m.AddDepWithRegistry(eco, key, pkg, alias, "")
}

func (m *Manifest) AddDepWithRegistry(eco, key, pkg, alias, reg string) {
	if pkg == "" {
		pkg = key
	}
	list := m.Deps[eco]
	for i := range list {
		if list[i].Key == key {
			list[i].Package = pkg
			list[i].Alias = alias
			list[i].Registry = reg
			m.Deps[eco] = list
			return
		}
	}
	list = append(list, DepSpec{Key: key, Package: pkg, Alias: alias, Registry: reg})
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	m.Deps[eco] = list
}

func (m *Manifest) RemoveDep(eco, key string) bool {
	list := m.Deps[eco]
	for i := range list {
		if list[i].Key == key || list[i].Package == key {
			m.Deps[eco] = append(list[:i], list[i+1:]...)
			return true
		}
	}
	return false
}

func (m *Manifest) SetOverride(eco string, ov OverrideSpec) {
	if m.Overrides == nil {
		m.Overrides = make(map[string][]OverrideSpec)
	}
	list := m.Overrides[eco]
	for i := range list {
		if list[i].Target == ov.Target {
			list[i] = ov
			m.Overrides[eco] = list
			return
		}
	}
	list = append(list, ov)
	sort.Slice(list, func(i, j int) bool { return list[i].Target < list[j].Target })
	m.Overrides[eco] = list
}

func (m *Manifest) RemoveOverride(eco, target string) bool {
	list := m.Overrides[eco]
	for i := range list {
		if list[i].Target == target {
			m.Overrides[eco] = append(list[:i], list[i+1:]...)
			return true
		}
	}
	return false
}

func parseJSWorkspaceMember(pkgName string, val any) (JSWorkspaceMember, error) {
	switch v := val.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return JSWorkspaceMember{}, fmt.Errorf("expected non-empty package directory path")
		}
		return JSWorkspaceMember{Name: pkgName, Path: v}, nil
	case map[string]any:
		p := asString(v["path"])
		if p == "" {
			return JSWorkspaceMember{}, fmt.Errorf("JS workspace package must specify 'path'")
		}
		ts := asBool(v["typescript"])
		outDir := asString(v["out_dir"])
		if ts && outDir == "" {
			outDir = "dist"
		}
		entry := asString(v["entry"])
		return JSWorkspaceMember{
			Name:       pkgName,
			Path:       p,
			Entry:      entry,
			TypeScript: ts,
			OutDir:     outDir,
			Deps:       asStringSlice(v["deps"]),
			External:   asStringSlice(v["external"]),
		}, nil
	default:
		return JSWorkspaceMember{}, fmt.Errorf("expected string or inline table, got %T", val)
	}
}

func parseGoWorkspaceMember(modPath string, val any) (GoWorkspaceMember, error) {
	switch v := val.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return GoWorkspaceMember{}, fmt.Errorf("expected non-empty directory path")
		}
		return GoWorkspaceMember{Module: modPath, Path: v}, nil
	case map[string]any:
		p := asString(v["path"])
		if p == "" {
			return GoWorkspaceMember{}, fmt.Errorf("workspace member must specify 'path'")
		}
		return GoWorkspaceMember{
			Module:   modPath,
			Path:     p,
			Deps:     asStringSlice(v["deps"]),
			External: asStringSlice(v["external"]),
			Skip:     asStringSlice(v["skip"]),
		}, nil
	default:
		return GoWorkspaceMember{}, fmt.Errorf("expected string or inline table, got %T", val)
	}
}

func parseRustWorkspaceMember(name string, val any) (RustWorkspaceMember, error) {
	switch v := val.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return RustWorkspaceMember{}, fmt.Errorf("expected non-empty crate directory path")
		}
		return RustWorkspaceMember{Name: name, Path: v, Entry: "src/lib.rs", CrateType: "rlib"}, nil
	case map[string]any:
		p := asString(v["path"])
		if p == "" {
			return RustWorkspaceMember{}, fmt.Errorf("workspace crate must specify 'path'")
		}
		entry := asString(v["entry"])
		if entry == "" {
			entry = "src/lib.rs"
		}
		ct := asString(v["crate_type"])
		if ct == "" {
			ct = asString(v["type"])
		}
		if ct == "" {
			ct = "rlib"
		}
		return RustWorkspaceMember{
			Name:      name,
			Path:      p,
			Entry:     entry,
			CrateType: ct,
			Edition:   asString(v["edition"]),
			Deps:      asStringSlice(v["deps"]),
			External:  asStringSlice(v["external"]),
			Features:  asStringSlice(v["features"]),
		}, nil
	default:
		return RustWorkspaceMember{}, fmt.Errorf("expected string or inline table, got %T", val)
	}
}

func (m *Manifest) HasApps() bool {
	return len(m.Apps) > 0
}

func (m *Manifest) AppNames() []string {
	names := make([]string, 0, len(m.Apps))
	for k := range m.Apps {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

func (m *Manifest) GetApp(name string) (*AppConfig, bool) {
	if m.Apps == nil {
		return nil, false
	}
	a, ok := m.Apps[name]
	return a, ok
}

// DetectAppForDir returns the app whose `dir` is the longest directory prefix of cwd
// (ignoring apps with dir == "." so running at the monorepo root stays unscoped).
func (m *Manifest) DetectAppForDir(projectDir, cwd string) string {
	if !m.HasApps() {
		return ""
	}
	absRoot, err := filepath.Abs(projectDir)
	if err != nil {
		return ""
	}
	absCwd, err := filepath.Abs(cwd)
	if err != nil {
		return ""
	}
	relCwd, err := filepath.Rel(absRoot, absCwd)
	if err != nil || relCwd == "." || strings.HasPrefix(relCwd, "..") {
		return ""
	}
	relCwd = filepath.ToSlash(filepath.Clean(relCwd))

	bestName := ""
	bestLen := -1
	for _, name := range m.AppNames() {
		app := m.Apps[name]
		appDir := filepath.ToSlash(filepath.Clean(app.Dir))
		if appDir == "" || appDir == "." {
			continue
		}
		if relCwd == appDir || strings.HasPrefix(relCwd, appDir+"/") {
			if len(appDir) > bestLen {
				bestLen = len(appDir)
				bestName = name
			}
		}
	}
	return bestName
}

// JSWorkspaceForApp returns ONLY the transitive closure of [workspace.js] packages
// required by the given app's `workspace` declarations.
func (m *Manifest) JSWorkspaceForApp(app *AppConfig) ([]JSWorkspaceMember, error) {
	if app == nil {
		return m.Workspace.JS, nil
	}
	if len(app.Workspace) == 0 || len(m.Workspace.JS) == 0 {
		return nil, nil
	}
	byName := make(map[string]JSWorkspaceMember, len(m.Workspace.JS))
	for _, jm := range m.Workspace.JS {
		byName[jm.Name] = jm
	}
	needed := make(map[string]bool)
	var visit func(name string) error
	visit = func(name string) error {
		if needed[name] {
			return nil
		}
		jm, ok := byName[name]
		if !ok {
			return nil
		}
		needed[name] = true
		for _, dep := range jm.Deps {
			if _, ok := byName[dep]; !ok {
				return fmt.Errorf("[workspace.js].%s depends on unknown JS workspace package %q", name, dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range app.Workspace {
		if _, ok := byName[ref]; ok {
			if err := visit(ref); err != nil {
				return nil, err
			}
		} else if app.Lang == "js" {
			return nil, fmt.Errorf("[apps.%s].workspace references unknown JS workspace package %q", app.Name, ref)
		}
	}
	var out []JSWorkspaceMember
	for _, jm := range m.Workspace.JS {
		if needed[jm.Name] {
			out = append(out, jm)
		}
	}
	return out, nil
}

// GoWorkspaceForApp returns ONLY the transitive closure of [workspace.go] modules
// required by the given app's `workspace` declarations.
func (m *Manifest) GoWorkspaceForApp(app *AppConfig) ([]GoWorkspaceMember, error) {
	if app == nil {
		return m.Workspace.Go, nil
	}
	if len(app.Workspace) == 0 || len(m.Workspace.Go) == 0 {
		return nil, nil
	}
	byMod := make(map[string]GoWorkspaceMember, len(m.Workspace.Go))
	for _, gm := range m.Workspace.Go {
		byMod[gm.Module] = gm
	}
	needed := make(map[string]bool)
	var visit func(mod string) error
	visit = func(mod string) error {
		if needed[mod] {
			return nil
		}
		gm, ok := byMod[mod]
		if !ok {
			return nil // might be a Rust workspace crate in a polyglot app
		}
		needed[mod] = true
		for _, dep := range gm.Deps {
			if _, ok := byMod[dep]; !ok {
				return fmt.Errorf("[workspace.go].%s depends on unknown workspace module %q", mod, dep)
			}
			if err := visit(dep); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range app.Workspace {
		if _, ok := byMod[ref]; ok {
			if err := visit(ref); err != nil {
				return nil, err
			}
		} else if app.Lang == "go" {
			return nil, fmt.Errorf("[apps.%s].workspace references unknown Go workspace module %q", app.Name, ref)
		}
	}
	var out []GoWorkspaceMember
	for _, gm := range m.Workspace.Go {
		if needed[gm.Module] {
			out = append(out, gm)
		}
	}
	return out, nil
}

// RustWorkspaceForApp returns ONLY the transitive closure of [workspace.rust] crates
// required by the given app's `workspace` declarations.
func (m *Manifest) RustWorkspaceForApp(app *AppConfig) ([]RustWorkspaceMember, error) {
	if app == nil {
		return m.Workspace.Rust, nil
	}
	if len(app.Workspace) == 0 || len(m.Workspace.Rust) == 0 {
		return nil, nil
	}
	byName := make(map[string]RustWorkspaceMember, len(m.Workspace.Rust))
	for _, rm := range m.Workspace.Rust {
		byName[strings.ReplaceAll(rm.Name, "-", "_")] = rm
	}
	needed := make(map[string]bool)
	var visit func(ident string) error
	visit = func(ident string) error {
		if needed[ident] {
			return nil
		}
		rm, ok := byName[ident]
		if !ok {
			return nil
		}
		needed[ident] = true
		for _, dep := range rm.Deps {
			depIdent := strings.ReplaceAll(dep, "-", "_")
			if _, ok := byName[depIdent]; !ok {
				return fmt.Errorf("[workspace.rust].%s depends on unknown workspace crate %q", rm.Name, dep)
			}
			if err := visit(depIdent); err != nil {
				return err
			}
		}
		return nil
	}
	for _, ref := range app.Workspace {
		ident := strings.ReplaceAll(ref, "-", "_")
		if _, ok := byName[ident]; ok {
			if err := visit(ident); err != nil {
				return nil, err
			}
		} else if app.Lang == "rust" {
			return nil, fmt.Errorf("[apps.%s].workspace references unknown Rust workspace crate %q", app.Name, ref)
		}
	}
	var out []RustWorkspaceMember
	for _, rm := range m.Workspace.Rust {
		if needed[strings.ReplaceAll(rm.Name, "-", "_")] {
			out = append(out, rm)
		}
	}
	return out, nil
}

// ActiveEcosystemsForApp returns the exact minimal ecosystems required by a single app.
func (m *Manifest) ActiveEcosystemsForApp(app *AppConfig) []string {
	has := map[string]bool{}
	if app.Lang == "js" || app.Lang == "go" || app.Lang == "rust" {
		has[app.Lang] = true
	}
	if app.Build.JS.Entry != "" {
		has["js"] = true
	}
	if app.Build.Go.IsConfigured() {
		has["go"] = true
	}
	if app.Build.Rust.Entry != "" {
		has["rust"] = true
	}
	for _, eco := range []string{"js", "go", "rust"} {
		if len(app.Deps[eco]) > 0 {
			has[eco] = true
		}
	}
	if jws, _ := m.JSWorkspaceForApp(app); len(jws) > 0 {
		has["js"] = true
	}
	if gws, _ := m.GoWorkspaceForApp(app); len(gws) > 0 {
		has["go"] = true
	}
	if rws, _ := m.RustWorkspaceForApp(app); len(rws) > 0 {
		has["rust"] = true
	}
	var out []string
	for _, eco := range []string{"js", "go", "rust"} {
		if has[eco] {
			out = append(out, eco)
		}
	}
	return out
}

// EffectiveDepsForApp returns the deduplicated direct dependencies for a single app:
// app's own [apps.<name>.deps.*] + external deps from app's workspace subgraph +
// root shared [deps.<eco>] ONLY for ecosystems active in this app!
func (m *Manifest) EffectiveDepsForApp(app *AppConfig) (map[string][]DepSpec, error) {
	active := make(map[string]bool)
	for _, eco := range m.ActiveEcosystemsForApp(app) {
		active[eco] = true
	}

	out := map[string][]DepSpec{"js": {}, "go": {}, "rust": {}}
	seen := map[string]map[string]bool{"js": {}, "go": {}, "rust": {}}
	addSpec := func(eco string, spec DepSpec) {
		k := spec.Key
		if seen[eco][k] {
			return
		}
		seen[eco][k] = true
		out[eco] = append(out[eco], spec)
	}

	// 1. App-explicit deps (highest precedence)
	for _, eco := range []string{"js", "go", "rust"} {
		for _, d := range app.Deps[eco] {
			addSpec(eco, d)
		}
	}

	// 2. External registry deps declared on this app's workspace modules/crates/packages
	jws, err := m.JSWorkspaceForApp(app)
	if err != nil {
		return nil, err
	}
	for _, jm := range jws {
		for _, ext := range jm.External {
			addSpec("js", DepSpec{Key: ext, Package: ext})
		}
	}
	gws, err := m.GoWorkspaceForApp(app)
	if err != nil {
		return nil, err
	}
	for _, gm := range gws {
		for _, ext := range gm.External {
			addSpec("go", DepSpec{Key: ext, Package: ext})
		}
	}
	rws, err := m.RustWorkspaceForApp(app)
	if err != nil {
		return nil, err
	}
	for _, rm := range rws {
		for _, ext := range rm.External {
			addSpec("rust", DepSpec{Key: ext, Package: ext})
		}
	}

	// 3. Shared root [deps.<eco>] for ecosystems active in this app
	for _, eco := range []string{"js", "go", "rust"} {
		if !active[eco] {
			continue
		}
		for _, d := range m.Deps[eco] {
			addSpec(eco, d)
		}
	}

	for _, eco := range []string{"js", "go", "rust"} {
		sort.Slice(out[eco], func(i, j int) bool { return out[eco][i].Key < out[eco][j].Key })
	}
	return out, nil
}

func (m *Manifest) AddAppDepWithRegistry(appName, eco, key, pkg, alias, reg string) error {
	app, ok := m.GetApp(appName)
	if !ok {
		return fmt.Errorf("unknown app %q in %s (available: %s)", appName, ManifestFilename, strings.Join(m.AppNames(), ", "))
	}
	if pkg == "" {
		pkg = key
	}
	if app.Deps == nil {
		app.Deps = map[string][]DepSpec{"js": {}, "go": {}, "rust": {}, "native": {}}
	}
	list := app.Deps[eco]
	for i := range list {
		if list[i].Key == key {
			list[i].Package = pkg
			list[i].Alias = alias
			list[i].Registry = reg
			app.Deps[eco] = list
			return nil
		}
	}
	list = append(list, DepSpec{Key: key, Package: pkg, Alias: alias, Registry: reg})
	sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
	app.Deps[eco] = list
	return nil
}

func (m *Manifest) RemoveAppDep(appName, eco, key string) (bool, error) {
	app, ok := m.GetApp(appName)
	if !ok {
		return false, fmt.Errorf("unknown app %q in %s", appName, ManifestFilename)
	}
	list := app.Deps[eco]
	for i := range list {
		if list[i].Key == key || list[i].Package == key {
			app.Deps[eco] = append(list[:i], list[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}

func (m *Manifest) ActiveEcosystems() []string {
	has := map[string]bool{}
	for _, eco := range []string{"js", "go", "rust"} {
		if len(m.Deps[eco]) > 0 {
			has[eco] = true
		}
	}
	if m.Build.JS.Entry != "" || len(m.Workspace.JS) > 0 {
		has["js"] = true
	}
	if m.Build.Go.IsConfigured() || len(m.Workspace.Go) > 0 {
		has["go"] = true
	}
	if m.Build.Rust.Entry != "" || len(m.Workspace.Rust) > 0 {
		has["rust"] = true
	}
	for _, name := range m.AppNames() {
		for _, eco := range m.ActiveEcosystemsForApp(m.Apps[name]) {
			has[eco] = true
		}
	}
	var out []string
	for _, eco := range []string{"js", "go", "rust"} {
		if has[eco] {
			out = append(out, eco)
		}
	}
	return out
}

func (m *Manifest) Serialize() string {
	var b strings.Builder
	b.WriteString("[project]\n")
	fmt.Fprintf(&b, "name = %s\n", formatValue(m.Project.Name))
	fmt.Fprintf(&b, "version = %s\n", formatValue(m.Project.Version))
	if len(m.Project.Include) > 0 {
		fmt.Fprintf(&b, "include = %s\n", formatValue(m.Project.Include))
	}

	regs := m.AllRegistries()
	if len(regs) <= 1 {
		b.WriteString("\n[registry]\n")
		fmt.Fprintf(&b, "url = %s\n", formatValue(regs["default"]))
	} else {
		b.WriteString("\n[registries]\n")
		names := make([]string, 0, len(regs))
		for k := range regs {
			names = append(names, k)
		}
		sort.Slice(names, func(i, j int) bool {
			if names[i] == "default" {
				return true
			}
			if names[j] == "default" {
				return false
			}
			return names[i] < names[j]
		})
		for _, name := range names {
			fmt.Fprintf(&b, "%s = %s\n", formatKey(name), formatValue(regs[name]))
		}
	}

	if len(m.Cache.Substituters) > 0 || len(m.Cache.TrustedPublicKeys) > 0 || m.Cache.UsePublicCache != nil {
		b.WriteString("\n[cache]\n")
		if len(m.Cache.Substituters) > 0 {
			fmt.Fprintf(&b, "substituters = %s\n", formatValue(m.Cache.Substituters))
		}
		if len(m.Cache.TrustedPublicKeys) > 0 {
			fmt.Fprintf(&b, "trusted_public_keys = %s\n", formatValue(m.Cache.TrustedPublicKeys))
		}
		if m.Cache.UsePublicCache != nil {
			fmt.Fprintf(&b, "use_public_cache = %t\n", *m.Cache.UsePublicCache)
		}
	}

	if m.Lockfile.IncludeStorePaths != nil || m.Lockfile.IncludeDeps != nil {
		b.WriteString("\n[lockfile]\n")
		if m.Lockfile.IncludeStorePaths != nil {
			fmt.Fprintf(&b, "include_store_paths = %t\n", *m.Lockfile.IncludeStorePaths)
		}
		if m.Lockfile.IncludeDeps != nil {
			fmt.Fprintf(&b, "include_deps = %t\n", *m.Lockfile.IncludeDeps)
		}
	}

	if m.Security.MinReleaseAge != "" || len(m.Security.MinReleaseAgeExclude) > 0 {
		b.WriteString("\n[security]\n")
		if m.Security.MinReleaseAge != "" {
			fmt.Fprintf(&b, "min_release_age = %s\n", formatValue(m.Security.MinReleaseAge))
		}
		if len(m.Security.MinReleaseAgeExclude) > 0 {
			fmt.Fprintf(&b, "min_release_age_exclude = %s\n", formatValue(m.Security.MinReleaseAgeExclude))
		}
	}

	for _, eco := range []string{"js", "go", "rust", "native"} {
		deps := m.Deps[eco]
		if len(deps) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n[deps.%s]\n", eco)
		for _, d := range deps {
			writeDepLine(&b, d)
		}
	}

	for _, eco := range []string{"js", "go", "rust"} {
		ovs := m.Overrides[eco]
		if len(ovs) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n[overrides.%s]\n", eco)
		for _, ov := range ovs {
			tbl := map[string]any{}
			if ov.Path != "" {
				tbl["path"] = ov.Path
			} else {
				if ov.Registry != "" {
					tbl["registry"] = ov.Registry
				}
				if ov.Package != "" && ov.Package != ov.Target {
					tbl["pkg"] = ov.Package
				}
				if len(ov.Features) > 0 {
					tbl["features"] = ov.Features
				}
			}
			fmt.Fprintf(&b, "%s = %s\n", formatKey(ov.Target), formatValue(tbl))
		}
	}

	if len(m.Workspace.JS) > 0 {
		b.WriteString("\n[workspace.js]\n")
		for _, mem := range m.Workspace.JS {
			if !mem.TypeScript && mem.Entry == "" && mem.OutDir == "" && len(mem.Deps) == 0 && len(mem.External) == 0 {
				fmt.Fprintf(&b, "%s = %s\n", formatKey(mem.Name), formatValue(mem.Path))
			} else {
				tbl := map[string]any{"path": mem.Path}
				if mem.TypeScript {
					tbl["typescript"] = true
				}
				if mem.Entry != "" {
					tbl["entry"] = mem.Entry
				}
				if mem.OutDir != "" {
					tbl["out_dir"] = mem.OutDir
				}
				if len(mem.Deps) > 0 {
					tbl["deps"] = mem.Deps
				}
				if len(mem.External) > 0 {
					tbl["external"] = mem.External
				}
				fmt.Fprintf(&b, "%s = %s\n", formatKey(mem.Name), formatValue(tbl))
			}
		}
	}

	if len(m.Workspace.Go) > 0 {
		b.WriteString("\n[workspace.go]\n")
		for _, mem := range m.Workspace.Go {
			if len(mem.Deps) == 0 && len(mem.External) == 0 && len(mem.Skip) == 0 {
				fmt.Fprintf(&b, "%s = %s\n", formatKey(mem.Module), formatValue(mem.Path))
			} else {
				tbl := map[string]any{"path": mem.Path}
				if len(mem.Deps) > 0 {
					tbl["deps"] = mem.Deps
				}
				if len(mem.External) > 0 {
					tbl["external"] = mem.External
				}
				if len(mem.Skip) > 0 {
					tbl["skip"] = mem.Skip
				}
				fmt.Fprintf(&b, "%s = %s\n", formatKey(mem.Module), formatValue(tbl))
			}
		}
	}

	if len(m.Workspace.Rust) > 0 {
		b.WriteString("\n[workspace.rust]\n")
		for _, mem := range m.Workspace.Rust {
			if (mem.Entry == "" || mem.Entry == "src/lib.rs") && (mem.CrateType == "" || mem.CrateType == "rlib") && mem.Edition == "" && len(mem.Deps) == 0 && len(mem.External) == 0 && len(mem.Features) == 0 {
				fmt.Fprintf(&b, "%s = %s\n", formatKey(mem.Name), formatValue(mem.Path))
			} else {
				tbl := map[string]any{"path": mem.Path}
				if mem.Entry != "" && mem.Entry != "src/lib.rs" {
					tbl["entry"] = mem.Entry
				}
				if mem.CrateType != "" && mem.CrateType != "rlib" {
					tbl["crate_type"] = mem.CrateType
				}
				if mem.Edition != "" {
					tbl["edition"] = mem.Edition
				}
				if len(mem.Deps) > 0 {
					tbl["deps"] = mem.Deps
				}
				if len(mem.External) > 0 {
					tbl["external"] = mem.External
				}
				if len(mem.Features) > 0 {
					tbl["features"] = mem.Features
				}
				fmt.Fprintf(&b, "%s = %s\n", formatKey(mem.Name), formatValue(tbl))
			}
		}
	}

	for _, appName := range m.AppNames() {
		app := m.Apps[appName]
		if app.SourceFile != "" {
			continue // Stored in its own included child manifest!
		}
		fmt.Fprintf(&b, "\n[apps.%s]\n", appName)
		writeAppBody(&b, app, true)
		for _, eco := range []string{"js", "go", "rust", "native"} {
			deps := app.Deps[eco]
			if len(deps) == 0 {
				continue
			}
			fmt.Fprintf(&b, "\n[apps.%s.deps.%s]\n", appName, eco)
			for _, d := range deps {
				writeDepLine(&b, d)
			}
		}
		if len(app.Tasks) > 0 {
			fmt.Fprintf(&b, "\n[apps.%s.tasks]\n", appName)
			taskKeys := make([]string, 0, len(app.Tasks))
			for k := range app.Tasks {
				taskKeys = append(taskKeys, k)
			}
			sort.Strings(taskKeys)
			for _, k := range taskKeys {
				fmt.Fprintf(&b, "%s = %s\n", formatKey(k), formatValue(app.Tasks[k]))
			}
		}
		if !app.OCI.IsEmpty() {
			writeOCISection(&b, "apps."+appName+".oci", app.OCI)
		}
	}

	if !m.Toolchain.IsEmpty() {
		b.WriteString("\n[toolchain]\n")
		if m.Toolchain.Go != "" {
			fmt.Fprintf(&b, "go = %s\n", formatValue(m.Toolchain.Go))
		}
		if m.Toolchain.Node != "" {
			fmt.Fprintf(&b, "node = %s\n", formatValue(m.Toolchain.Node))
		}
		if m.Toolchain.TypeScript != "" {
			fmt.Fprintf(&b, "typescript = %s\n", formatValue(m.Toolchain.TypeScript))
		}
		if m.Toolchain.Rust != "" {
			fmt.Fprintf(&b, "rust = %s\n", formatValue(m.Toolchain.Rust))
		}
	}

	if len(m.Tasks) > 0 {
		b.WriteString("\n[tasks]\n")
		taskKeys := make([]string, 0, len(m.Tasks))
		for k := range m.Tasks {
			taskKeys = append(taskKeys, k)
		}
		sort.Strings(taskKeys)
		for _, k := range taskKeys {
			fmt.Fprintf(&b, "%s = %s\n", formatKey(k), formatValue(m.Tasks[k]))
		}
	}

	if m.Build.JS.Dir != "" || m.Build.JS.Entry != "" || m.Build.JS.TypeScript || m.Build.JS.OutDir != "" {
		b.WriteString("\n[build.js]\n")
		if m.Build.JS.Dir != "" {
			fmt.Fprintf(&b, "dir = %s\n", formatValue(m.Build.JS.Dir))
		}
		if m.Build.JS.Entry != "" {
			fmt.Fprintf(&b, "entry = %s\n", formatValue(m.Build.JS.Entry))
		}
		if m.Build.JS.TypeScript {
			fmt.Fprintf(&b, "typescript = true\n")
		}
		if m.Build.JS.OutDir != "" {
			fmt.Fprintf(&b, "out_dir = %s\n", formatValue(m.Build.JS.OutDir))
		}
	}

	if m.Build.Go.Dir != "" || m.Build.Go.Module != "" || m.Build.Go.Entry != "" || m.Build.Go.Output != "" ||
		m.Build.Go.GenerateVendor || len(m.Build.Go.Tags) > 0 || m.Build.Go.LDFlags != "" || m.Build.Go.CgoEnabled {
		b.WriteString("\n[build.go]\n")
		if m.Build.Go.Dir != "" {
			fmt.Fprintf(&b, "dir = %s\n", formatValue(m.Build.Go.Dir))
		}
		if m.Build.Go.Module != "" {
			fmt.Fprintf(&b, "module = %s\n", formatValue(m.Build.Go.Module))
		}
		if m.Build.Go.Entry != "" {
			fmt.Fprintf(&b, "entry = %s\n", formatValue(m.Build.Go.Entry))
		}
		if m.Build.Go.Output != "" {
			fmt.Fprintf(&b, "output = %s\n", formatValue(m.Build.Go.Output))
		}
		if m.Build.Go.GenerateVendor {
			fmt.Fprintf(&b, "generate_vendor = true\n")
		}
		if len(m.Build.Go.Tags) > 0 {
			fmt.Fprintf(&b, "tags = %s\n", formatValue(m.Build.Go.Tags))
		}
		if m.Build.Go.LDFlags != "" {
			fmt.Fprintf(&b, "ldflags = %s\n", formatValue(m.Build.Go.LDFlags))
		}
		if m.Build.Go.CgoEnabled {
			fmt.Fprintf(&b, "cgo_enabled = true\n")
		}
	}

	if !m.OCI.IsEmpty() {
		writeOCISection(&b, "oci", m.OCI)
	}

	if m.Build.Rust.Dir != "" || m.Build.Rust.Entry != "" || m.Build.Rust.Output != "" || m.Build.Rust.Edition != "" || m.Build.Rust.CrateName != "" || m.Build.Rust.OptLevel != "" {
		b.WriteString("\n[build.rust]\n")
		if m.Build.Rust.Dir != "" {
			fmt.Fprintf(&b, "dir = %s\n", formatValue(m.Build.Rust.Dir))
		}
		if m.Build.Rust.Entry != "" {
			fmt.Fprintf(&b, "entry = %s\n", formatValue(m.Build.Rust.Entry))
		}
		if m.Build.Rust.Edition != "" {
			fmt.Fprintf(&b, "edition = %s\n", formatValue(m.Build.Rust.Edition))
		}
		if m.Build.Rust.Output != "" {
			fmt.Fprintf(&b, "output = %s\n", formatValue(m.Build.Rust.Output))
		}
		if m.Build.Rust.CrateName != "" {
			fmt.Fprintf(&b, "crate_name = %s\n", formatValue(m.Build.Rust.CrateName))
		}
		if m.Build.Rust.OptLevel != "" {
			fmt.Fprintf(&b, "opt_level = %s\n", formatValue(m.Build.Rust.OptLevel))
		}
	}

	return b.String()
}

func writeOCISection(b *strings.Builder, section string, oci OCIConfig) {
	fmt.Fprintf(b, "\n[%s]\n", section)
	if oci.ImageName != "" {
		fmt.Fprintf(b, "image_name = %s\n", formatValue(oci.ImageName))
	}
	if oci.Tag != "" {
		fmt.Fprintf(b, "tag = %s\n", formatValue(oci.Tag))
	}
	if len(oci.Entrypoint) > 0 {
		fmt.Fprintf(b, "entrypoint = %s\n", formatValue(oci.Entrypoint))
	}
	if len(oci.Cmd) > 0 {
		fmt.Fprintf(b, "cmd = %s\n", formatValue(oci.Cmd))
	}
	if len(oci.Env) > 0 {
		fmt.Fprintf(b, "env = %s\n", formatValue(oci.Env))
	}
	if len(oci.ExposedPorts) > 0 {
		fmt.Fprintf(b, "exposed_ports = %s\n", formatValue(oci.ExposedPorts))
	}
	if len(oci.ExtraPackages) > 0 {
		fmt.Fprintf(b, "extra_packages = %s\n", formatValue(oci.ExtraPackages))
	}
	if oci.TargetSystem != "" {
		fmt.Fprintf(b, "target_system = %s\n", formatValue(oci.TargetSystem))
	}
	if oci.User != "" {
		fmt.Fprintf(b, "user = %s\n", formatValue(oci.User))
	}
	if oci.WorkingDir != "" {
		fmt.Fprintf(b, "working_dir = %s\n", formatValue(oci.WorkingDir))
	}
	if len(oci.Labels) > 0 {
		fmt.Fprintf(b, "\n[%s.labels]\n", section)
		keys := make([]string, 0, len(oci.Labels))
		for k := range oci.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(b, "%s = %s\n", formatKey(k), formatValue(oci.Labels[k]))
		}
	}
	if len(oci.ExtraBinaries) > 0 {
		fmt.Fprintf(b, "\n[%s.extra_binaries]\n", section)
		keys := make([]string, 0, len(oci.ExtraBinaries))
		for k := range oci.ExtraBinaries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			fmt.Fprintf(b, "%s = %s\n", formatKey(k), formatValue(oci.ExtraBinaries[k]))
		}
	}
}

func writeDepLine(b *strings.Builder, d DepSpec) {
	if !d.IsPrivate() && d.Registry == "" && d.Alias == "" && d.Package == d.Key && len(d.Subpkgs) == 0 {
		fmt.Fprintf(b, "%s = \"*\"\n", formatKey(d.Key))
	} else if !d.IsPrivate() && d.Registry == "" && d.Alias == d.Key && d.Package != d.Key && len(d.Subpkgs) == 0 {
		fmt.Fprintf(b, "%s = %s\n", formatKey(d.Key), formatValue(d.Package))
	} else {
		tbl := map[string]any{}
		if d.Package != d.Key || (!d.IsPrivate() && d.Registry == "" && d.Alias == "" && len(d.Subpkgs) == 0) {
			tbl["pkg"] = d.Package
		}
		if d.Alias != "" {
			tbl["alias"] = d.Alias
		}
		if d.Registry != "" {
			tbl["registry"] = d.Registry
		}
		if d.Path != "" {
			tbl["path"] = d.Path
		}
		if d.Git != "" {
			tbl["git"] = d.Git
		}
		if d.Rev != "" {
			tbl["rev"] = d.Rev
		}
		if d.Ref != "" {
			tbl["ref"] = d.Ref
		}
		if d.Subdir != "" {
			tbl["subdir"] = d.Subdir
		}
		if len(d.Subpkgs) > 0 {
			tbl["subpkgs"] = d.Subpkgs
		}
		fmt.Fprintf(b, "%s = %s\n", formatKey(d.Key), formatValue(tbl))
	}
}

func writeAppBody(b *strings.Builder, app *AppConfig, includeDir bool) {
	if !includeDir {
		fmt.Fprintf(b, "name = %s\n", formatValue(app.Name))
	}
	if app.Lang != "" {
		fmt.Fprintf(b, "lang = %s\n", formatValue(app.Lang))
	}
	if includeDir && app.Dir != "" && app.Dir != "." {
		fmt.Fprintf(b, "dir = %s\n", formatValue(app.Dir))
	}
	if len(app.Workspace) > 0 {
		fmt.Fprintf(b, "workspace = %s\n", formatValue(app.Workspace))
	}
	switch app.Lang {
	case "js":
		if app.Build.JS.Entry != "" {
			fmt.Fprintf(b, "entry = %s\n", formatValue(app.Build.JS.Entry))
		}
		if app.Build.JS.TypeScript {
			fmt.Fprintf(b, "typescript = true\n")
		}
		if app.Build.JS.OutDir != "" {
			fmt.Fprintf(b, "out_dir = %s\n", formatValue(app.Build.JS.OutDir))
		}
	case "go":
		if app.Build.Go.Module != "" {
			fmt.Fprintf(b, "module = %s\n", formatValue(app.Build.Go.Module))
		}
		if app.Build.Go.Entry != "" {
			fmt.Fprintf(b, "entry = %s\n", formatValue(app.Build.Go.Entry))
		}
		if app.Build.Go.Output != "" {
			fmt.Fprintf(b, "output = %s\n", formatValue(app.Build.Go.Output))
		}
		if app.Build.Go.GenerateVendor {
			fmt.Fprintf(b, "generate_vendor = true\n")
		}
		if len(app.Build.Go.Tags) > 0 {
			fmt.Fprintf(b, "tags = %s\n", formatValue(app.Build.Go.Tags))
		}
		if app.Build.Go.LDFlags != "" {
			fmt.Fprintf(b, "ldflags = %s\n", formatValue(app.Build.Go.LDFlags))
		}
		if app.Build.Go.CgoEnabled {
			fmt.Fprintf(b, "cgo_enabled = true\n")
		}
	case "rust":
		if app.Build.Rust.Entry != "" {
			fmt.Fprintf(b, "entry = %s\n", formatValue(app.Build.Rust.Entry))
		}
		if app.Build.Rust.Edition != "" {
			fmt.Fprintf(b, "edition = %s\n", formatValue(app.Build.Rust.Edition))
		}
		if app.Build.Rust.Output != "" {
			fmt.Fprintf(b, "output = %s\n", formatValue(app.Build.Rust.Output))
		}
		if app.Build.Rust.CrateName != "" {
			fmt.Fprintf(b, "crate_name = %s\n", formatValue(app.Build.Rust.CrateName))
		}
		if app.Build.Rust.OptLevel != "" {
			fmt.Fprintf(b, "opt_level = %s\n", formatValue(app.Build.Rust.OptLevel))
		}
	}
}

func serializeChildApp(app *AppConfig) string {
	var b strings.Builder
	b.WriteString("[app]\n")
	writeAppBody(&b, app, false)
	for _, eco := range []string{"js", "go", "rust", "native"} {
		deps := app.Deps[eco]
		if len(deps) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n[deps.%s]\n", eco)
		for _, d := range deps {
			writeDepLine(&b, d)
		}
	}
	if len(app.Tasks) > 0 {
		b.WriteString("\n[tasks]\n")
		taskKeys := make([]string, 0, len(app.Tasks))
		for k := range app.Tasks {
			taskKeys = append(taskKeys, k)
		}
		sort.Strings(taskKeys)
		for _, k := range taskKeys {
			fmt.Fprintf(&b, "%s = %s\n", formatKey(k), formatValue(app.Tasks[k]))
		}
	}
	return b.String()
}

func (m *Manifest) Save(dir string) error {
	p := filepath.Join(dir, ManifestFilename)
	if err := os.WriteFile(p, []byte(m.Serialize()), 0o644); err != nil {
		return err
	}
	// Save any included split child manifests back to their own files!
	for _, name := range m.AppNames() {
		app := m.Apps[name]
		if app.SourceFile == "" {
			continue
		}
		childPath := filepath.Join(dir, filepath.FromSlash(app.SourceFile))
		if err := os.WriteFile(childPath, []byte(serializeChildApp(app)), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func asBool(v any) bool {
	if b, ok := v.(bool); ok {
		return b
	}
	return false
}

func asStringSlice(v any) []string {
	if s, ok := v.([]string); ok {
		return s
	}
	return nil
}

// ParseAgeDuration parses human-readable release-age durations such as:
// "5d", "2w", "72h", "1d12h", "30m", "0", "0d", "off", "false", or "" (defaults to 5d).
func ParseAgeDuration(raw string) (time.Duration, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return DefaultMinReleaseAge, nil
	}
	switch s {
	case "0", "0s", "0m", "0h", "0d", "0w", "off", "none", "false", "disabled":
		return 0, nil
	}
	if strings.HasPrefix(s, "-") {
		return 0, fmt.Errorf("min_release_age %q cannot be negative", raw)
	}
	var total time.Duration
	rest := s
	for len(rest) > 0 {
		i := 0
		for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
			i++
		}
		if i == 0 || i == len(rest) {
			return 0, fmt.Errorf("invalid duration %q (examples: \"5d\", \"72h\", \"1d12h\", \"0\")", raw)
		}
		n, err := strconv.ParseInt(rest[:i], 10, 64)
		if err != nil || n < 0 {
			return 0, fmt.Errorf("invalid duration %q", raw)
		}
		unitEnd := i
		for unitEnd < len(rest) && rest[unitEnd] >= 'a' && rest[unitEnd] <= 'z' {
			unitEnd++
		}
		unit := rest[i:unitEnd]
		var mult time.Duration
		switch unit {
		case "s", "sec", "secs":
			mult = time.Second
		case "m", "min", "mins":
			mult = time.Minute
		case "h", "hr", "hrs":
			mult = time.Hour
		case "d", "day", "days":
			mult = 24 * time.Hour
		case "w", "wk", "wks", "week", "weeks":
			mult = 7 * 24 * time.Hour
		default:
			return 0, fmt.Errorf("unknown duration unit %q in %q (supported: s, m, h, d, w)", unit, raw)
		}
		total += time.Duration(n) * mult
		rest = rest[unitEnd:]
	}
	return total, nil
}

// EffectiveMinReleaseAge resolves the active minimum release age policy with clear precedence:
//   1. --ignore-min-age CLI flag (-> 0)
//   2. --min-age CLI flag
//   3. [security].min_release_age in nixpm.toml
//   4. NIXPM_MIN_RELEASE_AGE environment variable
//   5. Default: 5d (120h)
func (s SecurityConfig) EffectiveMinReleaseAge(cliOverride string, ignoreFlag bool) (time.Duration, string, error) {
	if ignoreFlag {
		return 0, "0 (--ignore-min-age)", nil
	}
	if strings.TrimSpace(cliOverride) != "" {
		d, err := ParseAgeDuration(cliOverride)
		return d, strings.TrimSpace(cliOverride), err
	}
	if strings.TrimSpace(s.MinReleaseAge) != "" {
		d, err := ParseAgeDuration(s.MinReleaseAge)
		return d, strings.TrimSpace(s.MinReleaseAge), err
	}
	if envVal := strings.TrimSpace(os.Getenv("NIXPM_MIN_RELEASE_AGE")); envVal != "" {
		d, err := ParseAgeDuration(envVal)
		return d, envVal, err
	}
	return DefaultMinReleaseAge, DefaultMinReleaseAgeOp, nil
}

// IsExcludedFromMinAge reports whether eco/name@version is explicitly exempted under
// [security].min_release_age_exclude (matches "eco/name", "eco/name@version", or "name").
func (s SecurityConfig) IsExcludedFromMinAge(eco, name, version string) bool {
	full := eco + "/" + name
	fullVer := full + "@" + version
	for _, ex := range s.MinReleaseAgeExclude {
		ex = strings.TrimSpace(ex)
		if ex == full || ex == fullVer || ex == name || ex == "*" {
			return true
		}
	}
	return false
}
