# Universal Shared Git Registry Protocol (`github:nixpm/registry`)

`github.com/nixpm/registry` applies the proven `github.com/NixOS/nixpkgs` model to **all programming language libraries** — redesigned from day one to scale to **1,000,000+ packages** with minimal Git tree size, fast C++ JSON parsing in Nix, and zero per-package boilerplate.

---

## 1. Schema v3 Layout: Two-Level Shards + Lazy `index.json` + Named Overrides

Instead of creating 200,000+ directories and `.nix` files — or flat 1-level shards that suffer hot-shard skew on `@types/*` and `github.com/aws/*` — Registry Schema v3 (`meta.json`) combines **deterministic two-level JSON shards**, a **lazy `index.json`**, and **named `.nix` overrides** strictly for the ~5% bespoke packages:

```
registry/
├── flake.nix
├── meta.json                    # {"schemaVersion": 3, "sharding": "two-level-v3", "versionSlotSeparator": "@"}
├── index.json                   # Fast O(deps) lazy package-name index (avoids reading untouched shards!)
├── lib/
│   ├── mkPackage.nix            # Universal standard builder (ABI v1, multi-output out + source)
│   ├── registry.nix             # Lazy 2-level shard loader + srcSpec/mirror expander + privateSrc evaluator
│   └── ecosystems/{js,go,rust}.nix
└── pkg/
    ├── js/
    │   ├── @ty/no.json          # Scoped npm: @<scope2>/<pkg2>.json
    │   ├── an/si.json           # 1 line per package: [version, srcSpec, hash, deps?, extra?]
    │   └── overrides/           # ONLY for non-standard packages
    ├── go/
    │   ├── aw/aw.json           # Domain-prefixed Go: <org2>/<sub2>.json
    │   ├── ha/sh.json
    │   └── overrides/
    └── rust/
        ├── he/xu.json
        ├── sl/ug.json
        ├── zl/ib.json
        └── overrides/
            └── zlib-ffi.nix     # Adds pkgs.zlib + -l z while version/hash stay in zl/ib.json!
```

### Why Schema v3 Scales Cleanly to 1,000,000+ Packages
- **Balanced 2-level sharding**: Uniformly distributes scoped npm packages (`@<scope2>/<pkg2>.json`), domain-prefixed Go modules (`<org2>/<sub2>.json`), and unscoped packages (`<c0c1>/<c2c3>.json`), eliminating hot shards.
- **O(deps) lazy Nix evaluation**: `registry/index.json` lets `registry.nix` declare the full attrset in ~2 ms and parse **only** the shard files touched by a project's dependency closure (~195 ms single-package eval even at 100k+ packages).
- **Collision-free `@` version slots**: Major versions coexist as `ansi-colors` + `ansi-colors@2` and `strcase` + `strcase@2`, never colliding with upstream package names containing underscores.
- **~90 bytes/package (~35 bytes compressed)** + **1-line Git diffs**: Automated update bots edit a single sorted line per release.

---

## 2. Standard Compact Tuple Schema (`pkg/<eco>/<d1>/<d2>.json`)

Every standard package is a 4-to-6 element compact JSON tuple:

```json
{
  "slugify": ["1.2.0","crate:slugify@1.2.0","sha256-...",1763640000,["hexutil","strcase"]],
  "pretty-table": ["1.0.0","npm:pretty-table@1.0.0","sha256-...",1763640000,[["ansi-colors@2","ansi-colors"]],{"ts":true}],
  "zlib-ffi": ["1.0.0","crate:zlib-ffi@1.0.0","sha256-...",1763640000,[],{"libs":["z"],"native":["zlib"]}]
}
```

- `[0]` `version`: SemVer version string
- `[1]` `srcSpec`: Compact source URI expanded inside Nix (with optional `sourceMirrors` fallback URLs for resilience against upstream takedowns!):
  - `npm:<pkg>@<ver>` -> `fetchzip` from `registry.npmjs.org`
  - `gomod:<mod>@<ver>` -> `fetchzip` from `proxy.golang.org`
  - `crate:<name>@<ver>` -> `fetchzip` from `static.crates.io`
  - `gh:<owner>/<repo>@<rev>` -> `fetchFromGitHub`
  - `url:<https://...>` -> `fetchzip`
  - `local:<relpath>` -> self-contained local path under `src/<relpath>`
