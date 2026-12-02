# Cloudflare R2 Public Nix Binary Cache (`https://cache.nixpm.org`)

Zero-code, zero-egress public Nix binary cache backed by **Cloudflare R2** + **Cloudflare CDN Cache Rules**, publishing pre-compiled `nixpm/registry` packages for **`x86_64-linux`** and **`aarch64-darwin`**.

## Architecture

- **Public Read Path**: `https://cache.nixpm.org` (R2 Public Custom Domain attached to bucket `nixpm-cache-prod`, read-only `GET`/`HEAD`, global Cloudflare CDN edge caching via declarative Cache Rules).
- **Authenticated Write Path**: CI builders (`x86_64-linux` + `aarch64-darwin`) sign `nixpm-*` closures with `cache.nixpm.org-1` (Ed25519), deduplicate against `https://cache.nixos.org`, and upload `zstd`-compressed NARs via Nix's native `s3://` store backend.
- **Priority (`41`)**: Sits directly behind `https://cache.nixos.org` (`40`), so shared Nixpkgs closures (`glibc`, `nodejs`, `go`, `rustc`) resolve from `cache.nixos.org` while `nixpm-*` outputs stream from `https://cache.nixpm.org`.

## Operator Setup (One-Time, ~5 Minutes)

### 1. Generate the Ed25519 Signing Keypair
```bash
nix key generate-secret --key-name cache.nixpm.org-1 > cache.nixpm.org-1.sec
nix key convert-secret-to-public < cache.nixpm.org-1.sec > cache.nixpm.org-1.pub
cat cache.nixpm.org-1.pub
```
Store `cache.nixpm.org-1.sec` in an encrypted vault (never commit it!).

### 2. Provision R2 Bucket, Custom Domain & Cache Rules
Requires `CLOUDFLARE_API_TOKEN` with permissions:
- `Account -> Workers R2 Storage -> Edit`
- `Zone -> DNS -> Edit` (on `nixpm.org`)
- `Zone -> Cache Rules -> Edit` (on `nixpm.org`)

```bash
cd infra/r2-cache
export CLOUDFLARE_API_TOKEN="<your-cloudflare-api-token>"
tofu init
tofu apply -var="cloudflare_account_id=<your-cf-account-id>"
```

### 3. Create Scoped R2 API Token (for CI Uploads)
In Cloudflare Dashboard → **R2 → Manage R2 API Tokens → Create API Token**:
- Permissions: **Object Read & Write**
- Specify bucket: **`nixpm-cache-prod` only**

Copy the generated **Access Key ID** and **Secret Access Key**.

### 4. Bootstrap `/nix-cache-info`
```bash
CF_ACCOUNT_ID="<your-cf-account-id>" \
AWS_ACCESS_KEY_ID="<r2-access-key>" \
AWS_SECRET_ACCESS_KEY="<r2-secret-key>" \
  ./bootstrap.sh
```

### 5. Publish the Public Key & Configure GitHub Actions Secrets
1. Put the contents of `cache.nixpm.org-1.pub` into:
   - `registry/meta.json` (`cache.trustedPublicKeys`)
   - `registry/flake.nix` (`nixConfig.extra-trusted-public-keys`)
   - `internal/nix/runner.go` (`DefaultPublicCacheKey`)
2. Add protected repository secrets to **`nixpm/registry`**:
   - `CF_ACCOUNT_ID`
   - `R2_ACCESS_KEY_ID`
   - `R2_SECRET_ACCESS_KEY`
   - `NIXPM_CACHE_SIGNING_KEY` (contents of `cache.nixpm.org-1.sec`)

### 6. Client Setup
`nixpm` automatically includes `https://cache.nixpm.org` by default (opt-out via `NIXPM_NO_PUBLIC_CACHE=1` or `[cache] use_public_cache = false` in `nixpm.toml`).
On multi-user Nix installations (NixOS / Determinate Nix / macOS daemon), run:
```bash
nixpm cache setup
```
to configure `nix-daemon` trust for `cache.nixpm.org-1`, then verify with `nixpm doctor`.
