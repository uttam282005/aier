# Upgrading and Rolling Back `aier`

1. **Back up the database first:**
   ```sh
   AIER_DATABASE_URL="$DB_URL" ./deploy/backup.sh
   ```
2. **Pause the installation so no worker starts new mutating jobs mid-upgrade:**
   ```sh
   docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate pause-all
   ```
3. **Pin the new tag in `.env`** (`AIER_IMAGE` / `AIER_RUNNER_IMAGE`), pull, and restart (Compose runs `migrate` automatically before `serve` and `worker`):
   ```sh
   docker compose --env-file .env -f deploy/docker-compose.yml pull
   docker compose --env-file .env -f deploy/docker-compose.yml up -d
   ```
4. **Resume and verify health:**
   ```sh
   docker compose --env-file .env -f deploy/docker-compose.yml run --rm migrate resume-all
   AIER_URL="https://aier.example.com" ./deploy/check-alerts.sh
   ```
5. **Rollback (if needed):**
   - Point `AIER_IMAGE` / `AIER_RUNNER_IMAGE` back to the previous tag and run `up -d`.
   - If a migration must be reverted, follow [backup-restore.md](backup-restore.md) using the dump from step 1 and run [reconcile.sql](reconcile.sql) before resuming.
