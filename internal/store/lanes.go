package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lib/pq"
)

// SlowJobKinds are the long-running job kinds isolated onto the slow worker lane.
var SlowJobKinds = []string{"plan_change", "run_attempt", "run_followup", "publish_change"}

const claimLaneQuery = `UPDATE jobs SET lease_token = gen_random_uuid(),
	lease_expires_at = now() + $1 * interval '1 millisecond', attempts = attempts + 1
	WHERE id = (SELECT j.id FROM jobs j
		WHERE j.status = 'pending' AND j.ready_at <= now() AND (j.lease_expires_at IS NULL OR j.lease_expires_at < now())
		  AND %s
		  AND (j.kind NOT IN ('plan_change', 'run_attempt', 'run_followup', 'publish_change', 'complete_change')
			OR NOT EXISTS (
			  SELECT 1 FROM workflows w
			  JOIN resource_references r ON r.id = w.ticket_reference_id
			  JOIN integration_connections c ON c.id = r.connection_id
			  JOIN installations i ON i.id = c.installation_id
			  WHERE w.id = j.workflow_id AND i.paused
			))
		ORDER BY j.priority DESC, j.ready_at LIMIT 1 FOR UPDATE OF j SKIP LOCKED)
	RETURNING id, kind, lease_token, COALESCE(workflow_id::text, ''), attempts, params,
		(extract(epoch FROM now() - created_at) * 1000)::bigint`

// ClaimDueIn leases the most urgent due job whose kind is in kinds. At most
// one in-kind job may be leased per workflow at a time, so simultaneous PR
// review comments or CI failures on the same ticket run sequentially instead
// of racing each other's branch head.
func (s Store) ClaimDueIn(ctx context.Context, lease time.Duration, kinds []string) (Job, bool, error) {
	if len(kinds) == 0 {
		return Job{}, false, nil
	}
	pred := `j.kind = ANY($2::text[])
		  AND (j.workflow_id IS NULL OR NOT EXISTS (
		    SELECT 1 FROM jobs j2
		    WHERE j2.workflow_id = j.workflow_id
		      AND j2.status = 'pending'
		      AND j2.lease_expires_at >= now()
		      AND j2.kind = ANY($2::text[])
		  ))`
	return s.claimLane(ctx, pred, lease, kinds)
}

// ClaimDueExcluding leases the most urgent due job whose kind is not in kinds.
func (s Store) ClaimDueExcluding(ctx context.Context, lease time.Duration, kinds []string) (Job, bool, error) {
	return s.claimLane(ctx, "NOT (j.kind = ANY($2::text[]))", lease, kinds)
}

func (s Store) claimLane(ctx context.Context, pred string, lease time.Duration, kinds []string) (job Job, ok bool, err error) {
	if kinds == nil {
		kinds = []string{}
	}
	var ageMs int64
	err = s.DB.QueryRowContext(ctx, fmt.Sprintf(claimLaneQuery, pred), lease.Milliseconds(), pq.Array(kinds)).
		Scan(&job.ID, &job.Kind, &job.Token, &job.WorkflowID, &job.Attempts, &job.Params, &ageMs)
	job.Age = time.Duration(ageMs) * time.Millisecond
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	return job, err == nil, err
}
