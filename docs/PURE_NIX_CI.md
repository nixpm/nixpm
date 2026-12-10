# Using `nixpm` in Pure-Nix Flake CI

This guide explains how to build Go binaries, OCI containers, linters (`golangci-lint`, `go vet`), and sharded `go test` suites in **pure-Nix flake CI** (`nix build`, `nix flake check`) using `nixpm.lib.go` — with zero `nixpm install` inside the sandbox, zero network access, zero `GOPROXY`, and zero recompilation of third-party Go dependencies.

---

## 1. Flake Inputs, Binary Cache & Lean `nixpm.lock/v3`

Add both `nixpm` and `nixpm-registry` to your `flake.nix`, and configure `nixConfig` (or your CI runner's `/etc/nix/nix.conf`) to pull precompiled `.a` archives from `https://cache.nixpm.org`:

```nix
{
  description = "Polyglot monorepo built hermetically with nixpm";

  nixConfig = {
    extra-substituters = [ "https://cache.nixpm.org" ];
    extra-trusted-public-keys = [
      "cache.nixpm.org-1:Qw4A/Glc2cNbcovqzecLiLZJb2QYFTV2gbdig+duEvY="
    ];
  };

  inputs = {
    nixpkgs.url = "github:NixOS/nixpkgs/nixos-unstable";
    nixpm.url = "github:nixpm/nixpm";
    nixpm-registry.url = "github:nixpm/registry";
  };

  outputs = { self, nixpkgs, nixpm, nixpm-registry }:
    let
      supportedSystems = [
        "x86_64-linux"
        "aarch64-linux"
        "x86_64-darwin"
        "aarch64-darwin"
      ];
      forAllSystems = nixpkgs.lib.genAttrs supportedSystems;
    in
    {
      packages = forAllSystems (system:
        let
          pkgs = nixpkgs.legacyPackages.${system};
          goEnv = nixpm.lib.go.mkEnv {
            inherit pkgs;
            registry = nixpm-registry;
            lockfile = ./nixpm.lock;
            src = ./go; # enables shared memoized pure-Nix autoScope & default src/go.mod
          };
        in
        {
          api = goEnv.buildApplication {
            pname = "api";
            subPackages = [ "cmd/api" ];
            autoScope = true; # zero-IFD, zero-file per-binary source scoping!
            ldflags = [ "-s" "-w" "-X main.version=${self.shortRev or "dev"}" ];
          };
        }
      );
    };
}
```

### Root Polyglot `nixpm.toml` & Storeless `nixpm.lock/v3`

`nixpm.lock/v3` groups packages by ecosystem (`"go"`, `"js"`, `"rust"`) keyed by `"<name>@<version>"` on one compact line per package. For pure-Nix monorepos targeting multiple platforms (`x86_64-linux`, `aarch64-linux`, `aarch64-darwin`), set `[lockfile] include_store_paths = false` so `nixpm.lock` stays **platform-independent and ~85% smaller** (local CLI installs automatically cache per-platform store paths under `~/.cache/nixpm/store-index/<rev>/<system>.json` so `nixpm install --frozen` stays O(1)):

```toml
[project]
name = "monorepo"
version = "0.1.0"

[registry]
url = "github:nixpm/registry"

[lockfile]
include_store_paths = false   # Omit per-platform /nix/store paths & toolchains (platform-independent)
# include_deps = false        # Optional: also omit transitive dep edges (not needed by nixpm.lib.go)

[go]
dir = "go"                    # Subdirectory containing go.mod; allows running `nixpm install`/`lock` at repo root
generate_vendor = true

[deps.go]
"github.com/gorilla/mux" = "*"
```

On CI machines (GitHub Actions, Buildkite, self-hosted runners), trust the public binary cache globally in `/etc/nix/nix.conf` (or via `nix.settings` on NixOS):

```ini
extra-substituters = https://cache.nixpm.org
extra-trusted-public-keys = cache.nixpm.org-1:Qw4A/Glc2cNbcovqzecLiLZJb2QYFTV2gbdig+duEvY=
```

---

## 2. What `nixpm.lib.go.mkEnv` Exposes

`nixpm.lib.go.mkEnv` parses `nixpm.lock/v3` in pure Nix, verifies that `nixpm-registry`'s revision matches `nixpm.lock`, separates build-platform tools from target-platform archives, and returns:

| Attribute | Description |
|---|---|
| `goEnv.depsImportcfgNocgo` | Deduplicated `importcfg` combining `targetSystem`'s `go-stdlib-cache` + every locked Go package's `lib/importcfg` (`CGO_ENABLED=0`). |
| `goEnv.depsImportcfg` | Hybrid CGO `importcfg` combining pure-Go `go-stdlib-cache` + CGO-only stdlib packages (e.g. `runtime/cgo`) from `go-stdlib-cache-cgo` + every locked Go package's `lib/importcfg`. |
| `goEnv.stdlibCache` / `goEnv.stdlibCacheCgo` | Target-system cached Go standard library derivations. |
| `goEnv.toolchain` | Build-platform tools: `{ go, goCompile, goCC, nixpm, targetGo }`. |
| `goEnv.vendor` / `goEnv.mkVendor` | Store path containing zero-copy symlinked `vendor/`, `vendor/modules.txt`, and synthetic `go.mod` matching `nixpm.lock` (exact parity with `nixpm install`). |
| `goEnv.mkVendorShellSetup` | Reusable shell snippet for custom offline `-mod=vendor` checks (`go vet`, `go build`, `golangci-lint`). |
| `goEnv.mkAutoScoper` / `goEnv.autoScoper` | Pure-Nix, zero-IFD Go import & `//go:embed` closure scanner (lazily memoized trie across all binaries, supporting `excludeTestDirs`, `compileOnlyTargets`, and `testdata`). |
| `goEnv.cleanSrc` / `goEnv.mkCleanSrc` | Clean Go source tree filter dropping `.git`, `.nixpm`, `vendor`, `node_modules`, and `result*`. |
| `goEnv.scopeSrc` / `nixpm.lib.go.scopeSrc` | Pure-Nix `builtins.path` source filter (backing `autoScope = true` and optional `closures` files). |
| `goEnv.forTarget` | Memoized function `targetSystem -> goEnv` for multi-platform native + Linux container builds. |
| `goEnv.buildApplication` | Builds Go binaries with reachable-package pruning, `env`, `doCheck`/`checkFlags`, `targetSystem`, `autoScope` (`passthru.localDirs`), native-vs-cross `cgoEnabled` default, and toolchain ref stripping. |
| `goEnv.mkTestCheck` | Hermetic Nix check derivation running `nixpm go-test` directly against `depsImportcfg` with zero third-party recompilation (supports `autoScope`, `scopeTargets`, `excludeTestDirs`, `compileOnlyTargets`). |
| `goEnv.mkLintCheck` | Hermetic Nix check derivation running offline `golangci-lint`, optional `gofmt -l` (`checkGofmt = true`), and optional `go build` (`runGoBuild = true`) via `goEnv.vendor` (supports `autoScope = true`). |
| `goEnv.mkDevShellHook` / `goEnv.devShellPackages` | Zero-config `devShell` wiring for offline local `go build`, `go test`, and `gopls` without checked-in `go.mod` / `go.sum`. |
| `goEnv.lockedPackages` / `goEnv.hasCgoDeps` | Resolved locked Go package metadata and CGO detection. |

---

## 3. `buildApplication`: CGO, `env`, `doCheck`, and Custom `-ldflags`

`buildApplication` always initializes `env = { };` (so `drv.overrideAttrs (old: { env = old.env // { ... }; })` works cleanly) and natively supports `doCheck`, `nativeCheckInputs`, `checkFlags`, and `cgoEnabled`:

```nix
# Pure-Go static binary with inline tests enabled
worker = goEnv.buildApplication {
  pname = "worker";
  src = ./go;
  subPackages = [ "cmd/worker" ];
  cgoEnabled = false;
  tags = [ "netgo" ];
  ldflags = [
    "-s"
    "-w"
    "-X example.com/repo/internal/buildinfo.Commit=${self.shortRev or "dirty"}"
  ];
  env = {
    APP_ENV = "test";
  };
  doCheck = true;
  checkPackages = [ "./cmd/worker/..." "./internal/worker/..." ];
  checkFlags = [ "-skip=TestIntegration" "-timeout=2m" ];
};

# CGO-enabled binary (e.g. imports github.com/mattn/go-sqlite3)
# Automatically selects goEnv.depsImportcfg, wires goEnv.toolchain.goCC as -extld,
# and passes native library -L/-Wl,-rpath/-l flags from locked CGO packages.
sqliteSvc = goEnv.buildApplication {
  pname = "sqlite-svc";
  src = ./go;
  subPackages = [ "cmd/sqlite-svc" ];
  cgoEnabled = true; # or "auto" (true on native when hasCgoDeps, false on cross)
};
```

### Multi-binary packages and custom output names

Pass multiple entries to `subPackages`, or map custom binary names with `extraBinaries`:

```nix
suite = goEnv.buildApplication {
  pname = "platform-tools";
  src = ./go;
  subPackages = [ "cmd/api" "cmd/migrator" ];
  extraBinaries = {
    # Installs $out/bin/healthcheck from ./cmd/probes/http
    healthcheck = "cmd/probes/http";
  };
};
```

---

## 4. Multi-Target & Cross-Building Linux Binaries / OCI Images on macOS

Use `goEnv.forTarget` (memoized across all 4 supported systems) or pass `targetSystem` directly to `buildApplication` — no manual `mkGoEnvFor` wrapper needed. If you pass `defaultCgoEnabled = "auto";` to `mkEnv`, native host builds enable CGO when needed while cross-builds automatically default to `cgoEnabled = false`:

```nix
packages = forAllSystems (system:
  let
    pkgs = nixpkgs.legacyPackages.${system};
    goEnv = nixpm.lib.go.mkEnv {
      inherit pkgs;
      registry = nixpm-registry;
      lockfile = ./nixpm.lock;
      srcGoMod = ./go/go.mod;
      defaultCgoEnabled = "auto";
    };

    # Cross-compile Linux binary directly on macOS with zero Linux VM!
    apiLinux = goEnv.buildApplication {
      pname = "api";
      src = ./go;
      subPackages = [ "cmd/api" ];
      targetSystem = "aarch64-linux"; # or use (goEnv.forTarget "aarch64-linux").buildApplication { ... }
    };

    n2c = nixpm-registry.nix2container.${system};
    linuxPkgs = nixpm-registry.pkgs.aarch64-linux;
  in
  {
    api-linux = apiLinux;
    api-oci = n2c.buildImage {
      name = "ghcr.io/acme/api";
      tag = "latest";
      config = {
        Entrypoint = [ "${apiLinux}/bin/api" ];
        Env = [
          "SSL_CERT_FILE=${linuxPkgs.cacert}/etc/ssl/certs/ca-bundle.crt"
          "TZDIR=${linuxPkgs.tzdata}/share/zoneinfo"
        ];
      };
      layers = [
        (n2c.buildLayer { deps = [ linuxPkgs.cacert linuxPkgs.tzdata ]; })
        (n2c.buildLayer { deps = [ apiLinux ]; })
      ];
    };
  }
);
```

> **Note on CGO cross-builds**: Pure-Go (`cgoEnabled = false`) cross-compiles natively from Darwin to Linux with zero extra setup. Services requiring `cgoEnabled = true` need either a Linux builder or a cross C compiler passed via `cc = pkgs.pkgsCross.aarch64-multiplatform.stdenv.cc`.

---

## 5. Per-Binary Local Source Scoping (`autoScope = true`, Zero IFD & Zero Generated Files)

In a large Go monorepo with dozens of binaries, passing the entire `./go` tree as `src` invalidates every binary derivation whenever any unrelated local package changes.

Pass `src = ./go;` once to `mkEnv` and set `autoScope = true;` on `buildApplication` (and optionally `mkTestCheck`):

```nix
goEnv = nixpm.lib.go.mkEnv {
  inherit pkgs;
  registry = nixpm-registry;
  lockfile = ./nixpm.lock;
  src = ./go; # creates one shared lazy memoized trie across all binaries & cross-targets
};

api = goEnv.buildApplication {
  pname = "api";
  subPackages = [ "cmd/api" ];
  autoScope = true;
  # Optional extra files/dirs outside Go imports or //go:embed:
  extraSrcPaths = [ "migrations" ];
};

test-api = goEnv.mkTestCheck {
  name = "go-test-api";
  scopeTargets = [ "cmd/api" ];
  packages = [ "./..." ];
  excludeTestDirs = [ "pkg/shared-with-external-fixtures" ];
  compileOnlyTargets = [ "pkg/test-helper-dep" ];
};
```

How `autoScope = true` works:
- **100% pure Nix, zero IFD** (`--option allow-import-from-derivation false` compatible): reads `go.mod` (or `module` passed to `mkEnv`) and parses only the import header + `//go:embed` directives of reachable `.go` files via C++ `builtins.genericClosure`.
- **Zero checked-in graph file**: changing Go imports immediately updates the binary's scoped input closure with zero maintenance or drift checks.
- **Fast & lazily memoized**: building one service only reads its reachable packages (~15 ms); evaluating 35 services across 400 packages reads each local directory at most once (~65 ms total).
- **Exposes `passthru.localDirs` & `passthru.embedDirs`**: downstream CI checks can read `api.passthru.localDirs` directly without recomputing the closure.
- **Test-aware, `testdata`-safe & embed-safe**: production binaries (`doCheck = false`) exclude `*_test.go` and test-only local imports, while `doCheck = true` / `mkTestCheck` include them + `<pkg>/testdata/**` automatically. Directories listed in `excludeTestDirs` or only reachable via `compileOnlyTargets` keep their non-test `.go` files and embeds while excluding their `*_test.go` files.

*(If you ever prefer a pre-computed JSON graph, `nixpm go-closures -src ./go -out ./go/local-closures.json` and `closures = ./go/local-closures.json;` also remain supported.)*

---

## 6. Hermetic `golangci-lint`, `gofmt`, `go test`, and Zero-`go.mod` DevShells

### Per-Service Closure Lint & Sharded Tests

```nix
checks = forAllSystems (system:
  let
    pkgs = nixpkgs.legacyPackages.${system};
    goEnv = nixpm.lib.go.mkEnv {
      inherit pkgs;
      registry = nixpm-registry;
      lockfile = ./nixpm.lock;
      src = ./go;
      module = "example.com/monorepo"; # optional when go.mod is omitted from git
    };
  in
  {
    test-pkg = goEnv.mkTestCheck {
      name = "go-test-pkg";
      packages = [ "./pkg/..." ];
      autoScope = true;
      timeout = "5m";
      skip = "TestIntegration";
      jobs = 4;
    };

    test-race-core = goEnv.mkTestCheck {
      name = "go-test-race-core";
      packages = [ "./pkg/core/..." ];
      autoScope = true;
      race = true;
    };

    lint-api = goEnv.mkLintCheck {
      name = "api-closure-lint";
      packages = [ "./cmd/api" ];
      autoScope = true;
      config = ./go/.golangci.yml;
      checkGofmt = true;
      runGoBuild = true;
      golangciLint = pkgs.golangci-lint;
      extraFlags = [ "--timeout=20m" ];
    };
  }
);
```

### Offline Local DevShell Without Checked-In `go.mod` / `go.sum`

```nix
devShells = forAllSystems (system:
  let
    pkgs = nixpkgs.legacyPackages.${system};
    goEnv = nixpm.lib.go.mkEnv {
      inherit pkgs;
      registry = nixpm-registry;
      lockfile = ./nixpm.lock;
      src = ./go;
      module = "example.com/monorepo";
    };
  in
  {
    default = pkgs.mkShell {
      packages = goEnv.devShellPackages ++ [ pkgs.gopls ];
      shellHook = goEnv.mkDevShellHook { goDir = "go"; };
    };
  }
);
```

`mkDevShellHook` symlinks `go/vendor` and `go/go.mod` from `${goEnv.vendor}` and exports `GOFLAGS=-mod=vendor`, `GOPROXY=off`, and `GOTOOLCHAIN=local` so `go build`, `go test`, and `gopls` work completely offline with zero checked-in `go.mod`/`go.sum`.

For custom vendor-based checks (e.g. `go vet` or custom generators), reuse `goEnv.mkVendorShellSetup`:

```nix
go-vet = pkgs.runCommand "go-vet"
  {
    src = ./go;
    nativeBuildInputs = [ goEnv.toolchain.go goEnv.toolchain.goCC ];
  }
  ''
    ${goEnv.mkVendorShellSetup { }}
    go vet ./...
    echo "ok" > "$out"
  '';
```

---

## 7. Go Toolchain Version Alignment (`gofmt`, `golangci-lint`, and Dep Versions)

`nixpm-registry` pins a single Go toolchain per registry snapshot (`goEnv.toolchain.go`) so every precompiled `.a` archive in `https://cache.nixpm.org` matches the exact Go compiler ABI. Keep two migration details in mind:

1. **`gofmt` consistency between devShell and CI**: Because newer Go releases occasionally refine `gofmt` formatting rules (e.g. Go 1.27 vs Go 1.26), either expose `goEnv.toolchain.go` in your repo's `devShell` so local editors and CI run the exact same `gofmt`, or keep your formatting check pinned to your `devShell`'s `pkgs.go` until you upgrade `devShell` to match `goEnv.toolchain.go`.
2. **Third-party minor version alignment (`SA1019` deprecation lints)**: `nixpm/registry` resolves each Go module to the registry's latest ABI-compatible version in its major version slot, which may be slightly newer than an older `go.mod` pin and occasionally introduce newly deprecated symbols flagged by `golangci-lint`'s `staticcheck` (`SA1019`). During migration you can:
   - Pin an exact older version via a surgical `[overrides.go]` entry (either from an earlier registry snapshot or a local override), OR
   - Exclude or update the newly deprecated calls in `.golangci.yml` once as part of adopting the newer registry snapshot.

---

## 8. Keeping `nixpm.lock` and `flake.lock` Synchronized

Both `nixpm.lock` and `flake.lock` pin a specific `github:nixpm/registry` commit SHA. To prevent silent drift between local `nixpm install` and pure-Nix CI:

1. **Automatic evaluation guard**: `nixpm.lib.{go,rust,js}.mkEnv` compares `registry.rev` against `nixpm.lock`'s pinned registry `rev` and fails fast with an actionable error if they diverge (pass `checkRegistryRev = false` only for temporary local path development).
2. **One-command sync**: Whenever you update `flake.lock` (e.g. `nix flake update nixpm-registry`), sync `nixpm.lock` to the exact same commit in one command:
   ```bash
   # Sync nixpm.lock to the nixpm-registry rev pinned in ./flake.lock
   nixpm lock --sync-flake ./flake.lock

   # Or pin to a specific commit SHA directly
   nixpm lock --registry-rev <40-char-sha>

   # Fast zero-Nix CI check (exits non-zero if nixpm.lock and flake.lock diverge)
   nixpm lock --check-flake ./flake.lock
   ```
   If your flake names the registry input something other than `nixpm-registry`, pass `--flake-input <input-name>`.

---

## 9. Pure-Nix Rust CI (`nixpm.lib.rust`)

`nixpm.lib.rust` brings the same zero-Cargo, zero-IFD pure-Nix workflow to Rust projects and multi-crate workspaces:

```nix
let
  rustEnv = nixpm.lib.rust.mkEnv {
    inherit pkgs;
    registry = nixpm-registry;
    lockfile = ./nixpm.lock;
    src = ./rust;
    edition = "2021";
    workspace = [
      { name = "core"; path = "crates/core"; }
      { name = "macros"; path = "crates/macros"; crateType = "proc-macro"; }
    ];
  };
in
{
  packages.my-service = rustEnv.buildApplication {
    pname = "my-service";
    entry = "apps/service/src/main.rs";
    autoScope = true; # Pure-Nix zero-IFD workspace crate pruning!
    doCheck = true;
    env = { BUILD_PROFILE = "ci"; };
  };

  checks.rust-test = rustEnv.mkTestCheck {
    name = "rust-unit-tests";
    entry = "apps/service/src/main.rs";
    autoScope = true;
  };

  checks.rust-lint = rustEnv.mkLintCheck {
    name = "rust-lint";
    entry = "apps/service/src/main.rs";
    autoScope = true;
    checkWarnings = true; # rustc -D warnings --emit=metadata (skips codegen)
    checkRustfmt = true;  # optional rustfmt --check
  };

  devShells.default = pkgs.mkShell {
    packages = rustEnv.devShellPackages ++ [ pkgs.rust-analyzer ];
    shellHook = rustEnv.mkDevShellHook {
      rustDir = "rust";
      crates = [ { name = "my-service"; rootModule = "apps/service/src/main.rs"; } ];
    };
  };
}
```

Key primitives on `rustEnv`:
- **`depsFarm` & `rustcArgs`**: Flat O(1) symlink farm of all precompiled `.rlib`/`.rmeta`/`.so` crates + a native `rustc @rustc.args` response file (with mold-accelerated `cc`, `--extern`, `-L dependency=`, `-L native=`, `-l`, and `-Wl,-rpath`). Zero Cargo, zero third-party crate recompilation.
- **`buildApplication`**: Compiles reachable local `workspace` crates in topological order, builds `entry` (+ optional `extraBins`), Shrinkwraps ELF `DT_NEEDED` on Linux, strips `rustc`/`cc` references from runtime closures, supports `env = {}`, `doCheck = true`, and pure-Nix zero-IFD `autoScope = true` (`passthru.localDirs`).
- **`mkTestCheck` / `mkLintCheck`**: Hermetic `rustc --test` runner (auto-discovering `src/lib.rs`, `src/main.rs`, `tests/*.rs`, and workspace library crates) and fast metadata-only `-D warnings` / `rustfmt` / optional `clippy-driver` checks.
- **`rustProjectJson` / `mkRustProjectJson` & `mkDevShellHook`**: Generates `rust-project.json` pointing into `/nix/store/...-source` + precompiled proc-macro `.so` libraries so `rust-analyzer` works offline with zero `Cargo.toml`.

---

## 10. Pure-Nix JS/TS CI (`nixpm.lib.js`)

`nixpm.lib.js` provides hermetic, zero-npm pure-Nix builds, bundling, typechecking, and tests for JavaScript and TypeScript monorepos:

```nix
let
  jsEnv = nixpm.lib.js.mkEnv {
    inherit pkgs;
    registry = nixpm-registry;
    lockfile = ./nixpm.lock;
    src = ./web;
    typescript = true;
    workspace = [
      { name = "@repo/shared"; path = "packages/shared"; }
    ];
  };
in
{
  # Option A: Compiled with tsc + runtime-only node_modules
  packages.web-cli = jsEnv.buildApplication {
    pname = "web-cli";
    entry = "apps/cli/src/index.ts";
    autoScope = true; # Pure-Nix zero-IFD workspace import closure!
    doCheck = true;
  };

  # Option B: Single-file esbuild bundle (zero runtime node_modules!)
  packages.web-worker = jsEnv.buildApplication {
    pname = "web-worker";
    entry = "apps/worker/src/index.ts";
    bundle = true;
    autoScope = true;
  };

  checks.js-test = jsEnv.mkTestCheck {
    name = "js-unit-tests";
    scopeTargets = [ "apps/cli" ];
    autoScope = true;
  };

  checks.js-lint = jsEnv.mkLintCheck {
    name = "js-typecheck";
    entry = "apps/cli/src/index.ts";
    autoScope = true;
    checkTypecheck = true; # tsc --noEmit
  };

  devShells.default = pkgs.mkShell {
    packages = jsEnv.devShellPackages;
    shellHook = jsEnv.mkDevShellHook { jsDir = "web"; };
  };
}
```

Key primitives on `jsEnv`:
- **`nodeModules` & `nodeModulesRuntime`**: Zero-copy symlinked `node_modules/` for direct deps (merging `${drv}/lib` and `${drv.types}/lib` `.d.ts` files for TypeScript, plus `.bin/*` links). `nodeModulesRuntime` omits `.types` to keep runtime closures small.
- **Pure-Nix zero-IFD `autoScope = true` (`mkAutoScoper`)**: Scans static `import`/`export`/`require` statements across local `.ts`/`.tsx`/`.js`/`.mjs` files (and auto-discovers `packages/*`, `libs/*`, `apps/*`, `services/*` `package.json` names when `workspace` is omitted) via `builtins.genericClosure` so editing an unrelated workspace package does not invalidate unchanged services.
- **`buildApplication`**: Compiles reachable local `workspace` packages, builds via `tsc` OR bundles into a standalone single-file executable via `esbuild` (`bundle = true`), supports `env = {}`, `doCheck = true` (`node --test`), and `passthru.localDirs`.
- **`mkNodeModulesShellSetup`, `mkTestCheck`, `mkLintCheck`, `mkDevShellHook`**: Hermetic `node --test`, `tsc --noEmit` (+ optional `eslint`), and offline `devShell` symlinking `<jsDir>/node_modules` with zero `npm install`.

---

## 11. Single-Lockfile Polyglot Monorepos (Go + Rust + JS)

A polyglot repository can share **one** root `nixpm.toml` and **one** compact `nixpm.lock/v3` across all three ecosystems:

```toml
[project]
name = "polyglot-monorepo"
version = "0.1.0"

[registry]
url = "github:nixpm/registry"

[lockfile]
include_store_paths = false
include_deps = false

[go]
dir = "go"
generate_vendor = true

[rust]
dir = "rust"
edition = "2021"

[js]
dir = "web"
typescript = true
```

In your root `flake.nix`, pass the same `./nixpm.lock` to `nixpm.lib.go.mkEnv`, `nixpm.lib.rust.mkEnv`, and `nixpm.lib.js.mkEnv`, and compose their `devShellPackages` and `mkDevShellHook` snippets in a single `pkgs.mkShell`:

```nix
devShells.default = pkgs.mkShell {
  packages = goEnv.devShellPackages ++ rustEnv.devShellPackages ++ jsEnv.devShellPackages;
  shellHook = ''
    ${goEnv.mkDevShellHook { goDir = "go"; }}
    ${rustEnv.mkDevShellHook { rustDir = "rust"; }}
    ${jsEnv.mkDevShellHook { jsDir = "web"; }}
  '';
};
```

---

## 12. Automatic `builtins.wasm` Acceleration (`useWasm`)

`nixpm.lib.{go,js,rust}.mkAutoScoper` (and `mkEnv`) automatically detect `builtins ? wasm` (available on Determinate Nix with `--extra-experimental-features wasm-builtin`):

- **Zero-IFD portable module**: Uses the checked-in, architecture-independent `nix/nixpm-eval.wasm` (~56 KiB, reproducibly built from `nix/wasm/nixpm_eval.rs` and verified by `nix flake check`'s `nixpm-eval-wasm-sync`), so `--option allow-import-from-derivation false` continues to pass.
- **Faster evaluation & lower memory**: Streams source file bytes straight into Wasm linear memory (`read_file_v2`) using real single-pass lexers that properly skip block comments, nested Rust comments, raw strings, and JS template literals.
- **100% transparent fallback**: On upstream Nix, Lix, or whenever `wasm-builtin` is not enabled, `useWasm` defaults to `false` and falls back to the memoized pure-Nix scanners with identical outputs.
- **Explicit override & inspection**:
  ```nix
  goEnv = nixpm.lib.go.mkEnv {
    inherit pkgs;
    registry = nixpm-registry;
    lockfile = ./nixpm.lock;
    src = ./go;
    useWasm = false; # optional override (default: builtins ? wasm)
  };
  # Inspect active backend: goEnv.wasmEnabled / goEnv.autoScoper.backend ("wasm" | "nix")
  ```

---

## 13. Selecting Compiler & Runtime Tracks (`[toolchain]`)

`github:nixpm/registry` exposes multiple active compiler/runtime tracks from the same `pkg/` shards without invalidating default cached packages:

| Toolchain | Supported Tracks | Default | Package Rebuild Impact |
| --- | --- | --- | --- |
| **Node.js** | `24`, `26` | `24` | Zero JS package rebuilds (`js/*` shared across tracks) |
| **TypeScript** | `7` | `7` | Shared `js/*` packages |
| **Go** | `1.26`, `1.27` | `1.27` | Per-track Go stdlib + `.a` archives (`tracks.<sys>.go.<ver>`) |
| **Rust** | `1.99` | `1.99` | Per-track Rust crates (`tracks.<sys>.rust.<ver>`) |

Declare tracks once in `nixpm.toml`:

```toml
[toolchain]
go = "1.26"
node = "26"
typescript = "7"
rust = "1.99"
```

`nixpm install` records `"toolchainTracks"` in `nixpm.lock/v3`, and `nixpm.lib.{go,js,rust}.mkEnv` automatically inherit the locked tracks (or accept explicit overrides `goTrack`, `nodeTrack`, `typescriptTrack`, `rustTrack`):

```nix
goEnv = nixpm.lib.go.mkEnv {
  inherit pkgs;
  registry = nixpm-registry;
  lockfile = ./nixpm.lock; # automatically selects Go 1.26 from toolchainTracks.go
};
jsEnv = nixpm.lib.js.mkEnv {
  inherit pkgs;
  registry = nixpm-registry;
  lockfile = ./nixpm.lock; # automatically selects Node 26 from toolchainTracks.node
};
```
