package shim

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"nixpm.dev/nixpm/internal/nix"
)

// JSResolveMap is a precomputed, Nix-store-immutable module resolution index emitted at
// `nixpm install` (and `nixpm package`) time. Node 24's synchronous `module.registerHooks`
// uses it to resolve bare package imports and immutable `/nix/store` relative CJS modules
// in O(1) memory lookups instead of walking `node_modules` directories and probing extensions.
type JSResolveMap struct {
	Version  int                      `json:"version"`
	RootDirs []string                 `json:"rootDirs"`
	Packages map[string]*JSPkgResolve `json:"packages"`
	Scopes   map[string]*JSScope      `json:"scopes"`
}

type JSPkgResolve struct {
	Dir        string            `json:"dir"`
	HasExports bool              `json:"hasExports,omitempty"`
	ESM        map[string]string `json:"esm,omitempty"`
	CJS        map[string]string `json:"cjs,omitempty"`
	Files      []string          `json:"files,omitempty"`
}

type JSScope struct {
	Deps map[string]string `json:"deps"`
}

// JSDirectEntry describes one direct JS dependency (package or workspace member).
type JSDirectEntry struct {
	ImportName string
	LibDir     string
	Immutable  bool // true for /nix/store packages; false for mutable local workspace dirs
}

const maxIndexedFilesPerPkg = 2500

// BuildJSResolveMap constructs the precomputed JS resolution map for a project or packaged app.
func BuildJSResolveMap(rootDir string, directs []JSDirectEntry, allPkgs []*nix.PkgManifest) (*JSResolveMap, error) {
	rootDirs := collectCanonicalDirs(rootDir)
	rm := &JSResolveMap{
		Version:  1,
		RootDirs: rootDirs,
		Packages: make(map[string]*JSPkgResolve),
		Scopes:   make(map[string]*JSScope),
	}

	// 1. Index every immutable Nix store JS package in the resolved DAG
	libDirByStore := make(map[string]string, len(allPkgs))
	for _, pkg := range allPkgs {
		if pkg.Ecosystem != "js" {
			continue
		}
		libRel := pkg.Artifacts.Lib
		if libRel == "" {
			libRel = "lib"
		}
		libDir := filepath.Clean(filepath.Join(pkg.StorePath, libRel))
		libDirByStore[pkg.StorePath] = libDir
		if _, exists := rm.Packages[libDir]; !exists {
			rm.Packages[libDir] = indexJSPkgDir(libDir, true, pkg.MetaStringSlice("runtimeFiles"))
		}
	}

	// 2. Build per-package strict dependency scopes (enforces isolation & self-referencing)
	for _, pkg := range allPkgs {
		if pkg.Ecosystem != "js" {
			continue
		}
		libDir := libDirByStore[pkg.StorePath]
		deps := make(map[string]string, len(pkg.Deps)+1)
		for _, dep := range pkg.Deps {
			alias := dep.Alias
			if alias == "" {
				alias = dep.Name
			}
			depLib := libDirByStore[dep.StorePath]
			if depLib == "" {
				depLib = filepath.Clean(filepath.Join(dep.StorePath, "lib"))
			}
			deps[alias] = depLib
		}
		// Node.js supports package self-referencing when `exports` is defined
		if entry := rm.Packages[libDir]; entry != nil && entry.HasExports {
			if pkgName := pkg.MetaString("packageName"); pkgName != "" {
				if _, exists := deps[pkgName]; !exists {
					deps[pkgName] = libDir
				}
			}
		}
		rm.Scopes[libDir] = &JSScope{Deps: deps}
	}

	// 3. Build root scope from direct JS dependencies + local JS workspace members
	rootDeps := make(map[string]string, len(directs))
	for _, d := range directs {
		if d.ImportName == "" || d.LibDir == "" {
			continue
		}
		cleanDir := filepath.Clean(d.LibDir)
		rootDeps[d.ImportName] = cleanDir
		if _, exists := rm.Packages[cleanDir]; !exists {
			rm.Packages[cleanDir] = indexJSPkgDir(cleanDir, d.Immutable, nil)
		}
	}
	rm.Scopes["__root__"] = &JSScope{Deps: rootDeps}

	return rm, nil
}

