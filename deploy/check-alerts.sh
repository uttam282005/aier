#!/usr/bin/env bash
# Poll aier /healthz, /readyz, and /metrics JSON for operational alerts.
# Exits 0 when healthy, non-zero with a summary line on threshold breach.
#
# Optional env:
#   AIER_URL (default: http://127.0.0.1:8080)
#   MAX_OVERDUE (default: 0)
#   MAX_FAILED (default: 0)
#   MAX_OLDEST_SECONDS (default: 300)
set -euo pipefail

AIER_URL="${AIER_URL:-http://127.0.0.1:8080}"
MAX_OVERDUE="${MAX_OVERDUE:-0}"
MAX_FAILED="${MAX_FAILED:-0}"
MAX_OLDEST_SECONDS="${MAX_OLDEST_SECONDS:-300}"

for ep in /healthz /readyz; do
  code="$(curl -sS -m 5 -o /dev/null -w '%{http_code}' "$AIER_URL$ep" || echo 000)"
  if [[ "$code" != "200" ]]; then
    echo "ALERT: $ep returned HTTP $code" >&2
    exit 1
  fi
done

metrics="$(curl -fsS -m 5 "$AIER_URL/metrics")"
METRICS_JSON="$metrics" python3 - "$MAX_OVERDUE" "$MAX_FAILED" "$MAX_OLDEST_SECONDS" <<'PY'
import json, os, sys

max_overdue = int(sys.argv[1])
max_failed = int(sys.argv[2])
max_oldest = float(sys.argv[3])

m = json.loads(os.environ["METRICS_JSON"])
overdue = int(m.get("overdue_jobs", 0))
failed = int(m.get("failed_job_count", 0))
oldest = float(m.get("oldest_pending_seconds", 0.0))

alerts = []
if overdue > max_overdue:
    alerts.append(f"overdue_jobs={overdue} (>{max_overdue})")
if failed > max_failed:
    alerts.append(f"failed_job_count={failed} (>{max_failed})")
if oldest > max_oldest:
    alerts.append(f"oldest_pending_seconds={oldest:.1f} (>{max_oldest})")

if alerts:
    print("ALERT: " + ", ".join(alerts), file=sys.stderr)
    sys.exit(1)

print(f"OK: overdue_jobs={overdue} failed_job_count={failed} oldest_pending_seconds={oldest:.1f}")
PY
