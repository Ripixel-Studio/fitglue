# Running FitGlue on the box

FitGlue runs only on the Jarvis box: six systemd **user** units running static
binaries, with every document and every message between services in one SQLite
file on the box (see "The on-box document store" and "The on-box queue" below).
The only things left in Google Cloud are two GCS buckets, the `fitglue-box`
service account that writes to them, DNS and Firebase Hosting for
`fitglue.tech` ("What is still cloud"). The Cloud Run deployment was cut over
in F3.4 (`docs/guides/box-cutover.md`, history) and torn down in F4 (2026-12-12).

```
internet ── Tailscale Funnel (443, F3.3) ── Caddy 127.0.0.1:8100 ──┐
                                                                   │  /fg/webhook/*          → 8101 api-webhook
                                                                   │  /fg/oauth/*            → 8102 api-client
                                                                   ▼
          api-webhook 8101 ─┐
          api-client  8102 ─┘─ gRPC over loopback ─► user 8103, pipeline 8104, activity 8105
                                                     destination 8106 ─► user, activity
                                                            │
             SQLite ~/.local/share/fitglue/fitglue.db (docs table + queue, on box)
                                   GCS (still Google Cloud)
```

Nothing listens on anything but `127.0.0.1`. The only way in from outside is
Caddy, and Caddy only forwards `/fg/*`.

## Ports

Fixed; Caddy and the units' `*_SERVICE_URL` settings depend on them.

| Port | Unit | Speaks | Calls |
|---|---|---|---|
| 8101 | `fitglue-api-webhook` | HTTP | user, pipeline, activity |
| 8102 | `fitglue-api-client` | HTTP (bearer token) | user, pipeline, activity |
| 8103 | `fitglue-user` | gRPC | — |
| 8104 | `fitglue-pipeline` | gRPC + HTTP (`/internal/parkrun-*`, `/health`); queue consumer | user |
| 8105 | `fitglue-activity` | gRPC + HTTP (`/health`); queue consumer | — (POSTs `SITE_EXPORT_HOOK_URL` on the box after site exports) |
| 8106 | `fitglue-destination` | HTTP (`/health`); queue consumer | user, activity |

gRPC between services is plaintext on loopback (`infra.GRPCDial` strips the
`http://` and dials insecure); the trust boundary is the loopback interface.

## Files

| Path | What |
|---|---|
| `deploy/box/fitglue-<svc>.service` | one user unit per service: `ExecStart=%h/work/fitglue-server/bin/<svc>`, fixed non-secret env, journald, `Restart=on-failure` |
| `deploy/box/fitglue.target` | wants the six services and the four timers; `start`/`stop` it to move them together |
| `deploy/box/fitglue-roundup-{weekly,monthly,yearly}.timer` (+ `.service`) | the roundup triggers (were Cloud Scheduler jobs): each runs `bin/fitgluectl trigger roundup …` |
| `deploy/box/fitglue-snapshot.timer` (+ `.service`) | 03:00 `fitgluectl snapshot` of the SQLite file for the backup |
| `deploy/box/install.sh` | symlinks the units into `~/.config/systemd/user/`, `daemon-reload`, enables the target (`--no-enable` to skip) |
| `deploy/box/fitglue.env.example` | every key `~/.jarvis/fitglue.env` must hold, with comments, no values |
| `deploy/box/caddy/`, `deploy/box/fitglue-caddy.service`, `deploy/box/funnel.md` | the ingress (F3.3, `docs/guides/box-ingress.md`); separate lifecycle, not part of `fitglue.target` |
| `~/.jarvis/fitglue.env` | secrets + per-box values, written by F3.5, `chmod 600` — [`box-secrets.md`](box-secrets.md) |
| `deploy/box/env-check.sh` | compares the file with the example, names only; exit 1 on a missing/empty required key |
| `~/.jarvis/fitglue-box-sa.json` | the `fitglue-box` service-account key from F3.2 (`GOOGLE_APPLICATION_CREDENTIALS`) |
| `bin/` | output of `make build-box`; gitignored |

The units are symlinks into the checkout, so a `git pull` changes them in
place; `make deploy-box` runs `daemon-reload` for that reason. systemd calls
such units *linked*, and `systemctl --user disable` on a linked unit deletes
the symlink itself, not just the `default.target.wants` entry — re-run
`install.sh` (with `--no-enable` if that was the intent) to get it back.
`fitglue-caddy.service` (F3.3) lives alongside these but is not part of
`fitglue.target` or `make deploy-box`.

## Environment: what lives where

**In the unit file** (non-secret, fixed by the deployment, same on every
box): `PORT`, `SERVICE_NAME` (Sentry server name),
`*_SERVICE_URL=http://127.0.0.1:<port>` for the services it calls,
`PROJECT_ID` and `GOOGLE_CLOUD_PROJECT` (`fitglue-server-prod`),
`ENVIRONMENT=prod`, `LOG_LEVEL=info`, `GOOGLE_APPLICATION_CREDENTIALS`, and
per service:

| Unit | Extra |
|---|---|
| pipeline | `ARTIFACT_BUCKET`, `GCS_ARTIFACT_BUCKET` = `fitglue-server-prod-artifacts`; `SHOWCASE_ASSETS_BUCKET` = `fitglue-server-prod-showcase-assets`; `ASSETS_BASE_URL=https://assets.fitglue.tech` |
| activity | `ARTIFACT_BUCKET`, `SHOWCASE_ASSETS_BUCKET`, `SITE_EXPORT_SLUG=james` |
| destination | `GCS_ARTIFACT_BUCKET`, `SHOWCASE_ASSETS_BUCKET` |

**In `~/.jarvis/fitglue.env`** (`EnvironmentFile=`, loaded by every unit; a
key set there overrides the unit): `FITGLUE_API_TOKEN`, `FITGLUE_OWNER_UID`,
`OAUTH_STATE_SECRET`, `FITGLUE_PUBLIC_BASE_URL` (`API_URL` is the legacy
fallback), `SITE_EXPORT_HOOK_URL` (+ optional `SITE_EXPORT_BUCKET`,
`SITE_EXPORT_DISABLED`), the provider
client pairs (`STRAVA_*`, `FITBIT_*` incl. `FITBIT_OAUTH_CLIENT_SECRET` and
`FITBIT_SUBSCRIBER_VERIFICATION_TOKEN`, `TRAININGPEAKS_*`, `GITHUB_*` incl.
`GITHUB_WEBHOOK_SECRET`, `SPOTIFY_*`), `SENTRY_DSN`, and the optional
`PARKRUN_FETCHER_URL`, `SENTRY_RELEASE`. The example file has the comments;
where each value came from, how to rotate one and the OAuth callback base are
in [`box-secrets.md`](box-secrets.md). `deploy/box/env-check.sh` reports what
is missing (names only). The deployment keys the units fix are repeated in the
file so a shell running `fitgluectl` can source it; keep the two in step.

The file is in systemd's format, not shell: no inline comments, no `export`.

## Build, deploy, status, logs

Always from `~/work/fitglue-server` on `main` — that is the path the units'
`ExecStart` points at.

```bash
make build-box     # CGO_ENABLED=0 GOOS=linux GOARCH=amd64, -trimpath -s -w → bin/
make deploy-box    # build-box; systemctl --user daemon-reload; restart the
                   # fitglue-*.service units that are *active*
make status-box    # systemctl --user list-units fitglue.target fitglue-*.service

deploy/box/install.sh                  # first time on a box; enables fitglue.target
systemctl --user start fitglue.target  # everything up
systemctl --user stop fitglue.target   # everything down
systemctl --user reload fitglue-caddy  # after a Caddyfile change (deploy-box does not touch Caddy)

journalctl --user -u fitglue-pipeline -f            # one service
journalctl --user -u 'fitglue-*' --since -1h        # all of them
journalctl --user -u fitglue-api-client -p warning  # warnings and worse
```

`make deploy-box` restarts only units that are running; it never starts a
stopped one.

`loginctl show-user jarvis -p Linger` is `yes`, so the user manager and these
units survive logout and come back after a reboot once `fitglue.target` is
enabled.

## The on-box document store (replaced Cloud Firestore, 2026-11-18)

Every document now lives in the `docs` table of the same SQLite file as the
queue (`FITGLUE_DB`). `pkg/docstore` keeps Firestore's model (collections,
documents, sub-collections, field maps) and the slice of the Firestore Go API
FitGlue used, under the same names, so each store moved over by changing its
import to `firestore "github.com/fitglue/server/src/go/pkg/docstore"`.

- **One row per document:** `path` (`users/{uid}/pipeline_runs/{id}`),
  `parent` (its collection path), the fields as JSON (times as `{"$t":…}`,
  bytes as `{"$b":…}`; `Data()` gives back int64/float64/time.Time/[]byte as
  Firestore did), create and update times.
- **Behaviour kept from Firestore:** Get of a missing document is a gRPC
  `NotFound`; Set replaces unless `MergeAll`; Update fails on a missing
  document and takes dotted paths; `Delete` as a value removes a field; a
  query skips documents missing a field it filters or orders on;
  `CollectionGroup`, `StartAfter`, counts and transactions work.
- **Queries filter in Go** after reading one collection's rows: one user,
  a few thousand documents.
- **Switch-over (history):** a one-off copy from Cloud Firestore filled the
  table on 2026-11-18. The copy command and Cloud Firestore itself went in F4
  (2026-12-12); a final export is archived on the box.
