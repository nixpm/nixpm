package manifest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

const (
	LockfileFilename = "nixpm.lock"
	LockfileSchema   = "nixpm.lock/v3"
	nixStorePrefix   = "/nix/store/"
)

// LockfileSaveOptions controls optional sections omitted when saving nixpm.lock/v3.
type LockfileSaveOptions struct {
	IncludeStorePaths bool // When false, omits per-platform store paths & toolchains (platform-independent lockfile)
	IncludeDeps       bool // When false, omits per-package deps arrays
}

func DefaultLockfileSaveOptions() LockfileSaveOptions {
	return LockfileSaveOptions{
		IncludeStorePaths: true,
		IncludeDeps:       true,
	}
}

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

func (t LockedToolchains) IsEmpty() bool {
	return len(t.AllPaths()) == 0
}

func stripStorePrefix(p string) string {
	return strings.TrimPrefix(p, nixStorePrefix)
}

func expandStorePrefix(p string) string {
	if p == "" || strings.HasPrefix(p, "/") {
		return p
	}
	return nixStorePrefix + p
}

func (t LockedToolchains) compact() LockedToolchains {
	return LockedToolchains{
		NodeJS:           stripStorePrefix(t.NodeJS),
		TypeScript:       stripStorePrefix(t.TypeScript),
		Go:               stripStorePrefix(t.Go),
		GoStdlibCache:    stripStorePrefix(t.GoStdlibCache),
		GoStdlibCacheCgo: stripStorePrefix(t.GoStdlibCacheCgo),
		GoCompile:        stripStorePrefix(t.GoCompile),
		GoCC:             stripStorePrefix(t.GoCC),
		Rustc:            stripStorePrefix(t.Rustc),
		LinkerCC:         stripStorePrefix(t.LinkerCC),
		LinkerMold:       stripStorePrefix(t.LinkerMold),
	}
}

