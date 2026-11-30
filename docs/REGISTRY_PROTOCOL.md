# Universal Shared Git Registry Protocol (`github:nixpm/registry`)

`github.com/nixpm/registry` applies the proven `github.com/NixOS/nixpkgs` model to **all programming language libraries** — redesigned from day one to scale to **1,000,000+ packages** with minimal Git tree size, fast C++ JSON parsing in Nix, and zero per-package boilerplate.

---

## 1. Two-Tier Layout: Compact JSON Shards + Named Overrides

Instead of creating 200,000+ directories and `.nix` files, the registry separates the **95% standard packages** from the **5% bespoke packages**:

```
registry/
├── flake.nix
├── lib/
│   ├── mkPackage.nix            # Universal standard builder (ABI v1)
│   ├── registry.nix             # Fast JSON shard loader + srcSpec expander + override merger
│   └── ecosystems/{js,go,rust}.nix
└── pkg/
    ├── js/
    │   ├── an.json              # 1 line per package: [version, srcSpec, hash, deps?, extra?]
    │   ├── lo.json
    │   └── overrides/           # ONLY for non-standard packages
    ├── go/
    │   ├── ha.json
    │   ├── lo.json
    │   └── overrides/
    └── rust/
        ├── he.json
        ├── sl.json
        ├── zl.json
        └── overrides/
            └── zlib-ffi.nix     # Adds pkgs.zlib + -l z while version/hash stay in zl.json!
```

### Why This Scales 100x Better Than Per-Package `.nix` Files
- **Bounded file count**: At most `26 × 26 = 676` shard files per ecosystem even at 1,000,000 packages.
- **~90 bytes/package (~35 bytes compressed)**: 50,000 packages fit in ~1.7 MB compressed; 1,000,000 packages fit in ~35 MB.
- **1-line Git diffs**: Every version bump touches a single sorted line (`"1.0.0"` -> `"1.0.1"`, `"sha256-old"` -> `"sha256-new"`), minimizing merge conflicts across automated update trains.
- **Fast Nix evaluation**: `builtins.fromJSON` parses thousands of entries in C++ in milliseconds instead of constructing Nix ASTs for every file.

---

## 2. Standard Compact Tuple Schema (`pkg/<eco>/<xx>.json`)

Every standard package is a 3-to-5 element JSON tuple:

```json
{
  "slugify": ["1.2.0", "crate:slugify@1.2.0", "sha256-...", ["strcase", "hexutil"]],
  "pretty-table": ["1.0.0", "npm:pretty-table@1.0.0", "sha256-...", [["ansi-colors_2", "ansi-colors"]], {"ts": true}],
  "zlib-ffi": ["1.0.0", "crate:zlib-ffi@1.0.0", "sha256-...", [], {"native": ["zlib"], "libs": ["z"]}]
}
```

- `[0]` `version`: SemVer version string
- `[1]` `srcSpec`: Compact source URI expanded inside Nix (zero language PMs!):
  - `npm:<pkg>@<ver>` -> `fetchzip` from `registry.npmjs.org`
  - `crate:<name>@<ver>` -> `fetchzip` from `static.crates.io`
  - `gh:<owner>/<repo>@<rev>` -> `fetchFromGitHub`
  - `url:<https://...>` -> `fetchzip`
  - `local:<relpath>` -> self-contained local path under `src/<relpath>`
- `[2]` `hash`: Content-addressed SRI hash (`sha256-...`)
- `[3]` `deps` *(optional)*: List of dependency names (`"strcase"`) or `[slot, alias]` pairs (`["ansi-colors_2", "ansi-colors"]`)
- `[4]` `extra` *(optional)*: Standard metadata including native C libraries:
  - `native`: list of `nixpkgs` attribute paths (e.g. `["zlib"]`, `["openssl", "sqlite"]`, `["xorg.libX11"]`)
  - `libs`: list of C linker library names for `-l` (e.g. `["z"]`, `["ssl", "crypto"]`)
  - Ecosystem flags: `ts`, `pkg`, `bin`, `imp`, `bins`, `crate`, `type`, `edition`, `desc`, `license`

---

## 3. Named Override Escape Hatch (`pkg/<eco>/overrides/<name>.nix`)

Reserved strictly for genuinely unusual packages (custom C codegen, upstream patches, custom build hooks, or platform-specific conditionals):

```nix
# pkg/rust/overrides/zlib-ffi.nix
{ pkgs, ... }:
base:
base // {
  nativeDeps = (base.nativeDeps or [ ]) ++ [ pkgs.zlib ];
  config = (base.config or { }) // {
    nativeLibs = [ "z" ];
  };
}
```

Because the override patches `base` (generated from `pkg/rust/zl.json`), automated update bots still only edit **1 line in `zl.json`** when `zlib-ffi` releases a new version! Standalone bespoke `.nix` derivations (`{ mkPackage, pkgs, ... }: mkPackage { ... }`) are also supported when a package has no shard tuple.

---

## 4. Publishing Workflow (`nixpm publish`)

```bash
# Publish a standard package (+1 line in pkg/rust/se.json, verifies hermetic Nix build & ABI v1)
nixpm publish \
  --registry ./registry \
  --eco rust \
  --name serde \
  --version 1.0.215 \
  --src-spec crate:serde@1.0.215 \
  --hash sha256-... \
  --cache file:///srv/nixpm-cache

# Publish a package that also needs a custom named override
nixpm publish --registry ./registry --eco rust --name sqlite-ffi --version 1.0.0 \
  --src-spec gh:org/sqlite-ffi@v1.0.0 --hash sha256-... --override
```
