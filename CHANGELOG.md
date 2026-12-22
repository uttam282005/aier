# Changelog

All notable changes to `aier` are documented here.

## Unreleased (v0.1.0)

### Added
- **Durable workflow engine (Phases 1–2):** Signature-verified Linear/GitHub webhooks, PostgreSQL-backed leased job queue (`FOR UPDATE SKIP LOCKED`), advisory-locked checksummed SQL migrations (`0001`–`0012`), planning before coding, isolated Docker runner, deterministic non-force commits, SHA-pinned auto-merge (`expectedHeadOid`), pause/resume/cancel, and installation-wide pause.
- **CI & review follow-up loop (Phase 3):** Bounded fixes (up to 3) for `check_run`, `pull_request_review`, and `pull_request_review_comment`, per-workflow slow-lane serialization, privileged-config gate, automatic re-review requests when all threads resolve and approval is required, and automatic branch updates for behind PRs (with event-driven wake-ups and `15s` `unknown` retry).
- **Approvals & human control (Phase 4):** Authorized Linear text commands (`pause`, `cancel`, `takeover`, `resume <id>`, `handback <id>`, `approve <id>`), monotonic `control_version`, active suspension IDs, and head-SHA-bound approvals for consequential changes.
- **Production ops & security (Phase 5 + P0/P1/P2):** Concurrent fast/slow worker lanes, Linear OAuth token renewal (`client_credentials`/`refresh_token`), `project_repositories` mapping, `linear.ClientRegistry` & `github.AppRegistry`, `OPENAI_API_KEY` env-only forwarding, `--cap-drop ALL --security-opt no-new-privileges`, `Retry-After` / `X-RateLimit-Reset` backoff, idempotent `postOnce` replies, `AIER_SCRATCH_DIR` + orphan sweep, `AIER_MAX_TICKET_TOKENS` budget, `/metrics`, `aier report` (with readable issue identifiers and outside-push tracking), and `deploy/` scripts (`backup.sh`, `check-alerts.sh`, `reconcile.sql`, `runner/setup-egress.sh`, `Caddyfile`).
- **Self-hosting DX:** Root `Dockerfile`, `.env.example`, `deploy/init.sh`, `aier init-github` (GitHub App Manifest flow), `aier init-linear` (Linear OAuth helper), `aier doctor`, `aier check-repo`, onboarding CLI (`setup-linear`, `setup-github`, `map-repo`, `allow-actor`), `aier --version`, GHCR release workflow, and split GCP guide (`deploy/gcp/`).
