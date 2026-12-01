package manifest

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const ManifestFilename = "nixpm.toml"

type ProjectConfig struct {
	Name    string
	Version string
}

type RegistryConfig struct {
	URL string
}

type CacheConfig struct {
	Substituters      []string
	TrustedPublicKeys []string
}

type DepSpec struct {
	// Key in nixpm.toml (defaults to Package name if not aliased)
	Key string
	// Registry package attribute name (e.g., "ansi-colors_2", "slugify")
	Package string
	// Optional local alias override (e.g., "ansi-colors", "my_slug")
	Alias string
	// Optional named registry pin from [registries] (defaults to "default")
	Registry string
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
	Entry      string
	TypeScript bool
	OutDir     string
}

type GoBuildConfig struct {
	Module         string
	Entry          string
	Output         string
	GenerateVendor bool
}

type RustBuildConfig struct {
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

// GoWorkspaceMember describes a local Go submodule in a monorepo under [workspace.go].
type GoWorkspaceMember struct {
	Module string   // Go import path (e.g. "github.com/myorg/repo/public")
	Path   string   // Relative directory path (e.g. "public")
	Deps   []string // Optional explicit workspace module dependencies
	Skip   []string // Optional relative subdirs to skip
}

// RustWorkspaceMember describes a local Rust library/proc-macro crate under [workspace.rust].
type RustWorkspaceMember struct {
	Name      string   // Crate name (hyphens normalized to underscores at compile time)
	Path      string   // Relative directory path (e.g. "crates/math")
	Entry     string   // Relative entry file inside Path (default "src/lib.rs")
	CrateType string   // "rlib" (default) or "proc-macro"
	Edition   string   // Rust edition (defaults to [build.rust].edition or "2021")
	Deps      []string // Sibling workspace crate names this crate depends on
	Features  []string // Optional cargo features to enable
}

type WorkspaceConfig struct {
	Go   []GoWorkspaceMember
	Rust []RustWorkspaceMember
}

type Manifest struct {
	Project    ProjectConfig
	Registry   RegistryConfig            // backwards-compatible single [registry] url
	Registries map[string]string         // named multi-snapshot pins under [registries]
	Cache      CacheConfig
	Deps       map[string][]DepSpec      // ecosystem -> sorted list of DepSpec
	Overrides  map[string][]OverrideSpec // ecosystem -> sorted list of OverrideSpec
	Workspace  WorkspaceConfig           // local monorepo submodules/crates
	Build      BuildConfig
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
	}
}

func Load(dir string) (*Manifest, error) {
	p := filepath.Join(dir, ManifestFilename)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", p, err)
	}
	return ParseManifest(string(data))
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
	}

	if proj, ok := doc.Sections["project"]; ok {
		m.Project.Name = asString(proj["name"])
		m.Project.Version = asString(proj["version"])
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

	if bjs, ok := doc.Sections["build.js"]; ok {
		m.Build.JS.Entry = asString(bjs["entry"])
		m.Build.JS.TypeScript = asBool(bjs["typescript"])
		m.Build.JS.OutDir = asString(bjs["out_dir"])
	}
	if bgo, ok := doc.Sections["build.go"]; ok {
		m.Build.Go.Module = asString(bgo["module"])
		m.Build.Go.Entry = asString(bgo["entry"])
		m.Build.Go.Output = asString(bgo["output"])
		m.Build.Go.GenerateVendor = asBool(bgo["generate_vendor"])
	}
	if brs, ok := doc.Sections["build.rust"]; ok {
		m.Build.Rust.Entry = asString(brs["entry"])
		m.Build.Rust.Edition = asString(brs["edition"])
		m.Build.Rust.Output = asString(brs["output"])
		m.Build.Rust.CrateName = asString(brs["crate_name"])
		m.Build.Rust.OptLevel = asString(brs["opt_level"])
	}

	return m, nil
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
		// String value names an explicit registry package slot (e.g. ansi = "ansi-colors_2")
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
		return DepSpec{Key: key, Package: pkg, Alias: alias, Registry: reg}, nil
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
			Module: modPath,
			Path:   p,
			Deps:   asStringSlice(v["deps"]),
			Skip:   asStringSlice(v["skip"]),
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
			Features:  asStringSlice(v["features"]),
		}, nil
	default:
		return RustWorkspaceMember{}, fmt.Errorf("expected string or inline table, got %T", val)
	}
}

