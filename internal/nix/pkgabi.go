package nix

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

const PkgABISchema = "nixpm.pkg/v1"

// PkgManifest represents Universal Package ABI v1 ($out/nixpm-pkg.json)
// emitted identically by EVERY language ecosystem builder in nixpm-registry.
type PkgManifest struct {
	Schema            string         `json:"schema"`
	ID                string         `json:"id"`
	Ecosystem         string         `json:"ecosystem"`
	Name              string         `json:"name"`
	Version           string         `json:"version"`
	StorePath         string         `json:"storePath"`
	Toolchain         map[string]any `json:"toolchain"`
	Artifacts         PkgArtifacts   `json:"artifacts"`
	EcosystemMeta     map[string]any `json:"ecosystemMeta"`
	Deps              []PkgDepRef    `json:"deps"`
	TransitiveClosure []string       `json:"transitiveClosure"`
	NativeDeps        []NativeDepRef `json:"nativeDeps"`
	Meta              PkgMeta        `json:"meta"`
}

type PkgArtifacts struct {
	Lib      string            `json:"lib"`
	Entry    string            `json:"entry"`
	Meta     string            `json:"meta,omitempty"`
	Types    string            `json:"types,omitempty"`
	Binaries map[string]string `json:"binaries,omitempty"`
}

type PkgDepRef struct {
	Name      string `json:"name"`
	ID        string `json:"id"`
	StorePath string `json:"storePath"`
	Alias     string `json:"alias"`
}

type NativeDepRef struct {
	Name      string `json:"name"`
	StorePath string `json:"storePath"`
	LibDir    string `json:"libDir,omitempty"`
}

type PkgMeta struct {
	Description string   `json:"description,omitempty"`
	License     string   `json:"license,omitempty"`
	PublishedAt int64    `json:"publishedAt,omitempty"`
	Deprecated  string   `json:"deprecated,omitempty"`
	Insecure    []string `json:"insecure,omitempty"`
}

func LoadPkgManifest(storePath string) (*PkgManifest, error) {
	p := filepath.Join(storePath, "nixpm-pkg.json")
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", p, err)
	}
	var m PkgManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", p, err)
	}
	if m.Schema != PkgABISchema {
		return nil, fmt.Errorf("%s: unsupported package ABI schema %q (expected %q)", p, m.Schema, PkgABISchema)
	}
	if m.StorePath == "" {
		m.StorePath = storePath
	}
	return &m, nil
}

func (m *PkgManifest) MetaString(key string) string {
	if v, ok := m.EcosystemMeta[key].(string); ok {
		return v
	}
	return ""
}

func (m *PkgManifest) MetaBool(key string) bool {
	if v, ok := m.EcosystemMeta[key].(bool); ok {
		return v
	}
	return false
}

func (m *PkgManifest) MetaStringSlice(key string) []string {
	raw, ok := m.EcosystemMeta[key].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func (m *PkgManifest) ToolchainString(key string) string {
	if v, ok := m.Toolchain[key].(string); ok {
		return v
	}
	return ""
}

// ResolvedGraph holds the full deduplicated direct + transitive package DAG
// loaded purely from /nix/store/.../nixpm-pkg.json manifests.
type ResolvedGraph struct {
	Direct   []DirectSelection
	ByPath   map[string]*PkgManifest
	Ordered  []*PkgManifest // deterministic order
}

type DirectSelection struct {
	Ecosystem string
	Alias     string // optional override from nixpm.toml
	Manifest  *PkgManifest
}

func LoadGraph(directs []DirectSelection) (*ResolvedGraph, error) {
	g := &ResolvedGraph{
		Direct: directs,
		ByPath: make(map[string]*PkgManifest),
	}

	var queue []string
	for _, d := range directs {
		if _, exists := g.ByPath[d.Manifest.StorePath]; !exists {
			g.ByPath[d.Manifest.StorePath] = d.Manifest
			queue = append(queue, d.Manifest.TransitiveClosure...)
		}
	}

	for len(queue) > 0 {
		sp := queue[0]
		queue = queue[1:]
		if _, exists := g.ByPath[sp]; exists {
			continue
		}
		pm, err := LoadPkgManifest(sp)
		if err != nil {
			return nil, fmt.Errorf("loading transitive dep %s: %w", sp, err)
		}
		g.ByPath[sp] = pm
		queue = append(queue, pm.TransitiveClosure...)
	}

	for _, pm := range g.ByPath {
		g.Ordered = append(g.Ordered, pm)
	}
	sort.Slice(g.Ordered, func(i, j int) bool {
		if g.Ordered[i].Ecosystem != g.Ordered[j].Ecosystem {
			return g.Ordered[i].Ecosystem < g.Ordered[j].Ecosystem
		}
		if g.Ordered[i].Name != g.Ordered[j].Name {
			return g.Ordered[i].Name < g.Ordered[j].Name
		}
		return g.Ordered[i].StorePath < g.Ordered[j].StorePath
	})

	return g, nil
}
