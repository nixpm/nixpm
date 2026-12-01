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
- `gomod:<mod>@<ver>` — fetches module zip from `proxy.golang.org` via `pkgs.fetchzip`
- `crate:<name>@<ver>` — fetches crate from `static.crates.io` via `pkgs.fetchzip`
- `gh:<owner>/<repo>@<rev>` — fetches via `pkgs.fetchFromGitHub`
- `url:<https://...>` — fetches archive via `pkgs.fetchzip`
- `local:<relpath>` — self-contained fixture under `src/<relpath>`

### Multi-Output Derivations (`out` + `source`) & Release Channels
- Every package builds with `outputs = [ "out" "source" ]`: CI and standard `nixpm install` download ONLY pre-compiled artifacts (`$out`), while `nixpm install --with-src` realizes `$source` on demand for IDEs (`gopls`, `rust-analyzer`) and offline vendor mirrors.
- Pin `github:nixpm/registry/release-26.11` for a stabilized compiler ABI channel, or `github:nixpm/registry` (`main`) for rolling updates.

### Automated Ingestion & Publishing (`nixpm ingest` / `nixpm publish`)

```bash
# Automatically fetch metadata, compute verified Nix SRI hash, upsert shard & verify build:
nixpm ingest --registry . npm:ms@2.1.3
nixpm ingest --registry . gomod:github.com/gorilla/mux@v1.8.1
nixpm ingest --registry . crate:rustversion@1.0.23

# Or publish a local/manual package (+1 line in pkg/rust/se.json, zero .nix boilerplate!)
nixpm publish --registry . --eco rust --name serde --version 1.0.215 \
  --src-spec crate:serde@1.0.215 --hash sha256-...
```
