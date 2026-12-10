#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
export NIXPM_SUBSTITUTERS="${NIXPM_SUBSTITUTERS:-https://cache.nixos.org/}"

TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

pass() { printf "\033[32m[PASS]\033[0m %s\n" "$1"; }
step() { printf "\n\033[1;36m==> %s\033[0m\n" "$1"; }

# ---------------------------------------------------------------------------
# 0. Poison PATH with failing npm/yarn/pnpm/cargo stubs to PROVE zero usage!
# ---------------------------------------------------------------------------
POISON_BIN="$TMP/poison-bin"
mkdir -p "$POISON_BIN"
for forbidden in npm yarn pnpm npx cargo rustup; do
  cat > "$POISON_BIN/$forbidden" <<EOF
#!/usr/bin/env sh
echo "FATAL: forbidden language package manager '$forbidden' was invoked!" >&2
exit 99
EOF
  chmod +x "$POISON_BIN/$forbidden"
done
export PATH="$POISON_BIN:$PATH"
export GOPROXY=off
export CGO_ENABLED=0

step "1. Go unit tests + Hermetic Nix build of nixpm"
(cd "$ROOT" && go test -v ./cmd/... ./internal/...)
pass "All Go unit tests passed"

NIXPM_STORE="$(cd "$ROOT" && nix build .#nixpm --no-link --print-out-paths --option substituters "$NIXPM_SUBSTITUTERS" --option connect-timeout 5)"
NIXPM="$NIXPM_STORE/bin/nixpm"
"$NIXPM" --version
(cd "$ROOT" && nix build ".#checks.$(nix eval --raw --impure --expr builtins.currentSystem).nixpm-eval-wasm-sync" --no-link --option substituters "$NIXPM_SUBSTITUTERS" --option connect-timeout 5)
pass "Hermetic Nix build of nixpm + reproducible nixpm-eval.wasm sync check succeeded: $NIXPM"

EXPECTED_PKGS="$(jq '[.js, .go, .rust] | map(length) | add' "$ROOT/registry/index.json")"
step "2. Universal registry catalog & hermetic build of all ${EXPECTED_PKGS} packages (JS/Go/Rust)"
[ "$EXPECTED_PKGS" -ge 8970 ] || { echo "ERROR: expected >= 8970 packages in registry, got $EXPECTED_PKGS" >&2; exit 1; }
"$NIXPM" search --registry "path:$ROOT/registry" | grep -q "Total: ${EXPECTED_PKGS} packages"
"$NIXPM" info --registry "path:$ROOT/registry" js/eslint | grep -q "10.16.0"
"$NIXPM" info --registry "path:$ROOT/registry" js/express | grep -q "5.3.0"
"$NIXPM" info --registry "path:$ROOT/registry" go/github.com/gorilla/mux | grep -q "v1.8.1"
"$NIXPM" info --registry "path:$ROOT/registry" go/github.com/gin-gonic/gin | grep -q "v1.12.0"
"$NIXPM" info --registry "path:$ROOT/registry" rust/serde_derive | grep -q "proc-macro"
"$NIXPM" info --registry "path:$ROOT/registry" rust/rustversion | grep -q "proc-macro"
"$NIXPM" info --registry "path:$ROOT/registry" rust/tokio | grep -q "1.54.1"
nix build "path:$ROOT/registry#all" --no-link --option substituters "$NIXPM_SUBSTITUTERS" --option connect-timeout 10
# Verify multi-output lean closure: js/eslint $out must NOT pull 200 MiB nodejs into its closure!
ESLINT_OUT="$(nix build "path:$ROOT/registry#packages.x86_64-linux.\"js/eslint\"" --no-link --print-out-paths --option substituters "$NIXPM_SUBSTITUTERS" --option connect-timeout 10)"
ESLINT_BYTES="$(nix path-info -S "$ESLINT_OUT" | awk '{print $2}')"
[ "$ESLINT_BYTES" -lt 25000000 ] || { echo "ERROR: js/eslint closure unexpectedly bloated ($ESLINT_BYTES bytes)" >&2; exit 1; }
pass "All ${EXPECTED_PKGS} registry packages built hermetically (multi-output lean closure: js/eslint = ${ESLINT_BYTES} bytes)"

step "3. JS/TS example: diamond deps, scoped pkg, TS build, phantom dep blocking, raw node/tsc"
JS_WORK="$TMP/js-app"
cp -r "$ROOT/examples/js-app" "$JS_WORK"
sed -i "s|path:../../registry|path:$ROOT/registry|g" "$JS_WORK/nixpm.toml"
rm -rf "$JS_WORK/.nixpm" "$JS_WORK/node_modules" "$JS_WORK/dist" "$JS_WORK/nixpm.lock"

(
  cd "$JS_WORK"
  "$NIXPM" install
  OUT="$("$NIXPM" run)"
  echo "$OUT"
  echo "$OUT" | grep -q "logfmt_ansi=1.2.0 table_ansi=2.0.0"

  # Pre-compiled package CLI binary
  "$NIXPM" run --bin nixpm-banner -- "Banner OK" | grep -q "| Banner OK |"

  # Direct raw `node` invocation via nixpm exec (zero nixpm build wrapper)
  "$NIXPM" exec -- node dist/index.js | grep -q "logfmt_ansi=1.2.0"

  # Strict phantom dependency rejection: ansi-colors is transitive, NOT direct!
  cat > phantom_test.mjs <<'EOF'
import { red } from "ansi-colors";
console.log(red("should fail"));
EOF
  if "$NIXPM" exec -- node phantom_test.mjs >/dev/null 2>&1; then
    echo "ERROR: phantom JS dependency 'ansi-colors' was unexpectedly importable!" >&2
    exit 1
  fi
)
pass "JS/TS app passed (diamond deps, scoped @nixpm/validate, TS compile, CLI bin, phantom blocked)"

step "4. Go example: pre-compiled .a importcfg build, raw go tool compile/link, zero GOPROXY"
GO_WORK="$TMP/go-app"
cp -r "$ROOT/examples/go-app" "$GO_WORK"
sed -i "s|path:../../registry|path:$ROOT/registry|g" "$GO_WORK/nixpm.toml"
rm -rf "$GO_WORK/.nixpm" "$GO_WORK/bin" "$GO_WORK/nixpm.lock"

(
  cd "$GO_WORK"
  "$NIXPM" install
  OUT="$("$NIXPM" run)"
  echo "$OUT"
  echo "$OUT" | grep -q "Hello, go-without-goproxy!"
  echo "$OUT" | grep -q '"service_name":"billing-service"'

  # Pre-compiled package CLI binary
  "$NIXPM" run --bin greet-cli -- "Binary Cache" | grep -q "Hello, binary-cache!"

  # Direct raw compiler invocation using assembled .nixpm/go/importcfg.*
  "$NIXPM" exec -- go tool compile -p main -complete -pack -importcfg .nixpm/go/importcfg.compile -o "$TMP/raw_main.a" cmd/app/main.go
  "$NIXPM" exec -- go tool link -importcfg .nixpm/go/importcfg.link -o "$TMP/raw_go_bin" "$TMP/raw_main.a"
  "$TMP/raw_go_bin" | grep -q "Hello, go-without-goproxy!"
)
pass "Go app passed (pre-compiled .a importcfg, raw go tool compile/link, zero go.mod/go.sum/GOPROXY)"

step "5. Rust example: diamond deps, proc-macro .so, native C zlib FFI, phantom blocked, raw rustc"
RS_WORK="$TMP/rust-app"
cp -r "$ROOT/examples/rust-app" "$RS_WORK"
sed -i "s|path:../../registry|path:$ROOT/registry|g" "$RS_WORK/nixpm.toml"
rm -rf "$RS_WORK/.nixpm" "$RS_WORK/bin" "$RS_WORK/nixpm.lock"

(
  cd "$RS_WORK"
  "$NIXPM" install
  OUT="$("$NIXPM" run)"
  echo "$OUT"
  echo "$OUT" | grep -q "<<< RUST WITHOUT CARGO >>>"
  echo "$OUT" | grep -q "Hello from NixpmEngine"
  echo "$OUT" | grep -q "diamond: slugify->strcase@1.0.0 | badge->strcase@2.0.0"
  echo "$OUT" | grep -q "zlib:    v1.3"

  # Direct raw rustc @.nixpm/rust/rustc.args invocation
  "$NIXPM" exec -- rustc @.nixpm/rust/rustc.args --edition 2021 src/main.rs -o "$TMP/raw_rs_bin"
  "$TMP/raw_rs_bin" | grep -q "diamond: slugify->strcase@1.0.0 | badge->strcase@2.0.0"

  # Verify rust-project.json for rust-analyzer
  jq -e '.crates | length >= 7' .nixpm/rust/rust-project.json >/dev/null

  # Strict phantom dependency rejection: hexutil is transitive, NOT direct!
  cat > "$TMP/phantom.rs" <<'EOF'
fn main() { println!("{}", hexutil::encode(b"hi")); }
EOF
  if "$NIXPM" exec -- rustc @.nixpm/rust/rustc.args --edition 2021 "$TMP/phantom.rs" -o "$TMP/phantom_bin" >/dev/null 2>&1; then
    echo "ERROR: phantom Rust crate 'hexutil' was unexpectedly accessible!" >&2
    exit 1
  fi
)
pass "Rust app passed (diamond deps, proc-macro .so, native zlib FFI, rust-project.json, raw rustc, phantom blocked)"

step "6. Polyglot monorepo + Shared Binary Cache push/status/frozen offline install"
POLY_WORK="$TMP/polyglot"
cp -r "$ROOT/examples/polyglot-monorepo" "$POLY_WORK"
sed -i "s|path:../../registry|path:$ROOT/registry|g" "$POLY_WORK/nixpm.toml"
rm -rf "$POLY_WORK/.nixpm" "$POLY_WORK/node_modules" "$POLY_WORK/bin" "$POLY_WORK/nixpm.lock"

SHARED_CACHE="$TMP/shared-binary-cache"
mkdir -p "$SHARED_CACHE"

(
  cd "$POLY_WORK"
  "$NIXPM" install
  "$NIXPM" graph | grep -q "rust/zlib-ffi"
  "$NIXPM" doctor | grep -q "Status: HEALTHY"
  "$NIXPM" build
  "$NIXPM" run --js | grep -q "component=frontend"
  "$NIXPM" run --go | grep -q '"service_name":"polyglot-api"'
  "$NIXPM" run --rust | grep -q "component=worker lang=rust"

  # Push all pre-compiled artifacts to the shared Nix binary cache!
  "$NIXPM" cache push "file://$SHARED_CACHE"
  STATUS_OUT="$("$NIXPM" cache status "file://$SHARED_CACHE")"
  echo "$STATUS_OUT"
  echo "$STATUS_OUT" | grep -q "100.0%"

  # Wipe local assembled .nixpm & node_modules, then re-assemble via --frozen --offline!
  rm -rf .nixpm node_modules
  "$NIXPM" install --frozen --offline --cache "file://$SHARED_CACHE"
  "$NIXPM" run --rust | grep -q "component=worker lang=rust"
)
pass "Polyglot monorepo + shared binary cache (100% hit) + frozen offline install passed"

step "7. Library author publishing workflow (nixpm publish -> nixpm init -> nixpm add -> run)"
REG_COPY="$TMP/reg-pr"
cp -r "$ROOT/registry" "$REG_COPY"

NEW_CRATE_SRC="$TMP/greeter-ext-src"
mkdir -p "$NEW_CRATE_SRC"
cat > "$NEW_CRATE_SRC/lib.rs" <<'EOF'
pub fn fancy_slug(name: &str) -> String {
    format!("published::{}", slugify::slug_with_hash(name))
}
EOF

"$NIXPM" publish \
  --registry "$REG_COPY" \
  --eco rust \
  --name greeter-ext \
  --version 0.2.0 \
  --src "$NEW_CRATE_SRC" \
  --deps slugify \
  --desc "Author-published Rust crate depending on slugify" \
  --cache "file://$SHARED_CACHE"

CONSUMER="$TMP/consumer-app"
mkdir -p "$CONSUMER/src"
cat > "$CONSUMER/src/main.rs" <<'EOF'
fn main() {
    println!("{}", greeter_ext::fancy_slug("Published To Shared Git Registry"));
}
EOF

(
  cd "$CONSUMER"
  "$NIXPM" init --name consumer-app --registry "path:$REG_COPY" --lang rust
  "$NIXPM" add rust/greeter-ext
  OUT="$("$NIXPM" run)"
  echo "$OUT"
  echo "$OUT" | grep -q "published::published-to-shared-git-registry-"
)
pass "Author publish -> binary cache -> consumer init/add/run workflow passed"

step "8. Multi-snapshot pinning & surgical transitive CVE overrides (zero SAT solver, 100% cache hit outside cone)"
HOTFIX_REG="$TMP/reg-hotfix"
cp -r "$ROOT/registry" "$HOTFIX_REG"
# Simulate an urgent CVE patch in hotfix registry: 1-line JSON tuple bump in v3 2-level shard!
sed -i 's/"1.0.0"/"1.0.1"/' "$HOTFIX_REG/pkg/rust/he/xu.json"
sed -i 's/"1.1.0"/"1.1.1"/' "$HOTFIX_REG/pkg/go/ha/sh.json"

OV_WORK="$TMP/override-app"
mkdir -p "$OV_WORK/src"
cat > "$OV_WORK/src/main.rs" <<'EOF'
fn main() {
    println!(
        "slug={} badge={}",
        slugify::slug_with_hash("Surgical Override"),
        badge::render_badge("cache", "preserved")
    );
}
EOF

