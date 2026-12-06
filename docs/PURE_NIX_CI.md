# Using `nixpm` in Pure-Nix Flake CI

This guide explains how to build Go binaries, OCI containers, linters (`golangci-lint`, `go vet`), and sharded `go test` suites in **pure-Nix flake CI** (`nix build`, `nix flake check`) using `nixpm.lib.go` — with zero `nixpm install` inside the sandbox, zero network access, zero `GOPROXY`, and zero recompilation of third-party Go dependencies.

---

## 1. Flake Inputs & Binary Cache Configuration

Add both `nixpm` and `nixpm-registry` to your `flake.nix`, and configure `nixConfig` (or your CI runner's `/etc/nix/nix.conf`) to pull precompiled `.a` archives from `https://cache.nixpm.org`:

```nix
{
  description = "Go monorepo built hermetically with nixpm";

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
            lockfile = ./go/nixpm.lock;
            srcGoMod = ./go/go.mod; # optional: preserves module path & local replace directives
          };
        in
        {
          api = goEnv.buildApplication {
            pname = "api";
            src = ./go;
            subPackages = [ "cmd/api" ];
            ldflags = [ "-s" "-w" "-X main.version=${self.shortRev or "dev"}" ];
          };
        }
      );
    };
}
```

On CI machines (GitHub Actions, Buildkite, self-hosted runners), add the cache globally in `/etc/nix/nix.conf` (or via `nix.settings` on NixOS) so untrusted builds also fetch precompiled derivations without `--accept-flake-config`:

```ini
extra-substituters = https://cache.nixpm.org
extra-trusted-public-keys = cache.nixpm.org-1:Qw4A/Glc2cNbcovqzecLiLZJb2QYFTV2gbdig+duEvY=
```

---

## 2. What `nixpm.lib.go.mkEnv` Exposes

`nixpm.lib.go.mkEnv` parses `nixpm.lock` in pure Nix, verifies that `nixpm-registry`'s revision matches `nixpm.lock`, separates build-platform tools from target-platform archives, and returns an environment attrset containing:

| Attribute | Description |
|---|---|
| `goEnv.depsImportcfgNocgo` | Deduplicated `importcfg` combining `targetSystem`'s `go-stdlib-cache` + every locked Go package's `lib/importcfg` (`CGO_ENABLED=0`). |
| `goEnv.depsImportcfg` | Hybrid CGO `importcfg` combining pure-Go `go-stdlib-cache` + CGO-only stdlib packages (e.g. `runtime/cgo`) from `go-stdlib-cache-cgo` + every locked Go package's `lib/importcfg`. |
| `goEnv.stdlibCache` / `goEnv.stdlibCacheCgo` | Target-system cached Go standard library derivations. |
| `goEnv.toolchain` | Build-platform tools: `{ go, goCompile, goCC, nixpm, targetGo }`. |
| `goEnv.vendor` | Store path containing zero-copy symlinked `vendor/`, `vendor/modules.txt`, and synthetic `go.mod` matching `nixpm.lock` (exact parity with `nixpm install`). |
| `goEnv.mkVendor` | Function `{ module ? null, srcGoMod ? null, goVersion ? null }` to build customized vendor trees. |
| `goEnv.buildApplication` | Builds one or more Go binaries with automatic reachable-package pruning and toolchain reference stripping. |
| `goEnv.mkTestCheck` | Hermetic Nix check derivation running `nixpm go-test` directly against `depsImportcfg` with zero third-party recompilation. |
| `goEnv.lockedPackages` | List of resolved locked Go packages (`{ name, version, drv, importPath, cgo, nativeDeps, nativeLibs }`). |
| `goEnv.hasCgoDeps` | Boolean indicating whether any locked Go dependency uses CGO. |

---

## 3. CGO vs `CGO_ENABLED=0` and Custom `-ldflags`

`buildApplication` handles both pure-Go static binaries and CGO-linked binaries through a single interface:

```nix
# Pure-Go static binary (default: cgoEnabled = false)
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
};

# CGO-enabled binary (e.g. imports github.com/mattn/go-sqlite3)
# Automatically selects goEnv.depsImportcfg, wires goEnv.toolchain.goCC as -extld,
# and passes native library -L/-Wl,-rpath/-l flags from locked CGO packages.
sqliteSvc = goEnv.buildApplication {
  pname = "sqlite-svc";
  src = ./go;
  subPackages = [ "cmd/sqlite-svc" ];
  cgoEnabled = true;
  ldflags = [ "-s" "-w" ];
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

Under the hood, `buildApplication` invokes `nixpm go-compile`, which performs BFS reachability pruning from each `main` package — so even when `src = ./go` contains hundreds of packages in a monorepo, only the local packages transitively imported by that binary are compiled, and Go/nixpm store references are stripped via `remove-references-to`.

---

## 4. Cross-Building Linux Binaries & OCI Images on macOS

Because `nixpm.lib.go.mkEnv` resolves compiler binaries from `pkgs.stdenv.buildPlatform.system` (`buildSystem`) and precompiled `.a` archives + `go-stdlib-cache` from `targetSystem`, you can build Linux binaries and layered `nix2container` OCI images directly on Apple Silicon macOS with no Linux VM for pure-Go services (`cgoEnabled = false`):

```nix
packages = forAllSystems (system:
  let
    pkgs = nixpkgs.legacyPackages.${system};
    # Build tools run natively on `system` (e.g. aarch64-darwin);
    # stdlib + third-party .a archives come from aarch64-linux!
    linuxGoEnv = nixpm.lib.go.mkEnv {
      inherit pkgs;
      registry = nixpm-registry;
      lockfile = ./go/nixpm.lock;
      targetSystem = "aarch64-linux"; # or "x86_64-linux"
    };

    apiLinux = linuxGoEnv.buildApplication {
      pname = "api";
      src = ./go;
      subPackages = [ "cmd/api" ];
      cgoEnabled = false;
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

> **Note on CGO cross-builds**: Pure-Go (`cgoEnabled = false`) cross-compiles natively from Darwin to Linux with zero extra setup. Services requiring `cgoEnabled = true` need either a Linux builder (recommended for CI) or a cross C compiler passed via `cc = pkgs.pkgsCross.aarch64-multiplatform.stdenv.cc`.

---

## 5. Per-Binary Source Filtering in a Go Monorepo

Even though `nixpm go-compile` prunes compilation to a binary's reachable packages, passing the entire `./go` tree as `src` changes the Nix derivation input hash whenever *any* file in `./go` changes. Use `lib.fileset` to scope each service's `src` to its own `cmd/` + shared `pkg/` / `internal/` directories so unrelated edits remain Nix cache hits:

```nix
let
  fs = pkgs.lib.fileset;
  mkServiceSrc = paths: fs.toSource {
    root = ./go;
    fileset = fs.unions (
      [ ./go/go.mod ]
      ++ paths
    );
  };
in
{
  service-a = goEnv.buildApplication {
    pname = "service-a";
    src = mkServiceSrc [
      ./go/cmd/service-a
      ./go/pkg/logging
      ./go/pkg/metrics
    ];
    subPackages = [ "cmd/service-a" ];
  };

  service-b = goEnv.buildApplication {
    pname = "service-b";
    src = mkServiceSrc [
      ./go/cmd/service-b
      ./go/pkg/logging
    ];
    subPackages = [ "cmd/service-b" ];
  };
}
```

---

## 6. Hermetic `golangci-lint`, `go vet`, and Sharded `go test`

### Sharded Hermetic `go test` (Zero Third-Party Recompilation)

Use `goEnv.mkTestCheck` to run sharded test checks inside `flake.checks` directly against precompiled `depsImportcfg` archives — compiling only the local packages reachable by that shard:

```nix
checks = forAllSystems (system:
  let
    pkgs = nixpkgs.legacyPackages.${system};
    goEnv = nixpm.lib.go.mkEnv {
      inherit pkgs;
      registry = nixpm-registry;
      lockfile = ./go/nixpm.lock;
      srcGoMod = ./go/go.mod;
    };
  in
  {
    test-pkg = goEnv.mkTestCheck {
      name = "go-test-pkg";
      src = ./go;
      packages = [ "./pkg/..." ];
      timeout = "5m";
      skip = "TestIntegration";
      jobs = 4;
    };

    test-services = goEnv.mkTestCheck {
      name = "go-test-services";
      src = ./go;
      packages = [ "./cmd/..." "./internal/..." ];
      timeout = "10m";
    };

    # Race-detector shard using goEnv.vendor (runs offline `go test -race -mod=vendor`)
    test-race-core = goEnv.mkTestCheck {
      name = "go-test-race-core";
      src = ./go;
      packages = [ "./pkg/core/..." ];
      race = true;
    };
  }
);
```

You can also invoke `nixpm go-test` (or `nixpm.packages.${system}.nixpm-go-test`) directly inside custom Nix derivations:

```bash
nixpm go-test \
  -go "${goEnv.toolchain.go}/bin/go" \
  -importcfg "${goEnv.depsImportcfg}" \
  -src "$PWD" \
  -timeout 5m \
  -skip TestSlow \
  ./pkg/...
```

### Hermetic `golangci-lint` and `go vet` via `goEnv.vendor`

`goEnv.vendor` produces a store path containing `vendor/`, `vendor/modules.txt` (with multi-level nested Go submodule symlinks handled identically to `nixpm install`), and a synthetic `go.mod` whose `require` versions match `nixpm.lock` byte-for-byte:

```nix
checks = forAllSystems (system:
  let
    pkgs = nixpkgs.legacyPackages.${system};
    goEnv = nixpm.lib.go.mkEnv {
      inherit pkgs;
      registry = nixpm-registry;
      lockfile = ./go/nixpm.lock;
      srcGoMod = ./go/go.mod;
    };
  in
  {
    go-vet = pkgs.runCommand "go-vet"
      {
        src = ./go;
        nativeBuildInputs = [ goEnv.toolchain.go goEnv.toolchain.goCC ];
      }
      ''
        cp -r "$src" work && chmod -R u+w work
        cd work
        rm -rf vendor
        ln -s "${goEnv.vendor}/vendor" vendor

        export HOME="$TMPDIR/home"
        export GOCACHE="$TMPDIR/go-build"
        export GOPATH="$TMPDIR/gopath"
        export GOPROXY=off
        export GOWORK=off
        export CC="${goEnv.toolchain.goCC}/bin/cc"
        mkdir -p "$HOME" "$GOCACHE" "$GOPATH"

        go vet -mod=vendor -modfile="${goEnv.vendor}/go.mod" ./...
        echo "ok" > "$out"
      '';

    golangci-lint = pkgs.runCommand "golangci-lint"
      {
        src = ./go;
        nativeBuildInputs = [ goEnv.toolchain.go goEnv.toolchain.goCC pkgs.golangci-lint ];
      }
      ''
        cp -r "$src" work && chmod -R u+w work
        cd work
        rm -rf vendor
        ln -s "${goEnv.vendor}/vendor" vendor
        cp "${goEnv.vendor}/go.mod" go.mod

        export HOME="$TMPDIR/home"
        export GOCACHE="$TMPDIR/go-build"
        export GOLANGCI_LINT_CACHE="$TMPDIR/golangci-lint-cache"
        export GOPATH="$TMPDIR/gopath"
        export GOPROXY=off
        export GOWORK=off
        export CC="${goEnv.toolchain.goCC}/bin/cc"
        mkdir -p "$HOME" "$GOCACHE" "$GOLANGCI_LINT_CACHE" "$GOPATH"

        golangci-lint run --modules-download-mode=vendor ./...
        echo "ok" > "$out"
      '';
  }
);
```

---

## 7. Keeping `nixpm.lock` and `flake.lock` Synchronized

Both `nixpm.lock` and `flake.lock` pin a specific `github:nixpm/registry` commit SHA. To prevent silent drift between local `nixpm install` and pure-Nix CI:

1. **Automatic evaluation guard**: `nixpm.lib.go.mkEnv` compares `registry.rev` against `nixpm.lock`'s pinned registry `rev` and fails fast with an actionable error if they diverge (pass `checkRegistryRev = false` only for temporary local path development).
2. **One-command sync**: Whenever you update `flake.lock` (e.g. `nix flake update nixpm-registry`), sync `nixpm.lock` to the exact same commit in one command:
   ```bash
   # Sync nixpm.lock to the nixpm-registry rev pinned in ../flake.lock
   nixpm lock --sync-flake ../flake.lock

   # Or pin to a specific commit SHA directly
   nixpm lock --registry-rev <40-char-sha>

   # Fast zero-Nix CI check (exits non-zero if nixpm.lock and flake.lock diverge)
   nixpm lock --check-flake ../flake.lock
   ```
   If your flake names the registry input something other than `nixpm-registry`, pass `--flake-input <input-name>`.