- **Backup:** `fitglue-snapshot.timer` (03:00) runs `fitgluectl snapshot`
  (`VACUUM INTO`) to `~/.jarvis/fitglue-snapshot/fitglue.db`, which the
  03:30 restic backup of `~/.jarvis` takes. Restore = stop `fitglue.target`,
  copy the snapshot over `FITGLUE_DB`, delete the `-wal`/`-shm` files, start.
- **There is no other live copy:** the snapshot is the backup.

## The on-box queue (replaced Cloud Pub/Sub, 2026-11-18)

Each message between services goes into
the `queue_messages` table of one SQLite file,
`~/.local/share/fitglue/fitglue.db` (`FITGLUE_DB`, set in each unit; WAL
mode, pure-Go driver, so `make build-box` stays static). The consuming
service delivers it in-process to its handler, wrapped in the Pub/Sub push
envelope the handlers were written for
(`pkg/infrastructure/localqueue`):

| Topic | Consumer (in-process) | Handler | Backoff | Dead after |
|---|---|---|---|---|
| `topic-raw-activity` | pipeline | splitter (`SplitByPipeline`) | 10 s → 10 min | 150 |
| `topic-pipeline-activity` | pipeline | enricher (`EnrichActivityHTTP`) | 30 s → 10 min | 5 |
| `topic-enrichment-lag` | pipeline | enricher (`EnrichActivityHTTP`) | 60 s → 10 min | 100 |
| `topic-enriched-activity` | pipeline | router (`RouteActivity`) | 10 s → 10 min | 150 |
| `topic-destination-upload` | destination | `UploadExecutor.HandlePubSubPush` | 10 s → 10 min | 150 |
| `topic-roundup-trigger` | activity | `HandleRoundupTrigger` | 60 s → 10 min | 150 |

The backoffs and dead-letter counts are the retry and dead-letter policies the
Cloud Pub/Sub subscriptions had. Where a subscription had no dead-letter policy,
150 attempts (about a day at the 10-minute cap) stands in for Pub/Sub's retention.

- **Ack/nack:** a 2xx response deletes the row. Anything else, or a panic,
  schedules a redelivery with doubling backoff. At the limit the row is kept
  with `dead_at` set rather than dropped.
- **Lease:** a delivery is leased for 10 minutes (the ack deadline). When a
  service starts, it releases the leases on its own topics, so a deploy or a
  crash redelivers at once.
- **Topics nobody consumes** (`topic-fitbit-updates`, `topic-job-upload-strava`)
  are dropped at publish, as Pub/Sub did with no subscription.
- **Latency:** an idle worker polls once a second. A publish from the same
  process wakes it at once.
- **Publishers:** api-webhook, api-client, pipeline, activity and destination,
  plus `fitgluectl trigger`/`reconcile --apply` and `showcase-reboost`.
  `fitgluectl` uses the same default path, so a shell needs nothing extra.

```bash
bin/fitgluectl queue              # per topic: ready, waiting (backing off), in flight, dead, oldest
bin/fitgluectl queue --dead       # dead letters, newest first, with the last error
bin/fitgluectl queue retry <id>   # put one back, due now, attempts reset
```

The queue table holds only messages in flight, so it is close to empty most
of the time; the documents in the same file are what the snapshot protects.

## Internal endpoints

The pipeline's `/internal/parkrun-*` endpoints verify the box parkrun agent's
Google identity token against `https://<Host header>`. The agent calls
`http://127.0.0.1:8104` directly and mints its token for audience
`https://127.0.0.1:8104` (`parkrun_agent.py`). Caddy does not route them.

## What is still cloud

- **GCS** — `fitglue-server-prod-artifacts` (FIT files, payloads, activity
  records), `fitglue-server-prod-showcase-assets` (images; served as
  `https://assets.fitglue.tech` through a Firebase Hosting redirect).
- **DNS and Firebase Hosting** for `fitglue.tech`.
- **Google Health API** OAuth client (project `fitglue-server-prod`).

All of it is in `terraform/`, applied by hand from the box with James's ADC
(`docs/infrastructure/terraform.md`). The services' identity is the
`fitglue-box` service-account key at `~/.jarvis/fitglue-box-sa.json`:
`storage.objectAdmin` on the two buckets, nothing else.

Gone in F4 (2026-12-12): Cloud Run, Pub/Sub, Firestore, Secret Manager, Cloud
Scheduler, Artifact Registry, the per-service accounts and the CircleCI deploy.

## Smoke test

`user` and `api-client` only read:

```bash
curl -s -H "Authorization: Bearer $(grep ^FITGLUE_API_TOKEN= ~/.jarvis/fitglue.env | cut -d= -f2-)" \
  http://127.0.0.1:8102/api/v2/users/me
for p in 8104 8105 8106; do curl -s -o /dev/null -w "$p %{http_code}\n" http://127.0.0.1:$p/health; done
```
