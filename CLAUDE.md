# FitGlue Server

Go backend — 6 services communicating via gRPC, running as systemd user units on the Jarvis box (`make deploy-box`). Only GCS, DNS and Firebase Hosting remain in Google Cloud.

## Stack

| Concern | Technology |
|---------|-----------|
| Language | Go 1.25.5 |
| HTTP | go-chi/v5 |
| RPC | gRPC + Protocol Buffers 3 |
| Database | Firestore-shaped document store in the on-box SQLite file (`pkg/docstore`, `docs` table in `FITGLUE_DB`; was Cloud Firestore) |
| Messaging | On-box SQLite queue (`pkg/infrastructure/localqueue`, `FITGLUE_DB`), consumed in-process (was Cloud Pub/Sub) |
| File storage | Google Cloud Storage |
| Auth | Static bearer token (`FITGLUE_API_TOKEN`); one user (`FITGLUE_OWNER_UID`) |
| AI | Claude via the box CLI (`pkg/claude`) |
| FIT files | muktihari/fit |
| Error tracking | Sentry — optional, one `SENTRY_DSN` for all services; unset means no-op |
| Deploy | Static binaries + systemd user units on the box (`deploy/box/`); Docker only for `make local` |
| Infra | Terraform (GCS buckets, `fitglue-box` SA, DNS, Firebase Hosting), applied by hand from the box |
| Node (tooling) | 22+ (proto generation, integration tests) |

## Key Commands

```bash
make setup              # Go mod download + npm install (run once)
make generate           # Regenerate protos (Go stubs + TS types + OpenAPI specs)
make build              # Compile all 7 services + CLI tools
make test               # Unit tests (go test -short ./...)
make lint               # gofmt check + go vet (excludes generated integrations/)
make preflight          # Full CI mirror: proto lint → generate → build → lint → test → coverage
make local              # docker-compose up --build (all 7 services)
make local-down         # docker-compose down
make integration        # Jest integration tests against local stack
make test-coverage      # Enforce per-package coverage thresholds

# Plugin scaffolding
make plugin-source name=<name>        # Scaffold new webhook source provider
make plugin-enricher name=<name>      # Scaffold new enricher step
make plugin-destination name=<name>   # Scaffold new destination uploader

# Single-user bootstrap (no sign-up path exists; run once, idempotent)
make bootstrap-owner UID=<owner uid> EMAIL=<email> [DISPLAY_NAME=...]

# Connect sources from the box (the web app's connect flow, as a CLI)
bin/fitgluectl connect googlehealth|strava|github|spotify  # prints the authorise URL; approve in any browser (fitbit: legacy, off 2 Nov 2026)
bin/fitgluectl connect hevy --api-key-stdin             # stores the key, prints the webhook ingress key once
bin/fitgluectl connect intervals --api-key-stdin --athlete-id i12345
bin/fitgluectl hevy-webhook [--apply] [--url U]          # where Hevy delivers workouts; --apply points it at the box with a fresh
                                                        # ingress key (unit fitglue-hevy-webhook.service has the env)
bin/fitgluectl connections [--json]                     # what is connected, token expiry
bin/fitgluectl fix-activity --id <showcase id> --type RUN [--distance-m M] [--calories-kcal K] [--apply]
                                                        # correct a mislabelled activity + everything derived (entry, totals,
                                                        # roundups, site export); distance defaults to the source's recorded set
bin/fitgluectl fix-activity --scan                      # list runs stored as strength sessions (read-only)
bin/fitgluectl regen-roundup-stories [--key K | --kind week|month|year | --since 2026-01-01] [--force] [--apply]
                                                        # rewrite roundup stories through Claude in his voice; dry run prints
                                                        # counts, a cost estimate and 3 old/new samples; skips stories already
                                                        # stamped ai_summary_model=claude-sonnet, so re-runs resume
bin/fitgluectl regen-activity-summaries [--id ID | --since 2026-01-01] [--limit N] [--force] [--apply]
                                                        # rewrite every site activity's AI summary through the enricher's own
                                                        # path (ai_companion.Summarize); site copy only, never Strava; skips
                                                        # summaries stamped aiSummary.model=claude-sonnet-observer
bin/fitgluectl backfill-photos [--since 2025-01-01] [--until 2025-12-31] [--id X] [--apply]
                                                        # copy his Strava photos (read only) onto showcased activities with
                                                        # none: resized into showcase-assets, set on showcase + entry, roundup
                                                        # mosaics refreshed (stories untouched), site re-exported + rebuild
                                                        # signalled. Graphics (Hevy cards, watch screenshots, app cards) are
                                                        # skipped. State: ~/.local/state/fitgluectl/backfill-photos.json.
bin/fitgluectl backfill-photos --prune [--drop-url U,...] [--apply]
                                                        # remove graphics it imported earlier (and any --drop-url) from showcase
                                                        # + entry, refresh roundup mosaics, re-export; his own uploads untouched
bin/fitgluectl queue [--dead] [--json] | queue retry <id>  # the on-box message queue: counts per topic, dead letters
bin/fitgluectl snapshot --out PATH                      # VACUUM INTO copy of the SQLite file (fitglue-snapshot.timer, 03:00)
bin/fitgluectl health-check                             # sleep/body/nutrition routes vs Google Health: counts + dates only
bin/fitgluectl reconcile [--since 14d] [--apply] [--json] # three-way check Hevy × FitGlue × Strava, one row per session;
                                                        # --apply replays missed ingests (same event as the webhook) and
                                                        # reposts missing Strava uploads; duplicates/deletions are reported
                                                        # only. State: ~/.local/state/fitgluectl/reconcile-state.json.
                                                        # Daily: jarvis-reconcile.timer (jarvis repo).

# Box deploy (systemd user units on Jarvis; docs/guides/box-deploy.md)
make build-box          # static linux/amd64 binaries for the 7 services + fitgluectl, bootstrap-owner → bin/
make deploy-box         # build-box, daemon-reload, restart the fitglue-*.service units that are active
make status-box         # systemctl --user list-units fitglue.target fitglue-*.service
make deploy-hosting     # fitglue.tech (Firebase Hosting: showcase redirects + legal pages) from
                        # deploy/hosting/ with the box's ADC; CHANNEL=<name> for a preview

# Integration tests against deployed envs
npm run test:dev        # Against dev environment
npm run test:test       # Against test environment
```

