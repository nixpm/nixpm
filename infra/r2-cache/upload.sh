#!/usr/bin/env bash
# Deduplicate built Nix store paths against https://cache.nixos.org, sign with
# the cache.nixpm.org Ed25519 key, and upload to Cloudflare R2 via Nix's s3:// store.
#
# Usage:
#   upload.sh <store-path-1> [store-path-2 ...]
#
# Required env:
#   CF_ACCOUNT_ID          - Cloudflare account ID
#   AWS_ACCESS_KEY_ID      - Scoped R2 API token access key
#   AWS_SECRET_ACCESS_KEY  - Scoped R2 API token secret key
#   NIXPM_SIGNING_KEY_FILE - Path to Ed25519 private key (cache.nixpm.org-1)
# Optional env:
#   R2_BUCKET              - Bucket name (default: nixpm-cache-prod)
#   SKIP_SUBSTITUTER       - Upstream cache to dedupe against (default: https://cache.nixos.org)
#   DEDUPE_JOBS            - Parallel HEAD check workers (default: 32)
set -euo pipefail

if [ "$#" -eq 0 ]; then
  echo "usage: upload.sh <store-path> [store-path ...]" >&2
  exit 2
fi

: "${CF_ACCOUNT_ID:?set CF_ACCOUNT_ID}"
: "${AWS_ACCESS_KEY_ID:?set AWS_ACCESS_KEY_ID}"
: "${AWS_SECRET_ACCESS_KEY:?set AWS_SECRET_ACCESS_KEY}"
: "${NIXPM_SIGNING_KEY_FILE:?set NIXPM_SIGNING_KEY_FILE}"

R2_BUCKET="${R2_BUCKET:-nixpm-cache-prod}"
SKIP_SUBSTITUTER="${SKIP_SUBSTITUTER:-https://cache.nixos.org}"
DEDUPE_JOBS="${DEDUPE_JOBS:-32}"
S3_URI="s3://${R2_BUCKET}?endpoint=https://${CF_ACCOUNT_ID}.r2.cloudflarestorage.com&region=auto&compression=zstd&compression-level=9&parallel-compression=true&write-nar-listing=1&ls-compression=br"

echo "==> Computing topologically ordered runtime closure for $# root store path(s)..."
ALL_PATHS=()
while IFS= read -r p; do
  [ -n "$p" ] && ALL_PATHS+=("$p")
done < <(nix-store -qR "$@")
echo "    Total closure paths: ${#ALL_PATHS[@]}"

# Sign only paths unique to nixpm (not already signed on cache.nixos.org), preserving topological order!
echo "==> Identifying nixpm-unique paths vs ${SKIP_SUBSTITUTER} (${DEDUPE_JOBS} parallel checks)..."
CACHED_SET="$(mktemp)"
trap 'rm -f "$CACHED_SET"' EXIT
printf '%s\n' "${ALL_PATHS[@]}" | xargs -P "${DEDUPE_JOBS}" -I{} bash -c '
  p="$1"
  base="${p#/nix/store/}"
  hash="${base%%-*}"
  if curl -fsI --max-time 5 "'"${SKIP_SUBSTITUTER%/}"'/${hash}.narinfo" >/dev/null 2>&1; then
    printf "%s\n" "$p"
  fi
' _ {} > "$CACHED_SET"

TO_SIGN=()
while IFS= read -r p; do
  [ -n "$p" ] && TO_SIGN+=("$p")
done < <(grep -Fxvf "$CACHED_SET" <(printf '%s\n' "${ALL_PATHS[@]}") || true)

echo "    Paths unique to nixpm cache: ${#TO_SIGN[@]} (already on ${SKIP_SUBSTITUTER}: $((${#ALL_PATHS[@]} - ${#TO_SIGN[@]})))"
if [ "${#TO_SIGN[@]}" -gt 0 ]; then
  echo "==> Signing ${#TO_SIGN[@]} store path(s) in chunks of 500 with ${NIXPM_SIGNING_KEY_FILE}..."
  for ((i=0; i<${#TO_SIGN[@]}; i+=500)); do
    chunk=("${TO_SIGN[@]:i:500}")
    nix store sign --key-file "${NIXPM_SIGNING_KEY_FILE}" "${chunk[@]}"
  done
fi

# Upload in strict bottom-up topological chunks of 500 (nix copy automatically skips paths already present in R2!)
echo "==> Uploading ${#ALL_PATHS[@]} closure path(s) to s3://${R2_BUCKET} in topological chunks of 500..."
for ((i=0; i<${#ALL_PATHS[@]}; i+=500)); do
  chunk=("${ALL_PATHS[@]:i:500}")
  echo "    Chunk $((i/500 + 1)) / $(( (${#ALL_PATHS[@]} + 499) / 500 )) (${#chunk[@]} paths)..."
  AWS_DEFAULT_REGION=auto nix copy --no-recursive --to "${S3_URI}" "${chunk[@]}"
done
echo "==> Successfully published ${#ALL_PATHS[@]} store path(s) (${#TO_SIGN[@]} newly signed) to https://cache.nixpm.org!"
