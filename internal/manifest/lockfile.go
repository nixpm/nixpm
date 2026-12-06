package manifest

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
)

const (
	LockfileFilename = "nixpm.lock"
	LockfileSchema   = "nixpm.lock/v2"
)

type LockedRegistry struct {
	URL          string `json:"url"`
	LockedURL    string `json:"lockedUrl,omitempty"`
	Rev          string `json:"rev,omitempty"`
	NarHash      string `json:"narHash,omitempty"`
	LastModified int64  `json:"lastModified,omitempty"`
}

type LockedOverride struct {
	Ecosystem      string   `json:"ecosystem"`
	Target         string   `json:"target"`
	SourceRegistry string   `json:"sourceRegistry,omitempty"`
	SourcePackage  string   `json:"sourcePackage,omitempty"`
	SourcePath     string   `json:"sourcePath,omitempty"`
	Features       []string `json:"features,omitempty"`
}

type LockedToolchains struct {
	NodeJS           string `json:"nodejs,omitempty"`
	TypeScript       string `json:"typescript,omitempty"`
	Go               string `json:"go,omitempty"`
	GoStdlibCache    string `json:"goStdlibCache,omitempty"`
	GoStdlibCacheCgo string `json:"goStdlibCacheCgo,omitempty"`
	GoCompile        string `json:"goCompile,omitempty"`
	GoCC             string `json:"goCC,omitempty"`
	Rustc            string `json:"rustc,omitempty"`
	LinkerCC         string `json:"linkerCC,omitempty"`
	LinkerMold       string `json:"linkerMold,omitempty"`
}

func (t LockedToolchains) MergeFrom(other LockedToolchains) LockedToolchains {
	if t.NodeJS == "" {
		t.NodeJS = other.NodeJS
	}
	if t.TypeScript == "" {
		t.TypeScript = other.TypeScript
	}
	if t.Go == "" {
		t.Go = other.Go
	}
	if t.GoStdlibCache == "" {
		t.GoStdlibCache = other.GoStdlibCache
	}
	if t.GoStdlibCacheCgo == "" {
		t.GoStdlibCacheCgo = other.GoStdlibCacheCgo
	}
	if t.GoCompile == "" {
		t.GoCompile = other.GoCompile
	}
	if t.GoCC == "" {
		t.GoCC = other.GoCC
	}
	if t.Rustc == "" {
		t.Rustc = other.Rustc
	}
	if t.LinkerCC == "" {
		t.LinkerCC = other.LinkerCC
	}
	if t.LinkerMold == "" {
		t.LinkerMold = other.LinkerMold
	}
	return t
}

