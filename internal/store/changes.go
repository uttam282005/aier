package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/uttam282005/aier/internal/integrations/github"
)

// ExtendLease gives a long job more time before others may claim it.
func (s Store) ExtendLease(ctx context.Context, job Job, lease time.Duration) error {
	return release(ctx, s.DB, `UPDATE jobs SET lease_expires_at = now() + $3 * interval '1 millisecond'
		WHERE id = $1 AND lease_token = $2`, job, lease.Milliseconds())
}

// DeferJob releases the lease and makes the job due again after delay,
// without counting it as a failure. Polling jobs use it.
func (s Store) DeferJob(ctx context.Context, job Job, delay time.Duration) error {
	return release(ctx, s.DB, `UPDATE jobs SET ready_at = now() + $3 * interval '1 millisecond',
		lease_token = NULL, lease_expires_at = NULL WHERE id = $1 AND lease_token = $2`, job, delay.Milliseconds())
}

// Attempt is one agent run's output.
type Attempt struct {
	BaseSHA, Patch, Summary string
	Usage                   json.RawMessage
}

// CompleteAttempt stores the attempt, reserves the ticket's branch, and
// schedules publishing, in one transaction.
func (s Store) CompleteAttempt(ctx context.Context, job Job, p SessionParams, a Attempt, repo, branch string) error {
	return s.complete(ctx, job, "attempted", func(tx *sql.Tx) error {
		var usage any
		if len(a.Usage) > 0 {
			usage = []byte(a.Usage)
		}
		var attemptID string
		if err := tx.QueryRowContext(ctx, `INSERT INTO attempts (workflow_id, base_sha, patch, summary, usage)
			VALUES ($1, $2, $3, $4, $5) RETURNING id`, job.WorkflowID, a.BaseSHA, []byte(a.Patch), a.Summary, usage).Scan(&attemptID); err != nil {
			return fmt.Errorf("record attempt: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO changes (workflow_id, attempt_id, repository, branch)
			VALUES ($1, $2, $3, $4)`, job.WorkflowID, attemptID, repo, branch); err != nil {
			return fmt.Errorf("reserve change: %w", err)
		}
		_, err := schedule(ctx, tx, &job.WorkflowID, "publish_change", "publish_change:"+job.WorkflowID, p, 20, 0)
		return err
	})
}

// StopWorkflow completes a job whose outcome needs a person, and suspends the workflow.
func (s Store) StopWorkflow(ctx context.Context, job Job, result string) error {
	return s.complete(ctx, job, result, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE workflows SET lifecycle = 'suspended', updated_at = now() WHERE id = $1`, job.WorkflowID)
		return err
	})
}

// Change is a ticket's change with the attempt it publishes.
type Change struct {
	AttemptID, AttemptKind, TriggerID           string
	Repository, Branch, BaseSHA, Patch, Summary string
	AttemptAt                                   time.Time
	PRNumber                                    int
	PRNodeID, PRURL, HeadSHA                    string
}

// LoadChange reads the workflow's change.
func (s Store) LoadChange(ctx context.Context, workflowID string) (c Change, err error) {
	var number sql.NullInt64
	var triggerID, nodeID, url, head sql.NullString
	var patch []byte
	err = s.DB.QueryRowContext(ctx, `SELECT a.id, a.kind, a.trigger_id, c.repository, c.branch, a.base_sha, a.patch, a.summary, a.created_at,
			c.pr_number, c.pr_node_id, c.pr_url, c.head_sha
		FROM changes c JOIN attempts a ON a.id = c.attempt_id WHERE c.workflow_id = $1`, workflowID).
		Scan(&c.AttemptID, &c.AttemptKind, &triggerID, &c.Repository, &c.Branch, &c.BaseSHA, &patch, &c.Summary, &c.AttemptAt, &number, &nodeID, &url, &head)
	c.TriggerID, c.Patch, c.PRNumber, c.PRNodeID, c.PRURL, c.HeadSHA = triggerID.String, string(patch), int(number.Int64), nodeID.String, url.String, head.String
	return c, err
}

// RecordPullRequest saves the PR and the head SHA it was verified at, before
// anything acts on it.
func (s Store) RecordPullRequest(ctx context.Context, workflowID string, pr github.PullRequest, headSHA string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE changes SET pr_number = $2, pr_node_id = $3, pr_url = $4, head_sha = $5
		WHERE workflow_id = $1`, workflowID, pr.Number, pr.NodeID, pr.URL, headSHA)
	return err
}

// watchEvery is how often a PR is polled, in case its merge webhook is missed.
const watchEvery = 2 * time.Minute

// CompletePublish completes publishing and starts watching the PR.
func (s Store) CompletePublish(ctx context.Context, job Job, p SessionParams) error {
	return s.complete(ctx, job, "published", func(tx *sql.Tx) error {
		_, err := schedule(ctx, tx, &job.WorkflowID, "watch_pull_request", attemptKey("watch_pull_request", job.WorkflowID, p.AttemptID), p, 5, watchEvery)
		return err
	})
}

// CompleteWatch records that the PR merged, scheduling completion, or closed
// unmerged, suspending the workflow.
func (s Store) CompleteWatch(ctx context.Context, job Job, p SessionParams, merged bool) error {
	if !merged {
		return s.StopWorkflow(ctx, job, "closed_unmerged")
	}
	return s.complete(ctx, job, "merged", func(tx *sql.Tx) error {
		_, err := schedule(ctx, tx, &job.WorkflowID, "complete_change", "complete_change:"+job.WorkflowID, p, 30, 0)
		return err
	})
}

// ReceivePullRequestMerged records a merge webhook and schedules completion
// for the active ticket whose PR merged. A merge of any other PR, or of a
// paused ticket's PR, is recorded only; resuming finds the merge.
func (s Store) ReceivePullRequestMerged(ctx context.Context, connectionID, deliveryID string, m github.MergedPullRequest) (jobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var workflowID, lifecycle string
	err = tx.QueryRowContext(ctx, `SELECT c.workflow_id, w.lifecycle FROM changes c JOIN workflows w ON w.id = c.workflow_id
		WHERE c.repository = $1 AND c.pr_number = $2`, m.Repository, m.Number).Scan(&workflowID, &lifecycle)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var wf *string
	if workflowID != "" {
		wf = &workflowID
	}
	if first, err := recordDelivery(ctx, tx, connectionID, deliveryID, "github.pull_request.merged", wf, nil); err != nil || !first {
		if err == nil {
			err = tx.Commit()
		}
		return "", err
	}
	// Wake sibling open PR watches in the same repository so strict
	// up-to-date branches update immediately instead of waiting for poll interval.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs j SET ready_at = now()
		FROM changes c
		WHERE j.workflow_id = c.workflow_id
		  AND j.kind = 'watch_pull_request'
		  AND j.status = 'pending'
		  AND c.repository = $1
		  AND c.pr_number <> $2`, m.Repository, m.Number); err != nil {
		return "", err
	}
	if lifecycle != "active" {
		return "", tx.Commit()
	}
	p, err := sessionParams(ctx, tx, workflowID)
	if err != nil {
		return "", err
	}
	if jobID, err = schedule(ctx, tx, wf, "complete_change", "complete_change:"+workflowID, p, 30, 0); err != nil {
		return "", err
	}
	return jobID, tx.Commit()
}

