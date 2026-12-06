package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nixpm.dev/nixpm/internal/manifest"
)

type flakeLockFile struct {
	Root  string                   `json:"root"`
	Nodes map[string]flakeLockNode `json:"nodes"`
}

type flakeLockNode struct {
	Inputs map[string]any     `json:"inputs,omitempty"`
	Locked *flakeLockNodeLock `json:"locked,omitempty"`
}

type flakeLockNodeLock struct {
	Type    string `json:"type"`
	Owner   string `json:"owner,omitempty"`
	Repo    string `json:"repo,omitempty"`
	Rev     string `json:"rev,omitempty"`
	URL     string `json:"url,omitempty"`
	Path    string `json:"path,omitempty"`
	Dir     string `json:"dir,omitempty"`
	NarHash string `json:"narHash,omitempty"`
}

// cmdLock manages pinning and synchronizing `nixpm.lock` with a Nix `flake.lock`
// (or an explicit registry commit SHA).
func cmdLock(args []string) error {
	fs := flag.NewFlagSet("lock", flag.ContinueOnError)
	syncFlake := fs.String("sync-flake", "", "Path to flake.lock whose nixpm-registry revision nixpm.lock should sync to")
	checkFlake := fs.String("check-flake", "", "Verify nixpm.lock matches flake.lock's nixpm-registry revision (no network, exits non-zero on drift)")
	flakeInput := fs.String("flake-input", "", "Flake input name in flake.lock (default: auto-detect nixpm-registry)")
	registryName := fs.String("registry", "default", "Registry name in nixpm.toml to pin/check (default: default)")
	registryRev := fs.String("registry-rev", "", "Explicit registry git revision SHA to pin nixpm.lock to")
	minAge := fs.String("min-age", "", "Override minimum release age policy (e.g. 0, 7d, 48h)")
	ignoreMinAge := fs.Bool("ignore-min-age", false, "Bypass minimum release age cooldown")
	systemsCSV := fs.String("systems", "", "Comma-separated Nix systems to lock in nixpm.lock")
	offline := fs.Bool("offline", false, "Do not access network (use local Nix store & configured caches only)")
	withSrc := fs.Bool("with-src", false, "Also realize separate $src outputs")
	cache := fs.String("cache", "", "Additional binary cache substituter URI")
	if err := fs.Parse(reorderFlags(args, map[string]bool{
		"ignore-min-age": true, "offline": true, "with-src": true,
	})); err != nil {
		return err
	}

	if *syncFlake != "" && *registryRev != "" {
		return fmt.Errorf("cannot specify both --sync-flake and --registry-rev")
	}

	dir, err := findProjectDir()
	if err != nil {
		return err
	}

	// Fast O(1) check mode: compare nixpm.lock and flake.lock revisions without invoking Nix
	if *checkFlake != "" {
		return checkLockAgainstFlakeLock(dir, *checkFlake, *flakeInput, *registryName)
	}

	m, err := manifest.Load(dir)
	if err != nil {
		return err
	}

	baseRef, err := m.ResolveNamedRegistryRef(dir, *registryName)
	if err != nil {
		return err
	}

	var targetRef string
	var targetRev string

	switch {
	case *syncFlake != "":
		inputName, locked, err := resolveRegistryFromFlakeLock(*syncFlake, *flakeInput)
		if err != nil {
			return err
		}
		targetRev = locked.Rev
		if locked.Type == "path" && locked.Path != "" {
			absPath := locked.Path
			if !filepath.IsAbs(absPath) {
				absPath = filepath.Join(filepath.Dir(*syncFlake), absPath)
			}
			targetRef = "path:" + filepath.Clean(absPath)
		} else {
			if targetRev == "" {
				return fmt.Errorf("flake.lock input %q (%s) has no locked rev", inputName, locked.Type)
			}
			targetRef, err = pinFlakeRefToRev(baseRef, targetRev)
			if err != nil {
				// Fall back to constructing flake ref directly from flake.lock's locked entry
				targetRef, err = flakeRefFromLockedNode(locked)
				if err != nil {
					return err
				}
			}
		}
		fmt.Printf("nixpm lock: syncing registry %q to flake.lock input %q (%s)\n", *registryName, inputName, targetRef)

	case *registryRev != "":
		targetRev = strings.TrimSpace(*registryRev)
		targetRef, err = pinFlakeRefToRev(baseRef, targetRev)
		if err != nil {
			return err
		}
		fmt.Printf("nixpm lock: pinning registry %q to revision %s (%s)\n", *registryName, targetRev, targetRef)

	default:
		// Plain `nixpm lock`: re-resolve against the current registry snapshot
		return runInstall(dir, InstallOptions{
			Offline:      *offline,
			WithSrc:      *withSrc,
			Cache:        *cache,
			MinAge:       *minAge,
			IgnoreMinAge: *ignoreMinAge,
			Systems:      splitCSV(*systemsCSV),
		})
	}

	return runInstall(dir, InstallOptions{
		Offline:              *offline,
		WithSrc:              *withSrc,
		Cache:                *cache,
		MinAge:               *minAge,
		IgnoreMinAge:         *ignoreMinAge,
		Systems:              splitCSV(*systemsCSV),
		RegistryRefOverrides: map[string]string{*registryName: targetRef},
	})
}

