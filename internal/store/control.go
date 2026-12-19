package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lib/pq"
)

// ErrNotControllable means the workflow's lifecycle does not allow the action.
var ErrNotControllable = errors.New("workflow cannot take that action now")

// controls maps an action to the lifecycles it applies to and the one it sets.
var controls = map[string]struct {
	from []string
	to   string
}{
	"pause":  {[]string{"active"}, "paused"},
	"resume": {[]string{"paused"}, "active"},
	"cancel": {[]string{"active", "paused", "suspended"}, "cancelled"},
	// replan restarts a stopped ticket that has no change yet, after a reply or a new delegation.
	"replan": {[]string{"suspended", "redirected"}, "active"},
}

// Control pauses, resumes, or cancels the workflow of a Linear issue. It
// returns the job that reports a pause or cancel, which the caller may run at
// once; a resume returns "" and leaves its work to the worker.
func (s Store) Control(ctx context.Context, issueID, action string) (jobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var workflowID string
	err = tx.QueryRowContext(ctx, `SELECT w.id FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
		WHERE r.resource_kind = 'issue' AND r.external_id = $1`, issueID).Scan(&workflowID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: aier has no workflow for this issue", ErrNotControllable)
	}
	if err != nil {
		return "", err
	}
	if jobID, err = control(ctx, tx, workflowID, action); err != nil {
		return "", err
	}
	return jobID, tx.Commit()
}

// control advances the workflow's control version and invalidates its
// pending and running work, so no older job can finish or write. The row lock
// it takes waits for a write already inside Guard. A pause or cancel schedules
// its report; a resume or replan schedules the next step from what already exists.
func control(ctx context.Context, tx *sql.Tx, workflowID, action string) (jobID string, err error) {
	c, ok := controls[action]
	if !ok {
		return "", fmt.Errorf("unknown control action %q", action)
	}
	res, err := tx.ExecContext(ctx, `UPDATE workflows SET lifecycle = $2, control_version = control_version + 1,
		updated_at = now() WHERE id = $1 AND lifecycle = ANY ($3)
		  AND NOT ($4 AND EXISTS (SELECT 1 FROM changes WHERE workflow_id = $1))`,
		workflowID, c.to, pq.Array(c.from), action == "replan")
	if err != nil {
		return "", err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		var lifecycle string
		if err := tx.QueryRowContext(ctx, `SELECT lifecycle FROM workflows WHERE id = $1`, workflowID).Scan(&lifecycle); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: it is %s or already has a change", ErrNotControllable, lifecycle)
	}
	// Clearing the lease makes a running job's next store call fail with ErrLeaseLost.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'done', result = 'superseded',
		lease_token = NULL, lease_expires_at = NULL
		WHERE workflow_id = $1 AND status = 'pending'
		  AND kind IN ('plan_change', 'run_attempt', 'publish_change', 'watch_pull_request', 'complete_change', 'pause_change')`, workflowID); err != nil {
		return "", err
	}
	p, err := sessionParams(ctx, tx, workflowID)
	if err != nil {
		return "", err
	}
	if action == "pause" || action == "cancel" {
		return schedule(ctx, tx, &workflowID, action+"_change", action+"_change:"+workflowID, p, 40, 0)
	}
	var attempted bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM changes WHERE workflow_id = $1)`, workflowID).Scan(&attempted); err != nil {
		return "", err
	}
	if attempted { // publishing re-checks the head and turns auto-merge back on
		_, err = schedule(ctx, tx, &workflowID, "publish_change", "publish_change:"+workflowID, p, 20, 0)
	} else {
		_, err = schedule(ctx, tx, &workflowID, "plan_change", "plan_change:"+workflowID, p, 10, 0)
	}
	return "", err
}

// Guard runs a write that could merge code while holding the workflow's row
// lock, and only while job still holds its lease. A pause therefore either
// waits for the write and then undoes it, or prevents it.
func (s Store) Guard(ctx context.Context, job Job, write func() error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var held bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM jobs WHERE id = $2 AND lease_token = $3 AND status = 'pending')
		FROM workflows WHERE id = $1 FOR UPDATE`, job.WorkflowID, job.ID, job.Token).Scan(&held); err != nil {
		return err
	}
	if !held {
		return ErrLeaseLost
	}
	if err := write(); err != nil {
		return err
	}
	return tx.Commit()
}

// CompleteControl completes a pause or cancel report.
func (s Store) CompleteControl(ctx context.Context, job Job) error {
	return s.complete(ctx, job, "reported", func(*sql.Tx) error { return nil })
}
