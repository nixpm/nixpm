package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"nixpm.dev/nixpm/internal/nix"
)

func cmdPublish(args []string) error {
	fs := flag.NewFlagSet("publish", flag.ContinueOnError)
	regDir := fs.String("registry", "", "Path to local checkout of nixpm/registry")
	eco := fs.String("eco", "", "Ecosystem: js | go | rust")
	name := fs.String("name", "", "Package name (e.g. my-lib)")
	version := fs.String("version", "0.1.0", "Package version (semver)")
	srcDir := fs.String("src", "", "Local source directory (stored under registry/src/<eco>/<name>)")
	srcSpec := fs.String("src-spec", "", "Compact remote source spec (e.g. npm:pkg@ver, crate:name@ver, gh:org/repo@rev, url:https://...)")
	hash := fs.String("hash", "", "SRI hash for remote src-spec (e.g. sha256-...)")
	desc := fs.String("desc", "", "Short package description")
	license := fs.String("license", "MIT", "SPDX license identifier")
	depsCSV := fs.String("deps", "", "Comma-separated registry dependency names")
	nativeCSV := fs.String("native", "", "Comma-separated nixpkgs native C dependencies (e.g. zlib,openssl)")
	libsCSV := fs.String("libs", "", "Comma-separated C linker library names for -l (e.g. z,ssl,crypto)")
	importPath := fs.String("import-path", "", "Go import path (default: nixpm.dev/<name>)")
	pkgName := fs.String("package-name", "", "JS package import name (default: <name>, supports @scope/name)")
	ts := fs.Bool("typescript", false, "JS package is written in TypeScript")
	crateType := fs.String("crate-type", "rlib", "Rust crate type: rlib | proc-macro")
	withOverride := fs.Bool("override", false, "Also scaffold a named override at pkg/<eco>/overrides/<name>.nix")
	cacheURI := fs.String("cache", "", "Optional binary cache URI to push the verified artifact to")
	verify := fs.Bool("verify", true, "Hermetically build and validate nixpm.pkg/v1 ABI via Nix")
	if err := fs.Parse(args); err != nil {
		return err
	}

	if *regDir == "" || *eco == "" || *name == "" || (*srcDir == "" && *srcSpec == "") {
		return fmt.Errorf("usage: nixpm publish --registry <dir> --eco <js|go|rust> --name <pkg> --version <ver> (--src-spec <spec> --hash <sri> | --src <dir>)")
	}
	switch *eco {
	case "js", "go", "rust":
	default:
		return fmt.Errorf("unsupported ecosystem %q (expected js, go, or rust)", *eco)
	}
	if len(*name) < 2 {
		return fmt.Errorf("package name %q must be at least 2 characters for shard prefixing", *name)
	}

	absReg, err := filepath.Abs(*regDir)
	if err != nil {
		return err
	}

	effectiveSrcSpec := *srcSpec
	effectiveHash := *hash
	var stagedPaths []string

	if *srcDir != "" {
		absSrc, err := filepath.Abs(*srcDir)
		if err != nil {
			return err
		}
		targetSrc := filepath.Join(absReg, "src", *eco, *name)
		_ = os.RemoveAll(targetSrc)
		if err := copyDir(absSrc, targetSrc); err != nil {
			return fmt.Errorf("copying source %s -> %s: %w", absSrc, targetSrc, err)
		}
		effectiveSrcSpec = fmt.Sprintf("local:%s/%s", *eco, *name)
		effectiveHash = ""
		stagedPaths = append(stagedPaths, filepath.Join("src", *eco, *name))
	}

	deps := []string{}
	if strings.TrimSpace(*depsCSV) != "" {
		for _, d := range strings.Split(*depsCSV, ",") {
			d = strings.TrimSpace(d)
			if d != "" {
				deps = append(deps, d)
			}
		}
	}

	extra := map[string]any{}
	if *desc != "" {
		extra["desc"] = *desc
	}
	if *license != "" {
		extra["license"] = *license
	}
	if nativeList := splitCSV(*nativeCSV); len(nativeList) > 0 {
		extra["native"] = nativeList
	}
	if libsList := splitCSV(*libsCSV); len(libsList) > 0 {
		extra["libs"] = libsList
	}
	switch *eco {
	case "js":
		if *pkgName != "" && *pkgName != *name {
			extra["pkg"] = *pkgName
		}
		if *ts {
			extra["ts"] = true
		}
	case "go":
		if *importPath != "" && *importPath != "nixpm.dev/"+*name {
			extra["imp"] = *importPath
		}
	case "rust":
		if *crateType != "" && *crateType != "rlib" {
			extra["type"] = *crateType
		}
	}

	// Build compact tuple: [version, srcSpec, hash, deps?, extra?]
	tuple := []any{*version, effectiveSrcSpec, effectiveHash}
	if len(deps) > 0 || len(extra) > 0 {
		tuple = append(tuple, deps)
	}
	if len(extra) > 0 {
		tuple = append(tuple, extra)
	}

	// Upsert the single compact JSON line into the registry's detected schema shard (v2 flat or v3 two-level)
	schema := detectRegistrySchema(absReg)
	shardRel := shardRelPathForSchema(schema, *eco, *name)
	shardPath := filepath.Join(absReg, shardRel)
	if err := upsertShardEntry(shardPath, *name, tuple); err != nil {
		return err
	}
	stagedPaths = append(stagedPaths, shardRel)
	if schema.HasIndex {
		if _, err := regenerateRegistryIndex(absReg); err != nil {
			return fmt.Errorf("updating index.json: %w", err)
		}
		stagedPaths = append(stagedPaths, "index.json")
		fmt.Printf("Updated compact v%d shard %s (+1 line for %s/%s@%s) & index.json\n", schema.Version, shardPath, *eco, *name, *version)
	} else {
		fmt.Printf("Updated compact v%d shard %s (+1 line for %s/%s@%s)\n", schema.Version, shardPath, *eco, *name, *version)
	}

	if *withOverride {
		ovRel := filepath.Join("pkg", *eco, "overrides", *name+".nix")
		ovPath := filepath.Join(absReg, ovRel)
		if err := os.MkdirAll(filepath.Dir(ovPath), 0o755); err != nil {
			return err
		}
		ovContent := fmt.Sprintf(`# Named override for %s/%s
# Version, src, and hash stay in %s; override only non-standard fields here.
{ pkgs, ... }:
base:
base // {
  # nativeDeps = (base.nativeDeps or [ ]) ++ [ pkgs.openssl ];
}
`, *eco, *name, shardRel)
		if err := os.WriteFile(ovPath, []byte(ovContent), 0o644); err != nil {
			return err
		}
		stagedPaths = append(stagedPaths, ovRel)
		fmt.Printf("Scaffolded named override %s\n", ovPath)
	}

	if *verify {
		runner := nix.NewRunner(nil, nil)
		system, err := runner.CurrentSystem()
		if err != nil {
			return err
		}
		installable := fmt.Sprintf("path:%s#packages.%s.\"%s/%s\"", absReg, system, *eco, *name)
		fmt.Printf("Verifying hermetic Nix build: %s...\n", installable)
		outPaths, err := runner.BuildInstallables([]string{installable})
		if err != nil {
			return fmt.Errorf("hermetic verification build failed: %w", err)
		}
		pm, err := nix.LoadPkgManifest(outPaths[0])
		if err != nil {
			return fmt.Errorf("ABI v1 verification failed: %w", err)
		}
		fmt.Printf("Verified ABI %s: %s -> %s (artifact=%s)\n", pm.Schema, pm.ID, pm.StorePath, pm.Artifacts.Lib)

		if *cacheURI != "" {
			uri := *cacheURI
			if !strings.Contains(uri, "://") {
				absCache, err := filepath.Abs(uri)
				if err != nil {
					return err
				}
				uri = "file://" + absCache
			}
			if err := runner.CopyToCache(uri, outPaths); err != nil {
				return fmt.Errorf("pushing to binary cache %s: %w", uri, err)
			}
			fmt.Printf("Pushed pre-compiled artifact to shared binary cache %s\n", uri)
		}
	}

	fmt.Printf("\nReady to publish PR to github.com/nixpm/registry:\n")
	fmt.Printf("  cd %s\n", absReg)
	fmt.Printf("  git checkout -b add-%s-%s\n", *eco, *name)
	fmt.Printf("  git add %s\n", strings.Join(stagedPaths, " "))
	fmt.Printf("  git commit -m \"%s/%s: init at %s\"\n", *eco, *name, *version)
	return nil
}

