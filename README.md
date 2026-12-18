# AI engineer

AI engineer is a Go service under development for taking delegated Linear tickets through verified GitHub merges. Phase 1 is complete: it receives Linear Agent Session webhooks, records each delivery with its workflow and jobs in PostgreSQL, acknowledges the session within Linear's ten-second window, and checks that the issue is delegated to the app in an allowed project. Mentions and other projects get a reply. Follow-up messages are recorded against their workflow and get a fixed reply until the coding agent can answer them. See the [implementation plan](IMPLEMENTATION_PLAN.md) and [system design](SYSTEM_DESIGN.md).

## Build and run the fixture tests

From the repository root, use Go 1.22 or newer.

```sh
go build -o /tmp/aier ./cmd/aier
/tmp/aier --help
go test ./...
```

The default suite needs no external accounts. PostgreSQL integration tests run when `AIER_TEST_DATABASE_URL` is set and are skipped otherwise.

## Run the webhook receiver

```sh
export AIER_DATABASE_URL=postgresql://...       # migrated database
export AIER_LINEAR_WEBHOOK_SECRET=...           # the Linear webhook's signing secret
export AIER_LINEAR_TOKEN=...                    # OAuth access token issued with actor=app
aier migrate
aier serve                                       # listens on AIER_LISTEN_ADDR, default :8080
aier worker                                      # in a second process: retries and recovers jobs
```

Point the Linear webhook at `POST /webhooks/linear`. `GET /healthz` reports the process and `GET /readyz` the database. Deliveries are accepted only from a configured Linear workspace. Until there is setup tooling, add one with SQL:

```sql
WITH i AS (INSERT INTO installations DEFAULT VALUES RETURNING id)
INSERT INTO integration_connections (installation_id, provider, role, external_account_id)
SELECT id, 'linear', 'tracker', '<Linear organization ID>' FROM i;

UPDATE integration_connections SET allowed_project_ids = '{<Linear project ID>}'
WHERE provider = 'linear' AND external_account_id = '<Linear organization ID>';
```

The agent works only on issues delegated to it in an allowed project. An empty list allows none.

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
