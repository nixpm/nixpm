variable "cloudflare_account_id" {
  type        = string
  description = "Cloudflare Account ID owning the R2 bucket"
}

variable "zone_name" {
  type        = string
  description = "Cloudflare DNS zone name"
  default     = "nixpm.org"
}

variable "cache_domain" {
  type        = string
  description = "Public hostname for the Nix binary cache"
  default     = "cache.nixpm.org"
}

variable "bucket_name" {
  type        = string
  description = "Cloudflare R2 bucket name"
  default     = "nixpm-cache-prod"
}

variable "r2_location" {
  type        = string
  description = "R2 bucket location hint (WNAM, ENAM, WEUR, EEUR, APAC, OC)"
  default     = "ENAM"
}
