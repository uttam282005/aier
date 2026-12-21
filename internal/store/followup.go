package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/uttam282005/aier/internal/integrations/github"
)

// FollowUpEvent is a recorded CI failure or PR review comment event.
type FollowUpEvent struct {
	ID, WorkflowID, Kind, ExternalID, HeadSHA string
	CommentID                                 int64
	Author, Path, Context                     string
	Action, ReplyBody                         string
	Replied, Resolved                         bool
	Status                                    string
}

// ReceiveFollowUp records a GitHub CI failure or review comment webhook and
// schedules run_followup for the matching active workflow. Duplicates, bots,
// unknown PRs, and non-active workflows are recorded (when known) without work.
func (s Store) ReceiveFollowUp(ctx context.Context, connectionID, deliveryID string, f github.FollowUpEvent) (jobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var workflowID, lifecycle string
	if f.PRNumber != 0 {
		err = tx.QueryRowContext(ctx, `SELECT c.workflow_id, w.lifecycle FROM changes c JOIN workflows w ON w.id = c.workflow_id
			WHERE c.repository = $1 AND c.pr_number = $2`, f.Repository, f.PRNumber).Scan(&workflowID, &lifecycle)
	} else {
		err = tx.QueryRowContext(ctx, `SELECT c.workflow_id, w.lifecycle FROM changes c JOIN workflows w ON w.id = c.workflow_id
			WHERE c.repository = $1 AND c.head_sha = $2`, f.Repository, f.HeadSHA).Scan(&workflowID, &lifecycle)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var wf *string
	if workflowID != "" {
		wf = &workflowID
	}
	if first, err := recordDelivery(ctx, tx, connectionID, deliveryID, "github."+f.Kind, wf, nil); err != nil || !first || lifecycle != "active" {
		if err == nil {
			err = tx.Commit()
		}
		return "", err
	}
	var eventID string
	err = tx.QueryRowContext(ctx, `INSERT INTO followup_events (workflow_id, kind, external_id, head_sha, comment_id, author, path, context)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (workflow_id, kind, external_id) DO NOTHING RETURNING id`,
		workflowID, f.Kind, f.ExternalID, f.HeadSHA, f.CommentID, f.Author, f.Path, f.Context).Scan(&eventID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", tx.Commit()
	}
	if err != nil {
		return "", fmt.Errorf("record follow-up event: %w", err)
	}
	p, err := sessionParams(ctx, tx, workflowID)
	if err != nil {
		return "", err
	}
	p.TriggerID = eventID
	if jobID, err = schedule(ctx, tx, wf, "run_followup", "run_followup:"+eventID, p, 15, 0); err != nil {
		return "", err
	}
	return jobID, tx.Commit()
}

// LoadFollowUp reads a follow-up event by ID.
func (s Store) LoadFollowUp(ctx context.Context, eventID string) (e FollowUpEvent, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT id, workflow_id, kind, external_id, head_sha, comment_id, author, path, context,
			action, reply_body, replied, resolved, status
		FROM followup_events WHERE id = $1`, eventID).
		Scan(&e.ID, &e.WorkflowID, &e.Kind, &e.ExternalID, &e.HeadSHA, &e.CommentID, &e.Author, &e.Path, &e.Context,
			&e.Action, &e.ReplyBody, &e.Replied, &e.Resolved, &e.Status)
	return e, err
}

// FollowUpCount returns how many follow-up coding attempts have run for a workflow.
func (s Store) FollowUpCount(ctx context.Context, workflowID string) (n int, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT count(*) FROM attempts WHERE workflow_id = $1 AND kind <> 'initial'`, workflowID).Scan(&n)
	return n, err
}

