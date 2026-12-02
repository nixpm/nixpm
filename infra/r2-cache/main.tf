terraform {
  required_version = ">= 1.6.0"
  required_providers {
    cloudflare = {
      source  = "cloudflare/cloudflare"
      version = "~> 4.49"
    }
  }
}

provider "cloudflare" {
  # Reads CLOUDFLARE_API_TOKEN from the environment.
}

data "cloudflare_zone" "nixpm" {
  name = var.zone_name
}

# 1. Private-write, public-CDN-read R2 bucket backing https://cache.nixpm.org
resource "cloudflare_r2_bucket" "cache" {
  account_id = var.cloudflare_account_id
  name       = var.bucket_name
  location   = var.r2_location
}

# 2. Zero-code R2 Public Custom Domain attached directly to cache.nixpm.org
#    Automatically configures DNS + TLS and serves GET/HEAD read-only via Cloudflare CDN.
resource "cloudflare_r2_custom_domain" "cache" {
  account_id  = var.cloudflare_account_id
  bucket_name = cloudflare_r2_bucket.cache.name
  domain      = var.cache_domain
  zone_id     = data.cloudflare_zone.nixpm.id
  enabled     = true
  min_tls     = "1.2"
}

# 3. Declarative Cloudflare Cache Rules on cache.nixpm.org (zero Worker code):
#    - /nar/*          -> immutable content-addressed NAR blobs, edge TTL 1 year
#    - /*.narinfo      -> 200 cached 24h; 404 cached 30s (fast visibility for new pushes)
#    - /nix-cache-info -> cached 1h
resource "cloudflare_ruleset" "cache_rules" {
  zone_id     = data.cloudflare_zone.nixpm.id
  name        = "nixpm public binary cache rules"
  description = "Edge caching rules for the R2-backed Nix binary cache at ${var.cache_domain}"
  kind        = "zone"
  phase       = "http_request_cache_settings"

  rules {
    action      = "set_cache_settings"
    description = "Cache immutable content-addressed Nix NAR blobs for 1 year"
    enabled     = true
    expression  = "(http.host eq \"${var.cache_domain}\" and starts_with(http.request.uri.path, \"/nar/\"))"

    action_parameters {
      cache = true
      edge_ttl {
        mode    = "override_origin"
        default = 31536000
        status_code_ttl {
          status_code = 404
          value       = 30
        }
      }
      browser_ttl {
        mode    = "override_origin"
        default = 31536000
      }
    }
  }

  rules {
    action      = "set_cache_settings"
    description = "Cache signed Nix .narinfo metadata (24h hit, 30s miss)"
    enabled     = true
    expression  = "(http.host eq \"${var.cache_domain}\" and ends_with(http.request.uri.path, \".narinfo\"))"

    action_parameters {
      cache = true
      edge_ttl {
        mode    = "override_origin"
        default = 86400
        status_code_ttl {
          status_code = 404
          value       = 30
        }
      }
      browser_ttl {
        mode    = "override_origin"
        default = 3600
      }
    }
  }

  rules {
    action      = "set_cache_settings"
    description = "Cache /nix-cache-info for 1 hour"
    enabled     = true
    expression  = "(http.host eq \"${var.cache_domain}\" and http.request.uri.path eq \"/nix-cache-info\")"

    action_parameters {
      cache = true
      edge_ttl {
        mode    = "override_origin"
        default = 3600
      }
      browser_ttl {
        mode    = "override_origin"
        default = 3600
      }
    }
  }
}
