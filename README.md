# `nixpm` — Universal Nix-Backed Package Manager (JS, Go, Rust)

**Zero `npm`. Zero `Cargo`. Zero `GOPROXY`. Zero redundant compilation.**

`nixpm` is a complete re-imagining of the language package manager ecosystem where **all packages across all languages** are published to a single shared Git repository (`nixpm-registry`, like `nixpkgs`), pre-compiled hermetically by Nix into a **shared binary cache**, and assembled locally via **minimal zero-copy compiler shims** so raw language compilers (`node`/`tsc`, `go tool compile`/`link`, `rustc`) consume them directly.

---

## Why `nixpm` Eliminates 1000% of Packaging Pain & Inefficiency

1. **Zero Local Dependency Compilation (Toolchain-Coupled Binary Cache)**
   - Rust `.rlib` crates, pre-compiled Rust `proc-macro` `.so` plugins, Go `.a` archives (+ cached Go stdlib), and transpiled TypeScript + `.d.ts` libraries are **pre-compiled once in CI** and fetched from the shared Nix binary cache.
   - Because Nix hashes the exact compiler toolchain into every derivation and `nixpm` links the exact matching compiler binaries into `.nixpm/bin/`, Rust `.rlib` and Go `.a` binary caching is **100% ABI-safe**.
2. **O(deps) Lazy Snapshot Resolution + v3 Two-Level Sharding (Scales to 1M+ Packages)**
   - 99% of packages — including native C library FFI (`"native": ["zlib"], "libs": ["z"]`), CGO (`"cgo": true`), platform-conditional deps (`"depsByPlatform"`), and security advisories (`"deprecated"`, `"insecure"`) — are a **single JSON line** (`[version,srcSpec,hash,publishedAt,deps?,extra?]`) inside a deterministic **two-level shard** (`pkg/<eco>/<d1>/<d2>.json`, ~90 bytes/package!), preventing hot-shard skew (`@types/*`, `github.com/aws/*`).
   - A generated `registry/index.json` enables **O(deps) lazy evaluation** in Nix (~195 ms for a single package), parsing ONLY the exact shards your project touches.
   - Major versions coexist cleanly with collision-free `@` version slots (`strcase` + `strcase@2`, `ansi-colors` + `ansi-colors@2`).
   - **Private package manifests (`nixpm-pkg.toml` / `package.nix`)** let teams host proprietary libraries in their own private Git repos (`{ git = "git+ssh://...", rev = "..." }`) or local paths (`{ path = "../acme-auth" }`) and compile them hermetically inside the consumer's exact registry fixpoint & binary cache.
3. **One Standard Package Format (`nixpm.pkg/v1`, Multi-Output) + Minimal Local Shims**
   - Every package in every ecosystem produces a split multi-output `/nix/store/` layout (`$out`: `nixpm-pkg.json`, `lib/`, `bin/`, `include/`; separate `$source` output opt-in via `nixpm install --with-src` for IDEs & vendor mirrors — cutting binary-cache closure sizes dramatically!).
   - Minimal shims (~80–180 LOC each) wire raw compilers directly into `/nix/store/` with zero file copying:
     - **JavaScript / TypeScript**: Strict zero-copy `node_modules` symlinks (blocks phantom deps, supports diamond deps natively!) + `.nixpm/js/tsconfig.nixpm.json`. CLI wrappers resolve `.nixpm/bin/node` without embedding a 200 MiB `nodejs` closure reference.
     - **Go**: Pre-compiled `.nixpm/go/importcfg.compile` & `importcfg.link` pointing directly to `/nix/store/.../lib/*.a` + first-class `[workspace.go]` monorepo submodules + opt-in `.nixpm/go/vendor/` (`--with-src`) for `gopls`.
     - **Rust**: Native `@.nixpm/rust/rustc.args` (`--extern`, `-L dependency=`, `-L native=`, `-l`, `-Wl,-rpath`, `-C linker=`) + `buildDeps` for sandboxed `build.rs` + declarative `--features` overrides + first-class `[workspace.rust]` multi-crate workspaces + `.nixpm/rust/rust-project.json` for `rust-analyzer`.
4. **Unified Native C + Polyglot Dependency Graph**
   - One `nixpm.toml` and one `nixpm.lock` manage JS, Go, Rust, AND native C system libraries (`pkgs.zlib`, `pkgs.openssl`, `pkgs.sqlite`) in a single Nix DAG.
