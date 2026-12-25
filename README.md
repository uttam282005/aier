# aier

[![CI](https://github.com/uttam282005/aier/actions/workflows/ci.yml/badge.svg)](https://github.com/uttam282005/aier/actions/workflows/ci.yml)
![Go 1.22+](https://img.shields.io/badge/Go-1.22%2B-00ADD8?logo=go&logoColor=white)
![PostgreSQL](https://img.shields.io/badge/PostgreSQL-13%2B-4169E1?logo=postgresql&logoColor=white)

A durable Go service that takes delegated **Linear** tickets through planning, isolated coding attempts, CI and review follow-up, and verified **GitHub** merges.

## How it works

```mermaid
flowchart LR
    L["Linear ticket delegated"] --> A["Acknowledge & assess"]
    A --> P["Plan against code"]
    P -- "clarify / too large" --> Q["Reply & wait for answer"]
    Q -- "user reply" --> P
    P -- "redirect / incident" --> R["Hand back to team"]
    P -- "proceed" --> C["Codex edits in container"]
    C --> PR["Open PR + pin auto-merge"]
    PR -- "CI failure / review comment" --> F["Bounded follow-up on same PR"]
    F --> PR
    PR -- "merged" --> D["Post evidence & mark Done"]
```

- **Durable intake:** Verifies Linear/GitHub signatures, deduplicates deliveries in PostgreSQL, acknowledges Linear sessions within 10 seconds, and uses leased jobs (`FOR UPDATE SKIP LOCKED`) with retries and crash recovery.
- **Plan before coding:** Codex reads the codebase first and posts intended behavior and acceptance criteria, asks clarifying questions, proposes a smaller scope, or hands back multi-repo/incident tickets.
- **Isolated execution:** Coding runs in a hardened Docker container (`--cap-drop ALL`, `--security-opt no-new-privileges`) with only the checkout and model credential — GitHub App tokens and database credentials never enter the container.
- **Safe merging:** Commits are deterministic and pushed non-force. GitHub auto-merge is pinned to the verified head SHA (`expectedHeadOid`), so an outside push never merges on stale checks. When a PR falls behind under a strict up-to-date branch protection rule, the watcher updates the branch automatically.
- **CI & review loop:** Failed checks (`check_run`), top-level reviews (`pull_request_review`), and non-bot inline review comments (`pull_request_review_comment`) schedule bounded follow-up fixes (up to 3) with persisted handoffs. Routine comments reply and resolve the thread; sign-off questions and escalations leave the thread open. Once all review threads are resolved and GitHub still requires an approval, `aier` requests re-review from the involved human reviewers. Edits to privileged CI/build files stop for maintainer review before publishing.
- **Pause, resume, and cancel:** Control individual tickets (via CLI or Linear's Stop button) or an entire installation. Pausing clears the lease, disables auto-merge on open PRs, and cancels any running coding container promptly.

## Status

| Phase | Scope | Status |
| --- | --- | --- |
| 0 | Agent feasibility on ~20 historical tickets | Informal (live pilot runs completed) |
| 1 | Go bootstrap & durable Linear intake | Complete |
| 2 | Plan → isolated PR → auto-merge → Done, pause/resume/cancel, installation pause | Complete (verified live) |
| 3 | CI & review follow-up loop, stale-head safety, budgets, privileged-config gate | Complete (verified live) |
| 4 | Linear commands, actor auth, suspension IDs, consequential-change approvals | Complete (verified live) |
| 5 | Deploy manifests, concurrent worker lanes, OAuth renewal, `/metrics`, backup/restore | Complete (pilot wiring ready) |
| 6 | Twenty-ticket pilot evaluation (`aier report`) | Ready to run |

## Quickstart

### Self-host in 5 minutes (Docker Compose + GHCR)

Pre-built images are published to GHCR on release tags (`ghcr.io/uttam282005/aier:latest` and `ghcr.io/uttam282005/aier-runner:latest`).

```sh
# 1. Interactive setup wizard (checks prereqs, generates secrets, writes .env)
./deploy/init.sh

# 2. Optional: 1-click GitHub App creation via Manifest flow (writes App ID + .pem + webhook secret)
aier init-github --url https://aier.example.com --env-file .env

# 3. Create isolated runner network (blocks RFC1918 + cloud metadata)
sudo ./deploy/runner/setup-egress.sh --apply

# 4. Start Postgres, run migrations automatically, serve (+ Caddy TLS), and worker
docker compose --env-file .env -f deploy/docker-compose.yml --profile tls up -d

# 5. Register Linear workspace, GitHub installation, repo mapping, and operator
docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate setup-linear <org-id> <project-id>
docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate setup-github <gh-inst-id>
docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate map-repo <project-id> <owner/name>
docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate allow-actor <linear-actor-uuid>
```

See [.env.example](.env.example) for all configuration options, or [deploy/gcp/README.md](deploy/gcp/README.md) for the split Cloud Run + locked-down runner VM setup.

### Build and test

Requires Go 1.22+. The default suite needs no external accounts; PostgreSQL integration tests run when `AIER_TEST_DATABASE_URL` is set.

```sh
make build        # outputs bin/aier
./bin/aier --help
make check        # fmt-check, vet, and go test -race -count=1 ./...
```

### Run the service

```sh
make runner    # docker build -t aier-runner:dev deploy/runner

aier migrate   # apply embedded, checksummed SQL migrations
aier serve     # HTTP webhook receiver (default :8080; /healthz, /readyz)
aier worker    # background job processor and container runner
```

### CLI commands

| Command | Description |
| --- | --- |
| `aier migrate` | Apply database migrations (`AIER_DATABASE_URL` only). Safe to rerun or run concurrently. |
| `aier serve` | Receive webhooks on `POST /webhooks/linear` and `POST /webhooks/github`; expose `/healthz`, `/readyz`, `/metrics`. |
| `aier worker` | Run due and recovered jobs in concurrent fast/slow lanes (`AIER_FAST_WORKERS`/`AIER_SLOW_WORKERS`). |
| `aier report` | Print the pilot outcome summary for the first 20 delegated tickets (`AIER_DATABASE_URL` only). |
| `aier doctor` | Run preflight checks (DB, migrations, Linear, GitHub, repo, Docker, runner image, disk, network). |
| `aier check-repo <owner/name>` | Verify auto-merge, branch protection, and workflow permissions on a target repository. |
| `aier init-github [flags]` | Create a GitHub App via 1-click Manifest flow (`--url`, `--org`, `--out-dir`, `--env-file`). |
| `aier init-linear [flags]` | Connect a Linear OAuth app and discover its workspace org ID (`--url`, `--env-file`, `--project-id`). |
| `aier --version` | Print the binary version. |
| `aier pause <issue>` | Pause a ticket, cancel any running container, disable PR auto-merge, and report in Linear. |
| `aier resume <issue>` | Resume a paused ticket, re-check the PR head, and re-enable auto-merge. |
| `aier cancel <issue>` | Stop a ticket permanently (leaves the PR open). |
| `aier pause-all [id]` | Pause an entire installation without changing individual tickets (`AIER_DATABASE_URL` only). |
| `aier resume-all [id]` | Resume a paused installation (`AIER_DATABASE_URL` only). |
| `aier setup-linear <org> <project>` | Register/update a Linear connection and allowed project (`AIER_DATABASE_URL` only). |
| `aier setup-github <gh-inst-id> [inst-id]` | Register a GitHub App installation connection (`AIER_DATABASE_URL` only). |
| `aier map-repo <project> <owner/name>` | Map a Linear project ID to a GitHub repository (`AIER_DATABASE_URL` only). |
| `aier allow-actor <actor-id>` | Authorize a Linear actor UUID for text commands (`AIER_DATABASE_URL` only). |

`<issue>` accepts a Linear identifier (e.g. `ENG-12`) or issue UUID.

### Environment variables

| Variable | Required for | Default | Notes |
| --- | --- | --- | --- |
| `AIER_DATABASE_URL` | All commands | — | PostgreSQL connection URL |
| `AIER_LISTEN_ADDR` | `serve` | `:8080` | HTTP listen address |
| `AIER_LINEAR_TOKEN` | `serve`, `worker`, ticket control | — | Static OAuth token issued with `actor=app` (or use client credentials below) |
| `AIER_LINEAR_CLIENT_ID` / `_SECRET` | Optional alternative | — | Automatic `client_credentials` or `refresh_token` renewal (`AIER_LINEAR_REFRESH_TOKEN`, `AIER_LINEAR_SCOPES`) |
| `AIER_FAST_WORKERS` / `AIER_SLOW_WORKERS` | `worker` | `2` / `2` | Fast control/watch lane vs. slow plan/attempt/publish lane |
| `AIER_LINEAR_WEBHOOK_SECRET` | `serve` | — | Linear webhook signing secret |
| `AIER_GITHUB_APP_ID` | `serve`, `worker`, ticket control | — | GitHub App ID |
| `AIER_GITHUB_INSTALLATION_ID` | `serve`, `worker`, ticket control | — | App installation ID |
| `AIER_GITHUB_PRIVATE_KEY_FILE` | `serve`, `worker`, ticket control | — | Path to App `.pem` private key |
| `AIER_GITHUB_REPOSITORY` | `serve`, `worker`, ticket control | — | Pilot repo (`owner/name`) |
| `AIER_GITHUB_WEBHOOK_SECRET` | `serve` | — | GitHub App webhook secret |
| `AIER_RUNNER_IMAGE` | `worker` | `aier-runner:dev` | Container image for coding attempts |
| `OPENAI_API_KEY` | Optional (recommended) | — | Passed to runner containers via env (never argv or `auth.json`) to avoid rotating OAuth tokens |
| `AIER_RUNNER_NETWORK` | Optional | — | Docker network name for egress-restricted runner containers |
| `AIER_SCRATCH_DIR` | Optional | OS temp dir | Disk-backed parent dir for per-attempt scratch homes (stale dirs `>1h` swept on worker start) |
| `AIER_GIT_MIRROR_DIR` | Optional | — | Host directory holding per-repo bare git mirrors for fast local `--depth 1` checkouts |
| `AIER_MAX_TICKET_TOKENS` | Optional | `0` (unlimited) | Per-ticket token cap enforced before follow-up coding attempts |
| `AIER_CODEX_AUTH_FILE` | `worker` | `~/.codex/auth.json` | Fallback credential copied per attempt when `OPENAI_API_KEY` is unset |

### Provider setup

- **GitHub App permissions:** `contents: write`, `pull_requests: write`, `checks: read`, `statuses: read`, `actions: read`, `metadata: read`. Do **not** grant `workflows` or `administration`.
- **GitHub App webhook events:** `pull_request`, `check_run`, `pull_request_review`, `pull_request_review_comment` → `POST /webhooks/github`.
- **Pilot repository:** enable auto-merge and require CI on the default branch. Ensure PR CI runs with limited credentials (no secrets or write permissions; explicit `permissions: contents: read` recommended).
- **Linear webhook:** `POST /webhooks/linear` (Agent Session events). Only issues delegated to the app inside an allowed project are accepted. Set `authorized_actor_ids` on the Linear connection (empty fails closed) to allow Linear text commands (`pause`, `cancel`, `takeover`, `resume <id>`, `handback <id>`, `approve <id>`).

Register the workspace, GitHub App installation, repository mapping, and authorized operator(s) using the onboarding CLI (all commands are idempotent and only need `AIER_DATABASE_URL`):

```sh
aier setup-linear <linear-org-id> <linear-project-id>
aier setup-github <github-app-installation-id>
aier map-repo <linear-project-id> <owner/name>
aier allow-actor <linear-actor-uuid>
```

## Verify with a disposable PostgreSQL cluster

Requires PostgreSQL 13+ CLI tools on Linux or macOS:

```sh
aier_pg_dir=$(mktemp -d /tmp/aier-pg.XXXXXXXX)
initdb -D "$aier_pg_dir/data" -A trust --no-locale -E UTF8
pg_ctl -D "$aier_pg_dir/data" -l "$aier_pg_dir/postgres.log" \
  -o "-k $aier_pg_dir -c listen_addresses=''" -w start
createdb -h "$aier_pg_dir" aier_test

export AIER_TEST_DATABASE_URL="postgresql:///aier_test?host=$aier_pg_dir&sslmode=disable"
AIER_DATABASE_URL="$AIER_TEST_DATABASE_URL" /tmp/aier migrate
AIER_DATABASE_URL="$AIER_TEST_DATABASE_URL" /tmp/aier migrate
go test -race -count=1 -v ./test/integration
```

Stop and clean up when done:

```sh
pg_ctl -D "$aier_pg_dir/data" -m fast -w stop
rm -rf "$aier_pg_dir"
unset AIER_TEST_DATABASE_URL
```

Each integration test creates and drops its own schema. Embedded SQL migrations are serialized by a PostgreSQL advisory lock and checksummed in `schema_migrations`.

## Documentation

- [First-principles architecture guide](docs/FIRST_PRINCIPLES_ARCHITECTURE.md)
- [Quickstart: Single hardened VPS](deploy/quickstarts/vps.md)
- [Quickstart: Named Cloudflare tunnel](deploy/quickstarts/tunnel.md)
- [Quickstart: Split GCP (Cloud Run + runner VM)](deploy/gcp/README.md)
- [Upgrading and rollback](deploy/UPGRADE.md)
- [Changelog](CHANGELOG.md)
- [Implementation plan](IMPLEMENTATION_PLAN.md)
- [Product decisions](PRODUCT_DECISIONS.md)
- [Repository layout](REPO_LAYOUT.md)
- [Domain language](CONTEXT.md)
- [Architecture diagrams](docs/diagrams/)