func checkLockAgainstFlakeLock(projectDir, flakeLockPath, flakeInput, registryName string) error {
	lf, err := manifest.LoadLockfile(projectDir)
	if err != nil {
		return fmt.Errorf("loading %s: %w", manifest.LockfileFilename, err)
	}

	lockReg, ok := lf.Registries[registryName]
	if !ok && registryName == "default" {
		lockReg = lf.Registry
		ok = lockReg.URL != "" || lockReg.Rev != ""
	}
	if !ok {
		return fmt.Errorf("registry %q not found in %s", registryName, manifest.LockfileFilename)
	}

	inputName, locked, err := resolveRegistryFromFlakeLock(flakeLockPath, flakeInput)
	if err != nil {
		return err
	}

	if lockReg.Rev == "" {
		return fmt.Errorf("%s registry %q has no pinned git rev (lockedUrl=%q)", manifest.LockfileFilename, registryName, lockReg.LockedURL)
	}
	if locked.Rev == "" {
		return fmt.Errorf("flake.lock input %q has no pinned git rev (type=%q)", inputName, locked.Type)
	}
	if lockReg.Rev != locked.Rev {
		return fmt.Errorf(
			"registry revision drift detected between %s and %s:\n"+
				"  nixpm.lock (%s): %s\n"+
				"  flake.lock (%s): %s\n"+
				"Fix: run `nixpm lock --sync-flake %s` (or update flake.lock with `nix flake update %s`).",
			manifest.LockfileFilename, flakeLockPath,
			registryName, lockReg.Rev,
			inputName, locked.Rev,
			flakeLockPath, inputName,
		)
	}
	fmt.Printf("nixpm lock: OK — %s (%s) matches %s (%s) at %s\n",
		manifest.LockfileFilename, registryName, flakeLockPath, inputName, lockReg.Rev)
	return nil
}

func resolveRegistryFromFlakeLock(flakeLockPath, wantedInput string) (string, *flakeLockNodeLock, error) {
	data, err := os.ReadFile(flakeLockPath)
	if err != nil {
		return "", nil, fmt.Errorf("reading %s: %w", flakeLockPath, err)
	}
	var fl flakeLockFile
	if err := json.Unmarshal(data, &fl); err != nil {
		return "", nil, fmt.Errorf("parsing %s: %w", flakeLockPath, err)
	}
	rootName := fl.Root
	if rootName == "" {
		rootName = "root"
	}
	rootNode, ok := fl.Nodes[rootName]
	if !ok {
		return "", nil, fmt.Errorf("%s missing root node %q", flakeLockPath, rootName)
	}

	resolveInputTarget := func(val any) string {
		switch v := val.(type) {
		case string:
			return v
		case []any:
			if len(v) > 0 {
				if s, ok := v[len(v)-1].(string); ok {
					return s
				}
			}
		}
		return ""
	}

	if wantedInput != "" {
		nodeKey := wantedInput
		if raw, exists := rootNode.Inputs[wantedInput]; exists {
			if resolved := resolveInputTarget(raw); resolved != "" {
				nodeKey = resolved
			}
		}
		node, exists := fl.Nodes[nodeKey]
		if !exists || node.Locked == nil {
			return "", nil, fmt.Errorf("flake input %q not found in %s", wantedInput, flakeLockPath)
		}
		return wantedInput, node.Locked, nil
	}

	// Auto-detect: prefer root input named "nixpm-registry", else any root input pointing at nixpm/registry.
	if raw, exists := rootNode.Inputs["nixpm-registry"]; exists {
		nodeKey := resolveInputTarget(raw)
		if node, ok := fl.Nodes[nodeKey]; ok && node.Locked != nil {
			return "nixpm-registry", node.Locked, nil
		}
	}

	var matched []string
	var matchedLock *flakeLockNodeLock
	inputNames := make([]string, 0, len(rootNode.Inputs))
	for k := range rootNode.Inputs {
		inputNames = append(inputNames, k)
	}
	sort.Strings(inputNames)
	for _, name := range inputNames {
		nodeKey := resolveInputTarget(rootNode.Inputs[name])
		node, ok := fl.Nodes[nodeKey]
		if !ok || node.Locked == nil {
			continue
		}
		l := node.Locked
		if (l.Owner == "nixpm" && l.Repo == "registry") ||
			strings.Contains(l.URL, "nixpm/registry") ||
			strings.Contains(strings.ToLower(name), "nixpm-registry") {
			matched = append(matched, name)
			matchedLock = l
		}
	}
	if len(matched) == 1 {
		return matched[0], matchedLock, nil
	}
	if len(matched) > 1 {
		return "", nil, fmt.Errorf("multiple registry inputs found in %s (%s); specify --flake-input", flakeLockPath, strings.Join(matched, ", "))
	}
	return "", nil, fmt.Errorf("could not auto-detect nixpm-registry input in %s (available root inputs: %s); specify --flake-input",
		flakeLockPath, strings.Join(inputNames, ", "))
}

