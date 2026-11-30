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

type Manifest struct {
	Project  ProjectConfig
	Registry RegistryConfig
	Cache    CacheConfig
	Deps     map[string][]DepSpec // ecosystem -> sorted list of DepSpec
	Build    BuildConfig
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
		Deps: map[string][]DepSpec{
			"js":     {},
			"go":     {},
			"rust":   {},
			"native": {},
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
		Deps: map[string][]DepSpec{
			"js":     {},
			"go":     {},
			"rust":   {},
			"native": {},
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

	if cache, ok := doc.Sections["cache"]; ok {
		m.Cache.Substituters = asStringSlice(cache["substituters"])
		m.Cache.TrustedPublicKeys = asStringSlice(cache["trusted_public_keys"])
	}

	for _, eco := range []string{"js", "go", "rust", "native"} {
		sec, ok := doc.Sections["deps."+eco]
		if !ok {
			continue
		}
		keys := make([]string, 0, len(sec))
		for k := range sec {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			spec, err := parseDepSpec(k, sec[k])
			if err != nil {
				return nil, fmt.Errorf("[deps.%s].%s: %w", eco, k, err)
			}
			m.Deps[eco] = append(m.Deps[eco], spec)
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
		return DepSpec{Key: key, Package: pkg, Alias: alias}, nil
	default:
		return DepSpec{}, fmt.Errorf("expected string or inline table, got %T", val)
	}
}

// ResolveRegistryRef resolves relative `path:` registry references against projectDir.
func (m *Manifest) ResolveRegistryRef(projectDir string) (string, error) {
	url := strings.TrimSpace(m.Registry.URL)
	if url == "" {
		return "", fmt.Errorf("manifest [registry].url is required")
	}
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

func (m *Manifest) AddDep(eco, key, pkg, alias string) {
	if pkg == "" {
		pkg = key
	}
	list := m.Deps[eco]
	for i := range list {
		if list[i].Key == key {
			list[i].Package = pkg
			list[i].Alias = alias
			m.Deps[eco] = list
			return
		}
	}
	list = append(list, DepSpec{Key: key, Package: pkg, Alias: alias})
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

func (m *Manifest) ActiveEcosystems() []string {
	var out []string
	for _, eco := range []string{"js", "go", "rust"} {
		if len(m.Deps[eco]) > 0 {
			out = append(out, eco)
			continue
		}
		if eco == "js" && m.Build.JS.Entry != "" {
			out = append(out, eco)
		} else if eco == "go" && m.Build.Go.Entry != "" {
			out = append(out, eco)
		} else if eco == "rust" && m.Build.Rust.Entry != "" {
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

	b.WriteString("\n[registry]\n")
	fmt.Fprintf(&b, "url = %s\n", formatValue(m.Registry.URL))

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
			if d.Alias == "" && d.Package == d.Key {
				fmt.Fprintf(&b, "%s = \"*\"\n", formatKey(d.Key))
			} else if d.Alias == d.Key && d.Package != d.Key {
				fmt.Fprintf(&b, "%s = %s\n", formatKey(d.Key), formatValue(d.Package))
			} else {
				tbl := map[string]any{"pkg": d.Package}
				if d.Alias != "" {
					tbl["alias"] = d.Alias
				}
				fmt.Fprintf(&b, "%s = %s\n", formatKey(d.Key), formatValue(tbl))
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