// sessionParams finds the ticket and its latest session for a workflow, so
// work started by GitHub reports in Linear.
func sessionParams(ctx context.Context, tx *sql.Tx, workflowID string) (p SessionParams, err error) {
	err = tx.QueryRowContext(ctx, `SELECT t.connection_id, s.external_id, t.external_id
		FROM workflows w
		JOIN resource_references t ON t.id = w.ticket_reference_id
		JOIN ticket_conversations c ON c.workflow_id = w.id
		JOIN resource_references s ON s.id = c.conversation_reference_id
		WHERE w.id = $1 ORDER BY c.created_at DESC LIMIT 1`, workflowID).Scan(&p.ConnectionID, &p.SessionID, &p.IssueID)
	if err != nil {
		return p, fmt.Errorf("find session for workflow: %w", err)
	}
	return p, nil
}

// SetIssueIdentifier stores the human-readable tracker key (e.g. AIR-15) for reporting.
func (s Store) SetIssueIdentifier(ctx context.Context, workflowID, identifier string) error {
	if identifier == "" {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE workflows SET issue_identifier = $2 WHERE id = $1 AND COALESCE(issue_identifier, '') <> $2`, workflowID, identifier)
	return err
}

// SetChangeHeadSHA records a new head SHA produced by the service itself
// (such as an automatic branch update) so watch does not treat it as a human push.
func (s Store) SetChangeHeadSHA(ctx context.Context, workflowID, headSHA string) error {
	if headSHA == "" {
		return nil
	}
	_, err := s.DB.ExecContext(ctx, `UPDATE changes SET head_sha = $2 WHERE workflow_id = $1`, workflowID, headSHA)
	return err
}

// MarkHumanCodeDetected flags that a non-agent commit was observed on the PR branch.
func (s Store) MarkHumanCodeDetected(ctx context.Context, workflowID string) error {
	_, err := s.DB.ExecContext(ctx, `UPDATE changes SET human_code_detected = true WHERE workflow_id = $1 AND NOT human_code_detected`, workflowID)
	return err
}

// CompleteMerge records the merge and completes the workflow.
func (s Store) CompleteMerge(ctx context.Context, job Job, mergeSHA string) error {
	return s.complete(ctx, job, "completed", func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `UPDATE changes SET merge_sha = $2 WHERE workflow_id = $1`, job.WorkflowID, mergeSHA); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE workflows SET lifecycle = 'completed', updated_at = now() WHERE id = $1`, job.WorkflowID)
		return err
	})
}
