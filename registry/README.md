# `nixpm/registry` — Ultra-Compact Universal Shared Package Registry

The shared Git repository of language packages (JavaScript/TypeScript, Go, Rust, ...) built hermetically with Nix and distributed via a shared binary cache — designed to scale to **1,000,000+ packages** without inode or AST explosion.

Used by [`nixpm`](https://github.com/nixpm/nixpm) (**12,260+** hermetically verified packages across **8,497** JS/TS, **2,230** Go, and **1,533** Rust packages):

```bash
# Search the registry directly from GitHub (pure-eval, zero builds)
nixpm search --registry github:nixpm/registry

# Build every pre-compiled package in the registry
nix build github:nixpm/registry#all
```

## Public Binary Cache (`https://cache.nixpm.org`)

Pre-compiled `zstd`-compressed binary artifacts for **`x86_64-linux`** and **`aarch64-darwin`** are published automatically to our Cloudflare R2 + CDN public Nix binary cache (`Priority: 41`, deduplicated against `cache.nixos.org`):

- **Substituter URL**: `https://cache.nixpm.org`
- **Public Signing Key**: `cache.nixpm.org-1:Qw4A/Glc2cNbcovqzecLiLZJb2QYFTV2gbdig+duEvY=`

`nixpm` enables `https://cache.nixpm.org` automatically by default (opt out via `NIXPM_NO_PUBLIC_CACHE=1` or `[cache] use_public_cache = false` in `nixpm.toml`). On multi-user Nix installs, run `nixpm cache setup` or configure Nix directly:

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

## Ultra-Compact v3 Two-Level Sharded Format + Lazy Index

Instead of one directory and one `package.nix` file per package (which would create 2,000,000+ inodes at 1M packages) or flat 2-char shards that skew heavily on `@types/*` and `github.com/aws/*`, **99% of packages — including native C FFI, CGO, `cc-rs`, platform-conditional deps, and advisories — are a single JSON line** inside a deterministic **two-level shard** (`pkg/<eco>/<d1>/<d2>.json`), indexed by `index.json` for **O(deps) lazy Nix evaluation**:

```
meta.json                        # schemaVersion: 3, sharding: "two-level-v3", versionSlotSeparator: "@"
index.json                       # O(deps) lazy package-name index (~195 ms single-pkg eval)
pkg/
├── js/
│   ├── @ty/no.json              # Scoped npm: @<scope2>/<pkg2>.json (prevents @types/* hot shard!)
│   ├── an/si.json               # Includes ansi-colors & ansi-colors@2 (collision-free @ slot!)
│   └── lo/gf.json
├── go/
│   ├── aw/aw.json               # Domain-prefixed Go: <org2>/<sub2>.json (prevents github.com/* skew!)
│   ├── ha/sh.json
│   └── lo/gg.json
└── rust/
    ├── he/xu.json
    ├── sl/ug.json
    ├── st/rc.json               # Includes strcase & strcase@2
    ├── zl/ib.json               # Native C deps ("native": ["zlib"], "libs": ["z"])!
    └── overrides/               # ONLY for truly unusual packages needing custom Nix
```

### Standard Package Tuple (1 line = ~90 bytes!)

```json
{
  "slugify": ["1.2.0","crate:slugify@1.2.0","sha256-...",1763640000,["hexutil","strcase"]],
  "zlib-ffi": ["1.0.0","crate:zlib-ffi@1.0.0","sha256-...",1763640000,[],{"libs":["z"],"native":["zlib"]}],
  "ansi-colors@2": ["2.0.0","npm:ansi-colors@2.0.0","sha256-...",1763640000]
}
```

Format: `[version,srcSpec,hash,publishedAt,deps?,extra?]` (where `publishedAt` is Unix epoch seconds, or `0` for local fixtures, enabling the 5-day default minimum release age supply-chain cooldown!)

Supported compact `srcSpec` schemes (expanded purely inside Nix with optional `sourceMirrors` fallback — zero language package managers):
- `npm:<pkg>@<ver>` — fetches tarball from `registry.npmjs.org` via `pkgs.fetchzip`
- `gomod:<mod>@<ver>` — fetches module zip from `proxy.golang.org` via `pkgs.fetchzip`
- `crate:<name>@<ver>` — fetches crate from `static.crates.io` via `pkgs.fetchzip`
- `gh:<owner>/<repo>@<rev>` — fetches via `pkgs.fetchFromGitHub`
- `url:<https://...>` — fetches archive via `pkgs.fetchzip`
- `local:<relpath>` — self-contained fixture under `src/<relpath>`

Supported `extra` fields include:
- **Platform-conditional metadata**: `platforms`, `depsByPlatform`, `nativeByPlatform`, `libsByPlatform`, `featuresByPlatform`
- **Native C / CGO / `cc-rs`**: `native`, `libs`, `cgo` (Go), `build` / `buildDeps` (Rust `build.rs` + `cc-rs`)
- **Security & lifecycle advisories**: `deprecated` (string), `insecure` (array of CVE/advisory strings)

### Multi-Output Derivations (`out` + `source`) & Release Channels
- Every package builds with `outputs = [ "out" "source" ]`: CI and standard `nixpm install` download ONLY pre-compiled artifacts (`$out`), while `nixpm install --with-src` realizes `$source` on demand for IDEs (`gopls`, `rust-analyzer`) and offline vendor mirrors.
- Pin `github:nixpm/registry/release-26.11` for a stabilized compiler ABI channel, or `github:nixpm/registry` (`main`) for rolling updates.

### Automated Ingestion, Validation & Publishing (`nixpm ingest` / `registry check` / `publish`)

```bash
# Automatically ingest a package (or its full transitive graph with --recursive!) into v3 shards + index.json:
nixpm ingest --registry . --recursive npm:debug@4.4.3
nixpm ingest --registry . gomod:github.com/gorilla/mux@v1.8.1
nixpm ingest --registry . --recursive crate:rustversion@1.0.23

# Format shards into canonical compact 1-line JSON (preserves unknown extra keys for forward compatibility!) & lint
nixpm registry fmt --registry .
nixpm registry check --registry .

# Automated OSV.dev security audit (syncs extra.insecure across npm/Go/crates.io) & verified updates (5d cooldown)
nixpm registry audit-security --registry . --write
nixpm registry update --registry . --security-only --verify
nixpm registry update --registry . --min-age 5d --limit 50 --verify

# Compute PR-scoped reverse-dependency cone for CI
nixpm registry affected --registry . --base origin/main

# Or publish a local/manual package (+1 line in pkg/rust/se/rd.json, zero .nix boilerplate!)
nixpm publish --registry . --eco rust --name serde --version 1.0.215 \
  --src-spec crate:serde@1.0.215 --hash sha256-...
```
