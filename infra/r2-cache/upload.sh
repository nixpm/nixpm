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

echo "==> Computing runtime closure for $# root store path(s)..."
ALL_PATHS=()
while IFS= read -r p; do
  [ -n "$p" ] && ALL_PATHS+=("$p")
done < <(nix path-info -r "$@" | sort -u)
echo "    Total closure paths: ${#ALL_PATHS[@]}"

# Filter out paths already served by cache.nixos.org so R2 only stores nixpm-* outputs!
echo "==> Deduplicating against ${SKIP_SUBSTITUTER} (${DEDUPE_JOBS} parallel checks)..."
TO_UPLOAD=()
while IFS= read -r p; do
  [ -n "$p" ] && TO_UPLOAD+=("$p")
done < <(
  printf '%s\n' "${ALL_PATHS[@]}" | xargs -P "${DEDUPE_JOBS}" -I{} bash -c '
    p="$1"
    base="${p#/nix/store/}"
    hash="${base%%-*}"
    if ! curl -fsI --max-time 5 "'"${SKIP_SUBSTITUTER%/}"'/${hash}.narinfo" >/dev/null 2>&1; then
      printf "%s\n" "$p"
    fi
  ' _ {}
)

echo "    Paths unique to nixpm cache: ${#TO_UPLOAD[@]} (skipped $((${#ALL_PATHS[@]} - ${#TO_UPLOAD[@]})) already on ${SKIP_SUBSTITUTER})"
if [ "${#TO_UPLOAD[@]}" -eq 0 ]; then
  echo "==> Nothing new to upload."
  exit 0
fi

echo "==> Signing ${#TO_UPLOAD[@]} store path(s) with ${NIXPM_SIGNING_KEY_FILE}..."
nix store sign --key-file "${NIXPM_SIGNING_KEY_FILE}" "${TO_UPLOAD[@]}"

echo "==> Uploading ${#TO_UPLOAD[@]} unique signed zstd NARs to s3://${R2_BUCKET} (--no-recursive, skipping paths already in R2)..."
AWS_DEFAULT_REGION=auto nix copy --no-recursive --to "${S3_URI}" "${TO_UPLOAD[@]}"
echo "==> Successfully published ${#TO_UPLOAD[@]} store path(s) to https://cache.nixpm.org!"
