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
	return s.connection(ctx, "linear", "tracker", organizationID)
}

// GitHubConnection finds the code-host connection for a GitHub App installation.
func (s Store) GitHubConnection(ctx context.Context, installationID string) (string, bool, error) {
	return s.connection(ctx, "github", "code_host", installationID)
}

func (s Store) connection(ctx context.Context, provider, role, account string) (string, bool, error) {
	var id string
	err := s.DB.QueryRowContext(ctx, `SELECT id FROM integration_connections
		WHERE provider = $1 AND role = $2 AND external_account_id = $3`, provider, role, account).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

// ProjectAllowed reports whether the connection's allowlist contains the project.
func (s Store) ProjectAllowed(ctx context.Context, connectionID, projectID string) (allowed bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT $2 = ANY (allowed_project_ids) FROM integration_connections
		WHERE id = $1`, connectionID, projectID).Scan(&allowed)
	return allowed && projectID != "", err
}

// ActorAuthorized reports whether actorID is allowed to run Linear control
// commands on the connection. Empty actorID or an empty allowlist fails closed.
func (s Store) ActorAuthorized(ctx context.Context, connectionID, actorID string) (allowed bool, err error) {
	if actorID == "" {
		return false, nil
	}
	err = s.DB.QueryRowContext(ctx, `SELECT $2 = ANY (authorized_actor_ids) FROM integration_connections
		WHERE id = $1`, connectionID, actorID).Scan(&allowed)
	return allowed, err
}

// SessionParams identifies the session and issue a session job works on.
type SessionParams struct {
	ConnectionID string `json:"connection_id"`
	SessionID    string `json:"session_id"`
	IssueID      string `json:"issue_id"`
	Stop         bool   `json:"stop,omitempty"`          // the follow-up was Linear's stop request
	Replan       bool   `json:"replan,omitempty"`        // the follow-up restarted planning
	AttemptID    string `json:"attempt_id,omitempty"`    // current attempt for publish/watch keys
	TriggerID    string `json:"trigger_id,omitempty"`    // followup_events.id for CI/review fixes
	DeliveryID   string `json:"delivery_id,omitempty"`   // source delivery for control/approval audit
	ActorID      string `json:"actor_id,omitempty"`      // Linear actor ID for control command auth
	ActivityID   string `json:"activity_id,omitempty"`   // agentActivity.id for authoritative actor lookup
	Body         string `json:"body,omitempty"`          // prompted message body
	SuspensionID string `json:"suspension_id,omitempty"` // suspension ID for pause/takeover reports
}

// ReceiveSessionCreated records a delivery, the issue's workflow, the
// session's conversation, and its acknowledgement job in one transaction. It
// returns the new job's ID, or "" when the delivery or session was already recorded.
func (s Store) ReceiveSessionCreated(ctx context.Context, connectionID, deliveryID string, e linear.SessionEvent) (jobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	if first, err := recordDelivery(ctx, tx, connectionID, deliveryID, "linear.agent_session.created", nil, nil); err != nil || !first {
		return "", err // a duplicate delivery: the first receipt scheduled the work
	}
	issueRef, err := reference(ctx, tx, connectionID, "issue", e.IssueID)
	if err != nil {
		return "", err
	}
	sessionRef, err := reference(ctx, tx, connectionID, "agent_session", e.SessionID)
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
	params := SessionParams{ConnectionID: connectionID, SessionID: e.SessionID, IssueID: e.IssueID}
	if jobID, err = schedule(ctx, tx, &workflowID, "acknowledge_session", sessionKey("acknowledge_session", params), params, 100, 0); err != nil {
		return "", err
	}
	return jobID, tx.Commit()
}

// ReceiveSessionPrompted records a follow-up message against the workflow of
// its session, and schedules its reply, in one transaction. A message for an
// unknown session is recorded without a workflow. It returns the reply job's
// ID, or "" when the delivery was already recorded.
func (s Store) ReceiveSessionPrompted(ctx context.Context, connectionID, deliveryID string, e linear.SessionEvent) (jobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var workflowID *string
	err = tx.QueryRowContext(ctx, `SELECT c.workflow_id FROM ticket_conversations c
		JOIN resource_references r ON r.id = c.conversation_reference_id
		WHERE r.connection_id = $1 AND r.resource_kind = 'agent_session' AND r.external_id = $2`,
		connectionID, e.SessionID).Scan(&workflowID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	body, _ := json.Marshal(map[string]string{"session_id": e.SessionID, "body": e.Body, "actor_id": e.ActorID})
	if first, err := recordDelivery(ctx, tx, connectionID, deliveryID, "linear.agent_session.prompted", workflowID, body); err != nil || !first {
		return "", err
	}
	p := SessionParams{
		ConnectionID: connectionID,
		SessionID:    e.SessionID,
		Stop:         e.Signal == linear.Stop,
		DeliveryID:   deliveryID,
		ActorID:      e.ActorID,
		ActivityID:   e.ActivityID,
		Body:         e.Body,
	}
	if p.Stop && workflowID != nil {
		if jobID, err = controlWithMeta(ctx, tx, *workflowID, "pause", e.SessionID, e.ActorID, deliveryID); err == nil {
			return jobID, tx.Commit()
		}
		if !errors.Is(err, ErrNotControllable) {
			return "", err
		}
		// Nothing is running; the answer says so.
	} else if workflowID != nil && !looksLikeControlCommand(e.Body) {
		// A reply to a stopped ticket with no change yet is the answer the plan waited for.
		if _, err = control(ctx, tx, *workflowID, "replan", e.SessionID); err == nil {
			p.Replan = true
		} else if !errors.Is(err, ErrNotControllable) {
			return "", err
		}
	}
	// One reply per message, so the key names the delivery rather than the session.
	if jobID, err = schedule(ctx, tx, workflowID, "answer_prompt", "answer_prompt:"+connectionID+":"+deliveryID, p, 100, 0); err != nil {
		return "", err
	}
	return jobID, tx.Commit()
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func recordDelivery(ctx context.Context, db execer, connectionID, deliveryID, kind string, workflowID *string, context []byte) (first bool, err error) {
	res, err := db.ExecContext(ctx, `INSERT INTO deliveries (connection_id, delivery_id, kind, workflow_id, context)
		VALUES ($1, $2, $3, $4, $5) ON CONFLICT DO NOTHING`, connectionID, deliveryID, kind, workflowID, context)
	if err != nil {
		return false, fmt.Errorf("record delivery: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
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

// sessionKey gives each session at most one job of a kind.
func sessionKey(kind string, p SessionParams) string {
	return kind + ":" + p.ConnectionID + ":" + p.SessionID
}

// schedule adds a job, due after delay, unless one with the same key exists,
// in which case it returns "". A workflow job's key carries the workflow's
// control version, so work after a pause and resume gets fresh keys.
func schedule(ctx context.Context, tx *sql.Tx, workflowID *string, kind, key string, p SessionParams, priority int, delay time.Duration) (id string, err error) {
	params, _ := json.Marshal(p)
	err = tx.QueryRowContext(ctx, `INSERT INTO jobs (workflow_id, job_key, kind, params, priority, ready_at)
		VALUES ($1, $2 || COALESCE(':v' || (SELECT control_version FROM workflows WHERE id = $1), ''), $3, $4, $5,
			now() + $6 * interval '1 millisecond') ON CONFLICT (job_key) DO NOTHING RETURNING id`,
		workflowID, key, kind, params, priority, delay.Milliseconds()).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("schedule %s: %w", kind, err)
	}
	return id, nil
}

// Job is a leased job. Only the holder of Token can record its outcome.
type Job struct {
	ID, Kind, Token, WorkflowID string
	Attempts                    int           // including this one
	Age                         time.Duration // since the job was scheduled, by the database clock
	Params                      json.RawMessage
}

const claim = `UPDATE jobs SET lease_token = gen_random_uuid(),
	lease_expires_at = now() + $2 * interval '1 millisecond', attempts = attempts + 1
	WHERE id = (SELECT j.id FROM jobs j
		WHERE j.status = 'pending' AND j.ready_at <= now() AND (j.lease_expires_at IS NULL OR j.lease_expires_at < now())
		  AND ($1::uuid IS NULL OR j.id = $1)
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

// ClaimJob leases one due job by ID. ok is false when it is done, not yet due,
// or leased by someone else.
func (s Store) ClaimJob(ctx context.Context, id string, lease time.Duration) (Job, bool, error) {
	return s.claim(ctx, &id, lease)
}

// ClaimDue leases the most urgent due job, including one whose earlier lease
// expired because its holder stopped.
func (s Store) ClaimDue(ctx context.Context, lease time.Duration) (Job, bool, error) {
	return s.claim(ctx, nil, lease)
}

func (s Store) claim(ctx context.Context, id *string, lease time.Duration) (job Job, ok bool, err error) {
	var ageMs int64
	err = s.DB.QueryRowContext(ctx, claim, id, lease.Milliseconds()).
		Scan(&job.ID, &job.Kind, &job.Token, &job.WorkflowID, &job.Attempts, &job.Params, &ageMs)
	job.Age = time.Duration(ageMs) * time.Millisecond
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	return job, err == nil, err
}

// ErrLeaseLost means another claimant now holds the job.
var ErrLeaseLost = errors.New("job lease lost")

// CompleteAcknowledgement completes an acknowledge_session job and schedules
// the session's assessment in the same transaction.
func (s Store) CompleteAcknowledgement(ctx context.Context, job Job, p SessionParams) error {
	return s.complete(ctx, job, "acknowledged", func(tx *sql.Tx) error {
		_, err := schedule(ctx, tx, &job.WorkflowID, "assess_session", sessionKey("assess_session", p), p, 50, 0)
		return err
	})
}

// CompleteAnswer completes an answer_prompt job.
func (s Store) CompleteAnswer(ctx context.Context, job Job) error {
	return s.complete(ctx, job, "answered", func(*sql.Tx) error { return nil })
}

// CompleteAssessment completes an assess_session job and records intake's
// decision. A delegated ticket becomes active and gets its plan, one per
// workflow however many sessions it has. A stopped ticket with no change
// plans again; any other workflow is left as it is.
func (s Store) CompleteAssessment(ctx context.Context, job Job, p SessionParams, eligibility string) error {
	return s.complete(ctx, job, eligibility, func(tx *sql.Tx) error {
		var lifecycle string
		err := tx.QueryRowContext(ctx, `UPDATE workflows SET eligibility = $2,
			lifecycle = CASE WHEN $2 = 'delegated' AND lifecycle = 'intake' THEN 'active' ELSE lifecycle END,
			updated_at = now() WHERE id = $1 RETURNING lifecycle`, job.WorkflowID, eligibility).Scan(&lifecycle)
		if err != nil || eligibility != "delegated" {
			return err
		}
		if lifecycle != "active" {
			if _, err := control(ctx, tx, job.WorkflowID, "replan", p.SessionID); !errors.Is(err, ErrNotControllable) {
				return err
			}
			return nil
		}
		_, err = schedule(ctx, tx, &job.WorkflowID, "plan_change", "plan_change:"+job.WorkflowID, p, 10, 0)
		return err
	})
}

func (s Store) complete(ctx context.Context, job Job, result string, effect func(*sql.Tx) error) error {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := release(ctx, tx, `UPDATE jobs SET status = 'done', result = $3, last_error = NULL,
		lease_token = NULL, lease_expires_at = NULL WHERE id = $1 AND lease_token = $2`, job, result); err != nil {
		return err
	}
	if err := effect(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// RetryJob releases the lease and makes the job due again after delay.
func (s Store) RetryJob(ctx context.Context, job Job, cause error, delay time.Duration) error {
	return release(ctx, s.DB, `UPDATE jobs SET last_error = $3, ready_at = now() + $4 * interval '1 millisecond',
		lease_token = NULL, lease_expires_at = NULL WHERE id = $1 AND lease_token = $2`,
		job, cause.Error(), delay.Milliseconds())
}

func release(ctx context.Context, db execer, query string, job Job, args ...any) error {
	res, err := db.ExecContext(ctx, query, append([]any{job.ID, job.Token}, args...)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrLeaseLost
	}
	return nil
}
