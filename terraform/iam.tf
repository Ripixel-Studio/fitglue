# circleci-web-deployer is fitglue-web's CI identity: it still deploys the
# fitglue.tech Firebase Hosting redirect site (and, until F4.3 folds that into
# this repo and archives fitglue-web, the Firestore rules — the database itself
# was deleted at the F4 teardown, so that step now needs F4.3 first).

# Service Usage Consumer - allows Firebase CLI to check API enablement status during deploy
resource "google_project_iam_member" "web_deployer_service_usage_consumer" {
  project = var.project_id
  role    = "roles/serviceusage.serviceUsageConsumer"
  member  = "serviceAccount:circleci-web-deployer@${var.project_id}.iam.gserviceaccount.com"
}

# Firebase Rules Admin - allows Firebase CLI to validate and deploy Firestore rules
resource "google_project_iam_member" "web_deployer_firebase_rules_admin" {
  project = var.project_id
  role    = "roles/firebaserules.admin"
  member  = "serviceAccount:circleci-web-deployer@${var.project_id}.iam.gserviceaccount.com"
}

# ──────────────────────────────────────────────────────────────────────────────
# fitglue-box — the one identity the FitGlue services use on the Jarvis box
# (personal-fitglue.md F3.2). Its key lives at ~/.jarvis/fitglue-box-sa.json on
# the box (chmod 600), never in state or CI.
#
# Since the F4 teardown (2026-12-12) it holds only storage.objectAdmin on the
# two buckets the box still uses: artifacts (FIT files, payloads, activity
# records) and showcase-assets (public images behind assets.fitglue.tech).
# Signed GCS URLs are signed locally with the key's private key, so no token
# creator role. Firestore, Pub/Sub, Cloud Run and Vertex are gone, and with
# them datastore.user, pubsub.publisher/subscriber, run.invoker and
# aiplatform.user.
# ──────────────────────────────────────────────────────────────────────────────

resource "google_service_account" "fitglue_box" {
  account_id   = "fitglue-box"
  display_name = "FitGlue services on the Jarvis box"
}

resource "google_storage_bucket_iam_member" "fitglue_box_artifacts" {
  bucket = google_storage_bucket.artifacts_bucket.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.fitglue_box.email}"
}

resource "google_storage_bucket_iam_member" "fitglue_box_showcase_assets" {
  bucket = google_storage_bucket.showcase_assets_bucket.name
  role   = "roles/storage.objectAdmin"
  member = "serviceAccount:${google_service_account.fitglue_box.email}"
}
