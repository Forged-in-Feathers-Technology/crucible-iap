# Crucible IAP — Build specification

How to build every Crucible artifact from source, and what each one needs.
For how the pieces fit together, see [architecture.md](architecture.md).

The versions below are the ones used by `main`. The source of truth is
[`.github/workflows/ci.yml`](../.github/workflows/ci.yml) and the Dockerfiles.

## Toolchain

| Tool | Version | Used for |
| --- | --- | --- |
| Go | 1.26 | API, worker, agent, CLI |
| Node.js | 22 (UI image), 24 (CI) | Web UI |
| pnpm | 10 | Web UI dependencies |
| Docker Engine with Compose v2 | 24 or newer | Images, local dependencies, runner containers |
| PostgreSQL | 17 (Compose), 16 (CI) | Database and job queue |

## Artifacts

| Artifact | Source | Build definition | Platforms |
| --- | --- | --- | --- |
| `crucible-iap-api` image (API and worker) | `api/cmd/crucible-iap` | `deploy/Dockerfile.api` | linux/amd64 |
| `crucible-iap-ui` image | `ui/` | `deploy/Dockerfile.ui` | linux/amd64 |
| `crucible-iap-runner` image | `runner/` | `runner/Dockerfile` | linux/amd64 |
| `crucible-agent` image | `api/cmd/crucible-agent` | `deploy/Dockerfile.agent` | linux/amd64 |
| `crucible` CLI binary | `api/cmd/crucible` | `go build` | linux and darwin, amd64 and arm64 |

Published images live under `ghcr.io/forged-in-feathers-technology/`.

## Build the binaries

```bash
make build-api          # api/bin/crucible-iap, version taken from git describe
make build-ui           # ui/build (run `pnpm install` in ui/ first)

cd api
CGO_ENABLED=0 go build -ldflags "-X main.version=dev" -o bin/crucible ./cmd/crucible
CGO_ENABLED=0 go build -ldflags "-X main.version=dev" -o bin/crucible-agent ./cmd/crucible-agent
```

`crucible-iap` takes a subcommand: `serve` (default), `worker`, `migrate`,
`health` or `version`.

## Build the images

Run from the repository root. The runner image uses `runner/` as its build
context; the others use the root.

```bash
docker build -f deploy/Dockerfile.api   --build-arg VERSION=dev -t crucible-iap-api .
docker build -f deploy/Dockerfile.ui    -t crucible-iap-ui .
docker build -f deploy/Dockerfile.agent --build-arg VERSION=dev -t crucible-agent .
docker build -f runner/Dockerfile       -t crucible-iap-runner runner
```

| Image | Base | Notes |
| --- | --- | --- |
| API | `golang:1.26-alpine` builder, `scratch` runtime | Static binary plus CA certificates |
| UI | `node:22-alpine` | SvelteKit Node server on port 3000 |
| Agent | `golang:1.26-alpine` builder, distroless static | Runs as non-root; needs the host's Docker group |
| Runner | Alpine 3.21, pinned by digest | Bundles the IaC tools; each download is pinned by SHA-256 |

Tool versions in the runner image are the `ARG` lines in `runner/Dockerfile`.
The image also carries a contract label (`io.crucible.runner-contract`); the
worker refuses a default runner image older than it supports.

`docker compose build` builds the API, worker and UI images. It does not build
the runner or agent images.

## Run from source

```bash
docker compose -f deploy/docker-compose.dev.yml up -d   # PostgreSQL and MinIO

export CRUCIBLE_SECRET_KEY="$(openssl rand -hex 32)"
export POSTGRES_HOST=localhost POSTGRES_PASSWORD=devpassword
export MINIO_ENDPOINT=localhost:9000
export MINIO_ACCESS_KEY=minioadmin MINIO_SECRET_KEY=minioadmin
export LOCAL_AUTH_ENABLED=true
export LOCAL_AUTH_EMAIL=admin@example.com LOCAL_AUTH_PASSWORD=change-this

make dev-api            # API on :8080, applies migrations on start
make dev-ui             # second terminal, UI on :5173, proxies /api and /auth
```

The API only queues runs. To execute them, also start
`cd api && go run ./cmd/crucible-iap worker` with the same environment and
access to the Docker socket.

Keep the same `CRUCIBLE_SECRET_KEY` for as long as you keep the database:
stored secrets cannot be decrypted with a different one.

## Run the full stack

Copy `.env.example` to `.env`, fill in the secrets, then:

```bash
make docker-up
```

See the [quickstart](quickstart.md) and [operator guide](operator-guide.md).

## Test and lint

```bash
# Go tests. Database tests skip unless TEST_DATABASE_URL points at a
# migrated, disposable database.
cd api && go test -race ./...

# UI
cd ui && pnpm svelte-check && pnpm test && pnpm build

# Go lint (needs staticcheck, gocyclo, ineffassign, misspell)
make lint-api

# Runner entrypoint tests
for t in runner/tests/*_test.sh; do bash "$t" || exit 1; done
```

CI also runs `govulncheck` for Go and `cve-lite` for UI dependencies.

## Releases

Pushes to `main` publish images tagged `edge`. A `v*` tag publishes versioned
and `latest` tags, signs the images and CLI checksums with cosign, and creates
the GitHub release. `scripts/verify-images.sh` checks the published images.

## Reporting a problem or requesting a feature

Open an issue with the
[bug report](../.github/ISSUE_TEMPLATE/bug_report.md) or
[feature request](../.github/ISSUE_TEMPLATE/feature_request.md) template.
For build problems, include the output of `go version`, `node --version`,
`docker version` and `git describe --tags --always`, plus the failing command.
Report security issues as described in [SECURITY.md](../SECURITY.md), not in a
public issue.
