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

// ErrInstallationPaused means an operator paused the entire installation.
var ErrInstallationPaused = errors.New("installation is paused")

// controls maps an action to the lifecycles it applies to and the one it sets.
var controls = map[string]struct {
	from []string
	to   string
}{
	"pause":    {[]string{"active"}, "paused"},
	"resume":   {[]string{"paused"}, "active"},
	"takeover": {[]string{"active", "paused", "suspended"}, "takeover"},
	"handback": {[]string{"takeover"}, "active"},
	"cancel":   {[]string{"active", "paused", "takeover", "suspended"}, "cancelled"},
	// replan restarts a stopped ticket that has no change yet, after a reply or a new delegation.
	"replan": {[]string{"suspended", "redirected"}, "active"},
}

// Control pauses, resumes, or cancels the workflow of a Linear issue. It
// returns the report job (pause, cancel, or resume), which the caller may run at once.
func (s Store) Control(ctx context.Context, issueID, action string) (jobID string, err error) {
	return s.ControlForConnection(ctx, "", issueID, action)
}

// ControlForConnection behaves like Control, scoped to connectionID when non-empty.
func (s Store) ControlForConnection(ctx context.Context, connectionID, issueID, action string) (jobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var workflowID string
	if connectionID != "" {
		err = tx.QueryRowContext(ctx, `SELECT w.id FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.connection_id = $1 AND r.resource_kind = 'issue' AND r.external_id = $2`, connectionID, issueID).Scan(&workflowID)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT w.id FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.resource_kind = 'issue' AND r.external_id = $1`, issueID).Scan(&workflowID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%w: aier has no workflow for this issue", ErrNotControllable)
	}
	if err != nil {
		return "", err
	}
	if jobID, err = control(ctx, tx, workflowID, action, ""); err != nil {
		return "", err
	}
	return jobID, tx.Commit()
}

// control advances the workflow's control version and invalidates its
// pending and running work, so no older job can finish or write. The row lock
// it takes waits for a write already inside Guard. A pause, cancel, or resume
// schedules its report (in sessionID if given, otherwise the latest session);
// a resume or replan schedules the next step from what already exists.
func control(ctx context.Context, tx *sql.Tx, workflowID, action, sessionID string) (jobID string, err error) {
	return controlWithMeta(ctx, tx, workflowID, action, sessionID, "", "")
}

func controlWithMeta(ctx context.Context, tx *sql.Tx, workflowID, action, sessionID, actorID, deliveryID string) (jobID string, err error) {
	c, ok := controls[action]
	if !ok {
		return "", fmt.Errorf("unknown control action %q", action)
	}
	var controlVersion int64
	err = tx.QueryRowContext(ctx, `UPDATE workflows SET lifecycle = $2, control_version = control_version + 1,
		updated_at = now() WHERE id = $1 AND lifecycle = ANY ($3)
		  AND NOT ($4 AND EXISTS (SELECT 1 FROM changes WHERE workflow_id = $1))
		RETURNING control_version`,
		workflowID, c.to, pq.Array(c.from), action == "replan").Scan(&controlVersion)
	if errors.Is(err, sql.ErrNoRows) {
		var lifecycle string
		if err := tx.QueryRowContext(ctx, `SELECT lifecycle FROM workflows WHERE id = $1`, workflowID).Scan(&lifecycle); err != nil {
			return "", err
		}
		return "", fmt.Errorf("%w: it is %s or already has a change", ErrNotControllable, lifecycle)
	}
	if err != nil {
		return "", err
	}
	var suspensionID string
	switch action {
	case "pause", "takeover":
		if _, err := tx.ExecContext(ctx, `UPDATE suspensions SET active = false WHERE workflow_id = $1 AND active`, workflowID); err != nil {
			return "", err
		}
		if err := tx.QueryRowContext(ctx, `INSERT INTO suspensions (workflow_id, kind, control_version, active, created_by, source_delivery_id)
			VALUES ($1, $2, $3, true, $4, $5) RETURNING id`,
			workflowID, action, controlVersion, actorID, deliveryID).Scan(&suspensionID); err != nil {
			return "", err
		}
	case "resume", "handback", "cancel":
		if _, err := tx.ExecContext(ctx, `UPDATE suspensions SET active = false WHERE workflow_id = $1 AND active`, workflowID); err != nil {
			return "", err
		}
	}
	// Clearing the lease makes a running job's next store call fail with ErrLeaseLost.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'done', result = 'superseded',
		lease_token = NULL, lease_expires_at = NULL
		WHERE workflow_id = $1 AND status = 'pending'
		  AND kind IN ('plan_change', 'run_attempt', 'run_followup', 'publish_change', 'watch_pull_request', 'complete_change', 'pause_change', 'takeover_change', 'resume_change')`, workflowID); err != nil {
		return "", err
	}
	p, err := sessionParams(ctx, tx, workflowID)
	if err != nil {
		return "", err
	}
	if sessionID != "" {
		p.SessionID = sessionID
	}
	if suspensionID != "" {
		p.SuspensionID = suspensionID
	}
	if action == "pause" || action == "cancel" || action == "takeover" {
		return schedule(ctx, tx, &workflowID, action+"_change", action+"_change:"+workflowID, p, 40, 0)
	}
	var attemptID sql.NullString
	err = tx.QueryRowContext(ctx, `SELECT attempt_id FROM changes WHERE workflow_id = $1`, workflowID).Scan(&attemptID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	if attemptID.Valid { // publishing re-checks the head and turns auto-merge back on
		p.AttemptID = attemptID.String
		_, err = schedule(ctx, tx, &workflowID, "publish_change", attemptKey("publish_change", workflowID, p.AttemptID), p, 20, 0)
	} else {
		_, err = schedule(ctx, tx, &workflowID, "plan_change", "plan_change:"+workflowID, p, 10, 0)
	}
	if err != nil || (action != "resume" && action != "handback") {
		return "", err
	}
	return schedule(ctx, tx, &workflowID, "resume_change", "resume_change:"+workflowID, p, 40, 0)
}

// Guard runs a write that could merge code while holding the workflow's row
// lock, only while job still holds its lease and its installation is not paused.
// A pause therefore either waits for the write and then undoes it, or prevents it.
func (s Store) Guard(ctx context.Context, job Job, write func() error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var held, paused bool
	if err := tx.QueryRowContext(ctx, `SELECT
			EXISTS (SELECT 1 FROM jobs WHERE id = $2 AND lease_token = $3 AND status = 'pending'),
			i.paused
		FROM workflows w
		JOIN resource_references r ON r.id = w.ticket_reference_id
		JOIN integration_connections c ON c.id = r.connection_id
		JOIN installations i ON i.id = c.installation_id
		WHERE w.id = $1 FOR UPDATE OF w`, job.WorkflowID, job.ID, job.Token).Scan(&held, &paused); err != nil {
		return err
	}
	if !held {
		return ErrLeaseLost
	}
	if paused {
		return ErrInstallationPaused
	}
	if err := write(); err != nil {
		return err
	}
	return tx.Commit()
}

// LeaseHeld reports whether job is still pending and owned by job.Token.
func (s Store) LeaseHeld(ctx context.Context, job Job) (bool, error) {
	var held bool
	err := s.DB.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM jobs WHERE id = $1 AND status = 'pending' AND lease_token = $2
	)`, job.ID, job.Token).Scan(&held)
	return held, err
}

// SetInstallationPaused pauses or resumes an installation without altering
// individual workflows' lifecycles. When installationID is empty, it applies
// to the sole installation in the database.
func (s Store) SetInstallationPaused(ctx context.Context, installationID string, paused bool) error {
	var res sql.Result
	var err error
	if installationID != "" {
		res, err = s.DB.ExecContext(ctx, `UPDATE installations SET paused = $2,
			control_version = control_version + 1, updated_at = now() WHERE id = $1`, installationID, paused)
	} else {
		var count int
		if err = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM installations`).Scan(&count); err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("expected exactly 1 installation, found %d; pass its ID", count)
		}
		res, err = s.DB.ExecContext(ctx, `UPDATE installations SET paused = $1,
			control_version = control_version + 1, updated_at = now()`, paused)
	}
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("installation %q not found", installationID)
	}
	return nil
}

// CompleteControl completes a pause, cancel, or resume report.
func (s Store) CompleteControl(ctx context.Context, job Job) error {
	return s.complete(ctx, job, "reported", func(*sql.Tx) error { return nil })
}
