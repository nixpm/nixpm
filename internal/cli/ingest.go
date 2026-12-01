package cli

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"nixpm.dev/nixpm/internal/nix"
)

const ingestUserAgent = "nixpm/0.1 (+https://github.com/nixpm/nixpm)"

// cmdIngest automates onboarding or updating upstream packages from npm, Go module proxy,
// or crates.io directly into the ultra-compact nixpm/registry 2-char JSON shards.
// Uses pure Go stdlib + `nix hash path --sri` (zero npm, zero Cargo, zero `go get`, zero Python!).
func cmdIngest(args []string) error {
	fs := flag.NewFlagSet("ingest", flag.ContinueOnError)
	regDir := fs.String("registry", "", "Path to local checkout of nixpm/registry (required)")
	customName := fs.String("name", "", "Optional registry package name override (e.g. version slot like hookified_1)")
	depsCSV := fs.String("deps", "", "Explicit comma-separated registry dependency names (overrides auto-detection)")
	buildDepsCSV := fs.String("build-deps", "", "Optional comma-separated Rust build.rs dependency names")
	featuresCSV := fs.String("features", "", "Optional comma-separated Rust crate features")
	nativeCSV := fs.String("native", "", "Optional comma-separated nixpkgs native C deps (e.g. zlib,openssl)")
	libsCSV := fs.String("libs", "", "Optional comma-separated C linker libs for -l (e.g. z,ssl)")
	verify := fs.Bool("verify", true, "Hermetically build and verify nixpm.pkg/v1 ABI via Nix after writing shard")
	dryRun := fs.Bool("dry-run", false, "Print the generated compact JSON tuple without modifying registry files")
	if err := fs.Parse(reorderFlags(args, map[string]bool{"verify": true, "dry-run": true})); err != nil {
		return err
	}

	if fs.NArg() != 1 || (*regDir == "" && !*dryRun) {
		return fmt.Errorf("usage: nixpm ingest --registry <dir> <npm:pkg[@ver] | gomod:mod[@ver] | crate:name[@ver]> [flags]")
	}
	rawSpec := fs.Arg(0)

	var absReg string
	if *regDir != "" {
		var err error
		absReg, err = filepath.Abs(*regDir)
		if err != nil {
			return err
		}
	}

	colon := strings.IndexByte(rawSpec, ':')
	if colon <= 0 {
		return fmt.Errorf("invalid spec %q (expected npm:pkg[@ver], gomod:mod[@ver], or crate:name[@ver])", rawSpec)
	}
	scheme := rawSpec[:colon]
	body := rawSpec[colon+1:]

	var res *ingestedPkg
	var err error
	switch scheme {
	case "npm":
		res, err = ingestNPM(body)
	case "gomod":
		res, err = ingestGoMod(body)
	case "crate":
		res, err = ingestCrate(body)
	default:
		return fmt.Errorf("unsupported ingest scheme %q (supported: npm:, gomod:, crate:)", scheme)
	}
	if err != nil {
		return err
	}

	pkgName := res.DefaultName
	if *customName != "" {
		pkgName = *customName
		if res.Ecosystem == "js" && pkgName != res.DefaultName {
			res.Extra["pkg"] = res.DefaultName
		}
	}

	// Determine final dependency list
	var deps []string
	var missingDeps []string
	if strings.TrimSpace(*depsCSV) != "" {
		deps = splitCSV(*depsCSV)
	} else if len(res.DetectedDeps) > 0 && absReg != "" {
		existing := listExistingRegistryPackages(absReg, res.Ecosystem)
		for _, d := range res.DetectedDeps {
			if existing[d] {
				deps = append(deps, d)
			} else {
				missingDeps = append(missingDeps, d)
			}
		}
		sort.Strings(deps)
		sort.Strings(missingDeps)
	}

	if bd := splitCSV(*buildDepsCSV); len(bd) > 0 {
		res.Extra["buildDeps"] = bd
	}
	if feats := splitCSV(*featuresCSV); len(feats) > 0 {
		res.Extra["features"] = feats
	}
	if native := splitCSV(*nativeCSV); len(native) > 0 {
		res.Extra["native"] = native
	}
	if libs := splitCSV(*libsCSV); len(libs) > 0 {
		res.Extra["libs"] = libs
	}

	// Build compact 1-line JSON tuple: [version, srcSpec, hash, deps?, extra?]
	tuple := []any{res.Version, res.SrcSpec, res.Hash}
	if len(deps) > 0 || len(res.Extra) > 0 {
		if len(deps) == 0 {
			tuple = append(tuple, nil)
		} else {
			tuple = append(tuple, deps)
		}
	}
	if len(res.Extra) > 0 {
		tuple = append(tuple, res.Extra)
	}

	encoded, err := json.Marshal(tuple)
	if err != nil {
		return err
	}
	fmt.Printf("Ingested %s/%s@%s:\n  %q: %s\n", res.Ecosystem, pkgName, res.Version, pkgName, string(encoded))
	if len(missingDeps) > 0 {
		fmt.Printf("  Note: %d upstream deps not yet in registry (%s) — ingest them too or pass --deps\n",
			len(missingDeps), strings.Join(missingDeps, ", "))
	}

	if *dryRun {
		return nil
	}

	prefix := shardPrefixFor(pkgName)
	shardRel := filepath.Join("pkg", res.Ecosystem, prefix+".json")
	shardPath := filepath.Join(absReg, shardRel)
	if err := upsertShardEntry(shardPath, pkgName, tuple); err != nil {
		return err
	}
	fmt.Printf("Updated shard %s\n", shardPath)

	if *verify {
		runner := nix.NewRunner(nil, nil)
		system, err := runner.CurrentSystem()
		if err != nil {
			return err
		}
		installable := fmt.Sprintf("path:%s#packages.%s.\"%s/%s\"", absReg, system, res.Ecosystem, pkgName)
		fmt.Printf("Verifying hermetic Nix build: %s...\n", installable)
		outPaths, err := runner.BuildInstallables([]string{installable})
		if err != nil {
			return fmt.Errorf("hermetic verification failed: %w", err)
		}
		pm, err := nix.LoadPkgManifest(outPaths[0])
		if err != nil {
			return fmt.Errorf("ABI v1 check failed: %w", err)
		}
		fmt.Printf("Verified ABI %s: %s -> %s (artifact=%s)\n", pm.Schema, pm.ID, pm.StorePath, pm.Artifacts.Lib)
	}
	return nil
}

