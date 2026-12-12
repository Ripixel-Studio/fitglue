# CI/CD

FitGlue is a single-user system that runs on the Jarvis box
(`~/jarvis-memory/specs/fitglue/personal-fitglue.md`). CI checks pull requests;
deploying is a command on the box. There is no cloud deploy pipeline.

## Pull requests — GitHub Actions

`.github/workflows/ci.yml` (job `build-lint-test`) is the only CI. On every PR
targeting `main` it runs, with a Go module/build cache keyed off `src/go/go.sum`:

1. `make build` — compile every service and CLI tool
2. `make lint` — `gofmt`, `go vet`, the sentry-import check, the proto-JSON check
3. `make test` — unit tests (`go test -short`)

That is all a PR needs. Proto linting, code generation and drift checks run
locally through `make preflight` (the pre-push hook in `.githooks/`). There is
no preview deploy, no release note generation and no coverage gate in CI.

The GitHub repo may still show a failing CircleCI status ("no configuration")
on a PR: the CircleCI project outlived `.circleci/config.yml`. Ignore it.

## Deploy — `make deploy-box` on the box

After a merge, in `~/work/fitglue-server` (the checkout the units' `ExecStart`
points at):

```bash
git pull --ff-only
make deploy-box     # static binaries → bin/, daemon-reload, restart the active fitglue-* units
make status-box
```

`deploy-box` does not restart `fitglue-caddy`; after a Caddyfile change run
`systemctl --user reload fitglue-caddy`. See `docs/guides/box-deploy.md`.

## Infrastructure — terraform by hand, from the box

What is left in GCP (two GCS buckets, the `fitglue-box` service account, DNS,
Firebase Hosting) is in `terraform/` and is applied by hand from the box with
James's Application Default Credentials. Nothing applies on merge.
See [Terraform](terraform.md).

## History

- **F1.8** removed the `create-release` job (`standard-version` tagging, the
  `version.json` in `gs://fitglue-server-prod-version-config`, the cross-repo
  `fitglue-web` rebuild), CircleCI `build-and-test` on PRs, and
  `scripts/upload_sourcemaps.sh`. `CHANGELOG.md` is hand-written.
- **F4** (2026-12-12, #139) deleted the CircleCI `main` pipeline that built
  Docker images, pushed them to Artifact Registry and ran
  `terraform apply -auto-approve` with OIDC as `circleci-deployer`. The
  `circleci-deployer` service account, Artifact Registry repos and Cloud Build
  buckets were deleted by hand the same day; `scripts/setup_oidc.sh` went in
  the follow-up that removed the dead cloud code.