## Service Architecture

6 services, each a systemd user unit on loopback (ports 8101–8106). **2 HTTP gateways** (public via Caddy/Funnel: webhooks and OAuth callbacks only) + **4 domain services** (private).

```
Internet
    │
    ├── api-client   (HTTP, static bearer)   → user, pipeline, activity
    └── api-webhook  (HTTP, HMAC/OAuth)       → pipeline (via the queue)
                                                user (resolve integration)
Queue (SQLite on the box, consumed in-process; was Cloud Pub/Sub)
    ├── topic-raw-activity       → pipeline service (splitter + enricher)
    ├── topic-pipeline-activity  → pipeline service (per-pipeline routing)
    ├── topic-enriched-activity  → destination service
    └── topic-destination-upload → destination service (upload jobs)

Domain Services (private):
    ├── user         (gRPC, port 50051) — profiles, integrations, OAuth tokens
    ├── pipeline     (gRPC, port 50053) — pipeline CRUD + enrichment orchestration
    ├── activity     (gRPC, port 50054) — activity CRUD, showcases, exports
    └── destination  (queue consumer)   — uploads to Strava, TrainingPeaks, Intervals, Hevy, Fitbit, etc.
```

## Directory Structure

```
server/
├── src/
│   ├── go/
│   │   ├── go.mod, go.sum          # Single root module (all services share it)
│   │   ├── services/               # One directory per service (one binary, one systemd unit)
│   │   │   ├── api-client/         # HTTP gateway (static bearer token, one user)
│   │   │   ├── api-webhook/        # HTTP gateway (HMAC/OAuth)
│   │   │   │   └── internal/webhook/sources/  # strava/, fitbit/, hevy/, intervals/, github/, parkrun/
│   │   │   ├── user/               # gRPC domain service
│   │   │   ├── pipeline/           # gRPC domain service + enrichment orchestration
│   │   │   ├── activity/           # gRPC domain service
│   │   │   └── destination/        # Pub/Sub domain service
│   │   │       └── internal/destination/uploaders/  # strava/, trainingpeaks/, intervals/, hevy/, fitbit/, googlesheets/, github/, showcase/
│   │   ├── internal/               # Shared domain logic (used by multiple services)
│   │   │   ├── user/               # User domain (profiles, integrations, Firestore store)
│   │   │   ├── pipeline/           # Pipeline orchestration + enrichers (45+ providers)
│   │   │   │   └── enricher/providers/   # One directory per enricher
│   │   │   ├── activity/           # Activity CRUD + showcases
│   │   │   ├── oauthflow/          # OAuth authorise URL + signed state (one impl for api-client and fitgluectl)
│   │   │   └── infra/              # Logger, Firestore client, gRPC helpers
│   │   ├── pkg/                    # Shared packages (exported)
│   │   │   ├── types/pb/           # Generated gRPC stubs — DO NOT EDIT manually
│   │   │   ├── bootstrap/          # Service init helpers (docstore, queue, GCS)
│   │   │   ├── domain/             # Domain models (activity, user, FIT parser/generator)
│   │   │   ├── integrations/       # Generated OpenAPI clients — DO NOT EDIT manually
│   │   │   ├── infrastructure/     # localqueue, Publisher interface + topic constants (pubsub/), storage
│   │   │   ├── sourceplugins/      # Historical activity sync providers (Fitbit, Hevy, Intervals, Strava)
│   │   │   ├── storage/            # Firestore client utilities
│   │   │   ├── errors/             # Error types + retryability
│   │   │   ├── loopprevention/     # Duplicate detection
│   │   │   ├── parkrun/            # Parkrun results parser
│   │   │   ├── pending_input/      # Pending user input models
│   │   │   └── testing/            # Test mocks
│   │   ├── cmd/                    # CLI tools (fitgluectl, fit-gen, fit-inspect, fit-combine, bootstrap-owner, etc.)
│   │   └── tests/e2e/              # Godog/Cucumber E2E tests
│   ├── proto/                      # Protocol Buffer definitions (source of truth)
│   │   ├── services/               # Service RPC definitions
│   │   ├── models/                 # Shared message types (activity, user, pipeline, plugin)
│   │   └── gateway/                # HTTP gateway API definitions
│   └── openapi/                    # Third-party OpenAPI specs (input for generating clients)
├── terraform/                      # GCP infrastructure as code
├── scripts/                        # Code gen, migrations, secret config, scaffolding
├── docs/                           # Architecture docs, guides, ADRs, API specs
│   └── api/gateway/                # Generated OpenAPI specs (output) — commit these
├── docker-compose.yaml             # Local dev stack (all 7 services)
├── Dockerfile                      # Multi-stage build (ARG SERVICE_NAME)
├── Makefile                        # All build/test/deploy automation
└── jest.config.js                  # Integration test config
```

