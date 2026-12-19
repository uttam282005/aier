# AI engineer

AI engineer is a Go service under development for taking delegated Linear tickets through verified GitHub merges. Phase 1 is complete: it receives Linear Agent Session webhooks, records each delivery with its workflow and jobs in PostgreSQL, acknowledges the session within Linear's ten-second window, and checks that the issue is delegated to the app in an allowed project. Mentions and other projects get a reply. Follow-up messages are recorded against their workflow and get a fixed reply until the coding agent can answer them.

Phase 2's main path works end to end: Codex first plans a delegated issue against the code and posts the intended behavior and acceptance criteria, or asks a question, proposes a smaller scope, or hands the issue back when it needs another repository or is an incident. A reply to a question starts a new plan. Then the issue moves to started, Codex makes the change in a container, the service opens a PR as the GitHub App with auto-merge pinned to the verified commit, and after GitHub confirms the merge it posts the evidence and moves the issue to Done. A ticket can be paused, resumed, or cancelled. An installation-wide pause is still to come. See the [implementation plan](IMPLEMENTATION_PLAN.md) and [system design](SYSTEM_DESIGN.md).

## Build and run the fixture tests

From the repository root, use Go 1.22 or newer.

```sh
go build -o /tmp/aier ./cmd/aier
/tmp/aier --help
go test ./...
```

The default suite needs no external accounts. PostgreSQL integration tests run when `AIER_TEST_DATABASE_URL` is set and are skipped otherwise.

## Run the service

```sh
docker build -t aier-runner:dev deploy/runner    # the container coding attempts run in

export AIER_DATABASE_URL=postgresql://...       # migrated database
export AIER_LINEAR_WEBHOOK_SECRET=...           # the Linear webhook's signing secret
export AIER_LINEAR_TOKEN=...                    # OAuth access token issued with actor=app
export AIER_GITHUB_APP_ID=...                   # GitHub App ID
export AIER_GITHUB_INSTALLATION_ID=...          # the App's installation on the pilot repository
export AIER_GITHUB_PRIVATE_KEY_FILE=...         # path to the App's .pem key
export AIER_GITHUB_REPOSITORY=owner/name        # the pilot repository
export AIER_GITHUB_WEBHOOK_SECRET=...           # the App's webhook secret
aier migrate
aier serve                                       # listens on AIER_LISTEN_ADDR, default :8080
aier worker                                      # in a second process: runs attempts, retries and recovers jobs
```

The worker runs Codex in `AIER_RUNNER_IMAGE` (default `aier-runner:dev`) with a copy of `AIER_CODEX_AUTH_FILE` (default `~/.codex/auth.json`). The container gets the checkout and that credential only; the GitHub token never enters it. Give the GitHub App contents and pull requests write access, checks, statuses and actions read access, and no workflows or administration access. The pilot repository needs auto-merge enabled and a required CI check on its default branch.

Point the Linear webhook at `POST /webhooks/linear` and the GitHub App webhook at `POST /webhooks/github`. `GET /healthz` reports the process and `GET /readyz` the database. Deliveries are accepted only from a configured Linear workspace. Until there is setup tooling, add one with SQL:

```sql
WITH i AS (INSERT INTO installations DEFAULT VALUES RETURNING id)
INSERT INTO integration_connections (installation_id, provider, role, external_account_id)
SELECT id, 'linear', 'tracker', '<Linear organization ID>' FROM i;

UPDATE integration_connections SET allowed_project_ids = '{<Linear project ID>}'
WHERE provider = 'linear' AND external_account_id = '<Linear organization ID>';

INSERT INTO integration_connections (installation_id, provider, role, external_account_id)
SELECT installation_id, 'github', 'code_host', '<GitHub App installation ID>'
FROM integration_connections WHERE provider = 'linear';
```

The agent works only on issues delegated to it in an allowed project. An empty list allows none.

### Pause, resume, or cancel a ticket

```sh
aier pause ENG-12     # stops its work, turns off auto-merge on its PR, and says so in Linear
aier resume ENG-12    # continues from the existing change; re-checks the PR head before turning auto-merge back on
aier cancel ENG-12    # stops it for good; the PR stays open
```

Clicking Stop in the issue's agent session in Linear pauses it too. These commands need the same environment as `serve`. A PR that merged before the pause is reported, not undone. A coding attempt that is already running finishes, and its result is discarded.

## Verify migrations on a disposable PostgreSQL database

On Linux or macOS, install PostgreSQL 13 or newer with its command-line tools. Run these commands as your normal user in one shell. They create a private temporary directory and start a separate database cluster listening only on a Unix socket in that directory.

```sh
aier_pg_dir=$(mktemp -d /tmp/aier-pg.XXXXXXXX)
initdb -D "$aier_pg_dir/data" -A trust --no-locale -E UTF8
pg_ctl -D "$aier_pg_dir/data" -l "$aier_pg_dir/postgres.log" \
  -o "-k $aier_pg_dir -c listen_addresses=''" -w start
createdb -h "$aier_pg_dir" aier_test

export AIER_TEST_DATABASE_URL="postgresql:///aier_test?host=$aier_pg_dir&sslmode=disable"
AIER_DATABASE_URL="$AIER_TEST_DATABASE_URL" /tmp/aier migrate
AIER_DATABASE_URL="$AIER_TEST_DATABASE_URL" /tmp/aier migrate
go test -count=1 -v ./test/integration
```

The CLI reads `AIER_DATABASE_URL`. The tests read only `AIER_TEST_DATABASE_URL` to select their database. To use an existing disposable database, set the test URL to its PostgreSQL connection URL and use a role that can create schemas. Each integration test run creates its own schema and removes it afterward.

The migrator applies embedded, zero-padded SQL files in filename order. It records the filename and checksum in `schema_migrations`. Concurrent migrators serialize, and the transaction commits schema changes and ledger entries together. Add a new numbered file for subsequent changes. The initial schema allows the same external issue ID on different connections and enforces uniqueness within each connection and resource kind.

### Reset or stop the local test cluster

To reset the disposable database created above, use its private socket and recreate just `aier_test`. Then rerun the migration commands.

```sh
dropdb -h "$aier_pg_dir" aier_test
createdb -h "$aier_pg_dir" aier_test
```

When finished, stop the cluster before removing its temporary directory.

```sh
pg_ctl -D "$aier_pg_dir/data" -m fast -w stop
unset AIER_TEST_DATABASE_URL
```