5. **Hermetic Supply-Chain Security + 5-Day Minimum Release Age Policy**
   - No `npm postinstall` or host `build.rs` execution; all builds happen inside the network-isolated Nix sandbox with content-addressed hashes.
   - **Minimum release age cooldown (default `5d`)**: `nixpm ingest` records each release's exact upstream Unix publish timestamp (`publishedAt`) and refuses releases younger than `5d` (overridable via `--min-age` / `--allow-young`); `nixpm install` / `add` / `update` enforce the same `5d` default (configurable via `[security].min_release_age`, `[security].min_release_age_exclude`, or `--ignore-min-age`).

---

## Real Measured Performance (Local Machine)

| Scenario | Measured Time / Size | Notes |
|---|---|---|
| TypeScript app compile (`examples/js-app`) | **41 ms** | Scoped `@nixpm/validate`, diamond `ansi-colors` v1 & v2, zero `npm` |
| Go app compile + link (`examples/go-app`) | **88 ms** | Pre-compiled `.a` archives, zero `go get`/`go.mod`/`GOPROXY` |
| Rust app compile + link (`examples/rust-app`) | **106 ms** | 7 crates incl. diamond deps, pre-compiled proc-macro `.so`, native C `zlib` FFI, zero Cargo |
| **Real ESLint v10.16.0 (`js/eslint` + `@eslint/js`)** | **1.7 s install (0 files copied)** | **79 real npm packages (incl. 2 diamond versions & scoped `@eslint/*`), linting real JS files with zero `npm`/`yarn`/`pnpm`!** |
| **Real Mattermost Server v12.2.0 (`./cmd/mattermost`)** | **23.5 s (137 MiB binary)** | **187 external Go modules (871 pkgs, 17 `.s` asm modules, 5 `//go:embed` modules) pre-compiled in `/nix/store`, zero `go.mod`/`go.sum`/`GOPROXY`!** |
| **Real ripgrep v16.0.0 (`./crates/core/main.rs`)** | **3.6 s (6.7 MiB `-O2` binary)** | **43 crates.io crates (incl. `serde_derive` proc-macro, `syn`, `quote`, `regex-automata`, sandboxed `build.rs`) pre-compiled in `/nix/store`, zero `Cargo`!** |
| Frozen offline install (`nixpm install --frozen --offline`) | **1–2 ms** | 11 packages across JS + Go + Rust, 24 symlinks, 0 Nix evals, 0 builds |
| Multi-output Nix closure sizes (`$out`, skipping `$source`) | **11.9 MiB** (`js/eslint`, −94.7%) / **148.0 MiB** (`rust/grep`, −11.9%) / **358.4 MiB** (`go/mattermost/public`, −21.5%) | Separate `$source` output opt-in via `--with-src`; compiler toolchains stay decoupled! |

---

## Quickstart

### 1. Build `nixpm` (pure Nix — zero external Go dependencies!)
```bash
nix build .#nixpm
./result/bin/nixpm --version
```

### 2. Enable the Public Binary Cache (`https://cache.nixpm.org`) & Explore the Registry
`nixpm` uses the public Cloudflare R2 + CDN Nix binary cache at **`https://cache.nixpm.org`** by default (`x86_64-linux` and `aarch64-darwin`, `zstd`-compressed, serving **12,260+** hermetically verified JS/TS, Go, and Rust packages).

On multi-user Nix installations (NixOS, Determinate Nix, macOS daemon), trust the public cache once so `nix-daemon` downloads pre-compiled packages instead of building locally:
```bash
# Inspect your Nix daemon config and print the exact snippet for your OS
./result/bin/nixpm cache setup
```
Or add directly to your Nix configuration:
```nix
# NixOS (configuration.nix / flake module)
nix.settings = {
  extra-substituters = [ "https://cache.nixpm.org" ];
  extra-trusted-public-keys = [ "cache.nixpm.org-1:Qw4A/Glc2cNbcovqzecLiLZJb2QYFTV2gbdig+duEvY=" ];
};
```
```ini
# Linux / macOS (/etc/nix/nix.custom.conf or /etc/nix/nix.conf)
extra-substituters = https://cache.nixpm.org
extra-trusted-public-keys = cache.nixpm.org-1:Qw4A/Glc2cNbcovqzecLiLZJb2QYFTV2gbdig+duEvY=
```
*(Air-gapped or private-cache-only environments can opt out anytime via `NIXPM_NO_PUBLIC_CACHE=1` or `[cache] use_public_cache = false` in `nixpm.toml`.)*

