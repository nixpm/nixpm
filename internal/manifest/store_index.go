package manifest

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// StoreIndex caches per-system Nix store paths and toolchains keyed by registry rev
// under ~/.cache/nixpm/store-index/<rev>/<system>.json (or .nixpm/store-index-<system>.json
// for local path: registries without a git rev). This keeps `nixpm install --frozen` O(1)
// with zero Nix eval even when `[lockfile] include_store_paths = false`!
type StoreIndex struct {
	RegistryRev string                      `json:"registryRev,omitempty"`
	System      string                      `json:"system"`
	Toolchains  LockedToolchains            `json:"toolchains"`
	Packages    map[string][]string         `json:"packages"` // pkgID ("go/name@ver") -> compact platform tuple
}

func nixpmUserCacheDir() string {
	if v := strings.TrimSpace(os.Getenv("NIXPM_CACHE_DIR")); v != "" {
		return v
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "nixpm")
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".cache", "nixpm")
	}
	return filepath.Join(os.TempDir(), "nixpm-cache")
}

func storeIndexTrackSuffix(tracks map[string]string) string {
	if len(tracks) == 0 {
		return ""
	}
	keys := make([]string, 0, len(tracks))
	for k, v := range tracks {
		if strings.TrimSpace(v) != "" {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		safeV := strings.NewReplacer("/", "_", "\\", "_", "..", "_").Replace(tracks[k])
		b.WriteByte('-')
		b.WriteString(k)
		b.WriteByte('_')
		b.WriteString(safeV)
	}
	return b.String()
}

func storeIndexPath(projectDir, registryRev, system string, tracks map[string]string) string {
	suffix := storeIndexTrackSuffix(tracks)
	if registryRev != "" && !strings.ContainsAny(registryRev, "/\\..") {
		return filepath.Join(nixpmUserCacheDir(), "store-index", registryRev, system+suffix+".json")
	}
	return filepath.Join(projectDir, ".nixpm", "store-index-"+system+suffix+".json")
}

// SaveStoreIndex persists resolved per-system toolchains and package store paths into
// the local store-index cache so storeless lockfiles (`include_store_paths = false`)
// still enjoy instant zero-eval frozen installs.
func SaveStoreIndex(projectDir string, lf *Lockfile) {
	if lf == nil {
		return
	}
	rev := lf.Registry.Rev
	if rev == "" {
		if def, ok := lf.Registries["default"]; ok {
			rev = def.Rev
		}
	}
	for _, sys := range lf.Systems() {
		tc := lf.ToolchainsFor(sys)
		idxPath := storeIndexPath(projectDir, rev, sys, lf.ToolchainTracks)
		// Merge with any existing entries for the same (rev, system) so multiple projects share one cache!
		idx := StoreIndex{
			RegistryRev: rev,
			System:      sys,
			Toolchains:  tc.compact(),
			Packages:    make(map[string][]string, len(lf.Packages)),
		}
		if prevBytes, err := os.ReadFile(idxPath); err == nil {
			var prev StoreIndex
			if json.Unmarshal(prevBytes, &prev) == nil {
				for k, v := range prev.Packages {
					idx.Packages[k] = v
				}
				idx.Toolchains = idx.Toolchains.MergeFrom(prev.Toolchains)
			}
		}
		for _, pkg := range lf.Packages {
			if art, ok := pkg.ArtifactFor(sys); ok {
				if tuple := encodeCompactPlatform(art); len(tuple) > 0 {
					idx.Packages[pkg.ID] = tuple
				}
			}
		}
		if len(idx.Packages) == 0 && idx.Toolchains.IsEmpty() {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(idxPath), 0o755); err != nil {
			continue
		}
		if data, err := json.Marshal(idx); err == nil {
			tmp := idxPath + ".tmp"
			if os.WriteFile(tmp, data, 0o644) == nil {
				_ = os.Rename(tmp, idxPath)
			}
		}
	}
}

// HydrateStorePathsFromIndex populates missing toolchains and per-package platform store paths
// on `lf` for `system` from the local store-index cache. Returns true if all packages were hydrated.
func HydrateStorePathsFromIndex(projectDir string, lf *Lockfile, system string) bool {
	if lf == nil || system == "" {
		return false
	}
	if lf.HasSystem(system) {
		return true
	}
	rev := lf.Registry.Rev
	if rev == "" {
		if def, ok := lf.Registries["default"]; ok {
			rev = def.Rev
		}
	}
	// Try rev-keyed global cache first, then project-local `.nixpm/` fallback
	suffix := storeIndexTrackSuffix(lf.ToolchainTracks)
	candidates := []string{storeIndexPath(projectDir, rev, system, lf.ToolchainTracks)}
	if rev != "" {
		candidates = append(candidates, filepath.Join(projectDir, ".nixpm", "store-index-"+system+suffix+".json"))
	}

	var idx StoreIndex
	loaded := false
	for _, cand := range candidates {
		data, err := os.ReadFile(cand)
		if err == nil && json.Unmarshal(data, &idx) == nil {
			loaded = true
			break
		}
	}
	if !loaded {
		return false
	}

	if tc := idx.Toolchains.expand(); !tc.IsEmpty() {
		existing := lf.ToolchainsFor(system)
		lf.SetToolchains(system, existing.MergeFrom(tc))
	}
	allFound := true
	for i := range lf.Packages {
		if lf.Packages[i].StorePathFor(system) != "" {
			continue
		}
		tuple, ok := idx.Packages[lf.Packages[i].ID]
		if !ok || len(tuple) == 0 {
			allFound = false
			continue
		}
		art := decodeCompactPlatform(tuple)
		if art.StorePath == "" {
			allFound = false
			continue
		}
		if lf.Packages[i].Platforms == nil {
			lf.Packages[i].Platforms = make(map[string]LockedPlatformArtifact)
		}
		lf.Packages[i].Platforms[system] = art
	}
	return allFound && lf.HasSystem(system)
}
