# Universal Shared Git Registry Protocol (`github:nixpm/registry`)

`github.com/nixpm/registry` applies the proven `github.com/NixOS/nixpkgs` model to **all programming language libraries**. Instead of fragmenting packages across npmjs.org, crates.io, proxy.golang.org, and PyPI, library authors publish declarative Nix package definitions to a single sharded Git repository.

---

## 1. Directory Layout (`by-name` Auto-Discovery)

To eliminate merge conflicts across thousands of concurrent author PRs, `nixpm-registry` has **no central package index file**. Packages are auto-discovered by `registry/lib/registry.nix` using two-character prefix sharding:

```
registry/
├── flake.nix
├── lib/
│   ├── mkPackage.nix            # Universal standard builder (ABI v1)
│   ├── registry.nix             # Auto-discovery + pure-eval catalog
│   └── ecosystems/
│       ├── js.nix
│       ├── go.nix
│       └── rust.nix
└── packages/
    ├── js/
    │   ├── an/ansi-colors/package.nix
    │   ├── an/ansi-colors_2/package.nix
    │   ├── lo/logfmt/package.nix
    │   └── va/validate/package.nix
    ├── go/
    │   ├── lo/logger/package.nix
    │   └── st/strutil/package.nix
    └── rust/
        ├── de/derive-greet/package.nix
        ├── sl/slugify/package.nix
        └── zl/zlib-ffi/package.nix
```

The loader asserts that every package `packages/<eco>/<xx>/<name>/package.nix` resides in the exact lowercased two-character shard `xx = substring 0 2 name`.

---

## 2. Standard Authoring Format (`package.nix`)

Every library author writes the exact same declarative schema regardless of language:

```nix
{ mkPackage, pkgs, ... }:
mkPackage {
  pname = "slugify";
  version = "1.2.0";
  ecosystem = "rust"; # "js" | "go" | "rust"
  src = pkgs.fetchFromGitHub {
    owner = "example";
    repo = "slugify";
    rev = "v1.2.0";
    hash = "sha256-...";
  };

  # Dependencies resolved directly from the coherent registry snapshot!
  deps = [
    "strcase"
    "hexutil"
  ];

  # System C/native libraries from nixpkgs (optional)
  nativeDeps = [ ];

  # Minimal compiler-specific hints
  config = {
    crateName = "slugify";
    edition = "2021";
  };

  meta = {
    description = "Deterministic URL slug generator";
    license = "MIT";
  };
}
```

### Major Version Slots & Diamond Dependencies

Just like `nixpkgs` maintains `python312`/`python313` or `openssl_3`, breaking major versions coexist cleanly via versioned attribute slots (`strcase` for v1, `strcase_2` for v2). Downstream packages can alias any slot cleanly:

```nix
deps = [
  {
    name = "strcase_2";
    alias = "strcase";
  }
];
```

Both `strcase` v1 and `strcase_2` v2 coexist simultaneously in the same JS Node process and the same Rust binary with zero conflicts.

---

## 3. Publishing Workflow (`nixpm publish`)

Authors do not need to hand-write boilerplate. `nixpm publish` scaffolds the sharded `package.nix`, builds it hermetically inside the Nix sandbox, validates the resulting `$out/nixpm-pkg.json` against `nixpm.pkg/v1`, optionally pushes the pre-compiled artifact to a binary cache, and prints the exact Git PR steps:

```bash
nixpm publish \
  --registry ./registry \
  --eco rust \
  --name greeter-ext \
  --version 0.2.0 \
  --src ./my-crate-src \
  --deps slugify \
  --desc "Friendly slug helper" \
  --cache file:///srv/nixpm-cache
```

### CI / Binary Cache Pipeline (On PR Merge)

1. **PR Check**: CI runs `nix flake check ./registry` to verify that the new/updated package AND every reverse-dependency in the snapshot builds hermetically without network access.
2. **Binary Cache Population**: On merge to `main`, CI builds `nix build ./registry#all` for each supported platform (`x86_64-linux`, `aarch64-linux`, `aarch64-darwin`) and runs `nix copy --to <shared-binary-cache>`.
3. **Instant Consumption**: Every developer and CI pipeline pinning that registry commit substitutes the pre-compiled artifacts in milliseconds — zero local compilation!

---

## 4. Security & Supply-Chain Guarantees

- **Content-addressed inputs**: Every upstream source tarball/repo is verified by a cryptographic SRI hash (`sha256-...`).
- **Network-isolated builds**: Nix sandbox builds have no network access and cannot exfiltrate credentials or download unverified binaries.
- **No host install hooks**: There is no equivalent to `npm postinstall` or host-executed `build.rs`.
- **Auditable Git history**: Every package addition or version bump is a standard, reviewable Git commit with full blame and instant rollback (`git revert`).
