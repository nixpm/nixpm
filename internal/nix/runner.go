package nix

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultPublicCacheURL is the official zero-egress Cloudflare R2 public Nix binary cache.
	DefaultPublicCacheURL = "https://cache.nixpm.org"
	// DefaultPublicCacheKey is the Ed25519 public key for https://cache.nixpm.org.
	DefaultPublicCacheKey = "cache.nixpm.org-1:Qw4A/Glc2cNbcovqzecLiLZJb2QYFTV2gbdig+duEvY="
)

type Runner struct {
	Substituters      []string
	TrustedPublicKeys []string
	UsePublicCache    bool
	Offline           bool
	Verbose           bool
}

func NewRunner(substituters, trustedKeys []string) *Runner {
	return &Runner{
		Substituters:      substituters,
		TrustedPublicKeys: trustedKeys,
		UsePublicCache:    true,
	}
}

func publicCacheDisabledByEnv() bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv("NIXPM_NO_PUBLIC_CACHE")))
	return v == "1" || v == "true" || v == "yes"
}

// EffectiveSubstituters returns the deduplicated list of extra substituters
// (merging user-configured substituters with DefaultPublicCacheURL when enabled).
func (r *Runner) EffectiveSubstituters() []string {
	var out []string
	seen := make(map[string]bool)
	add := func(u string) {
		u = strings.TrimSpace(u)
		if u == "" || seen[u] {
			return
		}
		seen[u] = true
		out = append(out, u)
	}
	for _, s := range r.Substituters {
		add(s)
	}
	if r.UsePublicCache && !r.Offline && !publicCacheDisabledByEnv() && DefaultPublicCacheURL != "" {
		add(DefaultPublicCacheURL)
	}
	return out
}

// EffectiveTrustedPublicKeys returns the deduplicated list of extra trusted public keys
// (merging user-configured keys with DefaultPublicCacheKey when enabled and configured).
func (r *Runner) EffectiveTrustedPublicKeys() []string {
	var out []string
	seen := make(map[string]bool)
	add := func(k string) {
		k = strings.TrimSpace(k)
		if k == "" || seen[k] {
			return
		}
		seen[k] = true
		out = append(out, k)
	}
	for _, k := range r.TrustedPublicKeys {
		add(k)
	}
	if r.UsePublicCache && !r.Offline && !publicCacheDisabledByEnv() && DefaultPublicCacheKey != "" {
		add(DefaultPublicCacheKey)
	}
	return out
}

func (r *Runner) commonOpts() []string {
	opts := []string{
		"--option", "connect-timeout", "5",
		"--option", "fallback", "true",
	}
	if r.Offline {
		opts = append(opts, "--offline")
		return opts
	}
	if envSubs := strings.TrimSpace(os.Getenv("NIXPM_SUBSTITUTERS")); envSubs != "" {
		opts = append(opts, "--option", "substituters", envSubs)
	} else if subs := r.EffectiveSubstituters(); len(subs) > 0 {
		opts = append(opts, "--option", "extra-substituters", strings.Join(subs, " "))
	}
	if keys := r.EffectiveTrustedPublicKeys(); len(keys) > 0 {
		opts = append(opts, "--option", "extra-trusted-public-keys", strings.Join(keys, " "))
	}
	return opts
}