func collectCanonicalDirs(dir string) []string {
	if dir == "" {
		return nil
	}
	clean := filepath.Clean(dir)
	out := []string{clean}
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		real = filepath.Clean(real)
		if real != clean {
			out = append(out, real)
		}
	}
	return out
}

// DefaultV8CacheDir returns the shared cross-project Node 24 V8 bytecode cache directory.
// Because /nix/store paths are content-addressed and immutable, V8 bytecode cached for
// eslint, typescript, zod, etc. in one project is 100% valid across every other project!
func DefaultV8CacheDir(nixpmRoot string) string {
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		return filepath.Join(xdg, "nixpm", "v8-cache")
	}
	if home := os.Getenv("HOME"); home != "" {
		return filepath.Join(home, ".cache", "nixpm", "v8-cache")
	}
	return filepath.Join(nixpmRoot, "js", "v8-cache")
}

// ResolveJSBinEntry resolves the concrete JS entrypoint path for a package CLI binary
// by inspecting <storePath>/lib/package.json's "bin" field.
func ResolveJSBinEntry(storePath, binName string) string {
	libDir := filepath.Join(storePath, "lib")
	data, err := os.ReadFile(filepath.Join(libDir, "package.json"))
	if err != nil {
		return ""
	}
	var raw struct {
		Bin any `json:"bin"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || raw.Bin == nil {
		return ""
	}
	var rel string
	switch v := raw.Bin.(type) {
	case string:
		rel = v
	case map[string]any:
		if s, ok := v[binName].(string); ok {
			rel = s
		}
	}
	if rel == "" {
		return ""
	}
	full := filepath.Clean(filepath.Join(libDir, filepath.FromSlash(rel)))
	if !strings.HasPrefix(full, libDir+string(filepath.Separator)) {
		return ""
	}
	if isRegularFile(full) {
		return full
	}
	return ""
}

// precomputedStoreResolve is the optional build-time index emitted at
// `$out/nixpm-resolve.json` by js.nix so `nixpm install` avoids WalkDir over /nix/store.
type precomputedStoreResolve struct {
	Files []string `json:"files"`
}

func indexJSPkgDir(libDir string, immutable bool, embeddedFiles []string) *JSPkgResolve {
	entry := &JSPkgResolve{
		Dir: libDir,
		ESM: make(map[string]string),
		CJS: make(map[string]string),
	}

	pkgJSONPath := filepath.Join(libDir, "package.json")
	data, err := os.ReadFile(pkgJSONPath)
	if err == nil {
		parsePackageJSONExports(libDir, data, entry)
	}

	// Only pre-index the file list for immutable Nix store packages so mutable
	// local workspace edits can never go stale. Prefer runtimeFiles embedded in
	// nixpm-pkg.json (0 extra open() calls!), falling back to legacy nixpm-resolve.json
	// or WalkDir.
	if immutable {
		if len(embeddedFiles) > 0 {
			entry.Files = embeddedFiles
		} else {
			prePath := filepath.Join(filepath.Dir(libDir), "nixpm-resolve.json")
			if preData, err := os.ReadFile(prePath); err == nil {
				var pre precomputedStoreResolve
				if json.Unmarshal(preData, &pre) == nil && len(pre.Files) > 0 {
					entry.Files = pre.Files
				}
			}
			if entry.Files == nil {
				entry.Files = collectImmutableJSFiles(libDir)
			}
		}
	}

	if len(entry.ESM) == 0 {
		entry.ESM = nil
	}
	if len(entry.CJS) == 0 {
		entry.CJS = nil
	}
	return entry
}

func collectImmutableJSFiles(libDir string) []string {
	var files []string
	exceeded := false
	_ = filepath.WalkDir(libDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if p != libDir && (name == "node_modules" || name == ".git") {
				return filepath.SkipDir
			}
			return nil
		}
		// Skip symlinks (e.g. inside node_modules) and non-runtime files (.d.ts, .map, docs)
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		name := d.Name()
		if !(strings.HasSuffix(name, ".js") ||
			strings.HasSuffix(name, ".cjs") ||
			strings.HasSuffix(name, ".mjs") ||
			strings.HasSuffix(name, ".json") ||
			strings.HasSuffix(name, ".node")) {
			return nil
		}
		rel, err := filepath.Rel(libDir, p)
		if err != nil {
			return nil
		}
		files = append(files, filepath.ToSlash(rel))
		if len(files) > maxIndexedFilesPerPkg {
			exceeded = true
			return fs.SkipAll
		}
		return nil
	})
	if exceeded || len(files) == 0 {
		return nil
	}
	sort.Strings(files)
	return files
}

// --- Order-preserving JSON parsing for Node.js `package.json` `exports` ---

type orderedKV struct {
	Key string
	Val orderedValue
}

type orderedValue struct {
	Kind string // "null", "string", "array", "object", "other"
	Str  string
	Arr  []orderedValue
	Obj  []orderedKV
}

func parseOrderedJSON(data []byte) (orderedValue, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	return decodeOrderedValue(dec)
}

func decodeOrderedValue(dec *json.Decoder) (orderedValue, error) {
	tok, err := dec.Token()
	if err != nil {
		return orderedValue{}, err
	}
	switch v := tok.(type) {
	case nil:
		return orderedValue{Kind: "null"}, nil
	case string:
		return orderedValue{Kind: "string", Str: v}, nil
	case json.Delim:
		switch v {
		case '[':
			var arr []orderedValue
			for dec.More() {
				item, err := decodeOrderedValue(dec)
				if err != nil {
					return orderedValue{}, err
				}
				arr = append(arr, item)
			}
			if _, err := dec.Token(); err != nil {
				return orderedValue{}, err
			}
			return orderedValue{Kind: "array", Arr: arr}, nil
		case '{':
			var obj []orderedKV
			for dec.More() {
				kTok, err := dec.Token()
				if err != nil {
					return orderedValue{}, err
				}
				key, ok := kTok.(string)
				if !ok {
					return orderedValue{}, fmt.Errorf("expected object key")
				}
				val, err := decodeOrderedValue(dec)
				if err != nil {
					return orderedValue{}, err
				}
				obj = append(obj, orderedKV{Key: key, Val: val})
			}
			if _, err := dec.Token(); err != nil {
				return orderedValue{}, err
			}
			return orderedValue{Kind: "object", Obj: obj}, nil
		}
	}
	return orderedValue{Kind: "other"}, nil
}

var (
	esmConditions = map[string]bool{
		"node":        true,
		"node-addons": true,
		"import":      true,
		"default":     true,
	}
	cjsConditions = map[string]bool{
		"node":        true,
		"node-addons": true,
		"require":     true,
		"module-sync": true,
		"default":     true,
	}
)

func parsePackageJSONExports(libDir string, data []byte, out *JSPkgResolve) {
	root, err := parseOrderedJSON(data)
	if err != nil && err != io.EOF {
		return
	}
	if root.Kind != "object" {
		return
	}

	var (
		hasExports bool
		exportsVal orderedValue
		mainStr    string
	)
	for _, kv := range root.Obj {
		switch kv.Key {
		case "exports":
			if kv.Val.Kind != "null" {
				hasExports = true
				exportsVal = kv.Val
			}
		case "main":
			if kv.Val.Kind == "string" {
				mainStr = kv.Val.Str
			}
		}
	}

	if hasExports {
		out.HasExports = true
		switch exportsVal.Kind {
		case "string", "array":
			if p := resolveExportTarget(libDir, exportsVal, esmConditions); p != "" {
				out.ESM["."] = p
			}
			if p := resolveExportTarget(libDir, exportsVal, cjsConditions); p != "" {
				out.CJS["."] = p
			}
		case "object":
			if len(exportsVal.Obj) == 0 {
				return
			}
			isSubpathMap := strings.HasPrefix(exportsVal.Obj[0].Key, ".")
			if isSubpathMap {
				for _, kv := range exportsVal.Obj {
					if !strings.HasPrefix(kv.Key, ".") || strings.Contains(kv.Key, "*") {
						continue
					}
					if p := resolveExportTarget(libDir, kv.Val, esmConditions); p != "" {
						out.ESM[kv.Key] = p
					}
					if p := resolveExportTarget(libDir, kv.Val, cjsConditions); p != "" {
						out.CJS[kv.Key] = p
					}
				}
			} else {
				if p := resolveExportTarget(libDir, exportsVal, esmConditions); p != "" {
					out.ESM["."] = p
				}
				if p := resolveExportTarget(libDir, exportsVal, cjsConditions); p != "" {
					out.CJS["."] = p
				}
			}
		}
		return
	}

	// No `exports` field: resolve legacy `main` (or `index.js`) + `./package.json`
	if mainEntry := resolveLegacyMain(libDir, mainStr); mainEntry != "" {
		out.ESM["."] = mainEntry
		out.CJS["."] = mainEntry
	}
	pkgPath := filepath.Join(libDir, "package.json")
	if isRegularFile(pkgPath) {
		out.ESM["./package.json"] = pkgPath
		out.CJS["./package.json"] = pkgPath
	}
}

func resolveExportTarget(libDir string, val orderedValue, conds map[string]bool) string {
	switch val.Kind {
	case "null":
		return ""
	case "string":
		if !strings.HasPrefix(val.Str, "./") || strings.Contains(val.Str, "*") {
			return ""
		}
		full := filepath.Clean(filepath.Join(libDir, filepath.FromSlash(val.Str)))
		if !strings.HasPrefix(full, libDir+string(filepath.Separator)) && full != libDir {
			return ""
		}
		if isRegularFile(full) {
			return full
		}
		return ""
	case "array":
		for _, elem := range val.Arr {
			if p := resolveExportTarget(libDir, elem, conds); p != "" {
				return p
			}
		}
		return ""
	case "object":
		// Exact JSON key order determines precedence in Node.js conditional exports!
		for _, kv := range val.Obj {
			if conds[kv.Key] {
				if p := resolveExportTarget(libDir, kv.Val, conds); p != "" {
					return p
				}
			}
		}
		return ""
	}
	return ""
}

func resolveLegacyMain(libDir, mainField string) string {
	var candidates []string
	if mainField != "" {
		base := filepath.Clean(filepath.Join(libDir, filepath.FromSlash(mainField)))
		if strings.HasPrefix(base, libDir+string(filepath.Separator)) || base == libDir {
			candidates = append(candidates,
				base,
				base+".js",
				base+".json",
				base+".node",
				filepath.Join(base, "index.js"),
				filepath.Join(base, "index.json"),
				filepath.Join(base, "index.node"),
			)
		}
	}
	candidates = append(candidates,
		filepath.Join(libDir, "index.js"),
		filepath.Join(libDir, "index.json"),
		filepath.Join(libDir, "index.node"),
	)
	for _, c := range candidates {
		if isRegularFile(c) {
			return c
		}
	}
	return ""
}

func isRegularFile(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir()
}

// RenderNixpmJSLoaderMJS returns the `.nixpm/js/nixpm-loader.mjs` source with the
// precomputed resolve map inlined directly as a JS object literal so Node 24's V8
// compile cache compiles it into binary bytecode ONCE (zero openat/readFileSync/JSON.parse!).
func RenderNixpmJSLoaderMJS(resolveMapJSON []byte) string {
	trimmed := strings.TrimSpace(string(resolveMapJSON))
	if trimmed == "" {
		trimmed = "null"
	}
	return strings.Replace(NixpmJSLoaderMJS, "__NIXPM_INLINE_RESOLVE_MAP__", trimmed, 1)
}

// NixpmJSLoaderMJS is the zero-dependency Node 24 synchronous module resolution hook
// emitted at `.nixpm/js/nixpm-loader.mjs` and loaded via `NODE_OPTIONS=--import=...`.
const NixpmJSLoaderMJS = `// Generated by nixpm — Purpose-built for Nix zero-ENOENT JS/TS module resolver.
// Uses Node 24's synchronous module.registerHooks() + V8-cached inlined /nix/store resolve map.
// Opt out anytime with NIXPM_NO_FAST_LOADER=1.
import module from "node:module";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

if (process.env.NIXPM_NO_FAST_LOADER !== "1" && typeof module.registerHooks === "function") {
  const rawMap = __NIXPM_INLINE_RESOLVE_MAP__;

  if (rawMap && rawMap.packages && rawMap.scopes) {
    const mapDir = path.dirname(fileURLToPath(import.meta.url));
    const rootDirs = (rawMap.rootDirs || []).map((d) => {
      const resolved = d === "__APP_ROOT__" ? mapDir : d;
      return resolved.endsWith(path.sep) ? resolved : resolved + path.sep;
    });
    const packages = rawMap.packages;
    const scopes = rawMap.scopes;
    const fileSets = new Map();
    const urlCache = new Map();

    const toFileURL = (absPath) => {
      let u = urlCache.get(absPath);
      if (u === undefined) {
        u = pathToFileURL(absPath).href;
        urlCache.set(absPath, u);
      }
      return u;
    };

    const getFileSet = (libDir) => {
      let s = fileSets.get(libDir);
      if (s !== undefined) return s;
      const pkg = packages[libDir];
      if (!pkg || !Array.isArray(pkg.files)) {
        fileSets.set(libDir, null);
        return null;
      }
      s = new Set(pkg.files);
      fileSets.set(libDir, s);
      return s;
    };

    const resolveInImmutablePkg = (libDir, rel, isDirOnly) => {
      const fset = getFileSet(libDir);
      if (!fset) return null;
      if (!isDirOnly) {
        if (fset.has(rel)) return path.join(libDir, rel);
        if (fset.has(rel + ".js")) return path.join(libDir, rel + ".js");
        if (fset.has(rel + ".json")) return path.join(libDir, rel + ".json");
        if (fset.has(rel + ".node")) return path.join(libDir, rel + ".node");
      }
      const cleanRel = rel.endsWith("/") ? rel.slice(0, -1) : rel;
      const pkgPrefix = cleanRel === "" ? "" : cleanRel + "/";
      if (!fset.has(pkgPrefix + "package.json")) {
        if (fset.has(pkgPrefix + "index.js")) return path.join(libDir, pkgPrefix + "index.js");
        if (fset.has(pkgPrefix + "index.json")) return path.join(libDir, pkgPrefix + "index.json");
        if (fset.has(pkgPrefix + "index.node")) return path.join(libDir, pkgPrefix + "index.node");
      }
      return null;
    };

    const extractStoreLibDir = (p) => {
      if (!p.startsWith("/nix/store/")) return null;
      const idx = p.indexOf("/lib/", 11);
      if (idx === -1) return null;
      return p.slice(0, idx + 4);
    };

    const findScope = (parentPath) => {
      const libDir = extractStoreLibDir(parentPath);
      if (libDir) {
        const sc = scopes[libDir];
        return sc ? { scope: sc, libDir } : null;
      }
      for (let i = 0; i < rootDirs.length; i++) {
        if (parentPath.startsWith(rootDirs[i])) {
          const sc = scopes["__root__"];
          return sc ? { scope: sc, libDir: null } : null;
        }
      }
      return null;
    };

    const parseBareSpecifier = (spec) => {
      if (spec.charCodeAt(0) === 64) {
        const s1 = spec.indexOf("/");
        if (s1 === -1) return null;
        const s2 = spec.indexOf("/", s1 + 1);
        if (s2 === -1) return [spec, "."];
        return [spec.slice(0, s2), "./" + spec.slice(s2 + 1)];
      }
      const s = spec.indexOf("/");
      if (s === -1) return [spec, "."];
      return [spec.slice(0, s), "./" + spec.slice(s + 1)];
    };

    // Track require.resolve(..., { paths }) calls so we only short-circuit missing
    // optional deps (like debug -> supports-color) when no custom search paths were given.
    let inCustomPaths = 0;
    const origResolveFilename = module._resolveFilename;
    if (typeof origResolveFilename === "function") {
      module._resolveFilename = function (req, parent, isMain, options) {
        if (options && Array.isArray(options.paths) && options.paths.length > 0) {
          inCustomPaths++;
          try {
            return origResolveFilename.call(this, req, parent, isMain, options);
          } finally {
            inCustomPaths--;
          }
        }
        return origResolveFilename.call(this, req, parent, isMain, options);
      };
    }

    module.registerHooks({
      resolve(specifier, context, nextResolve) {
        const parentURL = context.parentURL;
        if (!parentURL || !parentURL.startsWith("file://")) {
          return nextResolve(specifier, context);
        }
        const first = specifier.charCodeAt(0);
        // '#', '/', or URL schemes ('node:', 'file:', 'data:')
        if (first === 35 || first === 47 || specifier.includes(":")) {
          return nextResolve(specifier, context);
        }

        const isCJS = Array.isArray(context.conditions) && context.conditions.includes("require");

        // Relative CJS imports inside immutable /nix/store packages -> O(1) pre-indexed file set
        if (first === 46 && (specifier === "." || specifier === ".." || specifier.startsWith("./") || specifier.startsWith("../"))) {
          if (isCJS && !specifier.endsWith("/")) {
            const parentPath = fileURLToPath(parentURL);
            const libDir = extractStoreLibDir(parentPath);
            if (libDir && packages[libDir]) {
              const abs = path.resolve(path.dirname(parentPath), specifier);
              const prefix = libDir + "/";
              if (abs.startsWith(prefix)) {
                const hit = resolveInImmutablePkg(libDir, abs.slice(prefix.length), false);
                if (hit) {
                  return { url: toFileURL(hit), shortCircuit: true };
                }
              }
            }
          }
          return nextResolve(specifier, context);
        }

        if (module.isBuiltin(specifier)) {
          return nextResolve(specifier, context);
        }

        const parentPath = fileURLToPath(parentURL);
        const found = findScope(parentPath);
        if (!found) {
          return nextResolve(specifier, context);
        }

        const parsed = parseBareSpecifier(specifier);
        if (!parsed) {
          return nextResolve(specifier, context);
        }
        const [pkgName, subpath] = parsed;
        const depDir = found.scope.deps[pkgName];
        if (!depDir) {
          // Closed-world Nix store guarantee: every scope (both immutable /nix/store/.../lib
          // packages and the project root) can ONLY resolve its declared direct deps!
          // Short-circuiting misses in memory eliminates upward node_modules walks to /,
          // ~/.node_modules, ~/.node_libraries, and lib/node for missing optional/phantom deps.
          if (inCustomPaths === 0 && !process.env.NODE_PATH) {
            const err = new Error("Cannot find module '" + specifier + "'");
            err.code = isCJS ? "MODULE_NOT_FOUND" : "ERR_MODULE_NOT_FOUND";
            throw err;
          }
          return nextResolve(specifier, context);
        }
        const pkg = packages[depDir];
        if (!pkg) {
          return nextResolve(specifier, context);
        }

        const table = isCJS ? pkg.cjs : pkg.esm;
        if (table && Object.prototype.hasOwnProperty.call(table, subpath)) {
          return { url: toFileURL(table[subpath]), shortCircuit: true };
        }

        if (!pkg.hasExports && subpath !== "." && isCJS && !subpath.endsWith("/")) {
          const hit = resolveInImmutablePkg(depDir, subpath.slice(2), false);
          if (hit) {
            return { url: toFileURL(hit), shortCircuit: true };
          }
        }

        return nextResolve(specifier, context);
      },
    });
  }
}
`

// NixpmJSLoaderCJS is the CommonJS helper embedded in `nixpm package` JS derivations
// so direct `#!<node>` binaries install hooks synchronously with ZERO `/bin/sh` overhead.
const NixpmJSLoaderCJS = `// Generated by nixpm — Zero-ENOENT JS/TS module resolver for packaged Nix apps.
"use strict";
const fs = require("node:fs");
const moduleApi = require("node:module");
const path = require("node:path");
const { fileURLToPath, pathToFileURL } = require("node:url");

function installNixpmHooks(mapPath) {
  if (process.env.NIXPM_NO_FAST_LOADER === "1" || typeof moduleApi.registerHooks !== "function") {
    return;
  }
  let rawMap = null;
  try {
    rawMap = JSON.parse(fs.readFileSync(mapPath, "utf8"));
  } catch {
    return;
  }
  if (!rawMap || !rawMap.packages || !rawMap.scopes) return;

  const mapDir = path.dirname(mapPath);
  const rootDirs = (rawMap.rootDirs || []).map((d) => {
    const resolved = d === "__APP_ROOT__" ? mapDir : d;
    return resolved.endsWith(path.sep) ? resolved : resolved + path.sep;
  });
  const packages = rawMap.packages;
  const scopes = rawMap.scopes;
  const fileSets = new Map();
  const urlCache = new Map();

  const toFileURL = (absPath) => {
    let u = urlCache.get(absPath);
    if (u === undefined) {
      u = pathToFileURL(absPath).href;
      urlCache.set(absPath, u);
    }
    return u;
  };

  const getFileSet = (libDir) => {
    let s = fileSets.get(libDir);
    if (s !== undefined) return s;
    const pkg = packages[libDir];
    if (!pkg || !Array.isArray(pkg.files)) {
      fileSets.set(libDir, null);
      return null;
    }
    s = new Set(pkg.files);
    fileSets.set(libDir, s);
    return s;
  };

  const resolveInImmutablePkg = (libDir, rel) => {
    const fset = getFileSet(libDir);
    if (!fset) return null;
    if (fset.has(rel)) return path.join(libDir, rel);
    if (fset.has(rel + ".js")) return path.join(libDir, rel + ".js");
    if (fset.has(rel + ".json")) return path.join(libDir, rel + ".json");
    if (fset.has(rel + ".node")) return path.join(libDir, rel + ".node");
    const prefix = rel === "" ? "" : rel + "/";
    if (!fset.has(prefix + "package.json")) {
      if (fset.has(prefix + "index.js")) return path.join(libDir, prefix + "index.js");
      if (fset.has(prefix + "index.json")) return path.join(libDir, prefix + "index.json");
      if (fset.has(prefix + "index.node")) return path.join(libDir, prefix + "index.node");
    }
    return null;
  };

  const extractStoreLibDir = (p) => {
    if (!p.startsWith("/nix/store/")) return null;
    const idx = p.indexOf("/lib/", 11);
    if (idx === -1) return null;
    return p.slice(0, idx + 4);
  };

  const findScope = (parentPath) => {
    const libDir = extractStoreLibDir(parentPath);
    if (libDir) {
      const sc = scopes[libDir];
      return sc ? { scope: sc, libDir } : null;
    }
    for (let i = 0; i < rootDirs.length; i++) {
      if (parentPath.startsWith(rootDirs[i])) {
        const sc = scopes["__root__"];
        return sc ? { scope: sc, libDir: null } : null;
      }
    }
    return null;
  };

  const parseBareSpecifier = (spec) => {
    if (spec.charCodeAt(0) === 64) {
      const s1 = spec.indexOf("/");
      if (s1 === -1) return null;
      const s2 = spec.indexOf("/", s1 + 1);
      if (s2 === -1) return [spec, "."];
      return [spec.slice(0, s2), "./" + spec.slice(s2 + 1)];
    }
    const s = spec.indexOf("/");
    if (s === -1) return [spec, "."];
    return [spec.slice(0, s), "./" + spec.slice(s + 1)];
  };

  let inCustomPaths = 0;
  const origResolveFilename = moduleApi._resolveFilename;
  if (typeof origResolveFilename === "function") {
    moduleApi._resolveFilename = function (req, parent, isMain, options) {
      if (options && Array.isArray(options.paths) && options.paths.length > 0) {
        inCustomPaths++;
        try {
          return origResolveFilename.call(this, req, parent, isMain, options);
        } finally {
          inCustomPaths--;
        }
      }
      return origResolveFilename.call(this, req, parent, isMain, options);
    };
  }

  moduleApi.registerHooks({
    resolve(specifier, context, nextResolve) {
      const parentURL = context.parentURL;
      if (!parentURL || !parentURL.startsWith("file://")) {
        return nextResolve(specifier, context);
      }
      const first = specifier.charCodeAt(0);
      if (first === 35 || first === 47 || specifier.includes(":")) {
        return nextResolve(specifier, context);
      }
      const isCJS = Array.isArray(context.conditions) && context.conditions.includes("require");
      if (first === 46 && (specifier === "." || specifier === ".." || specifier.startsWith("./") || specifier.startsWith("../"))) {
        if (isCJS && !specifier.endsWith("/")) {
          const parentPath = fileURLToPath(parentURL);
          const libDir = extractStoreLibDir(parentPath);
          if (libDir && packages[libDir]) {
            const abs = path.resolve(path.dirname(parentPath), specifier);
            const prefix = libDir + "/";
            if (abs.startsWith(prefix)) {
              const hit = resolveInImmutablePkg(libDir, abs.slice(prefix.length));
              if (hit) return { url: toFileURL(hit), shortCircuit: true };
            }
          }
        }
        return nextResolve(specifier, context);
      }
      if (moduleApi.isBuiltin(specifier)) return nextResolve(specifier, context);
      const parentPath = fileURLToPath(parentURL);
      const found = findScope(parentPath);
      if (!found) return nextResolve(specifier, context);
      const parsed = parseBareSpecifier(specifier);
      if (!parsed) return nextResolve(specifier, context);
      const [pkgName, subpath] = parsed;
      const depDir = found.scope.deps[pkgName];
      if (!depDir) {
        if (inCustomPaths === 0 && !process.env.NODE_PATH) {
          const err = new Error("Cannot find module '" + specifier + "'");
          err.code = isCJS ? "MODULE_NOT_FOUND" : "ERR_MODULE_NOT_FOUND";
          throw err;
        }
        return nextResolve(specifier, context);
      }
      const pkg = packages[depDir];
      if (!pkg) return nextResolve(specifier, context);
      const table = isCJS ? pkg.cjs : pkg.esm;
      if (table && Object.prototype.hasOwnProperty.call(table, subpath)) {
        return { url: toFileURL(table[subpath]), shortCircuit: true };
      }
      if (!pkg.hasExports && subpath !== "." && isCJS && !subpath.endsWith("/")) {
        const hit = resolveInImmutablePkg(depDir, subpath.slice(2));
        if (hit) return { url: toFileURL(hit), shortCircuit: true };
      }
      return nextResolve(specifier, context);
    },
  });
}

module.exports = { installNixpmHooks };
`
