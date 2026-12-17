// Package store owns every SQL statement and transaction boundary.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/uttam282005/aier/internal/integrations/linear"
)

type Store struct{ DB *sql.DB }

// LinearConnection finds the tracker connection for a Linear workspace.
func (s Store) LinearConnection(ctx context.Context, organizationID string) (string, bool, error) {
	var id string
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM integration_connections
		WHERE provider = 'linear' AND role = 'tracker' AND external_account_id = $1`, organizationID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

// AckParams identifies the session an acknowledge_session job answers.
type AckParams struct {
	ConnectionID string `json:"connection_id"`
	SessionID    string `json:"session_id"`
}

// ReceiveLinearSession records a delivery, the issue's workflow, the session's
// conversation, and its acknowledgement job in one transaction. It returns the
// new job's ID, or "" when the delivery or session was already recorded.
func (s Store) ReceiveLinearSession(ctx context.Context, connectionID, deliveryID string, session linear.SessionCreated) (jobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	res, err := tx.ExecContext(ctx, `INSERT INTO deliveries (connection_id, delivery_id, kind)
		VALUES ($1, $2, 'linear.agent_session.created') ON CONFLICT DO NOTHING`, connectionID, deliveryID)
	if err != nil {
		return "", fmt.Errorf("record delivery: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return "", nil // duplicate delivery: the first receipt scheduled the work
	}
	issueRef, err := reference(ctx, tx, connectionID, "issue", session.IssueID)
	if err != nil {
		return "", err
	}
	sessionRef, err := reference(ctx, tx, connectionID, "agent_session", session.SessionID)
	if err != nil {
		return "", err
	}
	// The no-op update makes RETURNING yield the existing row on conflict.
	var workflowID string
	if err := tx.QueryRowContext(ctx, `INSERT INTO workflows (ticket_reference_id) VALUES ($1)
		ON CONFLICT (ticket_reference_id) DO UPDATE SET updated_at = now() RETURNING id`, issueRef).Scan(&workflowID); err != nil {
		return "", fmt.Errorf("upsert workflow: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO ticket_conversations (workflow_id, conversation_reference_id)
		VALUES ($1, $2) ON CONFLICT DO NOTHING`, workflowID, sessionRef); err != nil {
		return "", fmt.Errorf("link conversation: %w", err)
	}
	params, _ := json.Marshal(AckParams{connectionID, session.SessionID})
	err = tx.QueryRowContext(ctx, `INSERT INTO jobs (workflow_id, job_key, kind, params, priority)
		VALUES ($1, 'acknowledge_session:' || $2, 'acknowledge_session', $3, 100)
		ON CONFLICT (job_key) DO NOTHING RETURNING id`, workflowID, sessionRef, params).Scan(&jobID)
	if errors.Is(err, sql.ErrNoRows) {
		jobID, err = "", nil // a different delivery for the same session already scheduled it
	}
	if err != nil {
		return "", fmt.Errorf("schedule acknowledgement: %w", err)
	}
	return jobID, tx.Commit()
}

func reference(ctx context.Context, tx *sql.Tx, connectionID, kind, externalID string) (id string, err error) {
	err = tx.QueryRowContext(ctx, `INSERT INTO resource_references (connection_id, resource_kind, external_id)
		VALUES ($1, $2, $3) ON CONFLICT (connection_id, resource_kind, external_id)
		DO UPDATE SET external_id = EXCLUDED.external_id RETURNING id`, connectionID, kind, externalID).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("upsert %s reference: %w", kind, err)
	}
	return id, nil
}

// Job is a leased job. Only the holder of Token can record its outcome.
type Job struct {
	ID, Kind, Token string
	Params          json.RawMessage
}

// ClaimJob leases one due job by ID. ok is false when it is done, not yet due,
// or leased by someone else.
func (s Store) ClaimJob(ctx context.Context, id string, lease time.Duration) (job Job, ok bool, err error) {
	err = s.DB.QueryRowContext(ctx, `UPDATE jobs
		SET lease_token = gen_random_uuid(), lease_expires_at = now() + $2 * interval '1 millisecond', attempts = attempts + 1
		WHERE id = $1 AND status = 'pending' AND ready_at <= now()
		  AND (lease_expires_at IS NULL OR lease_expires_at < now())
		RETURNING id, kind, lease_token, params`, id, lease.Milliseconds()).Scan(&job.ID, &job.Kind, &job.Token, &job.Params)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	return job, err == nil, err
}

// ErrLeaseLost means another claimant now holds the job.
var ErrLeaseLost = errors.New("job lease lost")

// CompleteJob records the job's effect if the caller still holds the lease.
func (s Store) CompleteJob(ctx context.Context, job Job, result string) error {
	return s.release(ctx, `UPDATE jobs SET status = 'done', result = $3, last_error = NULL,
		lease_token = NULL, lease_expires_at = NULL WHERE id = $1 AND lease_token = $2`, job, result)
}

// RetryJob releases the lease and makes the job due again after delay.
func (s Store) RetryJob(ctx context.Context, job Job, cause error, delay time.Duration) error {
	return s.release(ctx, `UPDATE jobs SET last_error = $3, ready_at = now() + $4 * interval '1 millisecond',
		lease_token = NULL, lease_expires_at = NULL WHERE id = $1 AND lease_token = $2`,
		job, cause.Error(), delay.Milliseconds())
}

func (s Store) release(ctx context.Context, query string, job Job, args ...any) error {
	res, err := s.DB.ExecContext(ctx, query, append([]any{job.ID, job.Token}, args...)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseLost
	}
	return nil
}
