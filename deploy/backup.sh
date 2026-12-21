#!/usr/bin/env bash
# Take a custom-format PostgreSQL backup of aier, write a SHA-256 checksum,
# and prune backups older than RETENTION_DAYS (default: 14).
#
# Required env:
#   AIER_DATABASE_URL
# Optional env:
#   BACKUP_DIR (default: ./backups)
#   RETENTION_DAYS (default: 14)
set -euo pipefail

: "${AIER_DATABASE_URL:?set AIER_DATABASE_URL}"
BACKUP_DIR="${BACKUP_DIR:-./backups}"
RETENTION_DAYS="${RETENTION_DAYS:-14}"

mkdir -p "$BACKUP_DIR"
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
DUMP="$BACKUP_DIR/aier-$STAMP.dump"

pg_dump \
  --format=custom \
  --no-owner \
  --no-privileges \
  --file="$DUMP" \
  "$AIER_DATABASE_URL"

sha256sum "$DUMP" > "$DUMP.sha256"
find "$BACKUP_DIR" -maxdepth 1 -type f \( -name 'aier-*.dump' -o -name 'aier-*.dump.sha256' \) -mtime +"$RETENTION_DAYS" -delete

echo "backup_ok=$DUMP"
