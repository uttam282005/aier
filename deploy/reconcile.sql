-- Read-only reconciliation queries for aier pilot operations.
-- Run before resuming writes after a restore or incident:
--   psql "$AIER_DATABASE_URL" -v ON_ERROR_STOP=1 -f deploy/reconcile.sql
--
-- Contains SELECT statements only; safe to execute while paused or active.

-- 1. Installation pause status
SELECT
    id AS installation_id,
    paused,
    control_version,
    updated_at
FROM installations
ORDER BY id;

-- 2. Active workflows with open PRs (merge_sha missing or empty)
SELECT
    w.id AS workflow_id,
    r.external_id AS issue_id,
    w.lifecycle,
    w.eligibility,
    w.control_version,
    c.repository,
    c.branch,
    c.pr_number,
    c.pr_url,
    c.head_sha,
    w.updated_at
FROM workflows w
JOIN resource_references r ON r.id = w.ticket_reference_id
JOIN changes c ON c.workflow_id = w.id
WHERE w.lifecycle IN ('active', 'paused', 'suspended', 'completing')
  AND c.pr_number IS NOT NULL
  AND COALESCE(c.merge_sha, '') = ''
ORDER BY w.updated_at ASC;

-- 3. Expired or stuck job leases
SELECT
    id AS job_id,
    workflow_id,
    kind,
    attempts,
    ready_at,
    lease_expires_at,
    ROUND(EXTRACT(EPOCH FROM (now() - lease_expires_at))::numeric, 1) AS expired_seconds,
    last_error,
    created_at
FROM jobs
WHERE status = 'pending'
  AND lease_expires_at IS NOT NULL
  AND lease_expires_at < now()
ORDER BY lease_expires_at ASC;

-- 4. Jobs with repeated failures (attempts >= 2)
SELECT
    id AS job_id,
    workflow_id,
    kind,
    status,
    attempts,
    ready_at,
    last_error,
    created_at
FROM jobs
WHERE attempts >= 2
  AND (status = 'pending' OR last_error IS NOT NULL)
ORDER BY attempts DESC, created_at ASC;

-- 5. Pending follow-up events with replied = false or resolved = false
SELECT
    f.id AS followup_id,
    f.workflow_id,
    r.external_id AS issue_id,
    c.pr_number,
    f.kind,
    f.head_sha,
    f.action,
    f.replied,
    f.resolved,
    f.status,
    f.author,
    f.path,
    f.created_at
FROM followup_events f
JOIN workflows w ON w.id = f.workflow_id
JOIN resource_references r ON r.id = w.ticket_reference_id
LEFT JOIN changes c ON c.workflow_id = w.id
WHERE f.status = 'pending'
  AND (f.replied = false OR f.resolved = false)
ORDER BY f.created_at ASC;