## Code Generation Workflow

All generated files are committed. Run `make generate` after any proto or OpenAPI spec change.

```
src/proto/**/*.proto
    │
    ├── protoc → src/go/pkg/types/pb/**          (Go gRPC stubs)
    ├── ts-proto → ../web/src/types/pb/**        (TypeScript types for web)
    ├── buf → docs/api/gateway/*.openapi.yaml    (OpenAPI specs — consumed by web)
    └── oapi-codegen → src/go/pkg/integrations/ (Go clients for third-party APIs)

src/openapi/{provider}/swagger.json
    └── oapi-codegen → src/go/pkg/integrations/{provider}/client.gen.go
```

After `make generate`, if `../web` exists, web's protobuf types are also updated. Run `npm run gen-api` in `web/` to update the REST schema types.

## Plugin System

Three categories of plugins, each following the same provider interface pattern:

### Sources (webhook ingestion)
- Location: `services/api-webhook/internal/webhook/sources/{name}/`
- Interface: `SourceProvider`
- Registered in `services/api-webhook/main.go`
- Scaffold: `make plugin-source name=<name>`
- Current: strava, fitbit, hevy, intervals, github, parkrun

### Enrichers (pipeline steps)
- Location: `internal/pipeline/enricher/providers/{name}/`
- Interface: `EnricherProvider` (runs in sequence, can modify `StandardizedActivity`)
- Registered via `init()` in each provider package
- Scaffold: `make plugin-enricher name=<name>`
- 45+ enrichers: heart rate (Google Health; `fitbit-heart-rate`), Spotify, Weather, Parkrun Detector, Personal Records, AI Companion, etc.