```bash
# Query the live shared registry on GitHub (12,260+ packages across JS/TS, Go, and Rust; pure-eval)
./result/bin/nixpm search --registry github:nixpm/registry
./result/bin/nixpm info --registry github:nixpm/registry rust/tokio
```

### 3. Run the Example Projects (JS/TS, Go, Rust, and Polyglot)
```bash
# JavaScript + TypeScript (diamond deps, scoped pkg, zero npm)
(cd examples/js-app && ../../result/bin/nixpm install && ../../result/bin/nixpm run)

# Go (pre-compiled .a importcfg, zero go.mod / GOPROXY)
(cd examples/go-app && ../../result/bin/nixpm install && ../../result/bin/nixpm run)

# Rust (diamond deps, proc-macro .so, native C zlib FFI, zero Cargo)
(cd examples/rust-app && ../../result/bin/nixpm install && ../../result/bin/nixpm run)

# Polyglot Monorepo (JS + Go + Rust from ONE nixpm.toml & ONE nixpm.lock!)
(cd examples/polyglot-monorepo && ../../result/bin/nixpm install && ../../result/bin/nixpm graph && ../../result/bin/nixpm doctor && ../../result/bin/nixpm build)
```

### 4. Use Raw Language Compilers Directly (No Wrapper Required)
```bash
# JS / TypeScript
nixpm exec -- tsc -p tsconfig.json
nixpm exec -- node dist/index.js

# Go (links directly against /nix/store/*.a!)
nixpm exec -- go tool compile -p main -complete -pack -importcfg .nixpm/go/importcfg.compile -o main.a cmd/app/main.go
nixpm exec -- go tool link -importcfg .nixpm/go/importcfg.link -o app main.a

# Rust (links directly against /nix/store/*.rlib + *.so + libz.so!)
nixpm exec -- rustc @.nixpm/rust/rustc.args --edition 2021 src/main.rs -o app
```

### 5. Push/Pull Shared Nix Binary Cache, Auto-Ingest & Publish Packages
```bash
# Push pre-compiled closures to a shared binary cache
nixpm cache push file:///tmp/shared-nixpm-cache
nixpm cache status file:///tmp/shared-nixpm-cache

# Re-assemble offline from lockfile + binary cache in milliseconds (or add --with-src for IDE sources)
nixpm install --frozen --offline --cache file:///tmp/shared-nixpm-cache

# Auto-ingest an upstream npm / Go module / crates.io package (or entire transitive graph with --recursive!)
nixpm ingest --registry ./registry --recursive npm:debug@4.4.3
nixpm ingest --registry ./registry gomod:github.com/gorilla/mux@v1.8.1
nixpm ingest --registry ./registry --recursive crate:itoa@1.0.19

# Format & validate registry integrity (canonical compact 1-line JSON, v3 schema, 2-level shards, 0 dangling deps, 0 cycles)
nixpm registry fmt --registry ./registry
nixpm registry check --registry ./registry

# Automated OSV.dev security audit (marks extra.insecure / clears fixed CVEs) & verified slot-preserving updates
nixpm registry audit-security --registry ./registry --write
nixpm registry update --registry ./registry --security-only --verify
nixpm registry update --registry ./registry --min-age 5d --limit 50 --verify

# Compute PR-scoped reverse-dependency cone for CI
nixpm registry affected --registry ./registry --base origin/main

# Library author publishing workflow (+1 line in v3 2-level shard + hermetic Nix verification!)
nixpm publish --registry ./registry --eco rust --name my-crate --version 0.1.0 --src ./src --deps slugify
```

### 5b. Private Packages in User / Org Repos (`nixpm-pkg.toml`)
Packages that cannot be published to the public registry live in their own private Git repo (or local path) with a tiny `nixpm-pkg.toml` (or `package.nix`), and depend directly on public registry packages:

```toml
# Inside private repo git@github.com:acme/acme-core.git -> nixpm-pkg.toml
[package]
name = "acme-core"
version = "0.9.0"
ecosystem = "rust"
edition = "2021"

[deps]
slugify = "*"
```