- `[2]` `hash`: Content-addressed SRI hash (`sha256-...`)
- `[3]` `publishedAt`: Upstream release publish timestamp in Unix epoch seconds (`0` for local fixtures / unknown). Automatically recorded by `nixpm ingest` and `nixpm registry update` (which ingest latest compatible releases by default without blocking on age) and enforced client-side on `install`/`update`/`doctor` against the **5-day default minimum release age** policy (`--min-age`, `[security].min_release_age`, `[security].min_release_age_exclude`, `--ignore-min-age`).
- `[4]` `deps` *(optional)*: Sorted list of dependency names (`"strcase"`) or `[slot, alias]` pairs (`["ansi-colors@2","ansi-colors"]`)
- `[5]` `extra` *(optional)*: Extensible object (unknown keys preserved for forward compatibility) including native C libraries, cross-platform rules, and advisories:
  - `native`: list of `nixpkgs` attribute paths (e.g. `["zlib"]`, `["openssl", "sqlite"]`, `["xorg.libX11"]`)
  - `libs`: list of C linker library names for `-l` (e.g. `["z"]`, `["ssl", "crypto"]`)
  - `cgo`: boolean enabling CGO (`CGO_ENABLED=1` + `stdenv.cc` + `CGO_CFLAGS`/`CGO_LDFLAGS`) for Go modules
  - `buildDeps`: list of Rust `build.rs` crate dependencies (e.g. `["rustversion"]`), compiled & linked hermetically inside Nix (including `cc-rs` C/C++ static lib compilation with `CC`/`CXX`/`AR`!)
  - Platform-conditional metadata: `platforms` (`["linux", "darwin"]`), `depsByPlatform`, `nativeByPlatform`, `libsByPlatform`, `featuresByPlatform` (keyed by `"linux"`, `"darwin"`, `"x86_64-linux"`, `"aarch64-darwin"`, etc.)
  - Security & lifecycle advisories: `deprecated` (string warning) and `insecure` (array of CVE/advisory strings surfaced by `nixpm install`, `nixpm doctor`, and `nixpm info`)
  - Ecosystem flags: `ts`, `pkg`, `bin`, `imp`, `pkgs`, `skip`, `bins`, `crate`, `type`, `edition`, `features`, `cfg`, `build`, `buildScript`, `desc`, `license`

### Multi-Output Derivations (`out` + `source`)
Every package in `nixpm/registry` uses `outputs = [ "out" "source" ]`:
- `$out` holds ONLY pre-compiled artifacts (`lib/`, `bin/`, `include/`, `nixpm-pkg.json`) with zero compiler/source references.
- `$source` holds canonical sources, fetched on demand only when developers run `nixpm install --with-src`.

---

## 3. Named Override Escape Hatch (`pkg/<eco>/overrides/<name>.nix`)

Reserved strictly for genuinely unusual packages (custom C codegen, upstream patches, or custom build hooks):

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

Because the override patches `base` (generated from `pkg/rust/zl/ib.json`), automated update bots still only edit **1 line in `zl/ib.json`** when `zlib-ffi` releases a new version! Standalone bespoke `.nix` derivations (`{ mkPackage, pkgs, ... }: mkPackage { ... }`) are also supported when a package has no shard tuple.

---

## 4. Private Package Manifests (`nixpm-pkg.toml` in User/Org Repos)

Proprietary or internal libraries do **not** need to be published to the public registry or wrapped in a private registry fork. Place a lightweight `nixpm-pkg.toml` (or `package.nix`) directly in the package's own Git repo or directory:

```toml
# nixpm-pkg.toml
[package]
name = "@acme/auth"
version = "0.4.0"
ecosystem = "js"          # js | go | rust
entry = "src/index.ts"
typescript = true
desc = "Private org auth helper"

[deps]
logfmt = "*"              # Resolves against the consumer's public registry & other private pkgs!
```

Consumers reference it in `nixpm.toml` via `{ path = "..." }` or `{ git = "...", rev = "...", ref = "...", subdir = "..." }`:
```toml
[deps.js]
"@acme/auth" = { path = "../acme-auth" }

[deps.rust]
acme-core = { git = "git+ssh://git@github.com/acme/acme-core.git", rev = "0123456789abcdef" }
```
`nixpm` injects these as `privateSrc` entries into `loadWithOverrides`, compiling them hermetically inside the consumer's exact pinned compiler toolchain and lockfile!

---

## 5. Automated Ingestion, Linting, PR-Scoped CI & Publishing

```bash
# Auto-ingest a package or entire transitive dependency graph into v3 shards + index.json
nixpm ingest --registry ./registry --recursive npm:debug@4.4.3
nixpm ingest --registry ./registry gomod:github.com/gorilla/mux@v1.8.1
nixpm ingest --registry ./registry --recursive crate:rustversion@1.0.23

# Format all shards, meta.json, and index.json into canonical compact 1-line JSON (forward-compatible with unknown extra keys)
nixpm registry fmt --registry ./registry
nixpm registry fmt --check --registry ./registry

# Lint the entire registry (schema v3, canonical compact formatting, zero duplicate keys, 2-level shards, SRI hashes, 0 dangling deps, 0 cycles, index.json)
nixpm registry check --registry ./registry

# Compute PR-scoped reverse-dependency cone (used by registry/.github/workflows/ci.yml)
nixpm registry affected --registry ./registry --base origin/main

# Publish a standard package (+1 line in pkg/rust/se/rd.json, verifies hermetic Nix build & ABI v1)
nixpm publish \
  --registry ./registry \
  --eco rust \
  --name serde \
  --version 1.0.215 \
  --src-spec crate:serde@1.0.215 \
  --hash sha256-... \
  --cache file:///srv/nixpm-cache
```

## 6. Stabilized Release Channels
- **`main`**: Rolling snapshot tracking the latest tested compiler & package versions.
- **`release-26.11`**: Stabilized compiler ABI channel — only backports security/bug fixes without compiler ABI churn, maximizing long-lived binary cache hit rates for teams.
