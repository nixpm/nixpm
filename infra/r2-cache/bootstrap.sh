#!/usr/bin/env bash
# Bootstrap /nix-cache-info in the Cloudflare R2 bucket backing https://cache.nixpm.org.
# Requires:
#   CF_ACCOUNT_ID          - Cloudflare account ID
#   AWS_ACCESS_KEY_ID      - Scoped R2 API token access key (Object Read & Write)
#   AWS_SECRET_ACCESS_KEY  - Scoped R2 API token secret key
# Optional:
#   R2_BUCKET              - Bucket name (default: nixpm-cache-prod)
#   CACHE_PUBLIC_URL       - Public URL to verify (default: https://cache.nixpm.org)
#   CACHE_PRIORITY         - Nix binary cache priority (default: 41, right after cache.nixos.org=40)
set -euo pipefail

: "${CF_ACCOUNT_ID:?set CF_ACCOUNT_ID}"
: "${AWS_ACCESS_KEY_ID:?set AWS_ACCESS_KEY_ID (scoped R2 token)}"
: "${AWS_SECRET_ACCESS_KEY:?set AWS_SECRET_ACCESS_KEY (scoped R2 token)}"

R2_BUCKET="${R2_BUCKET:-nixpm-cache-prod}"
CACHE_PUBLIC_URL="${CACHE_PUBLIC_URL:-https://cache.nixpm.org}"
CACHE_PRIORITY="${CACHE_PRIORITY:-41}"
ENDPOINT="https://${CF_ACCOUNT_ID}.r2.cloudflarestorage.com"

TMP_FILE="$(mktemp)"
trap 'rm -f "$TMP_FILE"' EXIT

cat > "$TMP_FILE" <<EOF
StoreDir: /nix/store
WantMassQuery: 1
Priority: ${CACHE_PRIORITY}
EOF

echo "==> Uploading /nix-cache-info to s3://${R2_BUCKET} (${ENDPOINT})..."
AWS_DEFAULT_REGION=auto aws s3 cp "$TMP_FILE" "s3://${R2_BUCKET}/nix-cache-info" \
  --endpoint-url "$ENDPOINT" \
  --content-type "text/x-nix-cache-info" \
  --cache-control "public, max-age=3600"

echo "==> Verifying ${CACHE_PUBLIC_URL}/nix-cache-info..."
curl -fsSL "${CACHE_PUBLIC_URL}/nix-cache-info"
echo "==> Done! ${CACHE_PUBLIC_URL} is ready to serve Nix binary cache requests."