type ingestedPkg struct {
	Ecosystem    string
	DefaultName  string
	Version      string
	SrcSpec      string
	Hash         string
	DetectedDeps []string
	Extra        map[string]any
}

func splitSpecVersion(body string) (string, string) {
	// Split on the LAST '@' so scoped npm names like @eslint/core@1.2.1 work cleanly!
	idx := strings.LastIndexByte(body, '@')
	if idx <= 0 {
		return body, ""
	}
	return body[:idx], body[idx+1:]
}

func httpGetBytes(url string) ([]byte, error) {
	client := &http.Client{Timeout: 60 * time.Second}
	req, err := http.NewRequest("GET", url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", ingestUserAgent)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func nixHashPathSRI(dir string) (string, error) {
	cmd := exec.Command("nix", "hash", "path", "--sri", dir)
	var out, stderr bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("nix hash path --sri failed: %w\n%s", err, strings.TrimSpace(stderr.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

func ingestNPM(body string) (*ingestedPkg, error) {
	name, ver := splitSpecVersion(body)
	if name == "" {
		return nil, fmt.Errorf("empty npm package name")
	}
	if ver == "" {
		metaBytes, err := httpGetBytes("https://registry.npmjs.org/" + name + "/latest")
		if err != nil {
			return nil, fmt.Errorf("resolving latest npm version for %s: %w", name, err)
		}
		var meta struct {
			Version string `json:"version"`
		}
		if err := json.Unmarshal(metaBytes, &meta); err != nil || meta.Version == "" {
			return nil, fmt.Errorf("could not parse latest npm version for %s", name)
		}
		ver = meta.Version
	}

	tarBase := name
	if slash := strings.LastIndexByte(name, '/'); slash >= 0 {
		tarBase = name[slash+1:]
	}
	tarURL := fmt.Sprintf("https://registry.npmjs.org/%s/-/%s-%s.tgz", name, tarBase, ver)
	raw, err := httpGetBytes(tarURL)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", tarURL, err)
	}

	tmp, err := os.MkdirTemp("", "nixpm-ingest-npm-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	unpacked, err := unpackTarGzStripRoot(raw, tmp)
	if err != nil {
		return nil, fmt.Errorf("unpacking npm tarball: %w", err)
	}
	hash, err := nixHashPathSRI(unpacked)
	if err != nil {
		return nil, err
	}

	extra := map[string]any{}
	var deps []string
	if pkgBytes, err := os.ReadFile(filepath.Join(unpacked, "package.json")); err == nil {
		var pj struct {
			Description  string            `json:"description"`
			License      any               `json:"license"`
			Bin          any               `json:"bin"`
			Dependencies map[string]string `json:"dependencies"`
		}
		if err := json.Unmarshal(pkgBytes, &pj); err == nil {
			if pj.Description != "" {
				extra["desc"] = pj.Description
			}
			if lic, ok := pj.License.(string); ok && lic != "" {
				extra["license"] = lic
			}
			switch b := pj.Bin.(type) {
			case string:
				if b != "" {
					extra["bin"] = map[string]string{tarBase: strings.TrimPrefix(b, "./")}
				}
			case map[string]any:
				bins := make(map[string]string, len(b))
				for k, v := range b {
					if s, ok := v.(string); ok && s != "" {
						bins[k] = strings.TrimPrefix(s, "./")
					}
				}
				if len(bins) > 0 {
					extra["bin"] = bins
				}
			}
			for d := range pj.Dependencies {
				deps = append(deps, d)
			}
		}
	}

	return &ingestedPkg{
		Ecosystem:    "js",
		DefaultName:  name,
		Version:      ver,
		SrcSpec:      fmt.Sprintf("npm:%s@%s", name, ver),
		Hash:         hash,
		DetectedDeps: deps,
		Extra:        extra,
	}, nil
}

func escapeGoModPath(mod string) string {
	var b strings.Builder
	for i := 0; i < len(mod); i++ {
		c := mod[i]
		if c >= 'A' && c <= 'Z' {
			b.WriteByte('!')
			b.WriteByte(c + ('a' - 'A'))
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func ingestGoMod(body string) (*ingestedPkg, error) {
	modPath, ver := splitSpecVersion(body)
	if modPath == "" {
		return nil, fmt.Errorf("empty Go module path")
	}
	escaped := escapeGoModPath(modPath)
	if ver == "" {
		metaBytes, err := httpGetBytes(fmt.Sprintf("https://proxy.golang.org/%s/@latest", escaped))
		if err != nil {
			return nil, fmt.Errorf("resolving latest Go module version for %s: %w", modPath, err)
		}
		var meta struct {
			Version string `json:"Version"`
		}
		if err := json.Unmarshal(metaBytes, &meta); err != nil || meta.Version == "" {
			return nil, fmt.Errorf("could not parse latest version for %s", modPath)
		}
		ver = meta.Version
	}

	zipURL := fmt.Sprintf("https://proxy.golang.org/%s/@v/%s.zip", escaped, ver)
	raw, err := httpGetBytes(zipURL)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", zipURL, err)
	}

	tmp, err := os.MkdirTemp("", "nixpm-ingest-go-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	// Matches registry.nix `pkgs.fetchzip { stripRoot = false; }`!
	if err := unpackZip(raw, tmp); err != nil {
		return nil, fmt.Errorf("unpacking Go module zip: %w", err)
	}
	hash, err := nixHashPathSRI(tmp)
	if err != nil {
		return nil, err
	}

	// Parse direct requires from go.mod if present
	var deps []string
	goModFile := filepath.Join(tmp, filepath.FromSlash(modPath+"@"+ver), "go.mod")
	if gmBytes, err := os.ReadFile(goModFile); err == nil {
		deps = parseGoModRequires(string(gmBytes))
	}

	return &ingestedPkg{
		Ecosystem:    "go",
		DefaultName:  modPath,
		Version:      ver,
		SrcSpec:      fmt.Sprintf("gomod:%s@%s", modPath, ver),
		Hash:         hash,
		DetectedDeps: deps,
		Extra:        map[string]any{},
	}, nil
}

func parseGoModRequires(content string) []string {
	var deps []string
	inBlock := false
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "//") {
			continue
		}
		if strings.HasPrefix(line, "require (") {
			inBlock = true
			continue
		}
		if inBlock && line == ")" {
			inBlock = false
			continue
		}
		if strings.Contains(line, "// indirect") {
			continue
		}
		if idx := strings.Index(line, "//"); idx >= 0 {
			line = strings.TrimSpace(line[:idx])
		}
		if strings.HasPrefix(line, "require ") && !inBlock {
			fields := strings.Fields(strings.TrimPrefix(line, "require "))
			if len(fields) >= 2 {
				deps = append(deps, fields[0])
			}
		} else if inBlock {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				deps = append(deps, fields[0])
			}
		}
	}
	return deps
}

func ingestCrate(body string) (*ingestedPkg, error) {
	name, ver := splitSpecVersion(body)
	if name == "" {
		return nil, fmt.Errorf("empty Rust crate name")
	}

	var apiDesc, apiLicense string
	if ver == "" {
		metaBytes, err := httpGetBytes("https://crates.io/api/v1/crates/" + name)
		if err != nil {
			return nil, fmt.Errorf("resolving latest crates.io version for %s: %w", name, err)
		}
		var resp struct {
			Crate struct {
				MaxStableVersion string `json:"max_stable_version"`
				NewestVersion    string `json:"newest_version"`
				Description      string `json:"description"`
			} `json:"crate"`
		}
		if err := json.Unmarshal(metaBytes, &resp); err != nil {
			return nil, fmt.Errorf("parsing crates.io metadata for %s: %w", name, err)
		}
		ver = resp.Crate.MaxStableVersion
		if ver == "" {
			ver = resp.Crate.NewestVersion
		}
		if ver == "" {
			return nil, fmt.Errorf("could not resolve version for crate %s", name)
		}
		apiDesc = strings.TrimSpace(resp.Crate.Description)
	}

	crateURL := fmt.Sprintf("https://static.crates.io/crates/%s/%s-%s.crate", name, name, ver)
	raw, err := httpGetBytes(crateURL)
	if err != nil {
		return nil, fmt.Errorf("downloading %s: %w", crateURL, err)
	}

	tmp, err := os.MkdirTemp("", "nixpm-ingest-crate-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	unpacked, err := unpackTarGzStripRoot(raw, tmp)
	if err != nil {
		return nil, fmt.Errorf("unpacking crate tarball: %w", err)
	}
	hash, err := nixHashPathSRI(unpacked)
	if err != nil {
		return nil, err
	}

	extra := map[string]any{}
	var deps []string
	if ctBytes, err := os.ReadFile(filepath.Join(unpacked, "Cargo.toml")); err == nil {
		edition, desc, lic, isProcMacro, libPath, cargoDeps := parseBasicCargoToml(string(ctBytes))
		if edition != "" && edition != "2021" {
			extra["edition"] = edition
		}
		if isProcMacro {
			extra["type"] = "proc-macro"
		}
		if libPath != "" && libPath != "src/lib.rs" {
			extra["entry"] = libPath
		}
		if desc != "" {
			extra["desc"] = desc
		} else if apiDesc != "" {
			extra["desc"] = apiDesc
		}
		if lic != "" {
			extra["license"] = lic
		} else if apiLicense != "" {
			extra["license"] = apiLicense
		}
		deps = cargoDeps
	}

	return &ingestedPkg{
		Ecosystem:    "rust",
		DefaultName:  name,
		Version:      ver,
		SrcSpec:      fmt.Sprintf("crate:%s@%s", name, ver),
		Hash:         hash,
		DetectedDeps: deps,
		Extra:        extra,
	}, nil
}

func parseBasicCargoToml(content string) (edition, desc, license string, isProcMacro bool, libPath string, deps []string) {
	section := ""
	seenDep := map[string]bool{}
	for _, rawLine := range strings.Split(content, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = strings.TrimSpace(line[1 : len(line)-1])
			continue
		}
		eq := strings.IndexByte(line, '=')
		if eq <= 0 {
			continue
		}
		k := strings.TrimSpace(line[:eq])
		v := strings.TrimSpace(line[eq+1:])
		unq := strings.Trim(v, `"'`)

		switch section {
		case "package":
			switch k {
			case "edition":
				edition = unq
			case "description":
				desc = unq
			case "license":
				license = unq
			}
		case "lib":
			switch k {
			case "proc-macro":
				if v == "true" {
					isProcMacro = true
				}
			case "path":
				libPath = unq
			}
		case "dependencies":
			// Skip clearly optional deps unless user passes --deps
			if strings.Contains(v, "optional = true") || strings.Contains(v, "optional=true") {
				continue
			}
			if !seenDep[k] {
				seenDep[k] = true
				deps = append(deps, k)
			}
		}
		if strings.HasPrefix(section, "dependencies.") {
			depName := strings.TrimPrefix(section, "dependencies.")
			if !strings.Contains(depName, ".") && !seenDep[depName] && k != "optional" {
				seenDep[depName] = true
				deps = append(deps, depName)
			}
		}
	}
	return
}

func listExistingRegistryPackages(absReg, eco string) map[string]bool {
	out := make(map[string]bool)
	ecoDir := filepath.Join(absReg, "pkg", eco)
	entries, err := os.ReadDir(ecoDir)
	if err != nil {
		return out
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(ecoDir, e.Name()))
		if err != nil {
			continue
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(data, &m); err == nil {
			for k := range m {
				out[k] = true
			}
		}
	}
	return out
}

func unpackTarGzStripRoot(raw []byte, dst string) (string, error) {
	gz, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return "", err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)

	extractRoot := filepath.Join(dst, "extract")
	if err := os.MkdirAll(extractRoot, 0o755); err != nil {
		return "", err
	}

	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", err
		}
		clean := filepath.Clean(hdr.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		target := filepath.Join(extractRoot, clean)
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return "", err
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			mode := os.FileMode(hdr.Mode) & 0o777
			if mode == 0 {
				mode = 0o644
			}
			f, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
			if err != nil {
				return "", err
			}
			_, cpErr := io.Copy(f, tr)
			_ = f.Close()
			if cpErr != nil {
				return "", cpErr
			}
		case tar.TypeSymlink:
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return "", err
			}
			_ = os.Remove(target)
			if err := os.Symlink(hdr.Linkname, target); err != nil {
				return "", err
			}
		}
	}

	// Match Nix `fetchzip` stripRoot = true: if extractRoot has a single top-level directory, return it!
	entries, err := os.ReadDir(extractRoot)
	if err != nil {
		return "", err
	}
	if len(entries) == 1 && entries[0].IsDir() {
		return filepath.Join(extractRoot, entries[0].Name()), nil
	}
	return extractRoot, nil
}

func unpackZip(raw []byte, dst string) error {
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return err
	}
	for _, f := range zr.File {
		clean := filepath.Clean(f.Name)
		if strings.HasPrefix(clean, "..") || filepath.IsAbs(clean) {
			continue
		}
		target := filepath.Join(dst, clean)
		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		rc, err := f.Open()
		if err != nil {
			return err
		}
		mode := f.Mode() & 0o777
		if mode == 0 {
			mode = 0o644
		}
		out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
		if err != nil {
			_ = rc.Close()
			return err
		}
		_, cpErr := io.Copy(out, rc)
		_ = out.Close()
		_ = rc.Close()
		if cpErr != nil {
			return cpErr
		}
	}
	return nil
}
