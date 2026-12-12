# APIs the remaining cloud footprint needs (F4.2). disable_on_destroy is false,
# so dropping one from this list only stops terraform managing it; the APIs the
# Cloud Run era used (run, pubsub, firestore, secretmanager, artifactregistry,
# cloudbuild, cloudfunctions, cloudscheduler, cloudtasks, eventarc) were
# disabled by hand at the F4 teardown on 2026-12-12.
resource "google_project_service" "apis" {
  for_each = toset([
    "iam.googleapis.com",
    "dns.googleapis.com",
    # Google Health API: heart rate, sleep, body, food (replaces the Fitbit Web API).
    "health.googleapis.com",
  ])

  project = var.project_id
  service = each.key

  disable_on_destroy = false
}