Consume it in any project's `nixpm.toml` — built hermetically under the consumer's exact pinned compiler & pushed to your private Nix binary cache:
```toml
[deps.js]
"@acme/auth" = { path = "../acme-auth" }

[deps.rust]
acme-core = { git = "git+ssh://git@github.com/acme/acme-core.git", rev = "a1b2c3d4" }
```

### 6. Incremental Upgrades, Declarative Feature Overrides & Monorepo Workspaces
```bash
# Pin a stabilized release channel (zero surprise compiler ABI rebuilds!) or secondary hotfix snapshot
nixpm registry add hotfix github:nixpm/registry/release-26.11

# Cherry-pick a single direct package from hotfix
nixpm add go/hashutil --registry hotfix

# Surgically override a transitive dependency for a CVE fix
# (rebuilds ONLY the overridden cone under your primary toolchain; 100% cache hit everywhere else!)
nixpm override rust/hexutil --registry hotfix

# Declaratively override Rust crate features without writing a .nix file!
nixpm override rust/simdutf8 --features public_imp,std

# Or apply a local hot-patch directory while waiting for upstream PR merge
nixpm override rust/hexutil --path ./patches/hexutil
nixpm override --remove rust/hexutil
```

Monorepo workspaces, split manifests, affected analysis, native testing, tasks, CI checks, and `nix2container` OCI packaging work natively in `nixpm.toml` with zero `go.work`, `Cargo.toml`, or `npm` workspaces:
```toml
[project]
name = "acme-monorepo"
version = "0.1.0"
include = ["apps/*/nixpm.toml", "services/*/nixpm.toml"]   # split per-app manifests (zero merge conflicts!)

[workspace.js]
"@acme/types" = { path = "packages/types", typescript = true }
"@acme/ui"    = { path = "packages/ui", typescript = true, deps = ["@acme/types"], external = ["logfmt"] }

[workspace.go]
"github.com/myorg/repo/public" = { path = "public", external = ["strutil"] }

[workspace.rust]
my_core = { path = "crates/core", external = ["hexutil"] }
```
```bash
# Install, build, and test ONLY `web` (skips Go/Rust toolchains & other apps completely!)
nixpm install --app web && nixpm build --app web && nixpm test --app web

# Or cd into an app directory — nixpm walks up past child manifests and auto-detects the app!
cd services/api && nixpm install && nixpm test && nixpm run

# Git-diff affected analysis & parallel execution (-j) for CI
nixpm affected --base origin/main --json
nixpm install --affected --base origin/main
nixpm build --affected -j 4
nixpm test --affected -j 4
nixpm task lint --affected -j 4

# CI lockfile & workspace graph linting
nixpm check

# Hermetic /nix/store runtime package & layered nix2container OCI image (zero intermediate tarball!)
nixpm package --app api --out-link ./result-api
nixpm package --app api --oci --image-name acme/api --tag v1 --oci-archive ./api.oci.tar
nixpm package --app api --oci --load-docker
```

---

## Running the Full Test Suite

The end-to-end test suite runs with a **poisoned `$PATH`** containing failing stubs for `npm`, `yarn`, `pnpm`, `npx`, `cargo`, and `rustup` plus `GOPROXY=off`, proving that **zero language package managers are ever invoked**:

```bash
bash tests/e2e_test.sh
```

---

## Documentation

- [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) — Deep architectural spec, Universal Package ABI v1, Toolchain-Coupled Binary Caching
- [docs/REGISTRY_PROTOCOL.md](docs/REGISTRY_PROTOCOL.md) — Shared Git registry (`by-name` sharding), author PR publishing workflow, CI cache pipeline, security model
- [docs/ECOSYSTEM_SHIMS.md](docs/ECOSYSTEM_SHIMS.md) — Technical specification of JS/TS, Go, and Rust shims + guide to adding new ecosystems
- [docs/PURE_NIX_CI.md](docs/PURE_NIX_CI.md) — Pure-Nix flake CI guide (`nixpm.lib.go`, `goEnv.vendor`, hermetic `go test` / `golangci-lint`, cross-builds, lock sync)
- [infra/r2-cache/README.md](infra/r2-cache/README.md) — Public Cloudflare R2 Nix binary cache (`https://cache.nixpm.org`) IaC, cache rules, and CI publishing runbook