func (r *Runner) run(args ...string) (string, string, error) {
	fullArgs := append([]string{}, args...)
	cmd := exec.Command("nix", fullArgs...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	if err != nil {
		return stdout.String(), stderr.String(), fmt.Errorf("nix %s failed: %w\n%s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return stdout.String(), stderr.String(), nil
}

func (r *Runner) CurrentSystem() (string, error) {
	if envSys := strings.TrimSpace(os.Getenv("NIXPM_SYSTEM")); envSys != "" {
		return envSys, nil
	}
	var arch string
	switch runtime.GOARCH {
	case "amd64":
		arch = "x86_64"
	case "arm64":
		arch = "aarch64"
	}
	var osName string
	switch runtime.GOOS {
	case "linux":
		osName = "linux"
	case "darwin":
		osName = "darwin"
	}
	if arch != "" && osName != "" {
		return arch + "-" + osName, nil
	}
	out, _, err := r.run("eval", "--impure", "--raw", "--expr", "builtins.currentSystem")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

type FlakeMeta struct {
	URL          string `json:"url"`
	ResolvedURL  string `json:"resolvedUrl"`
	Path         string `json:"path"`
	LastModified int64  `json:"lastModified"`
	Locked       struct {
		Type    string `json:"type"`
		Rev     string `json:"rev"`
		NarHash string `json:"narHash"`
		Path    string `json:"path"`
		URL     string `json:"url"`
	} `json:"locked"`
}

func (r *Runner) FlakeMetadata(flakeRef string) (*FlakeMeta, error) {
	args := append([]string{"flake", "metadata", "--json"}, r.commonOpts()...)
	args = append(args, flakeRef)
	out, _, err := r.run(args...)
	if err != nil {
		return nil, err
	}
	var meta FlakeMeta
	if err := json.Unmarshal([]byte(out), &meta); err != nil {
		return nil, fmt.Errorf("parsing flake metadata: %w", err)
	}
	return &meta, nil
}

type CatalogEntry struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Ecosystem    string   `json:"ecosystem"`
	Version      string   `json:"version"`
	Description  string   `json:"description"`
	License      string   `json:"license"`
	DefaultAlias string   `json:"defaultAlias"`
	Binaries     []string `json:"binaries"`
	PackageName  string   `json:"packageName,omitempty"`
	ImportPath   string   `json:"importPath,omitempty"`
	CrateName    string   `json:"crateName,omitempty"`
	CrateType    string   `json:"crateType,omitempty"`
	Edition      string   `json:"edition,omitempty"`
	PublishedAt  int64    `json:"publishedAt,omitempty"`
	Deprecated   string   `json:"deprecated,omitempty"`
	Insecure     []string `json:"insecure,omitempty"`
}

func (r *Runner) EvalCatalog(flakeRef, system string) (map[string]map[string]CatalogEntry, error) {
	attr := fmt.Sprintf("%s#catalog.%s", flakeRef, system)
	args := append([]string{"eval", "--json"}, r.commonOpts()...)
	args = append(args, attr)
	out, _, err := r.run(args...)
	if err != nil {
		return nil, err
	}
	var cat map[string]map[string]CatalogEntry
	if err := json.Unmarshal([]byte(out), &cat); err != nil {
		return nil, fmt.Errorf("parsing catalog JSON: %w", err)
	}
	return cat, nil
}

type RegistryToolchains struct {
	JS struct {
		Compiler          string `json:"compiler"`
		Version           string `json:"version"`
		TypeScriptVersion string `json:"typescriptVersion"`
		NodePath          string `json:"nodePath"`
		TscPath           string `json:"tscPath"`
		ABI               string `json:"abi"`
	} `json:"js"`
	Go struct {
		Compiler    string `json:"compiler"`
		Version     string `json:"version"`
		GoPath      string `json:"goPath"`
		StdlibCache string `json:"stdlibCache"`
		ABI         string `json:"abi"`
	} `json:"go"`
	Rust struct {
		Compiler   string `json:"compiler"`
		Version    string `json:"version"`
		RustcPath  string `json:"rustcPath"`
		LinkerPath string `json:"linkerPath"`
		ABI        string `json:"abi"`
	} `json:"rust"`
}

func (r *Runner) EvalToolchains(flakeRef, system string) (*RegistryToolchains, error) {
	attr := fmt.Sprintf("%s#toolchains.%s", flakeRef, system)
	args := append([]string{"eval", "--json"}, r.commonOpts()...)
	args = append(args, attr)
	out, _, err := r.run(args...)
	if err != nil {
		return nil, err
	}
	var tc RegistryToolchains
	if err := json.Unmarshal([]byte(out), &tc); err != nil {
		return nil, fmt.Errorf("parsing toolchains JSON: %w", err)
	}
	return &tc, nil
}

type BuildResult struct {
	Outputs map[string]string `json:"outputs"`
	DrvPath string            `json:"drvPath"`
}

// BuildInstallables realizes all installables in a single parallel Nix build/substitution
// pass and returns their `out` store paths in the exact same order.
func (r *Runner) BuildInstallables(installables []string) ([]string, error) {
	if len(installables) == 0 {
		return nil, nil
	}
	args := append([]string{"build", "--no-link", "--json"}, r.commonOpts()...)
	args = append(args, installables...)
	out, _, err := r.run(args...)
	if err != nil {
		return nil, err
	}
	var results []BuildResult
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		return nil, fmt.Errorf("parsing nix build --json output: %w", err)
	}
	paths := make([]string, 0, len(results))
	for _, res := range results {
		p := res.Outputs["out"]
		if p == "" {
			for _, v := range res.Outputs {
				p = v
				break
			}
		}
		paths = append(paths, p)
	}
	return paths, nil
}

// BuildExprOutPath builds a single Nix expression (with --impure for builtins.getFlake
// cross-registry overlay composition) and returns its single `out` store path.
func (r *Runner) BuildExprOutPath(nixExpr string) (string, error) {
	args := append([]string{"build", "--impure", "--no-link", "--json"}, r.commonOpts()...)
	args = append(args, "--expr", nixExpr)
	out, _, err := r.run(args...)
	if err != nil {
		return "", err
	}
	var results []BuildResult
	if err := json.Unmarshal([]byte(out), &results); err != nil {
		return "", fmt.Errorf("parsing nix build --expr --json output: %w", err)
	}
	if len(results) == 0 {
		return "", fmt.Errorf("nix build --expr returned no outputs")
	}
	p := results[0].Outputs["out"]
	if p == "" {
		for _, v := range results[0].Outputs {
			p = v
			break
		}
	}
	return p, nil
}

// EvalExprJSON evaluates a Nix expression with --impure --json (pure eval, zero builds)
// and unmarshals the JSON result into out. Used for multi-system lockfile evaluation.
func (r *Runner) EvalExprJSON(nixExpr string, out any) error {
	args := append([]string{"eval", "--impure", "--json"}, r.commonOpts()...)
	args = append(args, "--expr", nixExpr)
	raw, _, err := r.run(args...)
	if err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(raw), out); err != nil {
		return fmt.Errorf("parsing nix eval --expr --json output: %w", err)
	}
	return nil
}

type StorePathInfo struct {
	Path       string   `json:"path"`
	NarHash    string   `json:"narHash"`
	NarSize    int64    `json:"narSize"`
	References []string `json:"references"`
	Signatures []string `json:"signatures"`
}

func (r *Runner) PathInfos(storePaths []string) (map[string]StorePathInfo, error) {
	if len(storePaths) == 0 {
		return map[string]StorePathInfo{}, nil
	}
	args := append([]string{"path-info", "--json"}, storePaths...)
	out, _, err := r.run(args...)
	if err != nil {
		return nil, err
	}
	// Determinate Nix / Nix 2.19+ outputs either a map[path]info or an array of info objects.
	outTrim := strings.TrimSpace(out)
	result := make(map[string]StorePathInfo)
	if strings.HasPrefix(outTrim, "{") {
		var byPath map[string]StorePathInfo
		if err := json.Unmarshal([]byte(outTrim), &byPath); err != nil {
			return nil, fmt.Errorf("parsing path-info map: %w", err)
		}
		for k, v := range byPath {
			v.Path = k
			result[k] = v
		}
		return result, nil
	}
	var list []StorePathInfo
	if err := json.Unmarshal([]byte(outTrim), &list); err != nil {
		return nil, fmt.Errorf("parsing path-info array: %w", err)
	}
	for _, item := range list {
		result[item.Path] = item
	}
	return result, nil
}

func (r *Runner) CopyToCache(cacheURI string, storePaths []string) error {
	if len(storePaths) == 0 {
		return nil
	}
	args := append([]string{"copy", "--to", cacheURI, "--no-check-sigs"}, r.commonOpts()...)
	args = append(args, storePaths...)
	_, _, err := r.run(args...)
	return err
}

func (r *Runner) CopyPathsNoRecursiveToCache(cacheURI string, storePaths []string) error {
	if len(storePaths) == 0 {
		return nil
	}
	args := append([]string{"copy", "--no-recursive", "--to", cacheURI, "--no-check-sigs"}, r.commonOpts()...)
	args = append(args, storePaths...)
	_, _, err := r.run(args...)
	return err
}

func (r *Runner) CopyFromCache(cacheURI string, storePaths []string) error {
	if len(storePaths) == 0 {
		return nil
	}
	args := append([]string{"copy", "--from", cacheURI, "--no-check-sigs"}, r.commonOpts()...)
	args = append(args, storePaths...)
	_, _, err := r.run(args...)
	return err
}

// QueryClosureSize returns the full Nix closure store paths for the given roots.
func (r *Runner) ClosurePaths(storePaths []string) ([]string, error) {
	if len(storePaths) == 0 {
		return nil, nil
	}
	args := append([]string{"path-info", "-r"}, storePaths...)
	out, _, err := r.run(args...)
	if err != nil {
		return nil, err
	}
	var res []string
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			res = append(res, line)
		}
	}
	return res, nil
}