func (m *Manifest) ActiveEcosystems() []string {
	var out []string
	for _, eco := range []string{"js", "go", "rust"} {
		if len(m.Deps[eco]) > 0 {
			out = append(out, eco)
			continue
		}
		if eco == "js" && m.Build.JS.Entry != "" {
			out = append(out, eco)
		} else if eco == "go" && (m.Build.Go.Entry != "" || len(m.Workspace.Go) > 0) {
			out = append(out, eco)
		} else if eco == "rust" && (m.Build.Rust.Entry != "" || len(m.Workspace.Rust) > 0) {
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

	if len(m.Cache.Substituters) > 0 || len(m.Cache.TrustedPublicKeys) > 0 {
		b.WriteString("\n[cache]\n")
		if len(m.Cache.Substituters) > 0 {
			fmt.Fprintf(&b, "substituters = %s\n", formatValue(m.Cache.Substituters))
		}
		if len(m.Cache.TrustedPublicKeys) > 0 {
			fmt.Fprintf(&b, "trusted_public_keys = %s\n", formatValue(m.Cache.TrustedPublicKeys))
		}
	}

	for _, eco := range []string{"js", "go", "rust", "native"} {
		deps := m.Deps[eco]
		if len(deps) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n[deps.%s]\n", eco)
		for _, d := range deps {
			if d.Registry == "" && d.Alias == "" && d.Package == d.Key {
				fmt.Fprintf(&b, "%s = \"*\"\n", formatKey(d.Key))
			} else if d.Registry == "" && d.Alias == d.Key && d.Package != d.Key {
				fmt.Fprintf(&b, "%s = %s\n", formatKey(d.Key), formatValue(d.Package))
			} else {
				tbl := map[string]any{}
				if d.Package != d.Key || (d.Registry == "" && d.Alias == "") {
					tbl["pkg"] = d.Package
				}
				if d.Alias != "" {
					tbl["alias"] = d.Alias
				}
				if d.Registry != "" {
					tbl["registry"] = d.Registry
				}
				fmt.Fprintf(&b, "%s = %s\n", formatKey(d.Key), formatValue(tbl))
			}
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

	if len(m.Workspace.Go) > 0 {
		b.WriteString("\n[workspace.go]\n")
		for _, mem := range m.Workspace.Go {
			if len(mem.Deps) == 0 && len(mem.Skip) == 0 {
				fmt.Fprintf(&b, "%s = %s\n", formatKey(mem.Module), formatValue(mem.Path))
			} else {
				tbl := map[string]any{"path": mem.Path}
				if len(mem.Deps) > 0 {
					tbl["deps"] = mem.Deps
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
			if (mem.Entry == "" || mem.Entry == "src/lib.rs") && (mem.CrateType == "" || mem.CrateType == "rlib") && mem.Edition == "" && len(mem.Deps) == 0 && len(mem.Features) == 0 {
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
				if len(mem.Features) > 0 {
					tbl["features"] = mem.Features
				}
				fmt.Fprintf(&b, "%s = %s\n", formatKey(mem.Name), formatValue(tbl))
			}
		}
	}

	if m.Build.JS.Entry != "" || m.Build.JS.TypeScript || m.Build.JS.OutDir != "" {
		b.WriteString("\n[build.js]\n")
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

	if m.Build.Go.Module != "" || m.Build.Go.Entry != "" || m.Build.Go.Output != "" {
		b.WriteString("\n[build.go]\n")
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
	}

	if m.Build.Rust.Entry != "" || m.Build.Rust.Output != "" || m.Build.Rust.Edition != "" {
		b.WriteString("\n[build.rust]\n")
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

func (m *Manifest) Save(dir string) error {
	p := filepath.Join(dir, ManifestFilename)
	return os.WriteFile(p, []byte(m.Serialize()), 0o644)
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
