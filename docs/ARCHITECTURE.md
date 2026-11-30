# `nixpm` Architecture — Re-imagining Language Package Management with Nix

## 1. Why Existing Package Ecosystems Waste 1000% Effort

Modern software development suffers from a fragmented, redundant, and fragile packaging stack where every programming language reinvents the exact same broken machinery:

| Pain Point | Traditional Stack (`npm`, `go get`, `Cargo`) | `nixpm` + Universal Nix Registry |
|---|---|---|
| **Compilation redundancy** | Every developer & CI machine downloads source code and compiles `serde`, `syn`, `tokio`, Go modules, TypeScript, and C/native addons from scratch — millions of CPU-hours wasted daily. | **100% pre-compiled in a shared Nix binary cache.** Developers fetch pre-compiled `.rlib`/`.so` (Rust), `.a` (Go), and transpiled JS + `.d.ts` (JS/TS) directly from the cache. Local builds compile *only your own files* (~50–150 ms). |
| **Dependency resolution** | NP-complete SemVer SAT solvers run on every install, producing non-deterministic graphs, lockfile merge conflicts, and "worked yesterday, broke today" drift. | **O(1) snapshot resolution.** A single Git revision of `nixpm-registry` (like `nixpkgs`) defines a CI-verified, mutually coherent universe. Major versions coexist via explicit slots (`foo`, `foo_2`). |
| **Registries & lockfiles** | 3+ centralized mutable registries (`npmjs.org`, `proxy.golang.org`, `crates.io`), 3+ auth systems, 3+ lockfiles (`package-lock.json`, `go.sum`, `Cargo.lock`). | **1 shared Git repository**, **1 universal binary cache**, **1 manifest (`nixpm.toml`)**, **1 lockfile (`nixpm.lock`)** across all languages. |
| **Disk & I/O overhead** | Gigabytes of duplicated `node_modules/`, `target/`, and module caches copied per project. | **Zero-copy symlinks into `/nix/store`.** Every project on the machine shares the exact same immutable store artifacts. |
| **Native system libraries** | `openssl`, `zlib`, `sqlite`, `pkg-config`, and C linkers live outside npm/Cargo/Go, causing "works on my machine" failures. | **Unified native + language DAG.** `nativeDeps = [ pkgs.zlib ]` lives in the exact same Nix dependency graph and propagates `-L native`, `-l`, and `-Wl,-rpath` automatically. |
| **Supply-chain security** | Arbitrary host execution via `npm postinstall` and `build.rs` with network + filesystem access. | **Hermetic Nix sandbox builds** with content-addressed hashes, zero network access during build, and zero install-time host scripts. |
| **Diamond & phantom deps** | Flat `node_modules` hoisting causes phantom dependency bugs and version clashes. | **Strict per-package isolation.** Only direct dependencies are exposed to user code; transitive diamond dependencies coexist natively in JS, Go, and Rust. |

---

## 2. The Core Breakthrough: Toolchain-Coupled Binary Caching

Why can't `crates.io` ship pre-compiled `.rlib` files or `proxy.golang.org` ship pre-compiled `.a` files?

Because:
1. Rust's `.rlib` and `proc-macro` `.so` ABI is unstable across `rustc` versions, target triples, and `-C` flags.
2. Go's `.a` exportdata archive format is coupled to the exact `go` compiler version.
3. Traditional package managers are **decoupled from the compiler toolchain**, forcing registries to ship raw source code.

**Nix solves this fundamentally.** In `nixpm`, the compiler toolchain (`rustc`, `stdenv.cc`, `go`, `go-stdlib-cache`, `nodejs`, `typescript`) is a cryptographic input to every package's Nix derivation hash:

```
store_hash = sha256(compiler_drv + flags + source_hash + transitive_dep_hashes + native_lib_hashes)
```

Because `nixpm` pins and provides the **exact matching compiler binaries** (in `.nixpm/bin/`) alongside the locked packages, every single `.rlib`, `.so`, `.a`, and transpiled JS artifact in the shared Nix binary cache is **guaranteed ABI-compatible**!

---

## 3. Universal Package ABI v1 (`nixpm.pkg/v1`)

Every package in every language ecosystem is authored using the single universal Nix builder `mkPackage` (`registry/lib/mkPackage.nix`) and produces an identical Nix store layout:

```
/nix/store/<hash>-nixpm-<ecosystem>-<pname>-<version>/
├── nixpm-pkg.json     # Standard machine-readable manifest (schema: nixpm.pkg/v1)
├── lib/               # Pre-compiled ecosystem artifacts:
│                      #   JS/TS: runnable ESM/CJS JS + .d.ts + generated package.json
│                      #          + isolated lib/node_modules/<direct-dep> -> /nix/store/.../lib
│                      #   Go:    pkg.a (compiled via `go tool compile -importcfg`)
│                      #   Rust:  lib<crate>-<hash>.rlib + .rmeta (or .so for proc-macro)
├── src/               # Canonical source files (IDE jump-to-def, rust-analyzer, gopls, debuginfo)
├── bin/               # Optional pre-compiled executables (auto-linked into .nixpm/bin/)
└── include/           # Optional C ABI headers (for polyglot FFI)
```

