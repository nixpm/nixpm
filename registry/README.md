# `nixpm/registry` — Universal Shared Package Registry for All Languages

The shared Git repository of language packages (JavaScript/TypeScript, Go, Rust, ...) built hermetically with Nix and distributed via a shared binary cache — modeled after `NixOS/nixpkgs` for language libraries.

Used by [`nixpm`](https://github.com/nixpm/nixpm):

```bash
# Search the registry directly from GitHub (pure-eval, zero builds)
nixpm search --registry github:nixpm/registry

# Build every pre-compiled package in the registry
nix build github:nixpm/registry#all
```

## Directory Structure (`by-name` Sharding)

Packages are auto-discovered with zero central index files (eliminating PR merge conflicts):

```
packages/<ecosystem>/<two-char-prefix>/<package-name>/package.nix
```

- `packages/js/` — JavaScript & TypeScript libraries (transpiled in Nix, strict isolated `node_modules`)
- `packages/go/` — Go libraries pre-compiled into `.a` archives (`go tool compile -importcfg`)
- `packages/rust/` — Rust crates pre-compiled into `.rlib`/`.rmeta` and `proc-macro` `.so` plugins

## Publishing a Package

Every package across every language uses the same universal `mkPackage` builder (`lib/mkPackage.nix`) and produces Universal Package ABI v1 (`$out/nixpm-pkg.json`, `lib/`, `src/`, `bin/`, `include/`):

```nix
{ mkPackage, ... }:
mkPackage {
  pname = "my-lib";
  version = "1.0.0";
  ecosystem = "rust"; # "js" | "go" | "rust"
  src = ./src;
  deps = [ "strcase" ];
  config = {
    crateName = "my_lib";
    edition = "2021";
  };
  meta = {
    description = "My library";
    license = "MIT";
  };
}
```

Or scaffold & verify automatically with:

```bash
nixpm publish --registry . --eco rust --name my-lib --version 1.0.0 --src ./src
```