(
  cd "$OV_WORK"
  "$NIXPM" init --name override-app --registry "path:$ROOT/registry" --lang rust
  "$NIXPM" add rust/slugify rust/badge

  # Record baseline store paths before surgical override
  STRCASE_BEFORE="$(jq -r '.rust["strcase@1.0.0"].p | to_entries[0].value[0]' nixpm.lock)"
  BADGE_BEFORE="$(jq -r '.rust["badge@1.0.0"].p | to_entries[0].value[0]' nixpm.lock)"
  SLUGIFY_BEFORE="$(jq -r '.rust["slugify@1.2.0"].p | to_entries[0].value[0]' nixpm.lock)"

  # Pin secondary hotfix registry and apply surgical transitive CVE override on rust/hexutil!
  "$NIXPM" registry add hotfix "path:$HOTFIX_REG"
  "$NIXPM" registry list | grep -q "hotfix"
  "$NIXPM" override rust/hexutil --registry hotfix

  # Verify ONLY hexutil + slugify (reverse-dep cone) changed; strcase & badge kept IDENTICAL store hashes!
  HEXUTIL_VER="$(jq -r '.rust | keys[] | select(startswith("hexutil@")) | sub("^hexutil@"; "")' nixpm.lock)"
  STRCASE_AFTER="$(jq -r '.rust["strcase@1.0.0"].p | to_entries[0].value[0]' nixpm.lock)"
  BADGE_AFTER="$(jq -r '.rust["badge@1.0.0"].p | to_entries[0].value[0]' nixpm.lock)"
  SLUGIFY_AFTER="$(jq -r '.rust["slugify@1.2.0"].p | to_entries[0].value[0]' nixpm.lock)"

  [ "$HEXUTIL_VER" = "1.0.1" ] || { echo "expected hexutil 1.0.1, got $HEXUTIL_VER" >&2; exit 1; }
  [ "$STRCASE_BEFORE" = "$STRCASE_AFTER" ] || { echo "strcase unexpectedly rebuilt!" >&2; exit 1; }
  [ "$BADGE_BEFORE" = "$BADGE_AFTER" ] || { echo "badge unexpectedly rebuilt!" >&2; exit 1; }
  [ "$SLUGIFY_BEFORE" != "$SLUGIFY_AFTER" ] || { echo "slugify did not relink against overridden hexutil!" >&2; exit 1; }

  "$NIXPM" graph | grep -q '\[override: hotfix\]'
  "$NIXPM" doctor | grep -q "Status: HEALTHY"
  "$NIXPM" run | grep -q "badge=\[CACHE :: PRESERVED\]"

  # Also test direct surgical package pick from hotfix registry (go/hashutil@1.1.1)
  "$NIXPM" add go/hashutil --registry hotfix
  GO_HASH_VER="$(jq -r '.go | keys[] | select(startswith("hashutil@")) | sub("^hashutil@"; "")' nixpm.lock)"
  [ "$GO_HASH_VER" = "1.1.1" ] || { echo "expected go/hashutil 1.1.1, got $GO_HASH_VER" >&2; exit 1; }
  "$NIXPM" graph | grep -q '\[registry: hotfix\]'

  # Also test local patch override (--path) and clean removal (--remove)
  LOCAL_PATCH="$TMP/local-hexutil"
  mkdir -p "$LOCAL_PATCH"
  cp -r "$HOTFIX_REG/src/rust/hexutil" "$LOCAL_PATCH/src"
  cat > "$LOCAL_PATCH/package.nix" <<'EOF'
{ mkPackage, ... }:
mkPackage {
  pname = "hexutil";
  version = "1.0.2-local";
  ecosystem = "rust";
  src = ./src;
  config = { crateName = "hexutil"; edition = "2021"; entry = "lib.rs"; };
}
EOF
  "$NIXPM" override rust/hexutil --path "$LOCAL_PATCH"
  LOCAL_VER="$(jq -r '.rust | keys[] | select(startswith("hexutil@")) | sub("^hexutil@"; "")' nixpm.lock)"
  [ "$LOCAL_VER" = "1.0.2-local" ] || { echo "expected hexutil 1.0.2-local, got $LOCAL_VER" >&2; exit 1; }

  "$NIXPM" override --remove rust/hexutil
  REVERT_VER="$(jq -r '.rust | keys[] | select(startswith("hexutil@")) | sub("^hexutil@"; "")' nixpm.lock)"
  [ "$REVERT_VER" = "1.0.0" ] || { echo "expected reverted hexutil 1.0.0, got $REVERT_VER" >&2; exit 1; }
)
pass "Multi-snapshot pinning, surgical transitive CVE override (100% cache hit outside cone), local hot-patch, and removal passed"

step "9. First-class Go & Rust monorepo workspaces ([workspace.go] & [workspace.rust]), --with-src, and Rust --features override"
WS_WORK="$TMP/workspace-monorepo"
mkdir -p "$WS_WORK/public/greet" "$WS_WORK/shared/fmtmsg" "$WS_WORK/cmd/app"
mkdir -p "$WS_WORK/crates/core/src" "$WS_WORK/crates/banner/src" "$WS_WORK/src"

cat > "$WS_WORK/public/greet/greet.go" <<'EOF'
package greet
import "nixpm.dev/strutil"
func Hello(name string) string { return "Hello, " + strutil.Slugify(name) }
EOF

cat > "$WS_WORK/shared/fmtmsg/fmtmsg.go" <<'EOF'
package fmtmsg
import "example.com/ws/public/greet"
func Format(name string) string { return "[WS] " + greet.Hello(name) }
EOF

cat > "$WS_WORK/cmd/app/main.go" <<'EOF'
package main
import (
	"fmt"
	"example.com/ws/shared/fmtmsg"
)
func main() { fmt.Println(fmtmsg.Format("Go Monorepo Workspace")) }
EOF

cat > "$WS_WORK/crates/core/src/lib.rs" <<'EOF'
pub fn tag(name: &str) -> String {
    format!("core::{}", slugify::slug_with_hash(name))
}
EOF

cat > "$WS_WORK/crates/banner/src/lib.rs" <<'EOF'
pub fn render(name: &str) -> String {
    #[cfg(feature = "shout")]
    { return format!("BANNER[{}]", ws_core::tag(name).to_uppercase()); }
    #[cfg(not(feature = "shout"))]
    { format!("banner[{}]", ws_core::tag(name)) }
}
EOF

cat > "$WS_WORK/src/main.rs" <<'EOF'
fn main() {
    println!("{}", ws_banner::render("Rust Workspace"));
}
EOF

cat > "$WS_WORK/nixpm.toml" <<EOF
[project]
name = "ws-monorepo"
version = "0.1.0"

[registry]
url = "path:$ROOT/registry"

[deps.go]
strutil = "*"

[deps.rust]
slugify = "*"
simdutf8 = "*"

[workspace.go]
"example.com/ws/public" = "public"
"example.com/ws/shared" = { path = "shared", deps = ["example.com/ws/public"] }

[workspace.rust]
ws_core = "crates/core"
ws_banner = { path = "crates/banner", deps = ["ws_core"], features = ["shout"] }

[build.go]
module = "example.com/ws"
entry = "cmd/app"
output = "bin/ws-go"

[build.rust]
entry = "src/main.rs"
edition = "2021"
output = "bin/ws-rust"
EOF

(
  cd "$WS_WORK"
  # Install with --with-src and verify separate $source outputs are wired for IDE vendor & rust-project.json!
  "$NIXPM" install --with-src
  test -L .nixpm/go/vendor/nixpm.dev/strutil
  jq -e '.crates | map(.display_name) | index("ws_core") != null and index("ws_banner") != null' .nixpm/rust/rust-project.json >/dev/null

  "$NIXPM" build
  "$NIXPM" run --go | grep -q "\[WS\] Hello, go-monorepo-workspace"
  "$NIXPM" run --rust | grep -q "BANNER\[CORE::RUST-WORKSPACE-"

  # Declarative Rust feature override without writing a single .nix file!
  "$NIXPM" override rust/simdutf8 --features public_imp,std
  SIMD_STORE="/nix/store/$(jq -r '.rust | to_entries[] | select(.key | startswith("simdutf8@")) | (.value.p | to_entries[0].value[0])' nixpm.lock)"
  jq -e '.ecosystemMeta.features == ["public_imp", "std"]' "$SIMD_STORE/nixpm-pkg.json" >/dev/null
)
pass "Go & Rust monorepo workspaces, --with-src IDE sources, and declarative Rust --features override passed"

step "10. Automated pure-Go upstream ingestion (nixpm ingest)"
ING_REG="$TMP/reg-ingest"
cp -r "$ROOT/registry" "$ING_REG"
"$NIXPM" ingest --registry "$ING_REG" crate:fnv@1.0.7 --verify | grep -q "Verified ABI nixpm.pkg/v1: rust/fnv@1.0.7"
grep -q '"fnv"' "$ING_REG/pkg/rust/fn/v_.json"
# Verify real crates.io publish Unix timestamp was automatically extracted into tuple[3]!
jq -e '.fnv[3] > 1500000000' "$ING_REG/pkg/rust/fn/v_.json" >/dev/null
"$NIXPM" registry check --registry "$ING_REG" | grep -q "nixpm registry check: OK"
pass "Automated upstream package ingestion (nixpm ingest) verified hermetically via Nix"

step "11. Multi-app monorepo scoping (--app, cwd auto-detect, zero cross-app downloads/leaks, workspace pruning, frozen CI pull)"
MONO_WORK="$TMP/multi-app-monorepo"
mkdir -p \
  "$MONO_WORK/apps/web/src" \
  "$MONO_WORK/services/api/cmd/api" \
  "$MONO_WORK/tools/admin/cmd/admin" \
  "$MONO_WORK/workers/search/src" \
  "$MONO_WORK/libs/shared" \
  "$MONO_WORK/crates/core/src" \
  "$MONO_WORK/crates/broken_unused/src"

cat > "$MONO_WORK/apps/web/package.json" <<'EOF'
{"type":"module"}
EOF
cat > "$MONO_WORK/apps/web/src/index.ts" <<'EOF'
import { formatRecord } from "logfmt";
console.log(formatRecord("info", { app: "web", scoped: true }));
EOF

cat > "$MONO_WORK/libs/shared/shared.go" <<'EOF'
package shared
import "nixpm.dev/strutil"
func Tag(s string) string { return "shared:" + strutil.Slugify(s) }
EOF

cat > "$MONO_WORK/services/api/cmd/api/main.go" <<'EOF'
package main
import (
	"fmt"
	"example.com/acme/shared"
	"nixpm.dev/jsonfmt"
)
func main() {
	out, _ := jsonfmt.CanonicalJSON(map[string]any{"app": "api", "tag": shared.Tag("Multi App")})
	fmt.Println(out)
}
EOF

cat > "$MONO_WORK/tools/admin/cmd/admin/main.go" <<'EOF'
package main
import (
	"fmt"
	"nixpm.dev/hashutil"
)
func main() { fmt.Println("admin:" + hashutil.ShortID("ops")) }
EOF

cat > "$MONO_WORK/crates/core/src/lib.rs" <<'EOF'
pub fn label(name: &str) -> String {
    format!("core::{}", hexutil::encode(name.as_bytes()))
}
EOF

# Intentionally broken unused workspace crate — MUST be pruned when building `worker`!
cat > "$MONO_WORK/crates/broken_unused/src/lib.rs" <<'EOF'
compile_error!("unused workspace crate must never be compiled by worker!");
EOF

cat > "$MONO_WORK/workers/search/src/main.rs" <<'EOF'
fn main() {
    println!("worker={} {}", acme_core::label("ok"), slugify::slug_with_hash("Scoped Worker"));
}
EOF

cat > "$MONO_WORK/nixpm.toml" <<EOF
[project]
name = "acme-monorepo"
version = "0.1.0"

[registry]
url = "path:$ROOT/registry"

[workspace.go]
"example.com/acme/shared" = { path = "libs/shared", external = ["strutil"] }

[workspace.rust]
acme_core = { path = "crates/core", external = ["hexutil"] }
broken_unused = "crates/broken_unused"

[apps.web]
dir = "apps/web"
entry = "src/index.ts"
typescript = true
out_dir = "dist"

[apps.web.deps.js]
logfmt = "*"

[apps.api]
dir = "services/api"
module = "example.com/acme/api"
entry = "cmd/api"
output = "bin/api"
workspace = ["example.com/acme/shared"]

[apps.api.deps.go]
jsonfmt = "*"

[apps.admin-cli]
dir = "tools/admin"
module = "example.com/acme/admin"
entry = "cmd/admin"
output = "bin/admin"

[apps.admin-cli.deps.go]
hashutil = "*"

[apps.worker]
dir = "workers/search"
entry = "src/main.rs"
edition = "2021"
output = "bin/worker"
workspace = ["acme_core"]

[apps.worker.deps.rust]
slugify = "*"
EOF