// upsertShardEntry reads a compact shard JSON file (each package = 1 compact line),
// updates/inserts `name`, and writes canonical compact JSON via formatShardEntries.
func upsertShardEntry(shardPath, name string, tuple []any) error {
	if err := os.MkdirAll(filepath.Dir(shardPath), 0o755); err != nil {
		return err
	}
	entries := make(map[string]any)
	if data, err := os.ReadFile(shardPath); err == nil && len(strings.TrimSpace(string(data))) > 0 {
		if err := checkNoDuplicateJSONKeys(data); err != nil {
			return fmt.Errorf("parsing existing shard %s: %w", shardPath, err)
		}
		if err := json.Unmarshal(data, &entries); err != nil {
			return fmt.Errorf("parsing existing shard %s: %w", shardPath, err)
		}
	}

	// Round-trip `tuple` through JSON so typed slices/maps normalize identically to loaded shards.
	encoded, err := marshalCompactNoEscape(tuple)
	if err != nil {
		return err
	}
	var normalized any
	if err := json.Unmarshal(encoded, &normalized); err != nil {
		return err
	}
	entries[name] = normalized

	formatted, err := formatShardEntries(entries)
	if err != nil {
		return err
	}
	return os.WriteFile(shardPath, formatted, 0o644)
}

func shardPrefixFor(name string) string {
	name = strings.TrimPrefix(name, "@")
	parts := strings.Split(name, "/")
	keySeg := parts[0]
	if len(parts) >= 2 && strings.Contains(parts[0], ".") {
		if len(parts[1]) < 2 && len(parts) >= 3 {
			keySeg = parts[2]
		} else {
			keySeg = parts[1]
		}
	}
	lower := strings.ToLower(keySeg)
	if len(lower) > 2 {
		lower = lower[:2]
	}
	repl := strings.NewReplacer(".", "_", "-", "_", "_", "_")
	return repl.Replace(lower)
}

func splitCSV(raw string) []string {
	var out []string
	if strings.TrimSpace(raw) == "" {
		return out
	}
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item != "" {
			out = append(out, item)
		}
	}
	return out
}

func copyDir(src, dst string) error {
	return filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, info.Mode())
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, info.Mode())
		if err != nil {
			return err
		}
		defer out.Close()
		_, err = io.Copy(out, in)
		return err
	})
}