### Manifest Schema (`nixpm-pkg.json`)

```json
{
  "schema": "nixpm.pkg/v1",
  "id": "rust/zlib-ffi@1.0.0",
  "ecosystem": "rust",
  "name": "zlib-ffi",
  "version": "1.0.0",
  "storePath": "/nix/store/...-nixpm-rust-zlib-ffi-1.0.0",
  "toolchain": {
    "compiler": "rustc",
    "version": "1.99.1",
    "rustcPath": "/nix/store/.../bin/rustc",
    "linkerPath": "/nix/store/.../bin/cc",
    "abi": "x86_64-unknown-linux-gnu"
  },
  "artifacts": {
    "lib": "lib/libzlib_ffi-q2g04gg4.rlib",
    "meta": "lib/libzlib_ffi-q2g04gg4.rmeta",
    "entry": "lib/libzlib_ffi-q2g04gg4.rlib",
    "binaries": {}
  },
  "ecosystemMeta": {
    "crateName": "zlib_ffi",
    "crateType": "rlib",
    "edition": "2021",
    "nativeLibDirs": ["/nix/store/...-zlib-1.3.2/lib"],
    "nativeLibs": ["z"]
  },
  "deps": [],
  "transitiveClosure": [],
  "nativeDeps": [
    { "name": "zlib", "storePath": "/nix/store/...-zlib-1.3.2", "libDir": "/nix/store/...-zlib-1.3.2/lib" }
  ]
}
```

Both Nix builders (for upstream dependencies) and `nixpm` (for local shim assembly) consume packages **exclusively through `nixpm-pkg.json`**.

---

## 4. End-to-End Flow

```
Library Author                     Shared CI / Hydra                    Developer / CI Runner
──────────────                     ─────────────────                    ─────────────────────
nixpm publish                      nix build .#all                      nixpm install
  └─> PR to nixpm-registry           └─> Hermetic Nix sandbox builds      ├─> Single parallel `nix build`
      pkg/<eco>/<xx>.json (+1 line)      JS/TS, Go (.a), Rust (.rlib/.so) │   (substitutes from binary cache)
      package.nix                    └─> nix copy --to <binary-cache>     ├─> Writes unified nixpm.lock
                                                                          └─> Runs minimal local shims:
                                                                                • JS:   zero-copy node_modules symlinks
                                                                                • Go:   .nixpm/go/importcfg.* + vendor/
                                                                                • Rust: @.nixpm/rust/rustc.args + rust-project.json
                                                                                • All:  .nixpm/bin/<toolchains + CLIs>
```

---

## 5. Polyglot Unification

A single repository containing JavaScript/TypeScript, Go, and Rust services requires **one** `nixpm.toml` and **one** `nixpm.lock`:

- `nixpm install` realizes all three ecosystems and their ABI-matched toolchains in a single parallel Nix invocation.
- `nixpm cache push <uri>` pushes all pre-compiled artifacts across all three ecosystems to one binary cache.
- `nixpm install --frozen --offline` re-assembles all shims deterministically in milliseconds with zero Nix evaluation and zero network access.
- `nixpm build` compiles all configured targets directly via `tsc`/`node`, `go tool compile`/`go tool link`, and `rustc` — never touching `npm`, `yarn`, `pnpm`, `cargo`, or `GOPROXY`.

---

## 6. Incremental Upgrades & Security Patches Without a SAT Solver

Instead of solving SemVer constraints on developer laptops at install time, `nixpm` supports **incremental upgrades and surgical CVE fixes** via three composable mechanisms:

1. **Named Multi-Snapshot Registries (`[registries]`)**: Pin a stable default registry alongside secondary hotfix, release-channel, or private company registries, and cherry-pick direct packages (`nixpm add go/hashutil --registry hotfix`).
2. **Surgical Transitive DAG Overrides (`[overrides.<eco>]`)**: Replace a single transitive dependency anywhere in the DAG from a secondary registry (`nixpm override rust/hexutil --registry hotfix`) or a local hot-patch directory (`nixpm override rust/hexutil --path ./patches/hexutil`).
   - Uses `registry.lib.loadWithOverrides` to inject the replacement `package.nix` directly into the primary registry's Nix fixpoint **under the primary compiler toolchain ABI**.
   - **Zero cache busting outside the cone**: Every package not depending on the overridden node keeps its exact original `/nix/store/` hash (100% binary cache hit).
3. **Explicit Major Version Slots**: Breaking v1/v2 APIs coexist simultaneously (`strcase` + `strcase_2`, `ansi-colors` + `ansi-colors_2`), allowing gradual migration one package at a time.
4. **Automatic Compiler ABI Verification**: `nixpm install` checks compiler ABI uniformity across Go and Rust packages when mixing packages from multiple registries, catching ABI mismatches immediately.