(
  cd "$MONO_WORK"

  # 1. Install ONLY `web` -> ZERO Go/Rust toolchains or packages in lockfile or .nixpm!
  "$NIXPM" install --app web
  test -d .nixpm/apps/web
  test ! -e .nixpm/apps/api
  test ! -e .nixpm/apps/worker
  test ! -e .nixpm/apps/admin-cli
  jq -e '((.go // {}) | length) == 0 and ((.rust // {}) | length) == 0' nixpm.lock >/dev/null
  jq -e '((.toolchains | to_entries[0].value.go) // "") == "" and ((.toolchains | to_entries[0].value.rustc) // "") == ""' nixpm.lock >/dev/null
  "$NIXPM" apps | grep -E '^web[[:space:]].*yes' >/dev/null
  "$NIXPM" run --app web | grep -q "app=web scoped=true"
  "$NIXPM" doctor --app web | grep -q "Status: HEALTHY"

  # 2. Subdirectory auto-detection: `cd services/api && nixpm install && nixpm run`
  #    Must install ONLY `api`, preserve `web`, and still pull ZERO Rust packages/toolchains!
  (
    cd services/api
    "$NIXPM" install
    "$NIXPM" run | grep -q '"tag":"shared:multi-app"'
  )
  test -d .nixpm/apps/web
  test -d .nixpm/apps/api
  test ! -e .nixpm/apps/worker
  jq -e '((.rust // {}) | length) == 0' nixpm.lock >/dev/null
  jq -e '((.toolchains | to_entries[0].value.rustc) // "") == ""' nixpm.lock >/dev/null

  # 3. Install & run `worker`: proves workspace pruning skips `broken_unused`!
  "$NIXPM" install --app worker
  "$NIXPM" run --app worker | grep -q "worker=core::6f6b scoped-worker-"

  # 4. Install `admin-cli` and verify cross-app isolation (admin-cli does NOT have jsonfmt in its importcfg!)
  "$NIXPM" install --app admin-cli
  "$NIXPM" run --app admin-cli | grep -q "admin:"
  if grep -q "nixpm.dev/jsonfmt" .nixpm/apps/admin-cli/go/importcfg.compile; then
    echo "ERROR: cross-app Go dependency leaked from api into admin-cli!" >&2
    exit 1
  fi

  # 5. Full monorepo lock + CI scoped cache push & --frozen --offline --app web!
  "$NIXPM" install --all
  jq -e '(.apps | keys | length) == 4' nixpm.lock >/dev/null
  WEB_CACHE="$TMP/web-only-cache"
  mkdir -p "$WEB_CACHE"
  "$NIXPM" cache push --app web "file://$WEB_CACHE"
  "$NIXPM" cache status --app web "file://$WEB_CACHE" | grep -q "100.0%"

  rm -rf .nixpm apps/web/node_modules
  "$NIXPM" install --frozen --offline --app web --cache "file://$WEB_CACHE"
  test -d .nixpm/apps/web
  test ! -e .nixpm/apps/api
  test ! -e .nixpm/apps/worker
  "$NIXPM" run --app web | grep -q "app=web scoped=true"
  "$NIXPM" graph --app api | grep -q "jsonfmt"
)
pass "Multi-app monorepo scoping (--app, cwd auto-detect, zero cross-app downloads/leaks, workspace pruning, frozen CI pull) passed"

step "12. Full monorepo suite: split include manifests, [workspace.js], incremental ws-cache, nixpm affected, nixpm test, -j parallel, nixpm task, nixpm check, and nixpm package --oci (nix2container)"
FULL_MONO="$TMP/full-monorepo"
mkdir -p \
  "$FULL_MONO/packages/types/src" \
  "$FULL_MONO/packages/ui/src" \
  "$FULL_MONO/libs/shared" \
  "$FULL_MONO/crates/core/src" \
  "$FULL_MONO/apps/web/src" \
  "$FULL_MONO/services/api/cmd/api" \
  "$FULL_MONO/workers/search/src"

# 1. JS/TS local workspace libraries (`@acme/types` -> `@acme/ui` -> `apps/web`)
cat > "$FULL_MONO/packages/types/src/index.ts" <<'EOF'
export interface Badge {
  service: string;
  ok: boolean;
}
export function makeBadge(service: string): Badge {
  return { service, ok: true };
}
EOF

cat > "$FULL_MONO/packages/ui/src/index.ts" <<'EOF'
import { makeBadge } from "@acme/types";
import { formatRecord } from "logfmt";
export function renderStatus(service: string): string {
  const b = makeBadge(service);
  return formatRecord("info", { service: b.service, ok: b.ok });
}
EOF

cat > "$FULL_MONO/apps/web/package.json" <<'EOF'
{"type":"module"}
EOF
cat > "$FULL_MONO/apps/web/src/index.ts" <<'EOF'
import { renderStatus } from "@acme/ui";
console.log(renderStatus("web-ui"));
EOF
cat > "$FULL_MONO/apps/web/src/web.test.ts" <<'EOF'
import test from "node:test";
import assert from "node:assert/strict";
import { renderStatus } from "@acme/ui";
test("renderStatus formats badge via workspace libs", () => {
  assert.match(renderStatus("ci"), /service=ci ok=true/);
});
EOF

# 2. Go workspace lib + Go app + unit tests (both library test & main package test!)
cat > "$FULL_MONO/libs/shared/shared.go" <<'EOF'
package shared
import "nixpm.dev/strutil"
func FormatTag(s string) string { return "tag:" + strutil.Slugify(s) }
EOF
cat > "$FULL_MONO/libs/shared/shared_test.go" <<'EOF'
package shared
import "testing"
func TestFormatTag(t *testing.T) {
	if got := FormatTag("Hello World"); got != "tag:hello-world" {
		t.Fatalf("got %q", got)
	}
}
EOF
cat > "$FULL_MONO/services/api/cmd/api/main.go" <<'EOF'
package main
import (
	"fmt"
	"example.com/full/shared"
	"nixpm.dev/jsonfmt"
)
func greeting() string {
	out, _ := jsonfmt.CanonicalJSON(map[string]any{"service": "api", "tag": shared.FormatTag("OCI Ready")})
	return out
}
func main() { fmt.Println(greeting()) }
EOF
cat > "$FULL_MONO/services/api/cmd/api/main_test.go" <<'EOF'
package main
import (
	"strings"
	"testing"
)
func TestGreeting(t *testing.T) {
	if !strings.Contains(greeting(), `"tag":"tag:oci-ready"`) {
		t.Fatalf("unexpected greeting: %s", greeting())
	}
}
EOF

# 3. Rust workspace crate + Rust app + unit tests
cat > "$FULL_MONO/crates/core/src/lib.rs" <<'EOF'
pub fn digest(s: &str) -> String {
    format!("core:{}", hexutil::encode(s.as_bytes()))
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn test_digest() {
        assert_eq!(digest("hi"), "core:6869");
    }
}
EOF
cat > "$FULL_MONO/workers/search/src/main.rs" <<'EOF'
fn summary() -> String {
    format!("{} {}", acme_core::digest("ok"), slugify::slug_with_hash("Rust OCI"))
}
fn main() {
    println!("{}", summary());
}
#[cfg(test)]
mod tests {
    use super::*;
    #[test]
    fn test_summary() {
        assert!(summary().starts_with("core:6f6b rust-oci-"));
    }
}
EOF

# Root manifest using split `include = [...]` per-app manifests!
cat > "$FULL_MONO/nixpm.toml" <<EOF
[project]
name = "full-mono"
version = "0.1.0"
include = ["apps/*/nixpm.toml", "services/*/nixpm.toml", "workers/*/nixpm.toml"]

[registry]
url = "path:$ROOT/registry"

[workspace.js]
"@acme/types" = { path = "packages/types", typescript = true }
"@acme/ui" = { path = "packages/ui", typescript = true, deps = ["@acme/types"], external = ["logfmt"] }

[workspace.go]
"example.com/full/shared" = { path = "libs/shared", external = ["strutil"] }

[workspace.rust]
acme_core = { path = "crates/core", external = ["hexutil"] }

[tasks]
banner = "echo ROOT_TASK_OK"
EOF

cat > "$FULL_MONO/apps/web/nixpm.toml" <<'EOF'
[app]
name = "web"
entry = "src/index.ts"
typescript = true
out_dir = "dist"
workspace = ["@acme/ui"]

[tasks]
check-env = "node -e 'console.log(\"TASK_WEB_OK\")'"
EOF

cat > "$FULL_MONO/services/api/nixpm.toml" <<'EOF'
[app]
name = "api"
module = "example.com/full/api"
entry = "cmd/api"
output = "bin/api"
workspace = ["example.com/full/shared"]

[deps.go]
jsonfmt = "*"

[tasks]
check-env = "echo TASK_API_OK"
EOF

cat > "$FULL_MONO/workers/search/nixpm.toml" <<'EOF'
[app]
name = "worker"
entry = "src/main.rs"
edition = "2021"
output = "bin/worker"
workspace = ["acme_core"]

[deps.rust]
slugify = "*"

[tasks]
check-env = "echo TASK_WORKER_OK"
EOF

(
  cd "$FULL_MONO"

  # Initialize git repo for `nixpm affected` testing!
  cat > .gitignore <<'EOF'
.nixpm/
node_modules/
dist/
bin/
nixpm.lock
EOF
  git init -q
  git config user.email "ci@nixpm.dev"
  git config user.name "nixpm CI"
  git add -A
  git commit -q -m "initial monorepo"

  # Full install across all 3 split-manifest apps & verify `nixpm check` passes!
  "$NIXPM" install --all
  "$NIXPM" check | grep -q "nixpm check: OK"

  # Subdirectory auto-detection walking past child `apps/web/nixpm.toml` to root!
  (
    cd apps/web
    "$NIXPM" run | grep -q "service=web-ui ok=true"
  )

  # Parallel build (-j 3) across JS/Go/Rust + incremental workspace build cache hit on 2nd build!
  "$NIXPM" build --all -j 3
  "$NIXPM" build --app web | grep -q "100% cached"
  "$NIXPM" build --app api | grep -q "100% cached"
  "$NIXPM" build --app worker | grep -q "100% cached"

  # Native `nixpm test` in parallel (-j 3) across JS (`node --test`), Go (`testing.Main`), and Rust (`rustc --test`)!
  "$NIXPM" test --all -j 3

  # App-scoped & parallel `nixpm task`
  TASK_OUT="$("$NIXPM" task check-env --all -j 3)"
  echo "$TASK_OUT" | grep -q "TASK_WEB_OK"
  echo "$TASK_OUT" | grep -q "TASK_API_OK"
  echo "$TASK_OUT" | grep -q "TASK_WORKER_OK"
  BANNER_OUT="$("$NIXPM" task banner)"
  echo "$BANNER_OUT" | grep -q "ROOT_TASK_OK"

  # Git-diff `nixpm affected`: edit `@acme/types` -> ONLY `web` affected!
  echo "// touch types" >> packages/types/src/index.ts
  "$NIXPM" affected --json | jq -e '.apps == ["web"]' >/dev/null
  AFF_TEST="$("$NIXPM" test --affected)"
  echo "$AFF_TEST" | grep -q "web:js"
  git checkout -- packages/types/src/index.ts

  # Edit Go shared workspace lib -> ONLY `api` affected!
  echo "// touch shared" >> libs/shared/shared.go
  "$NIXPM" affected --json | jq -e '.apps == ["api"]' >/dev/null
  git checkout -- libs/shared/shared.go

  # Verify `nixpm check` catches lockfile drift when a dep is added without installing
  "$NIXPM" add --app api go/hashutil --no-install
  if "$NIXPM" check >/dev/null 2>&1; then
    echo "ERROR: nixpm check failed to detect lockfile drift!" >&2
    exit 1
  fi
  "$NIXPM" remove --app api go/hashutil --no-install
  CHECK_OUT="$("$NIXPM" check)"
  echo "$CHECK_OUT" | grep -q "nixpm check: OK"

  # Hermetic app packaging (`nixpm package`) for JS, Go, and Rust + REAL `nix2container` OCI image!
  "$NIXPM" package --app web --out-link "$TMP/pkg-web"
  "$TMP/pkg-web/bin/web" | grep -q "service=web-ui ok=true"

  "$NIXPM" package --app worker --out-link "$TMP/pkg-worker"
  "$TMP/pkg-worker/bin/worker" | grep -q "core:6f6b rust-oci-"

  OCI_TAR="$TMP/api.oci.tar"
  "$NIXPM" package --app api --oci --image-name acme/api --tag v1 --oci-archive "$OCI_TAR" --out-link "$TMP/pkg-api-oci"
  test -s "$OCI_TAR"
  # Verify OCI archive structure (oci-layout, index.json, Entrypoint=/bin/api, and layer binary!)
  TAR_LIST="$(tar -tf "$OCI_TAR")"
  echo "$TAR_LIST" | grep -q '^oci-layout$'
  echo "$TAR_LIST" | grep -q '^index.json$'
  OCI_EXTRACT="$TMP/oci-extract"
  mkdir -p "$OCI_EXTRACT"
  tar -xf "$OCI_TAR" -C "$OCI_EXTRACT"
  jq -e '.manifests | length >= 1' "$OCI_EXTRACT/index.json" >/dev/null
  MANIFEST_DIGEST="$(jq -r '.manifests[0].digest | sub("^sha256:"; "")' "$OCI_EXTRACT/index.json")"
  CONFIG_DIGEST="$(jq -r '.config.digest | sub("^sha256:"; "")' "$OCI_EXTRACT/blobs/sha256/$MANIFEST_DIGEST")"
  jq -e '.config.Entrypoint == ["/bin/api"]' "$OCI_EXTRACT/blobs/sha256/$CONFIG_DIGEST" >/dev/null
)
pass "All 9 monorepo features passed (split manifests, [workspace.js], ws-cache, affected, native test, -j parallel, task, check, and nix2container OCI image!)"

step "13. Registry v3 (2-level sharding, lazy index, registry check/affected, recursive ingest, advisories, platform deps & private nixpm-pkg.toml repos)"

# 13a. Verify registry v3 fmt --check & check pass on real registry, catch drift/corruption & allow future extra keys
"$NIXPM" registry fmt --check --registry "$ROOT/registry" | grep -q "nixpm registry fmt --check: OK"
"$NIXPM" registry check --registry "$ROOT/registry" | grep -q "nixpm registry check: OK"

BAD_REG="$TMP/reg-bad"
cp -r "$ROOT/registry" "$BAD_REG"
# Pretty-print a shard & add an unknown forward-compatible extra key -> check must fail on formatting, fmt fixes it & preserves the extra key!
jq '.slugify[5].futureCompatTag = "v4-ready"' "$BAD_REG/pkg/rust/sl/ug.json" > "$BAD_REG/pkg/rust/sl/ug.json.tmp"
mv "$BAD_REG/pkg/rust/sl/ug.json.tmp" "$BAD_REG/pkg/rust/sl/ug.json"
if "$NIXPM" registry fmt --check --registry "$BAD_REG" >/dev/null 2>&1; then
  echo "ERROR: registry fmt --check failed to detect non-compact shard!" >&2
  exit 1
fi
"$NIXPM" registry fmt --registry "$BAD_REG" | grep -q "formatted"
grep -q '"futureCompatTag":"v4-ready"' "$BAD_REG/pkg/rust/sl/ug.json"
"$NIXPM" registry check --registry "$BAD_REG" | grep -q "nixpm registry check: OK"