// CompleteFollowUpAttempt stores a follow-up attempt built on a.BaseSHA,
// points changes.attempt_id to it, records the review decision/reply (if any),
// and schedules publish_change under a key unique to this attempt.
func (s Store) CompleteFollowUpAttempt(ctx context.Context, job Job, p SessionParams, a Attempt, kind, action, replyBody string) error {
	return s.complete(ctx, job, "followed_up", func(tx *sql.Tx) error {
		var usage any
		if len(a.Usage) > 0 {
			usage = []byte(a.Usage)
		}
		var trigger any
		if p.TriggerID != "" {
			trigger = p.TriggerID
		}
		var attemptID string
		if err := tx.QueryRowContext(ctx, `INSERT INTO attempts (workflow_id, base_sha, parent_head_sha, patch, summary, usage, kind, trigger_id)
			VALUES ($1, $2, $2, $3, $4, $5, $6, $7) RETURNING id`,
			job.WorkflowID, a.BaseSHA, []byte(a.Patch), a.Summary, usage, kind, trigger).Scan(&attemptID); err != nil {
			return fmt.Errorf("record follow-up attempt: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE changes SET attempt_id = $2 WHERE workflow_id = $1`, job.WorkflowID, attemptID); err != nil {
			return fmt.Errorf("point change to follow-up attempt: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE jobs SET status = 'done', result = 'superseded',
			lease_token = NULL, lease_expires_at = NULL
			WHERE workflow_id = $1 AND kind = 'watch_pull_request' AND status = 'pending'`, job.WorkflowID); err != nil {
			return fmt.Errorf("supersede old PR watchers: %w", err)
		}
		if p.TriggerID != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE followup_events SET action = $2, reply_body = $3 WHERE id = $1`,
				p.TriggerID, action, replyBody); err != nil {
				return err
			}
		}
		p.AttemptID = attemptID
		_, err := schedule(ctx, tx, &job.WorkflowID, "publish_change", attemptKey("publish_change", job.WorkflowID, attemptID), p, 20, 0)
		return err
	})
}

// CompleteFollowUpNoCode completes a review follow-up that required no code push
// (reply_only or escalate). When suspend is true, it also suspends the workflow.
func (s Store) CompleteFollowUpNoCode(ctx context.Context, job Job, result, eventID, action, replyBody string, replied, suspend bool) error {
	return s.complete(ctx, job, result, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE followup_events
			SET status = 'done', action = $2, reply_body = $3, replied = $4 WHERE id = $1`,
			eventID, action, replyBody, replied); err != nil {
			return err
		}
		if suspend {
			_, err := tx.ExecContext(ctx, `UPDATE workflows SET lifecycle = 'suspended', updated_at = now() WHERE id = $1`, job.WorkflowID)
			return err
		}
		return nil
	})
}

// MarkFollowUpSkipped completes a follow-up job whose trigger is no longer
// relevant (for example, stale head or closed PR).
func (s Store) MarkFollowUpSkipped(ctx context.Context, job Job, result, eventID string) error {
	return s.complete(ctx, job, result, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE followup_events SET status = 'skipped' WHERE id = $1`, eventID)
		return err
	})
}

// RescheduleFollowUpForMovedHead discards a stale follow-up publish job without
// pushing and schedules a fresh run_followup against newHeadSHA.
func (s Store) RescheduleFollowUpForMovedHead(ctx context.Context, job Job, p SessionParams, newHeadSHA string) error {
	return s.complete(ctx, job, "head_moved_rescheduled", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE followup_events SET head_sha = $2 WHERE id = $1`, p.TriggerID, newHeadSHA); err != nil {
			return err
		}
		p.AttemptID = ""
		_, err := schedule(ctx, tx, &job.WorkflowID, "run_followup", "run_followup:"+p.TriggerID+":"+newHeadSHA, p, 15, 0)
		return err
	})
}

// MarkFollowUpReplied records that a review thread reply was posted.
func (s Store) MarkFollowUpReplied(ctx context.Context, eventID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE followup_events SET replied = true WHERE id = $1`, eventID)
	return err
}

// MarkFollowUpResolved records that a routine review thread was resolved.
func (s Store) MarkFollowUpResolved(ctx context.Context, eventID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE followup_events SET resolved = true WHERE id = $1`, eventID)
	return err
}

// MarkFollowUpDone marks a follow-up event complete after publishing.
func (s Store) MarkFollowUpDone(ctx context.Context, eventID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE followup_events SET status = 'done' WHERE id = $1`, eventID)
	return err
}

// WorkflowTokens sums recorded input and output token usage across all attempts for a workflow.
func (s Store) WorkflowTokens(ctx context.Context, workflowID string) (inputTokens, outputTokens int64, err error) {
	err = s.DB.QueryRowContext(ctx, `
		SELECT
			COALESCE(SUM(CASE
				WHEN jsonb_typeof(usage->'input_tokens') = 'number'
				 AND (usage->>'input_tokens') ~ '^[0-9]+$'
				THEN (usage->>'input_tokens')::bigint
				ELSE 0
			END), 0),
			COALESCE(SUM(CASE
				WHEN jsonb_typeof(usage->'output_tokens') = 'number'
				 AND (usage->>'output_tokens') ~ '^[0-9]+$'
				THEN (usage->>'output_tokens')::bigint
				ELSE 0
			END), 0)
		FROM attempts
		WHERE workflow_id = $1`, workflowID).Scan(&inputTokens, &outputTokens)
	return inputTokens, outputTokens, err
}

func attemptKey(kind, workflowID, attemptID string) string {
	if attemptID == "" {
		return kind + ":" + workflowID
	}
	return kind + ":" + workflowID + ":" + attemptID
}