func (t LockedToolchains) AllPaths() []string {
	var out []string
	for _, p := range []string{
		t.NodeJS,
		t.TypeScript,
		t.Go,
		t.GoStdlibCache,
		t.GoStdlibCacheCgo,
		t.GoCompile,
		t.GoCC,
		t.Rustc,
		t.LinkerCC,
		t.LinkerMold,
	} {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

type LockedPlatformArtifact struct {
	StorePath string `json:"storePath"`
	SrcPath   string `json:"srcPath,omitempty"`
	TypesPath string `json:"typesPath,omitempty"`
	NarHash   string `json:"narHash,omitempty"`
	NarSize   int64  `json:"narSize,omitempty"`
}

type LockedPackage struct {
	ID         string                            `json:"id"`
	Ecosystem  string                            `json:"ecosystem"`
	Name       string                            `json:"name"`
	Version    string                            `json:"version"`
	Direct     bool                              `json:"direct"`
	Alias      string                            `json:"alias,omitempty"`
	Registry   string                            `json:"registry,omitempty"`
	Overridden bool                              `json:"overridden,omitempty"`
	Deps       []string                          `json:"deps,omitempty"`
	Platforms  map[string]LockedPlatformArtifact `json:"platforms"`
}

func (lp LockedPackage) ArtifactFor(system string) (LockedPlatformArtifact, bool) {
	if lp.Platforms == nil {
		return LockedPlatformArtifact{}, false
	}
	art, ok := lp.Platforms[system]
	return art, ok && art.StorePath != ""
}

func (lp LockedPackage) StorePathFor(system string) string {
	if art, ok := lp.ArtifactFor(system); ok {
		return art.StorePath
	}
	return ""
}

func (lp LockedPackage) SrcPathFor(system string) string {
	if art, ok := lp.ArtifactFor(system); ok {
		return art.SrcPath
	}
	return ""
}

func (lp LockedPackage) TypesPathFor(system string) string {
	if art, ok := lp.ArtifactFor(system); ok {
		return art.TypesPath
	}
	return ""
}

type LockedAppDirect struct {
	ID        string `json:"id"`
	Ecosystem string `json:"ecosystem"`
	Alias     string `json:"alias,omitempty"`
}

type LockedApp struct {
	Name       string            `json:"name"`
	Dir        string            `json:"dir,omitempty"`
	Ecosystems []string          `json:"ecosystems"`
	Directs    []LockedAppDirect `json:"directs"`
	PackageIDs []string          `json:"packageIds"`
}

type Lockfile struct {
	Schema     string                      `json:"schema"`
	Registry   LockedRegistry              `json:"registry"`
	Registries map[string]LockedRegistry   `json:"registries,omitempty"`
	Overrides  []LockedOverride            `json:"overrides,omitempty"`
	Toolchains map[string]LockedToolchains `json:"toolchains"`
	Packages   []LockedPackage             `json:"packages"`
	Apps       map[string]LockedApp        `json:"apps,omitempty"`
}

func (lf *Lockfile) Systems() []string {
	seen := make(map[string]bool)
	for s := range lf.Toolchains {
		seen[s] = true
	}
	for _, p := range lf.Packages {
		for s := range p.Platforms {
			seen[s] = true
		}
	}
	out := make([]string, 0, len(seen))
	for s := range seen {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

func (lf *Lockfile) HasSystem(system string) bool {
	if lf == nil || system == "" {
		return false
	}
	if _, ok := lf.Toolchains[system]; ok {
		return true
	}
	if len(lf.Packages) > 0 {
		for _, p := range lf.Packages {
			if p.StorePathFor(system) == "" {
				return false
			}
		}
		return true
	}
	return false
}

func (lf *Lockfile) DefaultSystem() string {
	syss := lf.Systems()
	if len(syss) == 0 {
		return ""
	}
	return syss[0]
}

func (lf *Lockfile) ToolchainsFor(system string) LockedToolchains {
	if lf == nil || lf.Toolchains == nil {
		return LockedToolchains{}
	}
	return lf.Toolchains[system]
}

func (lf *Lockfile) SetToolchains(system string, tc LockedToolchains) {
	if lf.Toolchains == nil {
		lf.Toolchains = make(map[string]LockedToolchains)
	}
	lf.Toolchains[system] = tc
}

// RegistriesMatch reports whether lf and other pin the exact same registry snapshots
// (so other platforms' store paths from prev can be safely preserved on cross-OS installs!).
func (lf *Lockfile) RegistriesMatch(other *Lockfile) bool {
	if lf == nil || other == nil {
		return false
	}
	if lf.Registry.URL != other.Registry.URL || lf.Registry.Rev != other.Registry.Rev || lf.Registry.NarHash != other.Registry.NarHash {
		return false
	}
	if len(lf.Registries) != len(other.Registries) {
		return false
	}
	for k, v := range lf.Registries {
		ov, ok := other.Registries[k]
		if !ok || v.URL != ov.URL || v.Rev != ov.Rev || v.NarHash != ov.NarHash {
			return false
		}
	}
	return true
}

// MergePreservedSystems copies platform entries for all systems OTHER than `currentSystem`
// from `prev` when registries match, preventing cross-OS churn in nixpm.lock!
func (lf *Lockfile) MergePreservedSystems(prev *Lockfile, currentSystem string) {
	if prev == nil || !lf.RegistriesMatch(prev) {
		return
	}
	for sys, tc := range prev.Toolchains {
		if sys == currentSystem {
			continue
		}
		if _, exists := lf.Toolchains[sys]; !exists {
			lf.Toolchains[sys] = tc
		}
	}
	prevByID := make(map[string]LockedPackage, len(prev.Packages))
	for _, p := range prev.Packages {
		prevByID[p.ID] = p
	}
	for i := range lf.Packages {
		prevPkg, ok := prevByID[lf.Packages[i].ID]
		if !ok {
			continue
		}
		if lf.Packages[i].Platforms == nil {
			lf.Packages[i].Platforms = make(map[string]LockedPlatformArtifact)
		}
		for sys, art := range prevPkg.Platforms {
			if sys == currentSystem {
				continue
			}
			if _, exists := lf.Packages[i].Platforms[sys]; !exists {
				lf.Packages[i].Platforms[sys] = art
			}
		}
	}
}

func LoadLockfile(dir string) (*Lockfile, error) {
	p := filepath.Join(dir, LockfileFilename)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var lf Lockfile
	if err := json.Unmarshal(data, &lf); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", p, err)
	}
	if lf.Schema != LockfileSchema {
		return nil, fmt.Errorf("unsupported lockfile schema %q (expected %q)", lf.Schema, LockfileSchema)
	}
	if lf.Toolchains == nil {
		lf.Toolchains = make(map[string]LockedToolchains)
	}
	return &lf, nil
}

func (lf *Lockfile) Save(dir string) error {
	lf.Schema = LockfileSchema
	if lf.Toolchains == nil {
		lf.Toolchains = make(map[string]LockedToolchains)
	}
	sort.Slice(lf.Packages, func(i, j int) bool {
		if lf.Packages[i].Ecosystem != lf.Packages[j].Ecosystem {
			return lf.Packages[i].Ecosystem < lf.Packages[j].Ecosystem
		}
		if lf.Packages[i].Name != lf.Packages[j].Name {
			return lf.Packages[i].Name < lf.Packages[j].Name
		}
		return lf.Packages[i].ID < lf.Packages[j].ID
	})
	sort.Slice(lf.Overrides, func(i, j int) bool {
		if lf.Overrides[i].Ecosystem != lf.Overrides[j].Ecosystem {
			return lf.Overrides[i].Ecosystem < lf.Overrides[j].Ecosystem
		}
		return lf.Overrides[i].Target < lf.Overrides[j].Target
	})
	data, err := json.MarshalIndent(lf, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(filepath.Join(dir, LockfileFilename), data, 0o644)
}
