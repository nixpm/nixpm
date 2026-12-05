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
	LockfileSchema   = "nixpm.lock/v1"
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
	NodeJS        string `json:"nodejs,omitempty"`
	TypeScript    string `json:"typescript,omitempty"`
	Go            string `json:"go,omitempty"`
	GoStdlibCache string `json:"goStdlibCache,omitempty"`
	GoCompile     string `json:"goCompile,omitempty"`
	Rustc         string `json:"rustc,omitempty"`
	LinkerCC      string `json:"linkerCC,omitempty"`
	LinkerMold    string `json:"linkerMold,omitempty"`
}

type LockedPackage struct {
	ID         string   `json:"id"`
	Ecosystem  string   `json:"ecosystem"`
	Name       string   `json:"name"`
	Version    string   `json:"version"`
	StorePath  string   `json:"storePath"`
	SrcPath    string   `json:"srcPath,omitempty"`
	TypesPath  string   `json:"typesPath,omitempty"`
	NarHash    string   `json:"narHash,omitempty"`
	NarSize    int64    `json:"narSize,omitempty"`
	Direct     bool     `json:"direct"`
	Alias      string   `json:"alias,omitempty"`
	Registry   string   `json:"registry,omitempty"`
	Overridden bool     `json:"overridden,omitempty"`
	Deps       []string `json:"deps,omitempty"`
}

type LockedAppDirect struct {
	ID        string `json:"id"`
	Ecosystem string `json:"ecosystem"`
	StorePath string `json:"storePath"`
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
	Schema     string                    `json:"schema"`
	System     string                    `json:"system"`
	Registry   LockedRegistry            `json:"registry"`
	Registries map[string]LockedRegistry `json:"registries,omitempty"`
	Overrides  []LockedOverride          `json:"overrides,omitempty"`
	Toolchains LockedToolchains          `json:"toolchains"`
	Packages   []LockedPackage           `json:"packages"`
	Apps       map[string]LockedApp      `json:"apps,omitempty"`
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
	return &lf, nil
}

func (lf *Lockfile) Save(dir string) error {
	lf.Schema = LockfileSchema
	sort.Slice(lf.Packages, func(i, j int) bool {
		if lf.Packages[i].Ecosystem != lf.Packages[j].Ecosystem {
			return lf.Packages[i].Ecosystem < lf.Packages[j].Ecosystem
		}
		if lf.Packages[i].Name != lf.Packages[j].Name {
			return lf.Packages[i].Name < lf.Packages[j].Name
		}
		return lf.Packages[i].StorePath < lf.Packages[j].StorePath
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
