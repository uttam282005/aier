package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrStaleSuspension means a resume or handback command did not match the
	// workflow's currently active suspension ID and kind.
	ErrStaleSuspension = errors.New("suspension ID does not match the active suspension")
	// ErrApprovalInvalid means an approve command referenced a missing, decided,
	// invalidated, or head-SHA-mismatched approval.
	ErrApprovalInvalid = errors.New("approval is not valid for the current head")
)

// Suspension is a persisted pause or takeover barrier on a workflow.
type Suspension struct {
	ID               string
	WorkflowID       string
	Kind             string // pause or takeover
	ControlVersion   int64
	Active           bool
	CreatedBy        string
	SourceDeliveryID string
	CreatedAt        time.Time
}

// Approval is an explicit approval request tied to a PR head SHA.
type Approval struct {
	ID               string
	WorkflowID       string
	RequestKind      string
	Reason           string
	HeadSHA          string
	Status           string // pending, approved, invalidated
	DecidedBy        string
	SourceDeliveryID string
	CreatedAt        time.Time
	DecidedAt        sql.NullTime
}

// looksLikeControlCommand keeps prompted control commands from triggering a
// replan before answer_prompt checks actor authorization.
func looksLikeControlCommand(body string) bool {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(body), "\n", 2)[0])
	if len(line) >= 2 && strings.HasPrefix(line, "`") && strings.HasSuffix(line, "`") {
		line = strings.TrimSpace(line[1 : len(line)-1])
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return false
	}
	verb := strings.ToLower(fields[0])
	switch len(fields) {
	case 1:
		return verb == "pause" || verb == "cancel" || verb == "takeover"
	case 2:
		return verb == "resume" || verb == "handback" || verb == "approve"
	default:
		return false
	}
}

// ActiveSuspension returns the workflow's currently active pause or takeover suspension.
func (s Store) ActiveSuspension(ctx context.Context, workflowID string) (sus Suspension, found bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT id, workflow_id, kind, control_version, active, created_by, source_delivery_id, created_at
		FROM suspensions WHERE workflow_id = $1 AND active`, workflowID).
		Scan(&sus.ID, &sus.WorkflowID, &sus.Kind, &sus.ControlVersion, &sus.Active, &sus.CreatedBy, &sus.SourceDeliveryID, &sus.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Suspension{}, false, nil
	}
	return sus, err == nil, err
}

// ApplyControlCommand executes an authorized Linear control command and marks
// its answer_prompt job done in one transaction. For resume and handback,
// suspensionID must match the workflow's active suspension ID and kind.
func (s Store) ApplyControlCommand(ctx context.Context, job Job, action, suspensionID, sessionID, actorID, deliveryID string) (reportJobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	if action == "resume" || action == "handback" {
		var lifecycle string
		if err := tx.QueryRowContext(ctx, `SELECT lifecycle FROM workflows WHERE id = $1 FOR UPDATE`, job.WorkflowID).Scan(&lifecycle); err != nil {
			return "", err
		}
		var activeID, activeKind string
		err = tx.QueryRowContext(ctx, `SELECT id, kind FROM suspensions WHERE workflow_id = $1 AND active`, job.WorkflowID).Scan(&activeID, &activeKind)
		if errors.Is(err, sql.ErrNoRows) {
			return "", ErrStaleSuspension
		}
		if err != nil {
			return "", err
		}
		wantKind := "pause"
		if action == "handback" {
			wantKind = "takeover"
		}
		if activeID != suspensionID || activeKind != wantKind {
			return "", ErrStaleSuspension
		}
	}
	reportJobID, err = controlWithMeta(ctx, tx, job.WorkflowID, action, sessionID, actorID, deliveryID)
	if err != nil {
		return "", err
	}
	if err := release(ctx, tx, `UPDATE jobs SET status = 'done', result = $3, last_error = NULL,
		lease_token = NULL, lease_expires_at = NULL WHERE id = $1 AND lease_token = $2`, job, action); err != nil {
		return "", err
	}
	return reportJobID, tx.Commit()
}

// InvalidateStaleApprovals marks any non-invalidated approval for a different
// head SHA on workflowID as invalidated.
func (s Store) InvalidateStaleApprovals(ctx context.Context, workflowID, currentHeadSHA string) (int64, error) {
	res, err := s.DB.ExecContext(ctx, `UPDATE approvals SET status = 'invalidated'
		WHERE workflow_id = $1 AND status <> 'invalidated' AND head_sha <> $2`, workflowID, currentHeadSHA)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// GetApprovalForHead returns the latest non-invalidated approval for (workflowID, headSHA).
func (s Store) GetApprovalForHead(ctx context.Context, workflowID, headSHA string) (a Approval, found bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT id, workflow_id, request_kind, reason, head_sha, status, decided_by, source_delivery_id, created_at, decided_at
		FROM approvals WHERE workflow_id = $1 AND head_sha = $2 AND status <> 'invalidated'
		ORDER BY created_at DESC LIMIT 1`, workflowID, headSHA).
		Scan(&a.ID, &a.WorkflowID, &a.RequestKind, &a.Reason, &a.HeadSHA, &a.Status, &a.DecidedBy, &a.SourceDeliveryID, &a.CreatedAt, &a.DecidedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, false, nil
	}
	return a, err == nil, err
}