func (t LockedToolchains) expand() LockedToolchains {
	return LockedToolchains{
		NodeJS:           expandStorePrefix(t.NodeJS),
		TypeScript:       expandStorePrefix(t.TypeScript),
		Go:               expandStorePrefix(t.Go),
		GoStdlibCache:    expandStorePrefix(t.GoStdlibCache),
		GoStdlibCacheCgo: expandStorePrefix(t.GoStdlibCacheCgo),
		GoCompile:        expandStorePrefix(t.GoCompile),
		GoCC:             expandStorePrefix(t.GoCC),
		Rustc:            expandStorePrefix(t.Rustc),
		LinkerCC:         expandStorePrefix(t.LinkerCC),
		LinkerMold:       expandStorePrefix(t.LinkerMold),
	}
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
	Schema          string                      `json:"schema"`
	Registry        LockedRegistry              `json:"registry"`
	Registries      map[string]LockedRegistry   `json:"registries,omitempty"`
	ToolchainTracks map[string]string           `json:"toolchainTracks,omitempty"`
	Overrides       []LockedOverride            `json:"overrides,omitempty"`
	Toolchains      map[string]LockedToolchains `json:"toolchains"`
	Packages        []LockedPackage             `json:"packages"`
	Apps            map[string]LockedApp        `json:"apps,omitempty"`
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
	if tc, ok := lf.Toolchains[system]; ok && !tc.IsEmpty() {
		if len(lf.Packages) == 0 {
			return true
		}
		for _, p := range lf.Packages {
			if p.StorePathFor(system) == "" {
				return false
			}
		}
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

func (lf *Lockfile) effectiveRegistries() map[string]LockedRegistry {
	out := make(map[string]LockedRegistry, len(lf.Registries)+1)
	for k, v := range lf.Registries {
		out[k] = v
	}
	if _, hasDef := out["default"]; !hasDef && (lf.Registry.URL != "" || lf.Registry.Rev != "" || lf.Registry.NarHash != "") {
		out["default"] = lf.Registry
	}
	return out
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
	a := lf.effectiveRegistries()
	b := other.effectiveRegistries()
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		ov, ok := b[k]
		if !ok || v.URL != ov.URL || v.Rev != ov.Rev || v.NarHash != ov.NarHash {
			return false
		}
	}
	if len(lf.ToolchainTracks) != len(other.ToolchainTracks) {
		return false
	}
	for k, v := range lf.ToolchainTracks {
		if other.ToolchainTracks[k] != v {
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

// v3PkgEntry is the compact on-disk representation of a single package in nixpm.lock/v3.
// Ecosystem, Name, Version, and ID are carried by the enclosing map key `<eco>["<name>@<version>"]`.
type v3PkgEntry struct {
	Direct     bool                `json:"d,omitempty"`
	Alias      string              `json:"a,omitempty"`
	Registry   string              `json:"r,omitempty"`
	Overridden bool                `json:"o,omitempty"`
	Deps       []string            `json:"deps,omitempty"`
	Platforms  map[string][]string `json:"p,omitempty"` // sys -> [storeBase, srcHashOrBase?, typesHashOrBase?]
}

type v3LockfileDoc struct {
	Schema          string                      `json:"schema"`
	Registry        LockedRegistry              `json:"registry"`
	Registries      map[string]LockedRegistry   `json:"registries,omitempty"`
	ToolchainTracks map[string]string           `json:"toolchainTracks,omitempty"`
	Overrides       []LockedOverride            `json:"overrides,omitempty"`
	Toolchains      map[string]LockedToolchains `json:"toolchains,omitempty"`
	Apps            map[string]LockedApp        `json:"apps,omitempty"`
	JS              map[string]v3PkgEntry       `json:"js,omitempty"`
	Go              map[string]v3PkgEntry       `json:"go,omitempty"`
	Rust            map[string]v3PkgEntry       `json:"rust,omitempty"`
	Native          map[string]v3PkgEntry       `json:"native,omitempty"`
}

// encodeCompactPlatform compresses storePath, srcPath, typesPath into a minimal tuple:
//   - strips `/nix/store/` from all entries
//   - if srcPath ends with `-<storeDrvName>-source`, stores ONLY its 32-char Nix store hash!
//   - if typesPath ends with `-<storeDrvName>-types`, stores ONLY its 32-char Nix store hash!
func encodeCompactPlatform(art LockedPlatformArtifact) []string {
	if art.StorePath == "" {
		return nil
	}
	storeBase := stripStorePrefix(art.StorePath)
	drvSuffix := ""
	if dash := strings.IndexByte(storeBase, '-'); dash > 0 {
		drvSuffix = storeBase[dash+1:]
	}

	compressOut := func(fullPath, expectedOutSuffix string) string {
		if fullPath == "" {
			return ""
		}
		base := stripStorePrefix(fullPath)
		if drvSuffix != "" {
			wantTail := "-" + drvSuffix + "-" + expectedOutSuffix
			if strings.HasSuffix(base, wantTail) {
				hashPart := strings.TrimSuffix(base, wantTail)
				if hashPart != "" && !strings.Contains(hashPart, "-") && !strings.Contains(hashPart, "/") {
					return hashPart
				}
			}
		}
		return base
	}

	srcEnc := compressOut(art.SrcPath, "source")
	typesEnc := compressOut(art.TypesPath, "types")

	if typesEnc != "" {
		return []string{storeBase, srcEnc, typesEnc}
	}
	if srcEnc != "" {
		return []string{storeBase, srcEnc}
	}
	return []string{storeBase}
}

func decodeCompactPlatform(tuple []string) LockedPlatformArtifact {
	if len(tuple) == 0 || tuple[0] == "" {
		return LockedPlatformArtifact{}
	}
	storePath := expandStorePrefix(tuple[0])
	storeBase := stripStorePrefix(storePath)
	drvSuffix := ""
	if dash := strings.IndexByte(storeBase, '-'); dash > 0 {
		drvSuffix = storeBase[dash+1:]
	}

	expandOut := func(enc, outSuffix string) string {
		if enc == "" {
			return ""
		}
		if strings.HasPrefix(enc, "/") {
			return enc
		}
		if !strings.Contains(enc, "-") && drvSuffix != "" {
			return nixStorePrefix + enc + "-" + drvSuffix + "-" + outSuffix
		}
		return nixStorePrefix + enc
	}

	art := LockedPlatformArtifact{
		StorePath: storePath,
	}
	if len(tuple) >= 2 {
		art.SrcPath = expandOut(tuple[1], "source")
	}
	if len(tuple) >= 3 {
		art.TypesPath = expandOut(tuple[2], "types")
	}
	return art
}

func splitPkgKey(key string) (name, version string) {
	if idx := strings.LastIndexByte(key, '@'); idx > 0 {
		return key[:idx], key[idx+1:]
	}
	return key, ""
}

// ParseLockfileBytes parses nixpm.lock/v3 (compact, grouped by ecosystem) into
// a normalized in-memory Lockfile.
func ParseLockfileBytes(data []byte) (*Lockfile, error) {
	var hdr struct {
		Schema string `json:"schema"`
	}
	if err := json.Unmarshal(data, &hdr); err != nil {
		return nil, err
	}

	if hdr.Schema != LockfileSchema {
		return nil, fmt.Errorf("unsupported lockfile schema %q (expected %q; regenerate with 'nixpm install')", hdr.Schema, LockfileSchema)
	}

	var doc v3LockfileDoc
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	lf := &Lockfile{
		Schema:          LockfileSchema,
		Registry:        doc.Registry,
		Registries:      doc.Registries,
		ToolchainTracks: doc.ToolchainTracks,
		Overrides:       doc.Overrides,
		Toolchains:      make(map[string]LockedToolchains, len(doc.Toolchains)),
		Apps:            doc.Apps,
	}
	if lf.Registries == nil && (lf.Registry.URL != "" || lf.Registry.Rev != "") {
		lf.Registries = map[string]LockedRegistry{"default": lf.Registry}
	} else if lf.Registries != nil {
		if _, hasDef := lf.Registries["default"]; !hasDef && (lf.Registry.URL != "" || lf.Registry.Rev != "") {
			lf.Registries["default"] = lf.Registry
		}
	}
	for sys, tc := range doc.Toolchains {
		lf.Toolchains[sys] = tc.expand()
	}

	addEco := func(eco string, entries map[string]v3PkgEntry) {
		if len(entries) == 0 {
			return
		}
		keys := make([]string, 0, len(entries))
		for k := range entries {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			e := entries[k]
			name, ver := splitPkgKey(k)
			id := eco + "/" + k
			reg := e.Registry
			if reg == "" {
				reg = "default"
			}
			var deps []string
			if len(e.Deps) > 0 {
				deps = make([]string, 0, len(e.Deps))
				for _, d := range e.Deps {
					// Same-ecosystem deps omit the "<eco>/" prefix on disk
					if strings.HasPrefix(d, "js/") || strings.HasPrefix(d, "go/") || strings.HasPrefix(d, "rust/") || strings.HasPrefix(d, "native/") {
						deps = append(deps, d)
					} else {
						deps = append(deps, eco+"/"+d)
					}
				}
			}
			var plats map[string]LockedPlatformArtifact
			if len(e.Platforms) > 0 {
				plats = make(map[string]LockedPlatformArtifact, len(e.Platforms))
				for sys, tuple := range e.Platforms {
					if art := decodeCompactPlatform(tuple); art.StorePath != "" {
						plats[sys] = art
					}
				}
			}
			lf.Packages = append(lf.Packages, LockedPackage{
				ID:         id,
				Ecosystem:  eco,
				Name:       name,
				Version:    ver,
				Direct:     e.Direct,
				Alias:      e.Alias,
				Registry:   reg,
				Overridden: e.Overridden,
				Deps:       deps,
				Platforms:  plats,
			})
		}
	}
	addEco("go", doc.Go)
	addEco("js", doc.JS)
	addEco("native", doc.Native)
	addEco("rust", doc.Rust)

	sort.Slice(lf.Packages, func(i, j int) bool {
		if lf.Packages[i].Ecosystem != lf.Packages[j].Ecosystem {
			return lf.Packages[i].Ecosystem < lf.Packages[j].Ecosystem
		}
		if lf.Packages[i].Name != lf.Packages[j].Name {
			return lf.Packages[i].Name < lf.Packages[j].Name
		}
		return lf.Packages[i].ID < lf.Packages[j].ID
	})
	return lf, nil
}

func LoadLockfile(dir string) (*Lockfile, error) {
	p := filepath.Join(dir, LockfileFilename)
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	lf, err := ParseLockfileBytes(data)
	if err != nil {
		return nil, fmt.Errorf("parsing %s: %w", p, err)
	}
	return lf, nil
}

// Save writes nixpm.lock in compact nixpm.lock/v3 format with default options
// (including compact store paths and deps).
func (lf *Lockfile) Save(dir string) error {
	return lf.SaveWithOptions(dir, DefaultLockfileSaveOptions())
}

// SaveWithOptions writes nixpm.lock in compact, line-oriented nixpm.lock/v3 JSON
// (1 line per package, grouped by ecosystem, omitted default fields, optional store paths & deps).
func (lf *Lockfile) SaveWithOptions(dir string, opts LockfileSaveOptions) error {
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

	data, err := marshalCompactV3(lf, opts)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, LockfileFilename), data, 0o644)
}

func marshalCompactLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func marshalCompactV3(lf *Lockfile, opts LockfileSaveOptions) ([]byte, error) {
	var out bytes.Buffer
	out.WriteString("{\n")

	firstSection := true
	writeSep := func() {
		if !firstSection {
			out.WriteString(",\n")
		}
		firstSection = false
	}

	// 1. schema
	writeSep()
	fmt.Fprintf(&out, "  \"schema\": %q", LockfileSchema)

	// 2. registry
	regBytes, err := marshalCompactLine(lf.Registry)
	if err != nil {
		return nil, err
	}
	writeSep()
	out.WriteString("  \"registry\": ")
	out.Write(regBytes)

	// 3. registries (omit if only "default" matching lf.Registry)
	if len(lf.Registries) > 0 {
		onlySameDefault := len(lf.Registries) == 1 && lf.Registries["default"] == lf.Registry
		if !onlySameDefault {
			writeSep()
			out.WriteString("  \"registries\": {\n")
			names := make([]string, 0, len(lf.Registries))
			for k := range lf.Registries {
				names = append(names, k)
			}
			sort.Strings(names)
			for i, name := range names {
				b, err := marshalCompactLine(lf.Registries[name])
				if err != nil {
					return nil, err
				}
				kBytes, _ := marshalCompactLine(name)
				out.WriteString("    ")
				out.Write(kBytes)
				out.WriteString(": ")
				out.Write(b)
				if i < len(names)-1 {
					out.WriteByte(',')
				}
				out.WriteByte('\n')
			}
			out.WriteString("  }")
		}
	}

	// 3b. toolchainTracks (omitted when all defaults)
	if len(lf.ToolchainTracks) > 0 {
		ttBytes, err := marshalCompactLine(lf.ToolchainTracks)
		if err != nil {
			return nil, err
		}
		writeSep()
		out.WriteString("  \"toolchainTracks\": ")
		out.Write(ttBytes)
	}

	// 4. overrides
	if len(lf.Overrides) > 0 {
		writeSep()
		out.WriteString("  \"overrides\": [\n")
		for i, ov := range lf.Overrides {
			b, err := marshalCompactLine(ov)
			if err != nil {
				return nil, err
			}
			out.WriteString("    ")
			out.Write(b)
			if i < len(lf.Overrides)-1 {
				out.WriteByte(',')
			}
			out.WriteByte('\n')
		}
		out.WriteString("  ]")
	}

	// 5. toolchains (only when IncludeStorePaths is enabled and non-empty)
	if opts.IncludeStorePaths && len(lf.Toolchains) > 0 {
		syss := make([]string, 0, len(lf.Toolchains))
		for sys, tc := range lf.Toolchains {
			if !tc.IsEmpty() {
				syss = append(syss, sys)
			}
		}
		sort.Strings(syss)
		if len(syss) > 0 {
			writeSep()
			out.WriteString("  \"toolchains\": {\n")
			for i, sys := range syss {
				b, err := marshalCompactLine(lf.Toolchains[sys].compact())
				if err != nil {
					return nil, err
				}
				kBytes, _ := marshalCompactLine(sys)
				out.WriteString("    ")
				out.Write(kBytes)
				out.WriteString(": ")
				out.Write(b)
				if i < len(syss)-1 {
					out.WriteByte(',')
				}
				out.WriteByte('\n')
			}
			out.WriteString("  }")
		}
	}

	// 6. apps
	if len(lf.Apps) > 0 {
		appNames := make([]string, 0, len(lf.Apps))
		for k := range lf.Apps {
			appNames = append(appNames, k)
		}
		sort.Strings(appNames)
		writeSep()
		out.WriteString("  \"apps\": {\n")
		for i, name := range appNames {
			b, err := marshalCompactLine(lf.Apps[name])
			if err != nil {
				return nil, err
			}
			kBytes, _ := marshalCompactLine(name)
			out.WriteString("    ")
			out.Write(kBytes)
			out.WriteString(": ")
			out.Write(b)
			if i < len(appNames)-1 {
				out.WriteByte(',')
			}
			out.WriteByte('\n')
		}
		out.WriteString("  }")
	}

	// 7. Packages grouped by ecosystem (1 compact line per package!)
	byEco := map[string][]LockedPackage{}
	for _, p := range lf.Packages {
		byEco[p.Ecosystem] = append(byEco[p.Ecosystem], p)
	}
	for _, eco := range []string{"go", "js", "native", "rust"} {
		pkgs := byEco[eco]
		if len(pkgs) == 0 {
			continue
		}
		sort.Slice(pkgs, func(i, j int) bool {
			ki := pkgs[i].Name + "@" + pkgs[i].Version
			kj := pkgs[j].Name + "@" + pkgs[j].Version
			return ki < kj
		})
		writeSep()
		fmt.Fprintf(&out, "  %q: {\n", eco)
		ecoPrefix := eco + "/"
		for i, p := range pkgs {
			key := p.Name + "@" + p.Version
			entry := v3PkgEntry{
				Direct:     p.Direct,
				Alias:      p.Alias,
				Overridden: p.Overridden,
			}
			if p.Registry != "" && p.Registry != "default" {
				entry.Registry = p.Registry
			}
			if opts.IncludeDeps && len(p.Deps) > 0 {
				deps := make([]string, 0, len(p.Deps))
				for _, d := range p.Deps {
					deps = append(deps, strings.TrimPrefix(d, ecoPrefix))
				}
				sort.Strings(deps)
				entry.Deps = deps
			}
			if opts.IncludeStorePaths && len(p.Platforms) > 0 {
				pmap := make(map[string][]string, len(p.Platforms))
				for sys, art := range p.Platforms {
					if tuple := encodeCompactPlatform(art); len(tuple) > 0 {
						pmap[sys] = tuple
					}
				}
				if len(pmap) > 0 {
					entry.Platforms = pmap
				}
			}
			kBytes, err := marshalCompactLine(key)
			if err != nil {
				return nil, err
			}
			vBytes, err := marshalCompactLine(entry)
			if err != nil {
				return nil, err
			}
			out.WriteString("    ")
			out.Write(kBytes)
			out.WriteString(": ")
			out.Write(vBytes)
			if i < len(pkgs)-1 {
				out.WriteByte(',')
			}
			out.WriteByte('\n')
		}
		out.WriteString("  }")
	}

	out.WriteString("\n}\n")
	return out.Bytes(), nil
}