// SignPaths cryptographically signs the given Nix store paths in place using an Ed25519 secret key file.
func (r *Runner) SignPaths(keyFile string, storePaths []string) error {
	if len(storePaths) == 0 {
		return nil
	}
	args := append([]string{"store", "sign", "--key-file", keyFile}, storePaths...)
	_, _, err := r.run(args...)
	return err
}

// FilterUncachedPaths returns only those store paths whose .narinfo does NOT exist on skipSubstituter
// (e.g. https://cache.nixos.org), preventing redundant uploads of upstream Nixpkgs closures to R2.
func (r *Runner) FilterUncachedPaths(skipSubstituter string, storePaths []string) ([]string, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(skipSubstituter), "/")
	if baseURL == "" || len(storePaths) == 0 {
		return storePaths, nil
	}
	client := &http.Client{Timeout: 5 * time.Second}
	keep := make([]bool, len(storePaths))
	const workers = 24
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, sp := range storePaths {
		wg.Add(1)
		sem <- struct{}{}
		go func(idx int, storePath string) {
			defer wg.Done()
			defer func() { <-sem }()
			base := filepath.Base(storePath)
			hash, _, ok := strings.Cut(base, "-")
			if !ok || len(hash) != 32 {
				keep[idx] = true
				return
			}
			resp, err := client.Head(baseURL + "/" + hash + ".narinfo")
			if err != nil {
				keep[idx] = true
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				keep[idx] = true
			}
		}(i, sp)
	}
	wg.Wait()
	out := make([]string, 0, len(storePaths))
	for i, sp := range storePaths {
		if keep[i] {
			out = append(out, sp)
		}
	}
	return out, nil
}

// NixShowConfig parses `nix show-config` into key -> value pairs.
func (r *Runner) NixShowConfig() (map[string]string, error) {
	out, _, err := r.run("show-config")
	if err != nil {
		return nil, err
	}
	cfg := make(map[string]string)
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		cfg[strings.TrimSpace(k)] = strings.TrimSpace(v)
	}
	return cfg, nil
}

// CheckSubstituter checks whether a given store path is already present in a binary cache URI.
func (r *Runner) ExistsInCache(cacheURI, storePath string) bool {
	cmd := exec.Command("nix", "path-info", "--store", cacheURI, storePath)
	return cmd.Run() == nil
}