### Destinations (uploaders)
- Location: `services/destination/internal/destination/uploaders/{name}/`
- Interface: uploader interface
- Registered in `services/destination/internal/destination/registry.go`
- Scaffold: `make plugin-destination name=<name>`
- Current: Strava, TrainingPeaks, Intervals.icu, Hevy, Fitbit, Google Sheets, GitHub, Showcase

## Data Flow

```
Webhook → api-webhook
    → verify signature (HMAC/OAuth per provider)
    → resolve user via UserService.GetIntegration()
    → fetch activity from source API
    → normalize to StandardizedActivity proto
    → publish to topic-raw-activity

topic-raw-activity → pipeline service (splitter)
    → look up user's pipelines from Firestore
    → publish one message per matching pipeline to topic-pipeline-activity

topic-pipeline-activity → pipeline service (enricher)
    → run enricher chain (sequential, each can modify StandardizedActivity)
    → publish to topic-enriched-activity

topic-enriched-activity → destination service
    → store activity in Firestore
    → upload to each configured destination
    → retry with exponential backoff on failure
```

## Document Schema (docs table, Firestore-shaped)

Collections follow a user-subcollection pattern:
```
users/{userId}/
    integrations/{provider}   — OAuth tokens, scopes, config
    pipelines/{pipelineId}    — Pipeline configs
    pipeline_runs/{runId}     — Execution history (7-day TTL)
    pending_inputs/{inputId}  — Paused pipeline prompts
    activities/{activityId}   — Synchronized activities
    api_keys/{keyId}          — API keys

showcased_activities/{id}     — Public showcase records
```

No ORM. Store files (e.g., `internal/user/firestore_store.go`) use `pkg/docstore`, imported as `firestore`: the Firestore Go API FitGlue uses, over the `docs` table of the box's SQLite file. Nothing talks to Cloud Firestore; `cloud.google.com/go/firestore` is imported only for the `firestorepb` value types. See `docs/guides/box-deploy.md` ("The on-box document store").

## Authentication

FitGlue is single-user. There are no accounts and no identity provider.

- **The owner's API (`api-client`)**: `Authorization: Bearer $FITGLUE_API_TOKEN`, compared in constant time in `services/api-client/internal/server/middleware.go`. Every authenticated request acts as `FITGLUE_OWNER_UID`; handlers read it from the `Principal` the middleware sets (`getUserToken(r).UID`), never from the request. Both env vars are required at startup. `GET /api/v2/health` and the OAuth callbacks are outside the authenticated group.
- **Webhooks**: Per-provider signature verification (HMAC, OAuth token, API key)
- **Service-to-service**: gRPC over loopback on the box — no auth between services
- **OAuth flows**: `fitgluectl connect <provider>` prints the authorise URL (`internal/oauthflow` signs the state with `OAUTH_STATE_SECRET`, callback base from `FITGLUE_PUBLIC_BASE_URL`, else `API_URL`); `api-client` serves the callback at `GET /api/v2/oauth/{provider}/callback` (legacy alias `/auth/{provider}/callback`), reachable without the bearer because the provider redirects the browser there, and stores tokens in the docs table under the owner's integrations. Hevy/Intervals are API keys, stored by the same CLI. See `docs/guides/connect-sources.md`.
- **Where the values live**: `~/.jarvis/fitglue.env` on the box (the only copy; Secret Manager went in F4). Local `make local` uses the defaults in `docker-compose.yaml`.