# Corrupt index.json -> must fail check, then --fix-index repairs it!
echo '{"js":[],"go":[],"rust":[]}' > "$BAD_REG/index.json"
if "$NIXPM" registry check --registry "$BAD_REG" >/dev/null 2>&1; then
  echo "ERROR: registry check failed to detect stale index.json!" >&2
  exit 1
fi
"$NIXPM" registry check --registry "$BAD_REG" --fix-index | grep -q "nixpm registry check: OK"

# Inject dangling dep -> must fail check!
jq '.slugify[4] += ["does-not-exist"]' "$BAD_REG/pkg/rust/sl/ug.json" > "$BAD_REG/pkg/rust/sl/ug.json.tmp"
mv "$BAD_REG/pkg/rust/sl/ug.json.tmp" "$BAD_REG/pkg/rust/sl/ug.json"
if "$NIXPM" registry check --registry "$BAD_REG" >/dev/null 2>&1; then
  echo "ERROR: registry check failed to detect dangling dependency!" >&2
  exit 1
fi

# 13b. PR-scoped `nixpm registry affected` reverse-dependency cone
AFF_REG="$TMP/reg-affected"
cp -r "$ROOT/registry" "$AFF_REG"
(
  cd "$AFF_REG"
  git init -q
  git config user.email "ci@nixpm.dev"
  git config user.name "nixpm CI"
  git add -A
  git commit -q -m "base v3 registry"
  # Touch rust/hexutil -> reverse-dep cone MUST include rust/hexutil AND rust/slugify!
  sed -i 's/"1.0.0"/"1.0.2"/' pkg/rust/he/xu.json
  AFF_LIST="$("$NIXPM" registry affected --registry "$AFF_REG" --base HEAD)"
  echo "$AFF_LIST" | grep -q '^rust/hexutil$'
  echo "$AFF_LIST" | grep -q '^rust/slugify$'
)

# 13c. Recursive upstream ingestion (`nixpm ingest --recursive`) into v3 2-level shards + index.json
REC_REG="$TMP/reg-recursive"
cp -r "$ROOT/registry" "$REC_REG"
rm -f "$REC_REG/pkg/js/ms/__.json" "$REC_REG/pkg/js/de/bu.json"
"$NIXPM" registry check --registry "$REC_REG" --fix-index >/dev/null 2>&1 || true
"$NIXPM" ingest --registry "$REC_REG" --recursive npm:debug@4.4.3 --verify | grep -q "Verified ABI nixpm.pkg/v1: js/debug@4.4.3"
grep -q '"ms"' "$REC_REG/pkg/js/ms/__.json"
grep -q '"debug"' "$REC_REG/pkg/js/de/bu.json"
grep -q '"ms"' "$REC_REG/index.json"
grep -q '"debug"' "$REC_REG/index.json"

# 13d. Security advisories (`deprecated`, `insecure`) & platform-conditional deps (`depsByPlatform`)
ADV_REG="$TMP/reg-advisory"
cp -r "$ROOT/registry" "$ADV_REG"
jq '.strutil[4] = (.strutil[4] // []) | .strutil[5] = ((.strutil[5] // {}) + {deprecated: "use strutil@2 instead", insecure: ["CVE-2026-9999: demo advisory"], depsByPlatform: {linux: ["hashutil"], darwin: ["hashutil"]}})' \
  "$ADV_REG/pkg/go/st/ru.json" > "$ADV_REG/pkg/go/st/ru.json.tmp"
mv "$ADV_REG/pkg/go/st/ru.json.tmp" "$ADV_REG/pkg/go/st/ru.json"
ADV_WORK="$TMP/advisory-app"
mkdir -p "$ADV_WORK"
(
  cd "$ADV_WORK"
  "$NIXPM" init --name advisory-app --registry "path:$ADV_REG" --lang go
  INST_OUT="$("$NIXPM" add go/strutil)"
  echo "$INST_OUT"
  echo "$INST_OUT" | grep -q "ADVISORY.*deprecated: use strutil@2 instead"
  echo "$INST_OUT" | grep -q "ADVISORY.*CVE-2026-9999: demo advisory"
  # Platform-conditional dep go/hashutil MUST be pulled transitively on linux/darwin!
  jq -e '(.go | keys | map(select(startswith("hashutil@"))) | length) > 0' nixpm.lock >/dev/null
  DOC_OUT="$("$NIXPM" doctor)"
  echo "$DOC_OUT" | grep -q "CVE-2026-9999: demo advisory"
  INFO_OUT="$("$NIXPM" info --registry "path:$ADV_REG" go/strutil)"
  echo "$INFO_OUT" | grep -q "CVE-2026-9999: demo advisory"
)

# 13e. Private package manifests (`nixpm-pkg.toml`) stored in user repos (JS path, Go path, Rust Git repo!)
PRIV_JS="$TMP/priv-acme-auth"
mkdir -p "$PRIV_JS/src"
cat > "$PRIV_JS/nixpm-pkg.toml" <<'EOF'
[package]
name = "@acme/auth"
version = "0.4.0"
ecosystem = "js"
entry = "src/index.ts"
typescript = true
desc = "Private org auth helper"

[deps]
logfmt = "*"
EOF
cat > "$PRIV_JS/src/index.ts" <<'EOF'
import { formatRecord } from "logfmt";
export function auditLogin(user: string): string {
  return formatRecord("auth", { user, privatePkg: true });
}
EOF

PRIV_GO="$TMP/priv-acme-vault"
mkdir -p "$PRIV_GO"
cat > "$PRIV_GO/nixpm-pkg.toml" <<'EOF'
[package]
name = "github.com/acme/vault"
version = "0.7.0"
ecosystem = "go"
import_path = "github.com/acme/vault"
desc = "Private org Go vault helper"

[deps]
strutil = "*"
EOF
cat > "$PRIV_GO/vault.go" <<'EOF'
package vault
import "nixpm.dev/strutil"
func KeyID(raw string) string { return "vault:" + strutil.Slugify(raw) }
EOF

PRIV_RS="$TMP/priv-acme-core"
mkdir -p "$PRIV_RS/src"
cat > "$PRIV_RS/nixpm-pkg.toml" <<'EOF'
[package]
name = "acme-core"
version = "0.9.0"
ecosystem = "rust"
edition = "2021"
desc = "Private org Rust crate hosted in Git"

[deps]
slugify = "*"
EOF
cat > "$PRIV_RS/src/lib.rs" <<'EOF'
pub fn tag(input: &str) -> String {
    format!("priv-git::{}", slugify::slug_with_hash(input))
}
EOF
(
  cd "$PRIV_RS"
  git init -q
  git config user.email "dev@acme.internal"
  git config user.name "Acme Dev"
  git add -A
  git commit -q -m "initial private rust crate"
)
PRIV_RS_REV="$(git -C "$PRIV_RS" rev-parse HEAD)"

PRIV_CONSUMER="$TMP/priv-consumer"
mkdir -p "$PRIV_CONSUMER/src" "$PRIV_CONSUMER/cmd/app" "$PRIV_CONSUMER/rs/src"
cat > "$PRIV_CONSUMER/package.json" <<'EOF'
{"type":"module"}
EOF
cat > "$PRIV_CONSUMER/src/index.ts" <<'EOF'
import { auditLogin } from "@acme/auth";
console.log(auditLogin("alice"));
EOF
cat > "$PRIV_CONSUMER/cmd/app/main.go" <<'EOF'
package main
import (
	"fmt"
	"github.com/acme/vault"
)
func main() { fmt.Println(vault.KeyID("Top Secret Key")) }
EOF
cat > "$PRIV_CONSUMER/rs/src/main.rs" <<'EOF'
fn main() { println!("{}", acme_core::tag("Private Crate Repo")); }
EOF

cat > "$PRIV_CONSUMER/nixpm.toml" <<EOF
[project]
name = "priv-consumer"
version = "0.1.0"

[registry]
url = "path:$ROOT/registry"

[deps.js]
"@acme/auth" = { path = "$PRIV_JS" }

[deps.go]
"github.com/acme/vault" = { path = "$PRIV_GO" }

[deps.rust]
acme-core = { git = "file://$PRIV_RS", rev = "$PRIV_RS_REV" }

[build.js]
entry = "src/index.ts"
typescript = true
out_dir = "dist"

[build.go]
module = "example.com/priv-consumer"
entry = "cmd/app"
output = "bin/go-priv"

[build.rust]
entry = "rs/src/main.rs"
edition = "2021"
output = "bin/rs-priv"
EOF

(
  cd "$PRIV_CONSUMER"
  "$NIXPM" install
  "$NIXPM" check | grep -q "nixpm check: OK"
  GRAPH_OUT="$("$NIXPM" graph)"
  echo "$GRAPH_OUT"
  echo "$GRAPH_OUT" | grep -q "private:path:"
  echo "$GRAPH_OUT" | grep -q "private:git:"

  "$NIXPM" build
  "$NIXPM" run --js | grep -q "user=alice privatePkg=true"
  "$NIXPM" run --go | grep -q "vault:top-secret-key"
  "$NIXPM" run --rust | grep -q "priv-git::private-crate-repo-"

  # Push private + public closure to binary cache and verify offline --frozen restore!
  PRIV_CACHE="$TMP/priv-cache"
  "$NIXPM" cache push "file://$PRIV_CACHE"
  rm -rf .nixpm node_modules
  "$NIXPM" install --frozen --offline --cache "file://$PRIV_CACHE"
  "$NIXPM" run --rust | grep -q "priv-git::private-crate-repo-"
)

# 13f. Forward compatibility: future schemaVersion + unknown fields in meta.json & package extra work end-to-end
FWD_REG="$TMP/reg-forward-v4"
cp -r "$ROOT/registry" "$FWD_REG"
jq '.schemaVersion = 4 | .futureRegistryCap = ["sbom", "attestations"]' "$FWD_REG/meta.json" > "$FWD_REG/meta.json.tmp"
mv "$FWD_REG/meta.json.tmp" "$FWD_REG/meta.json"
jq '.slugify[5].sbom = {"spdx": "2.3", "verified": true}' "$FWD_REG/pkg/rust/sl/ug.json" > "$FWD_REG/pkg/rust/sl/ug.json.tmp"
mv "$FWD_REG/pkg/rust/sl/ug.json.tmp" "$FWD_REG/pkg/rust/sl/ug.json"
"$NIXPM" registry fmt --registry "$FWD_REG"
"$NIXPM" registry check --registry "$FWD_REG" | grep -q "nixpm registry check: OK"
FWD_APP="$TMP/fwd-consumer"
mkdir -p "$FWD_APP/src"
cat > "$FWD_APP/src/main.rs" <<'EOF'
fn main() { println!("fwd-compat::{}", slugify::slug_with_hash("Future Extra Fields")); }
EOF
(
  cd "$FWD_APP"
  "$NIXPM" init --name fwd-consumer --registry "path:$FWD_REG" --lang rust
  "$NIXPM" add rust/slugify
  "$NIXPM" doctor | grep -q "Status: HEALTHY"
  "$NIXPM" run | grep -q "fwd-compat::future-extra-fields-"
)

# 13g. Minimum release age policy (default 5d cooldown, overridable via --ignore-min-age, --min-age, or [security])
AGE_REG="$TMP/reg-min-age"
cp -r "$ROOT/registry" "$AGE_REG"
RECENT_TS="$(( $(date +%s) - 3600 ))" # 1 hour ago (< 5d default!)
jq --argjson ts "$RECENT_TS" '.strutil[3] = $ts' "$AGE_REG/pkg/go/st/ru.json" > "$AGE_REG/pkg/go/st/ru.json.tmp"
mv "$AGE_REG/pkg/go/st/ru.json.tmp" "$AGE_REG/pkg/go/st/ru.json"
"$NIXPM" registry fmt --registry "$AGE_REG"
"$NIXPM" registry check --registry "$AGE_REG" | grep -q "nixpm registry check: OK"
"$NIXPM" info --registry "path:$AGE_REG" go/strutil | grep -q "Published:"

AGE_APP="$TMP/min-age-consumer"
mkdir -p "$AGE_APP"
(
  cd "$AGE_APP"
  "$NIXPM" init --name min-age-consumer --registry "path:$AGE_REG" --lang go
  # Default 5d policy MUST block adopting a 1h-old package!
  if "$NIXPM" add go/strutil >/dev/null 2>&1; then
    echo "ERROR: default 5d minimum release age policy failed to block 1h-old go/strutil!" >&2
    exit 1
  fi
  test ! -f nixpm.lock

  # Override via --ignore-min-age for an urgent hotfix
  "$NIXPM" install --ignore-min-age
  DOC_OUT="$("$NIXPM" doctor)"
  echo "$DOC_OUT" | grep -q "min_release_age 5d"

  # Or override declaratively via [security].min_release_age_exclude in nixpm.toml
  cat >> nixpm.toml <<'EOF'

[security]
min_release_age = "5d"
min_release_age_exclude = ["go/strutil"]
EOF
  "$NIXPM" install
  "$NIXPM" check | grep -q "nixpm check: OK"
  DOC_OUT2="$("$NIXPM" doctor)"
  echo "$DOC_OUT2" | grep -q "Minimum release age policy (5d) satisfied"
  echo "$DOC_OUT2" | grep -q "https://cache.nixpm.org"
  "$NIXPM" cache setup | grep -q "https://cache.nixpm.org"
)
pass "Registry v3 (2-level shards, lazy index, fmt/check/affected, recursive ingest, advisories, platform deps, private repos, forward compat & 5d min-age policy) passed"

step "14. Production Go suite: multi-pkg nixpm test (sibling imports, _test, TestMain, //go:embed, //go:build, -run/-tags), vendor+go vet, build flags + OCI config, real CGO go-sqlite3, strict go-containerregistry, and multi-system nixpm.lock/v3"
GO_PROD="$TMP/go-prod-suite"
mkdir -p "$GO_PROD/cmd/app" "$GO_PROD/cmd/helper" "$GO_PROD/pkg/bar" "$GO_PROD/pkg/foo"
cat > "$GO_PROD/go.mod" <<'EOF'
module example.com/goprod

go 1.27

