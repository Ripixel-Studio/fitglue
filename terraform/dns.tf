locals {
  # Prod gets the root domain, others get subdomains
  dns_zone_name = var.environment == "prod" ? "fitglue-tech" : "${var.environment}-fitglue-tech"
  dns_name      = var.environment == "prod" ? "fitglue.tech." : "${var.environment}.fitglue.tech."

  # Base URL for OAuth redirects
  base_url = var.environment == "prod" ? "https://fitglue.tech" : "https://${var.environment}.fitglue.tech"
}

resource "google_dns_managed_zone" "main" {
  name        = local.dns_zone_name
  dns_name    = local.dns_name
  description = "Managed zone for ${local.dns_name}"
  visibility  = "public"

  labels = {
    managed-by  = "terraform"
    environment = var.environment
  }

  depends_on = [
    google_project_service.apis
  ]
}



# Firebase Hosting Custom Domain
# Note: Firebase will provide DNS instructions after creation
# The custom domain resource will output the required DNS records
resource "google_firebase_hosting_custom_domain" "main" {
  provider      = google-beta
  project       = var.project_id
  site_id       = var.project_id
  custom_domain = var.domain_name

  # Don't wait for DNS verification in Terraform
  # We'll configure DNS manually based on Firebase's instructions
  wait_dns_verification = false

  depends_on = [
    google_dns_managed_zone.main
  ]
}
# DNS Records for Firebase Hosting
# All environments are zone apexes, so they must use A records (not CNAME)

# A record for Firebase Hosting (all environments)
resource "google_dns_record_set" "firebase_a" {
  managed_zone = google_dns_managed_zone.main.name
  name         = "${var.domain_name}."
  type         = "A"
  ttl          = 300
  rrdatas      = ["199.36.158.100"]
}

# TXT records for domain verification + email authentication (all environments)
# Cloud DNS requires a single record set per name+type, so SPF must be merged here
resource "google_dns_record_set" "firebase_txt" {
  managed_zone = google_dns_managed_zone.main.name
  name         = "${var.domain_name}."
  type         = "TXT"
  ttl          = 300
  rrdatas = [
    "\"hosting-site=${var.project_id}\"",
    "\"v=spf1 include:_spf.google.com ~all\"",
  ]
}

# Assets subdomain - CNAME to the Firebase Hosting assets site, which 301s
# every path to the public showcase-assets GCS bucket (see firebase.tf).
# Firebase requires the CNAME (not a bare A record) to prove domain
# ownership before it will issue the managed cert.
# Domain pattern: dev -> assets.dev.fitglue.tech, test -> assets.test.fitglue.tech, prod -> assets.fitglue.tech
resource "google_dns_record_set" "assets_cname" {
  managed_zone = google_dns_managed_zone.main.name
  name         = var.environment == "prod" ? "assets.fitglue.tech." : "assets.${var.domain_name}."
  type         = "CNAME"
  ttl          = 300
  rrdatas      = ["${google_firebase_hosting_site.assets.site_id}.web.app."]
}

# DMARC record for email authentication
resource "google_dns_record_set" "dmarc" {
  managed_zone = google_dns_managed_zone.main.name
  name         = "_dmarc.${var.domain_name}."
  type         = "TXT"
  ttl          = 300
  rrdatas      = ["\"v=DMARC1; p=none; rua=mailto:system@fitglue.tech\""]
}