## Testing

```bash
make test               # Unit tests (fast, no external deps)
make test-coverage      # Unit tests with coverage enforcement
make test-integration   # Go integration tests (needs running services)
make test-e2e           # Godog BDD tests
npm run test:local      # Jest integration tests vs local docker-compose stack (suite currently empty)
npm run test:dev        # Jest integration tests vs dev deployment
```

Anything that calls the API in a test or script sends `Authorization: Bearer $FITGLUE_API_TOKEN` — the same value the `api-client` under test was started with.

- Unit tests: `*_test.go` throughout `internal/` and `pkg/`
- Integration tests: `TEST_ENVIRONMENT=local jest --testPathPatterns=local.test.ts`
- E2E: Godog/Cucumber at `src/go/tests/e2e/`

## Important Conventions

1. **Single root go.mod** — All services use `src/go/go.mod`. No per-service go.mod. Enforced by `make preflight`.
2. **IoC pattern** — Dependencies injected via constructor, no package-level globals.
3. **Each service owns its Firestore data** — No cross-service Firestore writes.
4. **Provider interfaces** — Sources, enrichers, destinations are pluggable via interfaces. Register via `init()`.
5. **Structured logging** — Use `infra.NewLoggerWithComponent(name)` (slog + Sentry integration). Never import `github.com/getsentry/sentry-go` directly — only `pkg/infrastructure/sentry/sentry.go` and `pkg/framework/wrapper.go` may do so. The logger automatically captures `Error`-level calls to Sentry.
6. **protojson** — Never use `encoding/json` on protobuf message types. Use `protojson.Marshal` / `protojson.Unmarshal` instead. Enforced by `scripts/lint-proto-json.sh` (suppress with `//nolint:proto-json` only when truly necessary).
7. **Error types** — Use `pkg/errors` for retryability classification and structured error codes (e.g. `CodeUserNotFound`, `CodeIntegrationExpired`). Never return ad-hoc `errors.New` from domain logic.
8. **gofmt required** — `make lint` fails if formatting is off. Run `gofmt -w pkg services cmd internal`.
9. **Generated code** — Never manually edit `pkg/types/pb/`, `pkg/integrations/`, or `docs/api/`. Regenerate instead.
10. **Coverage threshold** — `make test-coverage` enforces a 25% floor per package. This is a baseline to improve incrementally, not a target ceiling.

## Adding a New Enricher

```bash
make plugin-enricher name=my-enricher
# Creates scaffold at internal/pipeline/enricher/providers/my-enricher/
# (Sources: services/api-webhook/internal/webhook/sources/{name}/)
# (Destinations: services/destination/internal/destination/uploaders/{name}/)
```

Then:
1. Implement the `EnricherProvider` interface
2. Register via `init()` in the provider package (auto-imported by the enricher runner)
3. Write tests in `*_test.go`

## Dockerfile

Single multi-stage Dockerfile for all services. The `SERVICE_NAME` build arg selects which service to compile:

```bash
docker build --build-arg SERVICE_NAME=api-client -t api-client .
```

## CI/CD

- Pull requests: GitHub Actions (`.github/workflows/ci.yml`, job `build-lint-test`) runs `make build`, `make lint`, `make test`. That is the only CI.
- Deploy: after merge, on the box in `~/work/fitglue-server`: `git pull --ff-only && make deploy-box` (`docs/guides/box-deploy.md`). Caddyfile changes also need `systemctl --user reload fitglue-caddy`.
- Terraform: applied by hand from the box with James's ADC; nothing applies on merge (`docs/infrastructure/terraform.md`).
- No release job, no changelog generation, no version bumping: `CHANGELOG.md` is written by hand.
- See `docs/infrastructure/cicd.md`.
