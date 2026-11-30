# `nixpm/registry` — Ultra-Compact Universal Shared Package Registry

The shared Git repository of language packages (JavaScript/TypeScript, Go, Rust, ...) built hermetically with Nix and distributed via a shared binary cache — designed to scale to **1,000,000+ packages** without inode or AST explosion.

Used by [`nixpm`](https://github.com/nixpm/nixpm):

```bash
# Search the registry directly from GitHub (pure-eval, zero builds)
nixpm search --registry github:nixpm/registry

# Build every pre-compiled package in the registry
nix build github:nixpm/registry#all
```

## Ultra-Compact Sharded Format + Named Overrides

Instead of one directory and one `package.nix` file per package (which would create 2,000,000+ inodes at 1M packages), **99% of packages — including native C FFI libraries — are a single JSON line** inside a 2-character shard file (`pkg/<eco>/<xx>.json`), saving `pkg/<eco>/overrides/<name>.nix` strictly for truly bespoke cases (custom codegen, patches, non-standard build steps):

```
pkg/
├── js/
│   ├── an.json                  # 1 line per package!
│   └── lo.json
├── go/
│   ├── ha.json
│   └── lo.json
└── rust/
    ├── he.json
    ├── sl.json
    ├── zl.json                  # includes native C deps ("native": ["zlib"], "libs": ["z"])!
    └── overrides/               # ONLY for truly unusual packages needing custom Nix
```

### Standard Package Tuple (1 line = ~90 bytes!)

```json
{
  "slugify": ["1.2.0", "crate:slugify@1.2.0", "sha256-...", ["strcase", "hexutil"]],
  "zlib-ffi": ["1.0.0", "crate:zlib-ffi@1.0.0", "sha256-...", [], {"native": ["zlib"], "libs": ["z"]}]
}
```

Format: `[version, srcSpec, hash, deps?, extra?]`

Supported compact `srcSpec` schemes (expanded purely inside Nix — zero language package managers):
- `npm:<pkg>@<ver>` — fetches tarball from `registry.npmjs.org` via `pkgs.fetchzip`
- `crate:<name>@<ver>` — fetches crate from `static.crates.io` via `pkgs.fetchzip`
- `gh:<owner>/<repo>@<rev>` — fetches via `pkgs.fetchFromGitHub`
- `url:<https://...>` — fetches archive via `pkgs.fetchzip`
- `local:<relpath>` — self-contained fixture under `src/<relpath>`

### Named Override Escape Hatch (`pkg/<eco>/overrides/<name>.nix`)

When a package needs native system libraries (like `pkgs.zlib`), patches, or bespoke build logic, add a small named override while keeping version & hash in the 1-line JSON shard:

```nix
{ pkgs, ... }:
base:
base // {
  nativeDeps = (base.nativeDeps or [ ]) ++ [ pkgs.zlib ];
  config = (base.config or { }) // {
    nativeLibs = [ "z" ];
  };
}
```

### Publishing with `nixpm publish`

```bash
# Add a standard package (+1 line in pkg/rust/se.json, zero .nix boilerplate!)
nixpm publish --registry . --eco rust --name serde --version 1.0.215 \
  --src-spec crate:serde@1.0.215 --hash sha256-...
```