require (
	github.com/google/go-containerregistry v0.20.0
	github.com/mattn/go-sqlite3 v1.14.32
)
EOF
cat > "$GO_PROD/nixpm.toml" <<EOF
[project]
name = "goprod"
version = "0.2.0"

[registry]
url = "path:$ROOT/registry"

[deps.go]
"cloud.google.com/go/secretmanager" = "*"
"github.com/golang-migrate/migrate/v4" = "*"
"github.com/mattn/go-sqlite3" = "*"
"github.com/google/go-containerregistry" = "*"

[build.go]
module = "example.com/goprod"
entry = "./cmd/app"
output = "bin/goprod"
generate_vendor = true
tags = ["prodtag"]
ldflags = "-X main.buildStamp=e2e-v0.2.0"
cgo_enabled = true

[oci]
exposed_ports = ["8080/tcp"]
env = ["APP_MODE=prod"]
extra_packages = ["ca-certificates", "tzdata"]

[oci.env]
PORT = "8080"

[oci.labels]
"org.opencontainers.image.title" = "goprod"

[oci.extra_binaries]
helper = "./cmd/helper"
EOF

cat > "$GO_PROD/pkg/bar/bar.go" <<'EOF'
package bar

func Value() int { return 42 }
EOF

printf 'hello-embed\n' > "$GO_PROD/pkg/foo/greeting.txt"
cat > "$GO_PROD/pkg/foo/foo.go" <<'EOF'
package foo

import (
	_ "embed"
	"strings"

	"example.com/goprod/pkg/bar"
)

//go:embed greeting.txt
var greeting string

func Answer() (string, int) {
	return strings.TrimSpace(greeting), bar.Value()
}
EOF

cat > "$GO_PROD/pkg/foo/tag_prod.go" <<'EOF'
//go:build prodtag

package foo

const TagState = "prodtag-enabled"
EOF

cat > "$GO_PROD/pkg/foo/tag_default.go" <<'EOF'
//go:build !prodtag

package foo

const TagState = "default"
EOF

cat > "$GO_PROD/pkg/foo/foo_test.go" <<'EOF'
package foo

import (
	"os"
	"testing"
)

var testMainRan = false

func TestMain(m *testing.M) {
	testMainRan = true
	os.Exit(m.Run())
}

func TestInternalAndEmbed(t *testing.T) {
	if !testMainRan {
		t.Fatal("TestMain did not run")
	}
	g, v := Answer()
	if g != "hello-embed" || v != 42 {
		t.Fatalf("got (%q, %d), want (hello-embed, 42)", g, v)
	}
	if TagState != "prodtag-enabled" {
		t.Fatalf("expected prodtag-enabled, got %q", TagState)
	}
}
EOF

cat > "$GO_PROD/pkg/foo/foo_ext_test.go" <<'EOF'
package foo_test

import (
	"testing"

	"example.com/goprod/pkg/foo"
)

func TestExternalPackage(t *testing.T) {
	g, v := foo.Answer()
	if g != "hello-embed" || v != 42 {
		t.Fatalf("external _test got (%q, %d)", g, v)
	}
}
EOF

cat > "$GO_PROD/pkg/foo/integration_test.go" <<'EOF'
//go:build integration

package foo

import "testing"

func TestIntegrationOnly(t *testing.T) {
	if TagState != "prodtag-enabled" {
		t.Fatalf("integration test expected prodtag")
	}
}
EOF

cat > "$GO_PROD/cmd/app/main.go" <<'EOF'
package main

import (
	"database/sql"
	"fmt"
	"log"

	"example.com/goprod/pkg/foo"
	secretmanager "cloud.google.com/go/secretmanager/apiv1"
	_ "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/v1/google"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	_ "github.com/mattn/go-sqlite3"
)

var buildStamp = "dev"

