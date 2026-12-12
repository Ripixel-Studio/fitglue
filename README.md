# FitGlue Server

**FitGlue** is a single-user fitness data aggregation and routing platform that runs on one box (the Jarvis box). It ingests workout data from multiple sources (Hevy, Fitbit, Strava, Intervals.icu, GitHub, parkrun), enriches it through configurable pipelines, and routes it to connected services.

## Architecture

FitGlue uses a domain-service architecture: Go services, run as systemd user units on the box, communicating via gRPC, with a thin API gateway layer for HTTP clients.

```text
┌─────────────────┐      ┌──────────────────────┐
│  Data Sources   │─────▶│  service.api.webhook  │
│ (Hevy/Strava/   │      │  (HMAC / OAuth auth)  │
│  Fitbit / etc.) │      └──────────┬────────────┘
└─────────────────┘                 │ Pub/Sub
                                    ▼
                          ┌──────────────────────┐
                          │   service.pipeline    │
                          │   (enrich, split,     │
                          │    route)             │
                          └──────────┬────────────┘
                                     │ Pub/Sub
                                     ▼
                          ┌──────────────────────┐
                          │  service.destination  │
                          │  (upload to Strava,   │
                          │   TrainingPeaks, etc.)│
                          └──────────────────────┘
```

**API gateways** sit in front for HTTP clients:
- `service.api.client` — the owner's tools: Jarvis, `fitgluectl`, `fitglue-mcp` (static bearer token, see [Security](docs/architecture/security.md))
- `service.api.public` — Unauthenticated (showcase)

**Domain services** own their documents and expose gRPC interfaces:
- `service.user`, `service.pipeline`, `service.activity`

**Worker services** consume the on-box queue:
- `service.destination` — uploads to Strava, TrainingPeaks, Fitbit, etc.

See [Architecture Overview](docs/architecture/overview.md) for the full system diagram.

## Tech Stack

| Component | Technology |
|-----------|------------|
| Language | Go 1.25+ |
| Compute | Static binaries as systemd user units on the box (`make deploy-box`) |
| Messaging | SQLite queue on the box (`pkg/infrastructure/localqueue`) |
| Database | Firestore-shaped document store in the same SQLite file (`pkg/docstore`) |
| Storage | Cloud Storage (FIT files, GCS payloads) |
| Inter-service | gRPC (protobuf) |
| CI/CD | GitHub Actions on PRs; `make deploy-box` on the box (see [CI/CD](docs/infrastructure/cicd.md)) |
| Infrastructure | Terraform (GCS, DNS, Firebase Hosting; applied by hand from the box) |
| Observability | structured `slog`; Sentry optional via a single `SENTRY_DSN` |

## Quick Start

### Prerequisites

- Go 1.25+
- Docker + Docker Compose
- `protoc` (Protocol Buffers compiler)
- Google Cloud SDK

### Setup

```bash
# Install Go dependencies and generate proto stubs
make setup
make generate

# Build all services
make build

# Run unit tests
make test

# Start local development stack (all 11 services)
make local
```

See [Local Development](docs/development/local-development.md) for detailed instructions.

## Project Structure

```text
fitglue-server/
├── src/
│   ├── go/                    # Go monorepo
│   │   ├── services/          # one service per directory (main.go per service)
│   │   ├── internal/          # Domain logic (owned by services)
│   │   ├── pkg/               # Shared packages (proto stubs, integrations)
│   │   ├── cmd/               # CLI tools (fit-gen, fit-inspect)
│   │   └── tests/e2e/         # Cucumber/godog E2E tests
│   └── proto/                 # Protocol Buffer definitions
├── terraform/                 # Infrastructure as Code
├── docs/                      # Documentation
│   ├── api/                   # OpenAPI spec (auto-generated)
│   ├── architecture/          # Architecture guides
│   ├── decisions/             # ADRs + history
│   ├── development/           # Dev guides
│   ├── guides/                # How-to guides
│   ├── infrastructure/        # CI/CD, Terraform
│   └── reference/             # Errors
├── scripts/                   # Dev and CI scripts
└── Makefile                   # Build, test, generate, deploy commands
```

## Documentation

### Getting Started
- [Architecture Overview](docs/architecture/overview.md) — System topology and data flow
- [Go Services](docs/architecture/go-services.md) — Service structure, IoC pattern, directory map
- [Local Development](docs/development/local-development.md) — Running the stack locally

### Architecture
- [API Layers](docs/architecture/api-layers.md) — The three HTTP gateways
- [Service Communication](docs/architecture/service-communication.md) — gRPC inter-service RPC
- [Services & Stores](docs/architecture/services-and-stores.md) — Domain service patterns
- [Plugin System](docs/architecture/plugin-system.md) — Sources, enrichers, destinations
- [Security](docs/architecture/security.md) — Auth and access control

### Development
- [Testing Guide](docs/development/testing.md) — Unit, E2E, and integration tests
- [Enricher Testing](docs/guides/enricher-testing.md) — Testing enrichment providers
- [OAuth Integration](docs/guides/oauth-integration.md) — Strava and Fitbit OAuth setup
- [Connecting sources from the box](docs/guides/connect-sources.md) — `fitgluectl connect` / `connections`, per-provider webhook notes

### Troubleshooting
- [Troubleshooting Guide](docs/guides/troubleshooting.md) — **Start here** when debugging any issue
- [Error Codes Reference](docs/reference/errors.md) — All error codes and retryability

### Infrastructure
- [CI/CD](docs/infrastructure/cicd.md) — PR checks on GitHub Actions; the `main` deploy that F4 retires

### Decisions
- [Architecture Decisions (ADR)](docs/decisions/ADR.md) — Key design choices
- [Go Migration Proposal](docs/decisions/history/go-migration-proposal.md) — Historical migration rationale

## Contributing

This is a personal project, but suggestions and feedback are welcome via issues.

## License

MIT