// GetApproval looks up an approval by ID (safely returning found=false for invalid UUID text).
func (s Store) GetApproval(ctx context.Context, approvalID string) (a Approval, found bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT id, workflow_id, request_kind, reason, head_sha, status, decided_by, source_delivery_id, created_at, decided_at
		FROM approvals WHERE id::text = $1`, approvalID).
		Scan(&a.ID, &a.WorkflowID, &a.RequestKind, &a.Reason, &a.HeadSHA, &a.Status, &a.DecidedBy, &a.SourceDeliveryID, &a.CreatedAt, &a.DecidedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, false, nil
	}
	return a, err == nil, err
}

// EnsureApproval invalidates approvals for older heads and returns the existing
// active approval for headSHA, or inserts a new pending approval.
func (s Store) EnsureApproval(ctx context.Context, workflowID, kind, reason, headSHA string) (a Approval, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return Approval{}, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM workflows WHERE id = $1 FOR UPDATE`, workflowID); err != nil {
		return Approval{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE approvals SET status = 'invalidated'
		WHERE workflow_id = $1 AND status <> 'invalidated' AND head_sha <> $2`, workflowID, headSHA); err != nil {
		return Approval{}, err
	}
	err = tx.QueryRowContext(ctx, `SELECT id, workflow_id, request_kind, reason, head_sha, status, decided_by, source_delivery_id, created_at, decided_at
		FROM approvals WHERE workflow_id = $1 AND head_sha = $2 AND status <> 'invalidated'
		ORDER BY created_at DESC LIMIT 1`, workflowID, headSHA).
		Scan(&a.ID, &a.WorkflowID, &a.RequestKind, &a.Reason, &a.HeadSHA, &a.Status, &a.DecidedBy, &a.SourceDeliveryID, &a.CreatedAt, &a.DecidedAt)
	if err == nil {
		return a, tx.Commit()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Approval{}, err
	}
	err = tx.QueryRowContext(ctx, `INSERT INTO approvals (workflow_id, request_kind, reason, head_sha, status)
		VALUES ($1, $2, $3, $4, 'pending')
		RETURNING id, workflow_id, request_kind, reason, head_sha, status, decided_by, source_delivery_id, created_at, decided_at`,
		workflowID, kind, reason, headSHA).
		Scan(&a.ID, &a.WorkflowID, &a.RequestKind, &a.Reason, &a.HeadSHA, &a.Status, &a.DecidedBy, &a.SourceDeliveryID, &a.CreatedAt, &a.DecidedAt)
	if err != nil {
		return Approval{}, fmt.Errorf("create approval: %w", err)
	}
	return a, tx.Commit()
}

// ApproveCommand marks a pending approval approved for currentHeadSHA, completes
// the answer_prompt job, and schedules publish_change to enable auto-merge.
func (s Store) ApproveCommand(ctx context.Context, job Job, p SessionParams, approvalID, currentHeadSHA string) (publishJobID string, err error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()

	var lifecycle string
	if err := tx.QueryRowContext(ctx, `SELECT lifecycle FROM workflows WHERE id = $1 FOR UPDATE`, job.WorkflowID).Scan(&lifecycle); err != nil {
		return "", err
	}
	if lifecycle != "active" {
		return "", fmt.Errorf("%w: it is %s", ErrNotControllable, lifecycle)
	}
	var id, status, headSHA string
	err = tx.QueryRowContext(ctx, `SELECT id, status, head_sha FROM approvals
		WHERE id::text = $1 AND workflow_id = $2 FOR UPDATE`, approvalID, job.WorkflowID).Scan(&id, &status, &headSHA)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrApprovalInvalid
	}
	if err != nil {
		return "", err
	}
	if status != "pending" || headSHA != currentHeadSHA {
		return "", ErrApprovalInvalid
	}
	if _, err := tx.ExecContext(ctx, `UPDATE approvals SET status = 'approved', decided_by = $2,
		source_delivery_id = $3, decided_at = now() WHERE id = $1`, id, p.ActorID, p.DeliveryID); err != nil {
		return "", err
	}
	if err := release(ctx, tx, `UPDATE jobs SET status = 'done', result = $3, last_error = NULL,
		lease_token = NULL, lease_expires_at = NULL WHERE id = $1 AND lease_token = $2`, job, "approved"); err != nil {
		return "", err
	}
	publishParams := SessionParams{
		ConnectionID: p.ConnectionID,
		SessionID:    p.SessionID,
		IssueID:      p.IssueID,
	}
	if err := tx.QueryRowContext(ctx, `SELECT t.external_id FROM workflows w
		JOIN resource_references t ON t.id = w.ticket_reference_id WHERE w.id = $1`, job.WorkflowID).Scan(&publishParams.IssueID); err != nil {
		return "", err
	}
	publishJobID, err = schedule(ctx, tx, &job.WorkflowID, "publish_change", "publish_change:"+job.WorkflowID+":approval:"+id, publishParams, 20, 0)
	if err != nil {
		return "", err
	}
	return publishJobID, tx.Commit()
}