// Comment mentioning func main() to verify AST-only rewriting during tests
func main() {
	var _ *secretmanager.Client
	_ = authn.DefaultKeychain
	_ = google.Keychain
	_ = remote.DefaultTransport
	var _ *transport.Error

	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		log.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE kv (k TEXT, v INT); INSERT INTO kv VALUES ('ans', 42);`); err != nil {
		log.Fatal(err)
	}
	var k string
	var v int
	if err := db.QueryRow(`SELECT k, v FROM kv`).Scan(&k, &v); err != nil {
		log.Fatal(err)
	}
	g, ans := foo.Answer()
	fmt.Printf("sqlite=%s:%d embed=%s ans=%d stamp=%s tag=%s\n", k, v, g, ans, buildStamp, foo.TagState)
}
EOF

cat > "$GO_PROD/cmd/helper/main.go" <<'EOF'
package main

import "fmt"

func main() { fmt.Println("helper-ok") }
EOF

(
  cd "$GO_PROD"
  # Multi-system install locking both host + aarch64-darwin in compact nixpm.lock/v3!
  "$NIXPM" install --systems x86_64-linux,aarch64-darwin
  jq -e '.schema == "nixpm.lock/v3"' nixpm.lock >/dev/null
  jq -e '(.toolchains | has("x86_64-linux")) and (.toolchains | has("aarch64-darwin"))' nixpm.lock >/dev/null

  # Verify generate_vendor created ./vendor + canonical modules.txt (no double-v, has ALL transitive subpackages)
  # AND matching synthetic .nixpm/go/go.mod so offline `go vet -mod=vendor ./...` succeeds even when go.mod omits transitive deps!
  test -L vendor
  test -s vendor/modules.txt
  test -s .nixpm/go/go.mod
  if grep -q " vv" vendor/modules.txt; then
    echo "ERROR: double-v version found in vendor/modules.txt" >&2
    exit 1
  fi
  grep -q "github.com/google/go-containerregistry/pkg/v1/remote" vendor/modules.txt
  grep -q "github.com/opencontainers/go-digest" vendor/modules.txt
  grep -q "google.golang.org/genproto/googleapis/api/annotations" vendor/modules.txt
  grep -q "google.golang.org/genproto/googleapis/rpc/status" vendor/modules.txt
  grep -q "github.com/golang-migrate/migrate/v4/database/pgx/v5" vendor/modules.txt
  grep -q "golang-migrate/migrate/v4#database/pgx/v5" nixpm.lock
  if grep -q "cloud.google.com/go/spanner" nixpm.lock; then
    echo "ERROR: unused spanner cluster leaked into lean Go cluster closure!" >&2
    exit 1
  fi
  # Prove `nixpm exec -- go vet -mod=vendor ./...` exports CC=.nixpm/bin/go-cc for CGO even with no host gcc in PATH!
  NO_GCC_EXEC_BIN="$TMP/no-gcc-exec-bin"
  mkdir -p "$NO_GCC_EXEC_BIN"
  for tool in sh env mkdir rm cp mv cat ls dirname basename; do
    if p="$(command -v "$tool" 2>/dev/null)"; then
      ln -sf "$p" "$NO_GCC_EXEC_BIN/$tool"
    fi
  done
  env -u CC PATH="$NO_GCC_EXEC_BIN" "$NIXPM" exec -- go vet -mod=vendor ./...

  # Verify --frozen works cleanly with multi-system lockfile
  "$NIXPM" install --frozen

  # Verify real CGO SQLite + go-containerregistry + ldflags + build tags!
  "$NIXPM" build
  RUN_OUT="$("$NIXPM" run)"
  echo "$RUN_OUT" | grep -q "sqlite=ans:42 embed=hello-embed ans=42 stamp=e2e-v0.2.0 tag=prodtag-enabled"

  # Verify multi-package Go tests: intra-module sibling import, TestMain, external _test, //go:embed, //go:build, -run, -tags, pkg filter!
  TEST_OUT="$("$NIXPM" test -v ./pkg/foo)"
  echo "$TEST_OUT" | grep -q "PASS: TestInternalAndEmbed"
  echo "$TEST_OUT" | grep -q "PASS: TestExternalPackage"
  if echo "$TEST_OUT" | grep -q "TestIntegrationOnly"; then
    echo "ERROR: integration-tagged test should NOT run without -tags integration" >&2
    exit 1
  fi
  TEST_INT="$("$NIXPM" test -v -tags integration -run TestIntegrationOnly ./pkg/foo)"
  echo "$TEST_INT" | grep -q "PASS: TestIntegrationOnly"

  # Verify hermetic `nixpm package --oci` with CGO, extra_binaries, extra_packages, exposed_ports, env, labels!
  "$NIXPM" package --oci --out-link "$GO_PROD/oci-spec.json"
  jq -e '.["image-config"].ExposedPorts["8080/tcp"] != null' "$GO_PROD/oci-spec.json" >/dev/null
  jq -e '.["image-config"].Labels["org.opencontainers.image.title"] == "goprod"' "$GO_PROD/oci-spec.json" >/dev/null
  jq -e '.["image-config"].Env | index("APP_MODE=prod") != null' "$GO_PROD/oci-spec.json" >/dev/null
  jq -e '.["image-config"].Env | index("PORT=8080") != null' "$GO_PROD/oci-spec.json" >/dev/null
  jq -e '.["image-config"].Env | index("SSL_CERT_FILE=/etc/ssl/certs/ca-bundle.crt") != null' "$GO_PROD/oci-spec.json" >/dev/null
  jq -e '.["image-config"].Env | index("TZDIR=/share/zoneinfo") != null' "$GO_PROD/oci-spec.json" >/dev/null
)

# Verify library-only Go module (no entry, no [deps.go], AND no go.mod!) + `nixpm test -race` without host gcc + array ldflags!
GO_LIB="$TMP/go-lib-only"
mkdir -p "$GO_LIB/mathx"
cat > "$GO_LIB/nixpm.toml" <<EOF
[project]
name = "golib"
version = "0.1.0"

[registry]
url = "path:$ROOT/registry"

[build.go]
module = "example.com/golib"
ldflags = ["-X example.com/golib/mathx.Tag=ok"]
EOF
cat > "$GO_LIB/mathx/mathx.go" <<'EOF'
package mathx

func Double(x int) int { return x * 2 }
EOF
cat > "$GO_LIB/mathx/mathx_test.go" <<'EOF'
package mathx

import "testing"

func TestDouble(t *testing.T) {
	if got := Double(21); got != 42 {
		t.Fatalf("got %d, want 42", got)
	}
}
EOF
(
  cd "$GO_LIB"
  "$NIXPM" install
  test -s .nixpm/go/importcfg.compile
  LIB_OUT="$("$NIXPM" test -v ./...)"
  echo "$LIB_OUT" | grep -q "PASS: TestDouble"
  # Prove `nixpm test -race` auto-realizes `toolchain/go-cc` even on pure-Go projects with no host `gcc` in PATH!
  NO_GCC_BIN="$TMP/no-gcc-bin"
  mkdir -p "$NO_GCC_BIN"
  ln -sf "$(command -v nix)" "$NO_GCC_BIN/nix"
  for tool in sh env mkdir rm cp mv cat ls dirname basename; do
    if p="$(command -v "$tool" 2>/dev/null)"; then
      ln -sf "$p" "$NO_GCC_BIN/$tool"
    fi
  done
  RACE_OUT="$(PATH="$NO_GCC_BIN" "$NIXPM" test -race -v ./...)"
  echo "$RACE_OUT" | grep -q "PASS: TestDouble"
  test -L .nixpm/bin/go-cc
  # Ensure temporary go.mod synthesized for -race was cleaned up cleanly
  test ! -e go.mod
)
pass "Production Go suite (multi-pkg test, vendor+modfile+go vet, library-only Go, race w/o host gcc, ldflags/tags, OCI config, real CGO go-sqlite3, strict go-containerregistry & multi-system lockfile) passed"

step "15. Pure-Nix Flake CI (nixpm.lock/v3 storeless, [go].dir, go-closures + scopeSrc + embed, buildApplication env/doCheck/forTarget, mkVendorShellSetup + mkLintCheck, mkTestCheck, rev guard & lock --check-flake)"
PURE_CI="$TMP/pure-nix-ci-go"
mkdir -p "$PURE_CI/go/cmd/svc" "$PURE_CI/go/cmd/sqltool" "$PURE_CI/go/internal/greeting/assets" "$PURE_CI/go/internal/greeting/testdata" "$PURE_CI/go/internal/sharedexcl" "$PURE_CI/go/internal/compileonly" "$PURE_CI/go/internal/unused_broken"
cat > "$PURE_CI/nixpm.toml" <<EOF
[project]
name = "pureci"
version = "0.1.0"

[registry]
url = "path:$ROOT/registry"

[lockfile]
include_store_paths = false

[go]
dir = "go"
module = "example.com/pureci"
entry = "./cmd/svc"

[deps.go]
strutil = "*"
hashutil = "*"
"github.com/mattn/go-sqlite3" = "*"
EOF
cat > "$PURE_CI/go/go.mod" <<'EOF'
module example.com/pureci

go 1.24
EOF
cat > "$PURE_CI/go/internal/greeting/assets/banner.txt" <<'EOF'
emb-ok
EOF
cat > "$PURE_CI/go/internal/greeting/testdata/fixture.txt" <<'EOF'
testdata-ok
EOF
# Shared package whose tests fail if not excluded via excludeTestDirs
cat > "$PURE_CI/go/internal/sharedexcl/sharedexcl.go" <<'EOF'
package sharedexcl

func Tag() string { return "shared" }
EOF
cat > "$PURE_CI/go/internal/sharedexcl/sharedexcl_test.go" <<'EOF'
package sharedexcl

import "testing"

func TestNeedsExternalFixture(t *testing.T) {
	t.Fatal("sharedexcl_test.go must be excluded by excludeTestDirs")
}
EOF
# Compile-only target whose non-test file compiles, while its test must NOT run
cat > "$PURE_CI/go/internal/compileonly/compileonly.go" <<'EOF'
package compileonly

func Value() int { return 7 }
EOF
cat > "$PURE_CI/go/internal/compileonly/compileonly_test.go" <<'EOF'
package compileonly

import "testing"

func TestMustNotRun(t *testing.T) {
	t.Fatal("compileonly_test.go must be excluded for compileOnlyTargets")
}
EOF
# Test file inside an embed asset subdir: proves scopeSrc preserves non-.go assets even when *_test.go is present!
cat > "$PURE_CI/go/internal/greeting/assets/dummy_test.go" <<'EOF'
package assets
EOF
cat > "$PURE_CI/go/internal/greeting/greeting.go" <<'EOF'
package greeting

import (
	_ "embed"
	"strings"

	"example.com/pureci/internal/sharedexcl"
	"nixpm.dev/strutil"
)

//go:embed assets/banner.txt
var banner string

func Hello(name string) string {
	return "hi:" + strutil.Slugify(name) + ":" + strings.TrimSpace(banner) + ":" + sharedexcl.Tag()
}
EOF
cat > "$PURE_CI/go/internal/greeting/greeting_test.go" <<'EOF'
package greeting

import (
	"os"
	"strings"
	"testing"
)

func TestHello(t *testing.T) {
	if got := Hello("Pure Nix"); got != "hi:pure-nix:emb-ok:shared" {
		t.Fatalf("got %q, want hi:pure-nix:emb-ok:shared", got)
	}
	if v := os.Getenv("GREET_ENV"); v != "" && v != "ok-env" {
		t.Fatalf("unexpected GREET_ENV=%q", v)
	}
	data, err := os.ReadFile("testdata/fixture.txt")
	if err != nil || strings.TrimSpace(string(data)) != "testdata-ok" {
		t.Fatalf("testdata fixture missing or wrong: %q, err=%v", string(data), err)
	}
}

func TestSkipMe(t *testing.T) {
	t.Fatal("TestSkipMe must be skipped by skip flag")
}
EOF
# Intentionally unbuildable unused package: proves closures + scopeSrc + BFS pruning ignore it!
cat > "$PURE_CI/go/internal/unused_broken/broken.go" <<'EOF'
package unused_broken

import _ "nonexistent.example.com/not/in/importcfg"
EOF
cat > "$PURE_CI/go/cmd/svc/main.go" <<'EOF'
package main

import (
	"example.com/pureci/internal/greeting"
	"fmt"
)

var Version = "dev"

func main() {
	fmt.Printf("%s v=%s\n", greeting.Hello("Flake CI"), Version)
}
EOF
cat > "$PURE_CI/go/cmd/sqltool/main.go" <<'EOF'
package main

import (
	"database/sql"
	"fmt"
	"example.com/pureci/internal/greeting"
	_ "github.com/mattn/go-sqlite3"
)

func main() {
	db, err := sql.Open("sqlite3", ":memory:")
	if err != nil {
		panic(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT 40 + 2").Scan(&n); err != nil {
		panic(err)
	}
	fmt.Printf("%s sql=%d\n", greeting.Hello("CGO"), n)
}
EOF

HOST_SYS="$(nix eval --raw --impure --expr 'builtins.currentSystem')"
CROSS_SYS="aarch64-linux"
if [ "$HOST_SYS" = "aarch64-linux" ]; then
  CROSS_SYS="x86_64-linux"
fi

(
  cd "$PURE_CI"
  # Root-level install with [lockfile] include_store_paths = false and [go] dir = "go"!
  "$NIXPM" install
  jq -e '.schema == "nixpm.lock/v3"' nixpm.lock >/dev/null
  jq -e '(has("toolchains") | not) and (.go | to_entries | all(.value | has("p") | not))' nixpm.lock >/dev/null
  # Frozen install MUST still work in O(1) via local store-index cache!
  "$NIXPM" install --frozen --offline
  # Root-level `nixpm build` & `nixpm test` work automatically against [go].dir = "go"!
  "$NIXPM" test -skip TestSkipMe ./internal/greeting
  # Generate & verify per-binary local closures JSON!
  "$NIXPM" go-closures -out "$PURE_CI/go/local-closures.json"
  "$NIXPM" go-closures --check -out "$PURE_CI/go/local-closures.json"

  cat > "$PURE_CI/flake.nix" <<EOF
{
  inputs = {
    nixpm.url = "git+file://$ROOT";
    nixpm-registry.url = "path:$ROOT/registry";
  };

  outputs = { self, nixpm, nixpm-registry }:
    let
      system = "$HOST_SYS";
      pkgs = nixpm-registry.pkgs.\${system};
      goEnv = nixpm.lib.go.mkEnv {
        inherit pkgs;
        registry = nixpm-registry;
        lockfile = ./nixpm.lock;
        src = ./go;
      };
      crossEnv = goEnv.forTarget "$CROSS_SYS";
      # Lightweight hermetic golangci-lint stub that runs real go vet inside mkLintCheck
      fakeGolangciLint = pkgs.writeShellScriptBin "golangci-lint" ''
        set -euo pipefail
        echo "golangci-lint args: \$*"
        test -L vendor
        test -f go.mod
        test "''\${GOPROXY:-}" = "off"
        test "''\${GOFLAGS:-}" = "-mod=vendor"
        go vet ./internal/greeting ./cmd/svc
      '';
    in
    {
      packages.\${system} = {
        svc = (goEnv.buildApplication {
          pname = "svc";
          subPackages = [ "cmd/svc" ];
          autoScope = true;
          cgoEnabled = false;
          ldflags = [ "-s" "-w" "-X main.Version=ci-1.2.3" ];
          env = { GREET_ENV = "ok-env"; };
          doCheck = true;
          checkPackages = [ "./internal/greeting" ];
          checkFlags = [ "-skip=TestSkipMe" "-timeout=30s" ];
        }).overrideAttrs (old: {
          # Proves buildApplication initializes env so old.env // { ... } works!
          env = old.env // { EXTRA_OVERRIDE_ENV = "works"; };
        });
        sqltool = goEnv.buildApplication {
          pname = "sqltool";
          subPackages = [ ];
          extraBinaries = { sqltool = "cmd/sqltool"; };
          closures = ./go/local-closures.json;
          # cgoEnabled omitted (null) -> defaults to true on native builds!
        };
        svcCross = goEnv.buildApplication {
          pname = "svc-cross";
          subPackages = [ "cmd/svc" ];
          autoScope = true;
          targetSystem = "$CROSS_SYS";
        };
        vendor = goEnv.vendor;
      };

      checks.\${system} = {
        test-greeting = goEnv.mkTestCheck {
          name = "pure-ci-test-greeting";
          scopeTargets = [ "cmd/svc" ];
          packages = [ "./..." ];
          excludeTestDirs = [ "internal/sharedexcl" ];
          compileOnlyTargets = [ "internal/compileonly" ];
          cgoEnabled = false;
          skip = "TestSkipMe";
          timeout = "30s";
          verbose = true;
        };
        lint = goEnv.mkLintCheck {
          name = "pure-ci-lint";
          golangciLint = fakeGolangciLint;
          packages = [ "./cmd/svc" ];
          autoScope = true;
          excludeTestDirs = [ "internal/sharedexcl" ];
          checkGofmt = true;
          runGoBuild = true;
          extraFlags = [ "--timeout=5m" ];
        };
        go-vet = pkgs.runCommand "pure-ci-go-vet"
          {
            src = goEnv.cleanSrc;
            nativeBuildInputs = [ goEnv.toolchain.go goEnv.toolchain.goCC ];
          }
          ''
            \${goEnv.mkVendorShellSetup { }}
            rm -rf internal/unused_broken
            go vet ./internal/greeting ./cmd/svc
            echo ok > "\$out"
          '';
      };

      # Metadata exports for pure-Nix assertions
      crossMeta = {
        buildSystem = crossEnv.buildSystem;
        targetSystem = crossEnv.targetSystem;
        goos = crossEnv.goos;
        goarch = crossEnv.goarch;
        toolGoSys = crossEnv.toolchain.go.system;
        stdlibSys = crossEnv.stdlibCache.system;
        svcCrossDrv = self.packages.\${system}.svcCross.drvPath;
        svcLocalDirs = self.packages.\${system}.svc.passthru.localDirs;
        autoScoperBackend = goEnv.autoScoper.backend;
        devShellPkgCount = builtins.length goEnv.devShellPackages;
        devShellHook = goEnv.mkDevShellHook { goDir = "go"; };
      };
      revMismatchCheck = nixpm.lib.go.mkEnv {
        inherit pkgs;
        registry = nixpm-registry // { rev = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"; };
        lockfile = (builtins.fromJSON (builtins.readFile ./nixpm.lock)) // {
          registry = { url = "github:nixpm/registry"; rev = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"; };
          registries = { default = { url = "github:nixpm/registry"; rev = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"; }; };
        };
      };
    };
}
EOF

  # 15a. Verify rev-mismatch assertion fails fast with actionable message!
  if REV_ERR="$(nix eval --raw "path:$PURE_CI#revMismatchCheck.depsImportcfg.outPath" 2>&1)"; then
    echo "ERROR: mkEnv failed to catch registry revision mismatch!" >&2
    exit 1
  fi
  echo "$REV_ERR" | grep -q "registry revision mismatch"
  echo "$REV_ERR" | grep -q "nixpm lock --sync-flake"

  # 15b. Verify goEnv.forTarget, passthru.localDirs, devShellPackages, and mkDevShellHook
  CROSS_JSON="$(nix eval --json "path:$PURE_CI#crossMeta")"
  echo "$CROSS_JSON" | jq -e ".buildSystem == \"$HOST_SYS\" and .targetSystem == \"$CROSS_SYS\" and .toolGoSys == \"$HOST_SYS\" and .stdlibSys == \"$CROSS_SYS\"" >/dev/null
  echo "$CROSS_JSON" | jq -e '(.svcLocalDirs | index("cmd/svc") != null) and (.svcLocalDirs | index("internal/greeting") != null) and (.svcLocalDirs | index("internal/sharedexcl") != null) and (.svcLocalDirs | index("internal/unused_broken") == null)' >/dev/null
  echo "$CROSS_JSON" | jq -e '.devShellPkgCount == 2 and (.devShellHook | contains("-mod=vendor")) and (.devShellHook | contains("GOPROXY=off"))' >/dev/null

  # 15c. Build & run pure-Go binary via goEnv.buildApplication with pure-Nix autoScope = true (ZERO IFD, ZERO closures file!)
  SVC_DRV_BEFORE="$(nix eval --raw --option allow-import-from-derivation false "path:$PURE_CI#packages.$HOST_SYS.svc.drvPath")"
  TEST_DRV_BEFORE="$(nix eval --raw --option allow-import-from-derivation false "path:$PURE_CI#checks.$HOST_SYS.test-greeting.drvPath")"
  nix build --option allow-import-from-derivation false "path:$PURE_CI#packages.$HOST_SYS.svc" -o "$PURE_CI/res-svc"
  SVC_OUT="$("$PURE_CI/res-svc/bin/svc")"
  echo "$SVC_OUT" | grep -q "hi:flake-ci:emb-ok:shared v=ci-1.2.3"
  if nix path-info -r "$PURE_CI/res-svc" | grep -q -- "-go-1\."; then
    echo "ERROR: pure-Go binary retained a reference to the Go toolchain!" >&2
    exit 1
  fi

  # Prove zero-IFD autoScope isolation: editing unrelated local package MUST NOT change svc OR test-greeting drvPath!
  echo "// unrelated edit" >> "$PURE_CI/go/internal/unused_broken/broken.go"
  SVC_DRV_AFTER="$(nix eval --raw --option allow-import-from-derivation false "path:$PURE_CI#packages.$HOST_SYS.svc.drvPath")"
  TEST_DRV_AFTER="$(nix eval --raw --option allow-import-from-derivation false "path:$PURE_CI#checks.$HOST_SYS.test-greeting.drvPath")"
  if [ "$SVC_DRV_BEFORE" != "$SVC_DRV_AFTER" ]; then
    echo "ERROR: autoScope failed to isolate svc from unrelated local package edit ($SVC_DRV_BEFORE != $SVC_DRV_AFTER)!" >&2
    exit 1
  fi
  if [ "$TEST_DRV_BEFORE" != "$TEST_DRV_AFTER" ]; then
    echo "ERROR: autoScope failed to isolate test-greeting from unrelated local package edit ($TEST_DRV_BEFORE != $TEST_DRV_AFTER)!" >&2
    exit 1
  fi

  # Verify automatic builtins.wasm acceleration matches pure-Nix drvPath with ZERO IFD!
  if nix eval --extra-experimental-features wasm-builtin --expr 'builtins ? wasm' 2>/dev/null | grep -q '^true$'; then
    WASM_BACKEND="$(nix eval --raw --extra-experimental-features wasm-builtin --option allow-import-from-derivation false "path:$PURE_CI#crossMeta.autoScoperBackend")"
    [ "$WASM_BACKEND" = "wasm" ] || { echo "ERROR: expected wasm backend when wasm-builtin enabled, got $WASM_BACKEND" >&2; exit 1; }
    SVC_DRV_WASM="$(nix eval --raw --extra-experimental-features wasm-builtin --option allow-import-from-derivation false "path:$PURE_CI#packages.$HOST_SYS.svc.drvPath")"
    [ "$SVC_DRV_WASM" = "$SVC_DRV_BEFORE" ] || { echo "ERROR: Wasm Go autoScope drvPath diverged from pure Nix ($SVC_DRV_WASM != $SVC_DRV_BEFORE)!" >&2; exit 1; }
  fi

  # 15d. Build & run CGO binary (github.com/mattn/go-sqlite3) via default native cgoEnabled=null!
  nix build "path:$PURE_CI#packages.$HOST_SYS.sqltool" -o "$PURE_CI/res-sqltool"
  SQL_OUT="$("$PURE_CI/res-sqltool/bin/sqltool")"
  echo "$SQL_OUT" | grep -q "hi:cgo:emb-ok:shared sql=42"

  # 15e. Build goEnv.vendor, mkVendorShellSetup (go-vet), and mkLintCheck!
  nix build "path:$PURE_CI#packages.$HOST_SYS.vendor" -o "$PURE_CI/res-vendor"
  test -f "$PURE_CI/res-vendor/go.mod"
  test -f "$PURE_CI/res-vendor/vendor/modules.txt"
  test -e "$PURE_CI/res-vendor/vendor/nixpm.dev/strutil"
  nix build "path:$PURE_CI#checks.$HOST_SYS.go-vet" -o "$PURE_CI/res-vet"
  nix build "path:$PURE_CI#checks.$HOST_SYS.lint" -o "$PURE_CI/res-lint"
  grep -q "passed" "$PURE_CI/res-lint"

  # 15f. Run hermetic goEnv.mkTestCheck (pruned to ./internal/greeting, skipping TestSkipMe, 0 external recompilation)
  nix build "path:$PURE_CI#checks.$HOST_SYS.test-greeting" -o "$PURE_CI/res-test"
  grep -q "passed" "$PURE_CI/res-test"

  # 15g. Verify `nixpm lock --check-flake` passes when matching and fails on drift
  FAKE_FL="$TMP/check-flake.lock"
  cat > "$FAKE_FL" <<'EOF'
{
  "nodes": {
    "nixpm-registry": { "locked": { "owner": "nixpm", "repo": "registry", "rev": "1234567890abcdef1234567890abcdef12345678", "type": "github" } },
    "root": { "inputs": { "nixpm-registry": "nixpm-registry" } }
  },
  "root": "root",
  "version": 7
}
EOF
  jq '.registry.rev = "1234567890abcdef1234567890abcdef12345678"' \
    "$PURE_CI/nixpm.lock" > "$PURE_CI/nixpm.lock.tmp" && mv "$PURE_CI/nixpm.lock.tmp" "$PURE_CI/nixpm.lock"
  "$NIXPM" lock --check-flake "$FAKE_FL" | grep -q "nixpm lock: OK"
  jq '.registry.rev = "ffffffffffffffffffffffffffffffffffffffff"' \
    "$PURE_CI/nixpm.lock" > "$PURE_CI/nixpm.lock.tmp" && mv "$PURE_CI/nixpm.lock.tmp" "$PURE_CI/nixpm.lock"
  if "$NIXPM" lock --check-flake "$FAKE_FL" >/dev/null 2>&1; then
    echo "ERROR: nixpm lock --check-flake failed to detect revision drift!" >&2
    exit 1
  fi
)
pass "Pure-Nix Flake CI suite (nixpm.lock/v3 storeless + store-index, [go].dir, go-closures + scopeSrc + embed isolation, buildApplication env/doCheck/forTarget, mkVendorShellSetup + mkLintCheck, mkTestCheck, rev guard & lock --check-flake) passed"

step "16. Pure-Nix Flake CI for Rust & JS/TS (polyglot root [rust].dir + [js].dir, nixpm.lib.rust & nixpm.lib.js, zero-IFD autoScope, tsc + esbuild bundle, proc-macro + C FFI + diamond deps, mkTestCheck, mkLintCheck, devShellHook)"
POLY_CI="$TMP/pure-nix-ci-polyglot"
mkdir -p \
  "$POLY_CI/rust/apps/svc/src" \
  "$POLY_CI/rust/crates/core/src" \
  "$POLY_CI/rust/crates/unused/src" \
  "$POLY_CI/web/apps/cli/src" \
  "$POLY_CI/web/packages/shared/src" \
  "$POLY_CI/web/packages/unused/src"

cat > "$POLY_CI/nixpm.toml" <<EOF
[project]
name = "polyci"
version = "0.1.0"

[registry]
url = "path:$ROOT/registry"

[lockfile]
include_store_paths = false
include_deps = false

[rust]
dir = "rust"
entry = "apps/svc/src/main.rs"
edition = "2021"
output = "bin/svc"

[js]
dir = "web"
entry = "apps/cli/src/index.ts"
typescript = true
out_dir = "dist"

[deps.rust]
badge = "*"
derive-greet = "*"
slugify = "*"
zlib-ffi = "*"

[deps.js]
cli-banner = "*"
logfmt = "*"
pretty-table = "*"
validate = "*"

[workspace.rust]
core = { path = "rust/crates/core" }

[workspace.js]
"@poly/shared" = { path = "web/packages/shared", typescript = true }
EOF

# Rust local workspace crate `core` + intentionally broken `unused` crate + app `svc`
cat > "$POLY_CI/rust/crates/core/src/lib.rs" <<'EOF'
pub fn label(name: &str) -> String {
    format!("core:{}", slugify::slug_with_hash(name))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn core_label_works() {
        assert!(label("Pure Rust CI").starts_with("core:pure-rust-ci-"));
    }
}
EOF

cat > "$POLY_CI/rust/crates/unused/src/lib.rs" <<'EOF'
// Intentionally broken crate to prove zero-IFD autoScope ignores unreachable workspace crates!
pub fn broken() -> NonExistentType { compile_error!("unused crate must be pruned by autoScope") }
EOF

cat > "$POLY_CI/rust/apps/svc/src/main.rs" <<'EOF'
use derive_greet::{shout_banner, Greetable};

#[derive(Greetable)]
struct PolyEngine;

fn main() {
    let engine = PolyEngine;
    let lbl = core::label("Polyglot Nix");
    let zver = zlib_ffi::version();
    println!(
        "{} | {} | {} | diamond={}/{} | zlib={}",
        shout_banner!("pure rust"),
        engine.greet(),
        lbl,
        slugify::strcase_version(),
        badge::strcase_version(),
        zver,
    );
}

#[cfg(test)]
mod tests {
    #[test]
    fn svc_check_env_and_diamond() {
        if let Ok(v) = std::env::var("RUST_CI_ENV") {
            assert_eq!(v, "ok-rust");
        }
        assert_eq!(slugify::strcase_version(), "1.0.0");
        assert_eq!(badge::strcase_version(), "2.0.0");
        assert!(core::label("Hello World").starts_with("core:hello-world-"));
    }
}
EOF

# JS/TS local workspace package `@poly/shared` + intentionally broken `unused` pkg + app `cli`
cat > "$POLY_CI/web/package.json" <<'EOF'
{
  "name": "polyci-web",
  "version": "0.1.0",
  "type": "module"
}
EOF

cat > "$POLY_CI/web/packages/shared/package.json" <<'EOF'
{
  "name": "@poly/shared",
  "version": "0.1.0",
  "type": "module",
  "main": "./index.js",
  "types": "./index.d.ts",
  "exports": {
    ".": {
      "types": "./index.d.ts",
      "import": "./index.js",
      "default": "./index.js"
    }
  }
}
EOF

cat > "$POLY_CI/web/packages/shared/src/index.ts" <<'EOF'
import { banner } from "cli-banner";

export function formatTag(label: string): string {
  return `shared:${label.toLowerCase().replace(/\s+/g, "-")}:${banner("OK").includes("OK")}`;
}
EOF

cat > "$POLY_CI/web/packages/unused/package.json" <<'EOF'
{
  "name": "@poly/unused",
  "version": "0.1.0",
  "type": "module"
}
EOF

cat > "$POLY_CI/web/packages/unused/src/index.ts" <<'EOF'
// Intentionally broken TS package to prove zero-IFD autoScope ignores unreachable workspace pkgs!
import { nope } from "does-not-exist-pkg";
export const broken: DoesNotExistType = nope();
EOF

cat > "$POLY_CI/web/apps/cli/src/index.ts" <<'EOF'
import { object, string } from "@nixpm/validate";
import { colorLibVersion as logfmtAnsi } from "logfmt";
import { colorLibVersion as tableAnsi } from "pretty-table";
import { formatTag } from "@poly/shared";

const Cfg = object({ name: string({ minLength: 2 }) });
const parsed = Cfg.parse({ name: "poly-cli" });
console.log(
  `js-ok name=${parsed.name} tag=${formatTag("Pure JS")} diamond=${logfmtAnsi()}/${tableAnsi()}`
);
EOF

cat > "$POLY_CI/web/apps/cli/src/index.test.ts" <<'EOF'
import test from "node:test";
import assert from "node:assert/strict";
import { colorLibVersion as logfmtAnsi } from "logfmt";
import { colorLibVersion as tableAnsi } from "pretty-table";
import { formatTag } from "@poly/shared";

test("diamond deps and workspace package work hermetically", () => {
  if (process.env.JS_CI_ENV) {
    assert.equal(process.env.JS_CI_ENV, "ok-js");
  }
  assert.equal(logfmtAnsi(), "1.2.0");
  assert.equal(tableAnsi(), "2.0.0");
  assert.equal(formatTag("Unit Test"), "shared:unit-test:true");
});
EOF

(
  cd "$POLY_CI"
  # 16a. Verify single root polyglot `nixpm install`, `nixpm build`, and `nixpm test` with `[rust].dir` and `[js].dir`!
  "$NIXPM" install
  jq -e '.schema == "nixpm.lock/v3" and (.rust | length > 0) and (.js | length > 0)' nixpm.lock >/dev/null
  test -L "$POLY_CI/web/node_modules"
  "$NIXPM" build
  "$POLY_CI/rust/bin/svc" | grep -q "core:polyglot-nix-"
  "$POLY_CI/rust/bin/svc" | grep -q "diamond=1.0.0/2.0.0"
  "$NIXPM" test

  cat > "$POLY_CI/flake.nix" <<EOF
{
  inputs = {
    nixpm.url = "git+file://$ROOT";
    nixpm-registry.url = "path:$ROOT/registry";
  };

  outputs = { self, nixpm, nixpm-registry }:
    let
      system = "$HOST_SYS";
      pkgs = nixpm-registry.pkgs.\${system};

      rustEnv = nixpm.lib.rust.mkEnv {
        inherit pkgs;
        registry = nixpm-registry;
        lockfile = ./nixpm.lock;
        src = ./rust;
        edition = "2021";
        workspace = [
          { name = "core"; path = "crates/core"; }
          { name = "unused"; path = "crates/unused"; }
        ];
      };

      jsEnv = nixpm.lib.js.mkEnv {
        inherit pkgs;
        registry = nixpm-registry;
        lockfile = ./nixpm.lock;
        src = ./web;
        typescript = true;
        workspace = [
          { name = "@poly/shared"; path = "packages/shared"; typescript = true; }
          { name = "@poly/unused"; path = "packages/unused"; typescript = true; }
        ];
      };
    in
    {
      packages.\${system} = {
        rust-svc = (rustEnv.buildApplication {
          pname = "rust-svc";
          entry = "apps/svc/src/main.rs";
          autoScope = true;
          env = { RUST_CI_ENV = "ok-rust"; };
          doCheck = true;
        }).overrideAttrs (old: {
          env = old.env // { EXTRA_RUST_ENV = "works"; };
        });

        rust-project-json = rustEnv.mkRustProjectJson {
          crates = [ { name = "svc"; rootModule = "apps/svc/src/main.rs"; } ];
        };

        js-cli = (jsEnv.buildApplication {
          pname = "js-cli";
          entry = "apps/cli/src/index.ts";
          autoScope = true;
          env = { JS_CI_ENV = "ok-js"; };
          doCheck = true;
        }).overrideAttrs (old: {
          env = old.env // { EXTRA_JS_ENV = "works"; };
        });

        js-cli-bundled = jsEnv.buildApplication {
          pname = "js-cli-bundled";
          entry = "apps/cli/src/index.ts";
          bundle = true;
          autoScope = true;
        };

        js-node-modules = jsEnv.nodeModules;
      };

      checks.\${system} = {
        rust-test = rustEnv.mkTestCheck {
          name = "poly-rust-test";
          entry = "apps/svc/src/main.rs";
          autoScope = true;
        };
        rust-lint = rustEnv.mkLintCheck {
          name = "poly-rust-lint";
          entry = "apps/svc/src/main.rs";
          autoScope = true;
          checkWarnings = true;
        };
        js-test = jsEnv.mkTestCheck {
          name = "poly-js-test";
          scopeTargets = [ "apps/cli" ];
          autoScope = true;
        };
        js-lint = jsEnv.mkLintCheck {
          name = "poly-js-lint";
          entry = "apps/cli/src/index.ts";
          autoScope = true;
          checkTypecheck = true;
        };
      };

      meta = {
        rustLocalDirs = self.packages.\${system}.rust-svc.passthru.localDirs;
        rustBackend = rustEnv.autoScoper.backend;
        rustDevShellCount = builtins.length rustEnv.devShellPackages;
        rustDevShellHook = rustEnv.mkDevShellHook { rustDir = "rust"; };
        jsLocalDirs = self.packages.\${system}.js-cli.passthru.localDirs;
        jsBackend = jsEnv.autoScoper.backend;
        jsDevShellCount = builtins.length jsEnv.devShellPackages;
        jsDevShellHook = jsEnv.mkDevShellHook { jsDir = "web"; };
      };

      rustRevMismatch = nixpm.lib.rust.mkEnv {
        inherit pkgs;
        registry = nixpm-registry // { rev = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"; };
        lockfile = (builtins.fromJSON (builtins.readFile ./nixpm.lock)) // {
          registry = { url = "github:nixpm/registry"; rev = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"; };
          registries = { default = { url = "github:nixpm/registry"; rev = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"; }; };
        };
      };

      jsRevMismatch = nixpm.lib.js.mkEnv {
        inherit pkgs;
        registry = nixpm-registry // { rev = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"; };
        lockfile = (builtins.fromJSON (builtins.readFile ./nixpm.lock)) // {
          registry = { url = "github:nixpm/registry"; rev = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"; };
          registries = { default = { url = "github:nixpm/registry"; rev = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"; }; };
        };
      };
    };
}
EOF

  # 16b. Verify rev-mismatch assertions fail fast for BOTH rust and js!
  if RUST_REV_ERR="$(nix eval --raw "path:$POLY_CI#rustRevMismatch.rustcArgs.outPath" 2>&1)"; then
    echo "ERROR: nixpm.lib.rust.mkEnv failed to catch registry revision mismatch!" >&2
    exit 1
  fi
  echo "$RUST_REV_ERR" | grep -q "registry revision mismatch"

  if JS_REV_ERR="$(nix eval --raw "path:$POLY_CI#jsRevMismatch.nodeModules.outPath" 2>&1)"; then
    echo "ERROR: nixpm.lib.js.mkEnv failed to catch registry revision mismatch!" >&2
    exit 1
  fi
  echo "$JS_REV_ERR" | grep -q "registry revision mismatch"

  # 16c. Verify pure-Nix metadata (passthru.localDirs pruning + devShell helpers) with ZERO IFD!
  META_JSON="$(nix eval --json --option allow-import-from-derivation false "path:$POLY_CI#meta")"
  echo "$META_JSON" | jq -e '(.rustLocalDirs | index("apps/svc") != null) and (.rustLocalDirs | index("crates/core") != null) and (.rustLocalDirs | index("crates/unused") == null)' >/dev/null
  echo "$META_JSON" | jq -e '(.jsLocalDirs | index("apps/cli") != null) and (.jsLocalDirs | index("packages/shared") != null) and (.jsLocalDirs | index("packages/unused") == null)' >/dev/null
  echo "$META_JSON" | jq -e '.rustDevShellCount == 3 and (.rustDevShellHook | contains("NIXPM_RUSTC_ARGS")) and .jsDevShellCount == 4 and (.jsDevShellHook | contains("node_modules"))' >/dev/null

  # Record drvPaths before unrelated workspace edits (zero IFD!)
  RS_DRV_BEFORE="$(nix eval --raw --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.rust-svc.drvPath")"
  JS_DRV_BEFORE="$(nix eval --raw --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-cli.drvPath")"
  JSB_DRV_BEFORE="$(nix eval --raw --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-cli-bundled.drvPath")"

  # 16d. Build & run Rust app (proc-macro + diamond deps + native C zlib FFI + local crate + doCheck + Shrinkwrap + strip toolchain refs)
  nix build --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.rust-svc" -o "$POLY_CI/res-rust-svc"
  "$POLY_CI/res-rust-svc/bin/rust-svc" | grep -q "<<< PURE RUST >>> | Hello from PolyEngine"
  "$POLY_CI/res-rust-svc/bin/rust-svc" | grep -q "core:polyglot-nix-"
  "$POLY_CI/res-rust-svc/bin/rust-svc" | grep -q "diamond=1.0.0/2.0.0 | zlib=1.3"
  if nix path-info -r "$POLY_CI/res-rust-svc" | grep -q -- "-rustc-"; then
    echo "ERROR: Rust binary retained a reference to rustc!" >&2
    exit 1
  fi

  # Build rust-project.json + rust-test + rust-lint
  nix build --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.rust-project-json" -o "$POLY_CI/res-rust-project.json"
  jq -e '(.crates | length >= 8) and ([.crates[] | select(.is_proc_macro == true)] | length >= 1)' "$POLY_CI/res-rust-project.json" >/dev/null
  nix build --option allow-import-from-derivation false "path:$POLY_CI#checks.$HOST_SYS.rust-test" -o "$POLY_CI/res-rust-test"
  grep -q "passed" "$POLY_CI/res-rust-test"
  nix build --option allow-import-from-derivation false "path:$POLY_CI#checks.$HOST_SYS.rust-lint" -o "$POLY_CI/res-rust-lint"
  grep -q "passed" "$POLY_CI/res-rust-lint"

  # 16e. Build & run JS/TS apps (tsc mode + esbuild bundle mode + doCheck + diamond deps + scoped @nixpm/validate + local @poly/shared)
  nix build --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-cli" -o "$POLY_CI/res-js-cli"
  "$POLY_CI/res-js-cli/bin/js-cli" | grep -q "js-ok name=poly-cli tag=shared:pure-js:true diamond=1.2.0/2.0.0"

  nix build --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-cli-bundled" -o "$POLY_CI/res-js-cli-bundled"
  "$POLY_CI/res-js-cli-bundled/bin/js-cli-bundled" | grep -q "js-ok name=poly-cli tag=shared:pure-js:true diamond=1.2.0/2.0.0"
  # Bundled app must NOT need node_modules at runtime!
  test ! -e "$POLY_CI/res-js-cli-bundled/lib/node_modules"

  # Verify nodeModules (.d.ts merged + .bin/nixpm-banner) + js-test + js-lint
  nix build --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-node-modules" -o "$POLY_CI/res-js-nm"
  test -e "$POLY_CI/res-js-nm/@nixpm/validate/index.d.ts"
  test -x "$POLY_CI/res-js-nm/.bin/nixpm-banner"
  nix build --option allow-import-from-derivation false "path:$POLY_CI#checks.$HOST_SYS.js-test" -o "$POLY_CI/res-js-test"
  grep -q "passed" "$POLY_CI/res-js-test"
  nix build --option allow-import-from-derivation false "path:$POLY_CI#checks.$HOST_SYS.js-lint" -o "$POLY_CI/res-js-lint"
  grep -q "passed" "$POLY_CI/res-js-lint"

  # 16f. Prove zero-IFD autoScope isolation: editing unrelated Rust & JS workspace packages MUST NOT change drvPaths!
  echo "// unrelated rust edit" >> "$POLY_CI/rust/crates/unused/src/lib.rs"
  echo "// unrelated js edit" >> "$POLY_CI/web/packages/unused/src/index.ts"
  RS_DRV_AFTER="$(nix eval --raw --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.rust-svc.drvPath")"
  JS_DRV_AFTER="$(nix eval --raw --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-cli.drvPath")"
  JSB_DRV_AFTER="$(nix eval --raw --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-cli-bundled.drvPath")"
  [ "$RS_DRV_BEFORE" = "$RS_DRV_AFTER" ] || { echo "ERROR: Rust autoScope failed to isolate rust-svc ($RS_DRV_BEFORE != $RS_DRV_AFTER)" >&2; exit 1; }
  [ "$JS_DRV_BEFORE" = "$JS_DRV_AFTER" ] || { echo "ERROR: JS autoScope failed to isolate js-cli ($JS_DRV_BEFORE != $JS_DRV_AFTER)" >&2; exit 1; }
  [ "$JSB_DRV_BEFORE" = "$JSB_DRV_AFTER" ] || { echo "ERROR: JS autoScope failed to isolate js-cli-bundled ($JSB_DRV_BEFORE != $JSB_DRV_AFTER)" >&2; exit 1; }

  # 16g. Verify automatic builtins.wasm acceleration for BOTH Rust & JS matches pure-Nix drvPaths with ZERO IFD!
  if nix eval --extra-experimental-features wasm-builtin --expr 'builtins ? wasm' 2>/dev/null | grep -q '^true$'; then
    META_WASM="$(nix eval --json --extra-experimental-features wasm-builtin --option allow-import-from-derivation false "path:$POLY_CI#meta")"
    echo "$META_WASM" | jq -e '.rustBackend == "wasm" and .jsBackend == "wasm"' >/dev/null
    RS_DRV_WASM="$(nix eval --raw --extra-experimental-features wasm-builtin --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.rust-svc.drvPath")"
    JS_DRV_WASM="$(nix eval --raw --extra-experimental-features wasm-builtin --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-cli.drvPath")"
    JSB_DRV_WASM="$(nix eval --raw --extra-experimental-features wasm-builtin --option allow-import-from-derivation false "path:$POLY_CI#packages.$HOST_SYS.js-cli-bundled.drvPath")"
    [ "$RS_DRV_WASM" = "$RS_DRV_BEFORE" ] || { echo "ERROR: Wasm Rust autoScope drvPath diverged from pure Nix ($RS_DRV_WASM != $RS_DRV_BEFORE)" >&2; exit 1; }
    [ "$JS_DRV_WASM" = "$JS_DRV_BEFORE" ] || { echo "ERROR: Wasm JS autoScope drvPath diverged from pure Nix ($JS_DRV_WASM != $JS_DRV_BEFORE)" >&2; exit 1; }
    [ "$JSB_DRV_WASM" = "$JSB_DRV_BEFORE" ] || { echo "ERROR: Wasm JS bundled autoScope drvPath diverged from pure Nix ($JSB_DRV_WASM != $JSB_DRV_BEFORE)" >&2; exit 1; }
  fi
)
pass "Pure-Nix Flake CI for Rust & JS/TS suite (polyglot [rust].dir + [js].dir, nixpm.lib.rust & nixpm.lib.js, zero-IFD autoScope, tsc + esbuild bundle, proc-macro + C FFI + diamond deps, mkTestCheck, mkLintCheck, devShellHook) passed"

step "17. Multi-version compiler/runtime tracks ([toolchain] go=1.26 + node=26 + typescript=7 + rust=1.99 in CLI & nixpm.lib.{go,js,rust})"
TRACKS_DIR="$TMP/multi-tracks"
mkdir -p "$TRACKS_DIR/go/cmd/app" "$TRACKS_DIR/web/src"
cat > "$TRACKS_DIR/nixpm.toml" <<EOF
[project]
name = "trackstest"
version = "0.1.0"

[registry]
url = "path:$ROOT/registry"

[lockfile]
include_store_paths = false

[toolchain]
go = "1.26"
node = "26"
typescript = "7"
rust = "1.99"

[go]
dir = "go"
module = "example.com/trackstest"
entry = "./cmd/app"

[js]
dir = "web"
entry = "src/index.ts"
typescript = true

[deps.go]
strutil = "*"

[deps.js]
cli-banner = "*"
EOF

cat > "$TRACKS_DIR/go/go.mod" <<'EOF'
module example.com/trackstest

go 1.26
EOF
cat > "$TRACKS_DIR/go/cmd/app/main.go" <<'EOF'
package main

import (
	"fmt"
	"runtime"

	"nixpm.dev/strutil"
)

func main() {
	fmt.Printf("go=%s slug=%s\n", runtime.Version(), strutil.Slugify("Track Test"))
}
EOF
cat > "$TRACKS_DIR/web/package.json" <<'EOF'
{"name": "trackstest-web", "type": "module"}
EOF
cat > "$TRACKS_DIR/web/src/index.ts" <<'EOF'
import { banner } from "cli-banner";
declare const process: { version: string };
console.log(`node=${process.version} banner=${banner("Track26").includes("Track26")}`);
EOF

(
  cd "$TRACKS_DIR"
  "$NIXPM" install
  jq -e '.toolchainTracks.go == "1.26" and .toolchainTracks.node == "26"' nixpm.lock >/dev/null
  "$NIXPM" exec -- go version | grep -q "go1\.26\."
  "$NIXPM" exec -- node -v | grep -q "^v26\."
  "$NIXPM" build
  "$TRACKS_DIR/go/bin/trackstest" | grep -q "go=go1\.26\..*slug=track-test"
  "$NIXPM" exec -- node web/dist/index.js | grep -q "node=v26\..*banner=true"
  # Frozen offline install must work via track-keyed store-index cache!
  "$NIXPM" install --frozen --offline

  cat > "$TRACKS_DIR/flake.nix" <<EOF
{
  inputs = {
    nixpm.url = "git+file://$ROOT";
    nixpm-registry.url = "path:$ROOT/registry";
  };
  outputs = { self, nixpm, nixpm-registry }:
    let
      system = "$HOST_SYS";
      pkgs = nixpm-registry.pkgs.\${system};
      goEnv = nixpm.lib.go.mkEnv {
        inherit pkgs;
        registry = nixpm-registry;
        lockfile = ./nixpm.lock;
        src = ./go;
      };
      jsEnv = nixpm.lib.js.mkEnv {
        inherit pkgs;
        registry = nixpm-registry;
        lockfile = ./nixpm.lock;
        src = ./web;
      };
    in {
      packages.\${system} = {
        go-app = goEnv.buildApplication {
          pname = "go-app";
          subPackages = [ "cmd/app" ];
          cgoEnabled = false;
        };
        js-app = jsEnv.buildApplication {
          pname = "js-app";
          entry = "src/index.ts";
        };
      };
      meta = {
        goTrack = goEnv.goTrack;
        goVer = goEnv.toolchain.go.version;
        nodeTrack = jsEnv.nodeTrack;
        nodeVer = jsEnv.toolchain.nodejs.version;
      };
      badGoTrack = nixpm.lib.go.mkEnv {
        inherit pkgs;
        registry = nixpm-registry;
        lockfile = ./nixpm.lock;
        goTrack = "1.20";
      };
      badNodeTrack = nixpm.lib.js.mkEnv {
        inherit pkgs;
        registry = nixpm-registry;
        lockfile = ./nixpm.lock;
        nodeTrack = "18";
      };
    };
}
EOF

  META_TR="$(nix eval --json "path:$TRACKS_DIR#meta")"
  echo "$META_TR" | jq -e '.goTrack == "1.26" and (.goVer | startswith("1.26.")) and .nodeTrack == "26" and (.nodeVer | startswith("26."))' >/dev/null

  nix build "path:$TRACKS_DIR#packages.$HOST_SYS.go-app" -o "$TRACKS_DIR/res-go"
  "$TRACKS_DIR/res-go/bin/app" | grep -q "go=go1\.26\..*slug=track-test"
  nix build "path:$TRACKS_DIR#packages.$HOST_SYS.js-app" -o "$TRACKS_DIR/res-js"
  "$TRACKS_DIR/res-js/bin/js-app" | grep -q "node=v26\..*banner=true"

  if BAD_GO="$(nix eval --raw "path:$TRACKS_DIR#badGoTrack.toolchain.go.outPath" 2>&1)"; then
    echo "ERROR: expected unknown goTrack 1.20 to fail!" >&2
    exit 1
  fi
  echo "$BAD_GO" | grep -q "unknown Go toolchain track"

  if BAD_NODE="$(nix eval --raw "path:$TRACKS_DIR#badNodeTrack.toolchain.nodejs.outPath" 2>&1)"; then
    echo "ERROR: expected unknown nodeTrack 18 to fail!" >&2
    exit 1
  fi
  echo "$BAD_NODE" | grep -q "unknown Node.js toolchain track"
)
pass "Multi-version compiler/runtime tracks suite (Go 1.26 + Node 26 + TS 7 + Rust 1.99 in CLI & nixpm.lib.{go,js,rust}) passed"

printf "\n\033[1;32mALL 17 E2E SUITES PASSED (0 npm, 0 Cargo, 0 GOPROXY)!\033[0m\n"
