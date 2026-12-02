output "public_cache_url" {
  value       = "https://${var.cache_domain}"
  description = "Public Nix substituter URL for nixpm users"
}

output "r2_bucket_name" {
  value       = cloudflare_r2_bucket.cache.name
  description = "Cloudflare R2 bucket name"
}

output "r2_s3_endpoint" {
  value       = "https://${var.cloudflare_account_id}.r2.cloudflarestorage.com"
  description = "S3-compatible endpoint used by CI builders to upload signed NARs"
}

output "nix_s3_write_uri" {
  value       = "s3://${cloudflare_r2_bucket.cache.name}?endpoint=https://${var.cloudflare_account_id}.r2.cloudflarestorage.com&region=auto&compression=zstd&compression-level=9&parallel-compression=true&write-nar-listing=1&ls-compression=br"
  description = "Full Nix s3:// store URI for CI uploads (requires scoped R2 AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY)"
}
