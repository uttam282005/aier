# Backup, Restore, and Reconciliation Procedure

Keep the installation paused throughout backup verification or restore so no worker claims jobs or dispatches GitHub/Linear writes against stale database state.

## Backup

Take a consistent custom-format dump with `pg_dump`:

```sh
pg_dump \
  --format=custom \
  --no-owner \
  --no-privileges \
  --file="aier-$(date -u +%Y%m%dT%H%M%SZ).dump" \
  "$AIER_DATABASE_URL"
```

Store the dump privately (it contains ticket context, agent patches, and conversation references). Record its SHA-256 checksum and test restores periodically against a disposable database.

## Restore

1. **Pause the installation** so mutating jobs and code-merging writes are blocked even if a worker is still running:

   ```sh
   aier pause-all
   ```

   If the database is currently unreachable, skip to step 2 and pause immediately after restoring (before starting `serve` or `worker`).

2. **Stop `serve` and `worker`:**

   ```sh
   docker compose -f deploy/docker-compose.yml stop serve worker
   ```

3. **Restore the dump into the target database:**

   ```sh
   pg_restore \
     --clean \
     --if-exists \
     --no-owner \
     --no-privileges \
     --exit-on-error \
     --dbname="$AIER_DATABASE_URL" \
     aier-YYYYMMDDTHHMMSSZ.dump
   ```

4. **Ensure the installation is paused** (in case the backup was captured before step 1):

   ```sh
   aier pause-all
   ```

5. **Run migrations** so the schema matches the deployed `aier` binary checksums:

   ```sh
   aier migrate
   ```

6. **Run read-only reconciliation before resuming any writes:**

   ```sh
   psql "$AIER_DATABASE_URL" -v ON_ERROR_STOP=1 -f deploy/reconcile.sql
   ```

   Review every section carefully:
   - **Installation pause status:** confirm `paused = true`.
   - **Active workflows with open PRs:** compare each PR's `head_sha` and merge status against GitHub. If a PR merged after the backup was taken, do not let an old worker re-push or overwrite it; let webhook/reconciliation settle it or cancel the stale ticket.
   - **Expired / stuck leases:** confirm no orphaned container (`docker ps --filter name=aier-attempt-`) is still running on the host.
   - **Repeatedly failed jobs (`attempts >= 2`):** inspect `last_error` for auth revocations, rate limits, or transient runner errors.
   - **Pending follow-up events (`replied = false` or `resolved = false`):** verify whether replies were already posted on GitHub after the dump timestamp to avoid duplicates.

7. **Start `serve` and `worker`, then resume only when reconciliation is clean:**

   ```sh
   docker compose -f deploy/docker-compose.yml start serve worker
   aier resume-all
   ```

8. **Verify health:** confirm `/readyz` returns `200`, check `/metrics` (if enabled), and watch the first few log lines for unexpected retries or unauthorized errors.
