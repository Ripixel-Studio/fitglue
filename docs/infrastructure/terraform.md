# Terraform Infrastructure

FitGlue runs on the Jarvis box (systemd user units, SQLite for documents and
the message queue — `docs/guides/box-deploy.md`). Terraform manages only what is
still in GCP project `fitglue-server-prod`: two GCS buckets, the box's service
account, DNS for `fitglue.tech`, Firebase Hosting and the APIs those need.

Cloud Run, Pub/Sub, Firestore, Secret Manager, Cloud Scheduler, Artifact
Registry and the per-service accounts were torn down in F4 (2026-12-12, #139
plus hand deletions); see the CHANGELOG and `~/jarvis-memory/decisions.md`.

## Applying

There is one environment, `prod`. Nothing applies on merge: run it by hand from
the box with James's Application Default Credentials
(`gcloud auth application-default login` as James, not the `fitglue-box` key,
which can only write objects in two buckets).

```bash
cd terraform
terraform init -backend-config=envs/prod.backend.tfvars
terraform plan  -var-file=envs/prod.tfvars -out=plan.tfplan
terraform apply plan.tfplan
```

State is remote, in `gs://fitglue-server-prod-terraform-state` (prefix
`terraform/state`, `backend.tf`).

## What it manages

| File | Resources |
|------|-----------|
| `storage.tf` | `{project}-artifacts` (FIT files, enriched events, activity records; `payloads/` pruned after 30 days) and `{project}-showcase-assets` (public images behind `assets.fitglue.tech`) |
| `iam.tf` | `fitglue-box` service account with `storage.objectAdmin` on those two buckets only; `circleci-web-deployer` grants for the `fitglue.tech` Firebase Hosting redirect site |
| `dns.tf` | Cloud DNS zone `fitglue.tech`, Firebase Hosting A/TXT records, `assets` CNAME, DMARC |
| `firebase.tf` | Firebase web app, the default hosting site and custom domain, the `assets` hosting site that 301s to the showcase-assets bucket |
| `apis.tf` | `iam`, `dns`, `health` (Google Health API) — `disable_on_destroy = false` |
| `main.tf`, `versions.tf`, `variables.tf`, `outputs.tf`, `backend.tf` | providers, inputs (`envs/prod.tfvars`), outputs, state backend |

### `fitglue-box` — the box's identity

All the services use `GOOGLE_APPLICATION_CREDENTIALS` pointing at the
`fitglue-box` key on the box (chmod 600; never in state or CI). Its only grants
are `roles/storage.objectAdmin` on the artifacts and showcase-assets buckets.
Signed GCS URLs are signed locally with the key, so no token-creator role.
Its email is the `fitglue_box_sa_email` output.

Rotate the key (the old one keeps working until deleted):

```bash
gcloud iam service-accounts keys create <new key path> \
  --iam-account fitglue-box@fitglue-server-prod.iam.gserviceaccount.com \
  --project fitglue-server-prod
gcloud iam service-accounts keys delete <old key id> \
  --iam-account fitglue-box@fitglue-server-prod.iam.gserviceaccount.com
```

## Related Documentation

- [CI/CD](cicd.md)
- [Box deploy](../guides/box-deploy.md)