func flakeRefFromLockedNode(l *flakeLockNodeLock) (string, error) {
	if l == nil {
		return "", fmt.Errorf("empty locked node")
	}
	switch l.Type {
	case "github", "gitlab", "sourcehut":
		if l.Owner == "" || l.Repo == "" || l.Rev == "" {
			return "", fmt.Errorf("incomplete %s locked node (owner=%q repo=%q rev=%q)", l.Type, l.Owner, l.Repo, l.Rev)
		}
		ref := fmt.Sprintf("%s:%s/%s/%s", l.Type, l.Owner, l.Repo, l.Rev)
		if l.Dir != "" {
			ref += "?dir=" + url.QueryEscape(l.Dir)
		}
		return ref, nil
	case "git":
		if l.URL == "" || l.Rev == "" {
			return "", fmt.Errorf("incomplete git locked node (url=%q rev=%q)", l.URL, l.Rev)
		}
		return pinFlakeRefToRev("git+"+l.URL, l.Rev)
	default:
		return "", fmt.Errorf("unsupported flake.lock node type %q for registry pinning", l.Type)
	}
}

// pinFlakeRefToRev rewrites a Nix flake URL (github:/gitlab:/git+...) to pin an exact git revision.
func pinFlakeRefToRev(ref, rev string) (string, error) {
	ref = strings.TrimSpace(ref)
	rev = strings.TrimSpace(rev)
	if rev == "" {
		return "", fmt.Errorf("registry revision cannot be empty")
	}
	if strings.HasPrefix(ref, "path:") {
		return "", fmt.Errorf("cannot pin git revision %q on local path registry %q", rev, ref)
	}

	// Split optional query string
	base := ref
	var query url.Values
	if idx := strings.IndexByte(ref, '?'); idx >= 0 {
		base = ref[:idx]
		var err error
		query, err = url.ParseQuery(ref[idx+1:])
		if err != nil {
			return "", fmt.Errorf("parsing flake ref query %q: %w", ref, err)
		}
	} else {
		query = url.Values{}
	}

	for _, scheme := range []string{"github:", "gitlab:", "sourcehut:"} {
		if strings.HasPrefix(base, scheme) {
			rest := strings.TrimPrefix(base, scheme)
			parts := strings.Split(rest, "/")
			if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
				return "", fmt.Errorf("invalid %s flake ref %q", scheme, ref)
			}
			query.Del("ref")
			query.Del("rev")
			pinned := fmt.Sprintf("%s%s/%s/%s", scheme, parts[0], parts[1], rev)
			if encoded := query.Encode(); encoded != "" {
				pinned += "?" + encoded
			}
			return pinned, nil
		}
	}

	// Generic git+https://, git+ssh://, git+file://, etc.
	query.Del("ref")
	query.Set("rev", rev)
	return base + "?" + query.Encode(), nil
}
