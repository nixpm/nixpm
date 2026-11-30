# Minimal Ecosystem Shims Specification

A core design principle of `nixpm` is that **all language ecosystems share one universal Nix package format (`nixpm.pkg/v1`)** and require only the **absolute minimum local shim** (~80–180 LOC per ecosystem) to make native compilers and editors consume `/nix/store` artifacts directly — with zero language package managers.

---

## Shared Universal Layout (`.nixpm/`)

Every `nixpm install` assembles a deterministic, disposable `.nixpm/` directory (always gitignored, recreated in milliseconds from `nixpm.lock` and `/nix/store`):

```
.nixpm/
├── bin/               # Pinned ABI-matched toolchains (node, tsc, go, rustc, cc)
│                      #   + CLI binaries exposed by direct dependencies
├── store/             # Zero-copy symlinks to every locked /nix/store package
├── env.sh             # Sourceable POSIX shell exports (`eval "$(nixpm env)"`)
├── js/                # Minimal JS/TS shim (if JS deps/targets exist)
├── go/                # Minimal Go shim (if Go deps/targets exist)
└── rust/              # Minimal Rust shim (if Rust deps/targets exist)
```

---

## 1. JavaScript & TypeScript Shim (`internal/shim/js.go`)

### What Nix Pre-Builds (Cached in Binary Cache)
- Pure JS or TypeScript packages compiled inside the Nix sandbox using pinned `tsc`.
- `$out/lib/` contains runnable ESM/CJS `.js`/`.mjs` modules, `.d.ts` declarations, and a generated minimal `package.json` (`exports` with `"types"` first).
- **Crucial isolation mechanism**: Each store package's `$out/lib/node_modules/<depAlias>` contains symlinks ONLY to its own direct dependencies' `/nix/store/.../lib`.

### What the Local Shim Assembles
- `.nixpm/js/node_modules/<packageName>` -> `/nix/store/.../lib` for **direct project dependencies only** (creating `@scope/` parent directories for scoped packages like `@nixpm/validate`).
- Top-level symlink `./node_modules -> .nixpm/js/node_modules`.
- `.nixpm/js/tsconfig.nixpm.json` for zero-config TypeScript resolution.

### Guarantees
- **Zero files copied** (literally 1 symlink per direct dependency).
- **Zero phantom dependencies**: transitive packages are never linked into the project's top-level `node_modules`.
- **Native diamond dependencies**: Because Node.js resolves imports from each file's realpath, `logfmt` resolves `ansi-colors@1.2.0` from its own store directory while `pretty-table` resolves `ansi-colors@2.0.0` from its own store directory — in the exact same Node process!
- **Direct compiler usage**:
  ```bash
  nixpm exec -- tsc -p tsconfig.json
  nixpm exec -- node dist/index.js
  ```

---

## 2. Go Shim (`internal/shim/go_shim.go`)

### What Nix Pre-Builds (Cached in Binary Cache)
- `nixpm-go-stdlib-cache`: built **once** per Go toolchain version, exporting all 374 Go standard library `.a` archives and `stdlib.importcfg`.
- Every Go library package is compiled inside Nix via `go tool compile -p <importPath> -complete -pack -importcfg ...` into `$out/lib/pkg.a`, alongside `$out/src/` and optional `$out/bin/<cli>`.

### What the Local Shim Assembles
- `.nixpm/go/importcfg.compile` (and symlink `importcfg.link`): combines `stdlib.importcfg` with `packagefile <importPath>=/nix/store/.../lib/pkg.a` for every package in the transitive Go closure.
- `.nixpm/go/vendor/`: zero-copy symlinks `<importPath> -> /nix/store/.../src` + `modules.txt` so offline editors (`gopls`) and `go vet` work with `GOPROXY=off`.

### Direct Compiler Usage (Zero `go get`, Zero `go.mod`, Zero `go.sum`, Zero Recompilation)
```bash
nixpm exec -- go tool compile -p main -complete -pack \
  -importcfg .nixpm/go/importcfg.compile -o main.a cmd/app/main.go
nixpm exec -- go tool link \
  -importcfg .nixpm/go/importcfg.link -o bin/app main.a
```

---

## 3. Rust Shim (`internal/shim/rust.go`)

### What Nix Pre-Builds (Cached in Binary Cache)
- Every Rust crate is compiled directly by pinned `rustc` inside the Nix sandbox — zero Cargo!
- Library crates emit `$out/lib/lib<crate>-<nixHash8>.rlib` + `.rmeta` using `-C metadata=<nixHash8> -C extra-filename=-<nixHash8>`.
- Procedural macro crates (`crateType = "proc-macro"`) emit pre-compiled `$out/lib/lib<crate>-<nixHash8>.so`.
- Native C library dependencies (`nativeDeps = [ pkgs.zlib ]`, `nativeLibs = [ "z" ]`) are recorded in `nixpm-pkg.json`.

### What the Local Shim Assembles
- `.nixpm/rust/rustc.args` — native `rustc @file` response file:
  - `-C linker=/nix/store/.../bin/cc`
  - `--extern <alias>=/nix/store/.../lib/lib<crate>-<hash>.(rlib|so)` for **direct** deps only (blocks phantom deps!)
  - `-L dependency=/nix/store/.../lib` for all **transitive** deps (enables diamond deps via unique `-C metadata` hashes!)
  - `-L native=<dir>`, `-l <lib>`, and `-C link-arg=-Wl,-rpath,<dir>` for all transitive native C libraries!
- `.nixpm/rust/rust-project.json` — official `rust-analyzer` non-Cargo workspace manifest pointing directly to `/nix/store/.../src/lib.rs` and proc-macro `.so` paths.

### Direct Compiler Usage (Zero Cargo, Zero crates.io, ~100–150 ms Builds)
```bash
nixpm exec -- rustc @.nixpm/rust/rustc.args --edition 2021 src/main.rs -o bin/app
```

---

## 4. Extending `nixpm` to New Languages (Python, Zig, C/C++, Java)

Adding a new ecosystem requires only **two small files**:
1. `registry/lib/ecosystems/<lang>.nix`: compile source into `$out/lib/`, emit `$out/nixpm-pkg.json` (`schema: "nixpm.pkg/v1"`).
2. `internal/shim/<lang>.go`: read `nixpm-pkg.json` from the resolved graph and generate the minimal compiler bridge:
   - **Python**: `.nixpm/python/site-packages/` with `.pth` or symlinks -> `/nix/store/.../lib` (`PYTHONPATH`).
   - **Zig**: `.nixpm/zig/deps.args` (`--dep name:mod --mod ...`).
   - **C/C++**: `.nixpm/c/pkg-config/*.pc` + `cflags.args` / `ldflags.args` pointing to `$out/include` and `$out/lib`.
