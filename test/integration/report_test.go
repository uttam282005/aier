package integration_test

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/uttam282005/aier/internal/report"
	"github.com/uttam282005/aier/migrations"
)

func TestReportSnapshotPilotAndReconcileSQL(t *testing.T) {
	db := emptySchema(t)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	// 0001 + 0008: installation & connection
	var installID, connID string
	if err := db.QueryRowContext(ctx, `INSERT INTO installations (paused) VALUES (true) RETURNING id`).Scan(&installID); err != nil {
		t.Fatalf("insert installation: %v", err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO integration_connections
		(installation_id, provider, role, external_account_id, allowed_project_ids)
		VALUES ($1, 'linear', 'tracker', 'org-1', '{proj-1}') RETURNING id`, installID).Scan(&connID); err != nil {
		t.Fatalf("insert connection: %v", err)
	}

	addWorkflow := func(extID, lifecycle, eligibility, createdOffset, updatedOffset string) string {
		var refID, wfID string
		if err := db.QueryRowContext(ctx, `INSERT INTO resource_references
			(connection_id, resource_kind, external_id) VALUES ($1, 'issue', $2) RETURNING id`, connID, extID).Scan(&refID); err != nil {
			t.Fatalf("insert ref %s: %v", extID, err)
		}
		if err := db.QueryRowContext(ctx, `INSERT INTO workflows
			(ticket_reference_id, lifecycle, eligibility, created_at, updated_at)
			VALUES ($1, $2, $3, now() - $4::interval, now() - $5::interval) RETURNING id`,
			refID, lifecycle, eligibility, createdOffset, updatedOffset).Scan(&wfID); err != nil {
			t.Fatalf("insert workflow %s: %v", extID, err)
		}
		return wfID
	}

	wf1 := addWorkflow("ENG-1", "completed", "delegated", "10 minutes", "2 minutes")
	wf2 := addWorkflow("ENG-2", "active", "delegated", "8 minutes", "1 minute")
	wf3 := addWorkflow("ENG-3", "redirected", "delegated", "6 minutes", "5 minutes")
	_ = addWorkflow("ENG-4", "intake", "not_delegated", "4 minutes", "4 minutes")

	// Scopes (0006): wf1 clarified then proceeded; wf2 proceeded; wf3 redirected.
	if _, err := db.ExecContext(ctx, `INSERT INTO scopes
		(workflow_id, decision, intended_behavior, acceptance_criteria, message, created_at) VALUES
		($1, 'clarify', 'fix bug', '{tests pass}', 'which edge case?', now() - interval '9 minutes'),
		($1, 'too_large', 'split work', '{smaller}', 'too big', now() - interval '8 minutes'),
		($1, 'proceed', 'fix bug', '{tests pass}', 'proceeding', now() - interval '7 minutes'),
		($2, 'proceed', 'add flag', '{works}', 'proceeding', now() - interval '7 minutes'),
		($3, 'redirect', 'multi-repo', '{}', 'needs 2 repos', now() - interval '5 minutes 30 seconds')`,
		wf1, wf2, wf3); err != nil {
		t.Fatalf("insert scopes: %v", err)
	}

	// Attempts (0004 + 0007 + 0009): valid JSON usage, NULL usage, missing key, non-numeric value.
	var att1, att2 string
	if err := db.QueryRowContext(ctx, `INSERT INTO attempts
		(workflow_id, base_sha, patch, summary, usage, kind)
		VALUES ($1, 'base1', '\x64696666'::bytea, 'initial fix', '{"input_tokens":100,"output_tokens":25}'::jsonb, 'initial')
		RETURNING id`, wf1).Scan(&att1); err != nil {
		t.Fatalf("insert attempt 1: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO attempts
		(workflow_id, base_sha, patch, summary, usage, kind)
		VALUES ($1, 'base1', '\x64696666'::bytea, 'ci fix', '{"input_tokens":50}'::jsonb, 'ci_fix')`, wf1); err != nil {
		t.Fatalf("insert attempt 2: %v", err)
	}
	if err := db.QueryRowContext(ctx, `INSERT INTO attempts
		(workflow_id, base_sha, patch, summary, usage, kind)
		VALUES ($1, 'base2', '\x64696666'::bytea, 'open pr attempt', NULL, 'initial')
		RETURNING id`, wf2).Scan(&att2); err != nil {
		t.Fatalf("insert attempt 3: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO attempts
		(workflow_id, base_sha, patch, summary, usage, kind)
		VALUES ($1, 'base2', '\x64696666'::bytea, 'review fix', '{"input_tokens":"oops","output_tokens":15}'::jsonb, 'review_fix')`, wf2); err != nil {
		t.Fatalf("insert attempt 4: %v", err)
	}

	// Changes (0004): wf1 merged, wf2 open.
	if _, err := db.ExecContext(ctx, `INSERT INTO changes
		(workflow_id, attempt_id, repository, branch, pr_number, pr_url, head_sha, merge_sha) VALUES
		($1, $2, 'org/repo', 'aier/eng-1', 101, 'https://github.com/org/repo/pull/101', 'sha1', 'merge1'),
		($3, $4, 'org/repo', 'aier/eng-2', 102, 'https://github.com/org/repo/pull/102', 'sha2', NULL)`,
		wf1, att1, wf2, att2); err != nil {
		t.Fatalf("insert changes: %v", err)
	}

	// Follow-up events (0009): 1 pending un-replied/un-resolved, 1 done.
	if _, err := db.ExecContext(ctx, `INSERT INTO followup_events
		(workflow_id, kind, external_id, head_sha, context, replied, resolved, status) VALUES
		($1, 'review_fix', 'ev-1', 'sha2', 'please rename', false, false, 'pending'),
		($2, 'ci_fix', 'ev-2', 'sha1', 'go test failed', true, true, 'done')`,
		wf2, wf1); err != nil {
		t.Fatalf("insert followup events: %v", err)
	}

	// Jobs (0002): 2 ack+assess pairs, 1 overdue failed with expired lease, 1 future pending.
	if _, err := db.ExecContext(ctx, `INSERT INTO jobs
		(workflow_id, job_key, kind, params, status, ready_at, attempts, lease_expires_at, last_error, created_at) VALUES
		($1, 'ack:1', 'acknowledge_session', '{"connection_id":"c1","session_id":"s1"}', 'done', now() - interval '10 minutes', 1, NULL, NULL, now() - interval '10 minutes'),
		($1, 'assess:1', 'assess_session', '{"connection_id":"c1","session_id":"s1"}', 'done', now() - interval '9 minutes 58 seconds', 1, NULL, NULL, now() - interval '9 minutes 58 seconds'),
		($2, 'ack:2', 'acknowledge_session', '{"connection_id":"c1","session_id":"s2"}', 'done', now() - interval '8 minutes', 1, NULL, NULL, now() - interval '8 minutes'),
		($2, 'assess:2', 'assess_session', '{"connection_id":"c1","session_id":"s2"}', 'done', now() - interval '7 minutes 54 seconds', 1, NULL, NULL, now() - interval '7 minutes 54 seconds'),
		($2, 'stuck:1', 'run_followup', '{}', 'pending', now() - interval '2 minutes', 3, now() - interval '30 seconds', 'transient runner error', now() - interval '3 minutes'),
		($2, 'future:1', 'watch_change', '{}', 'pending', now() + interval '5 minutes', 0, NULL, NULL, now() - interval '1 minute')`,
		wf1, wf2); err != nil {
		t.Fatalf("insert jobs: %v", err)
	}

	// Verify Snapshot
	m, err := report.Snapshot(ctx, db)
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if m.PendingJobs != 2 {
		t.Errorf("PendingJobs = %d, want 2", m.PendingJobs)
	}
	if m.OverdueJobs != 1 {
		t.Errorf("OverdueJobs = %d, want 1", m.OverdueJobs)
	}
	if m.FailedJobCount != 1 {
		t.Errorf("FailedJobCount = %d, want 1", m.FailedJobCount)
	}
	if m.OldestPendingSeconds < 170 || m.OldestPendingSeconds > 210 {
		t.Errorf("OldestPendingSeconds = %.1f, want ~180", m.OldestPendingSeconds)
	}
	if math.Abs(m.AvgAckSeconds-4.0) > 0.5 {
		t.Errorf("AvgAckSeconds = %.2f, want ~4.0", m.AvgAckSeconds)
	}
	if math.Abs(m.MaxAckSeconds-6.0) > 0.5 {
		t.Errorf("MaxAckSeconds = %.2f, want ~6.0", m.MaxAckSeconds)
	}
	if m.WorkflowsByLifecycle["completed"] != 1 || m.WorkflowsByLifecycle["active"] != 1 ||
		m.WorkflowsByLifecycle["redirected"] != 1 || m.WorkflowsByLifecycle["intake"] != 1 {
		t.Errorf("WorkflowsByLifecycle = %v", m.WorkflowsByLifecycle)
	}
	if m.AttemptsByKind["initial"] != 2 || m.AttemptsByKind["ci_fix"] != 1 || m.AttemptsByKind["review_fix"] != 1 {
		t.Errorf("AttemptsByKind = %v", m.AttemptsByKind)
	}
	if m.InputTokens != 150 || m.OutputTokens != 40 {
		t.Errorf("tokens = %d/%d, want 150/40", m.InputTokens, m.OutputTokens)
	}

	// Verify PilotReport (excludes non-delegated ENG-4)
	outcomes, err := report.PilotReport(ctx, db, 0)
	if err != nil {
		t.Fatalf("PilotReport: %v", err)
	}
	if len(outcomes) != 3 {
		t.Fatalf("len(outcomes) = %d, want 3: %+v", len(outcomes), outcomes)
	}

	o1 := outcomes[0]
	if o1.IssueID != "ENG-1" || !o1.Merged || o1.PRNumber != 101 || o1.ScopeDecision != "proceed" ||
		o1.Attempts != 2 || o1.FollowUps != 1 || o1.Clarifications != 2 ||
		o1.InputTokens != 150 || o1.OutputTokens != 25 || o1.HumanCodeInvolvement != "unknown" {
		t.Errorf("unexpected ENG-1 outcome: %+v", o1)
	}
	if math.Abs(o1.ElapsedSeconds-480) > 5 {
		t.Errorf("ENG-1 ElapsedSeconds = %.1f, want ~480", o1.ElapsedSeconds)
	}

	o2 := outcomes[1]
	if o2.IssueID != "ENG-2" || o2.Merged || o2.PRNumber != 102 || o2.ScopeDecision != "proceed" ||
		o2.Attempts != 2 || o2.FollowUps != 1 || o2.Clarifications != 0 ||
		o2.InputTokens != 0 || o2.OutputTokens != 15 || o2.HumanCodeInvolvement != "unknown" {
		t.Errorf("unexpected ENG-2 outcome: %+v", o2)
	}

	o3 := outcomes[2]
	if o3.IssueID != "ENG-3" || o3.Lifecycle != "redirected" || o3.ScopeDecision != "redirect" ||
		o3.Merged || o3.HumanCodeInvolvement != "unknown" {
		t.Errorf("unexpected ENG-3 outcome: %+v", o3)
	}

	summary := report.FormatPilotSummary(outcomes)
	if !strings.Contains(summary, "1/3 merged") || !strings.Contains(summary, "3/3 human_code=unknown") {
		t.Errorf("unexpected summary:\n%s", summary)
	}

	// Verify deploy/reconcile.sql runs cleanly against migrations 0001-0009.
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "reconcile.sql"))
	if err != nil {
		t.Fatalf("read reconcile.sql: %v", err)
	}
	var cleaned strings.Builder
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		cleaned.WriteString(line)
		cleaned.WriteByte('\n')
	}
	ran := 0
	for _, stmt := range strings.Split(cleaned.String(), ";") {
		q := strings.TrimSpace(stmt)
		if q == "" {
			continue
		}
		rows, err := db.QueryContext(ctx, q)
		if err != nil {
			t.Fatalf("reconcile query %d failed: %v\nSQL:\n%s", ran+1, err, q)
		}
		count := 0
		for rows.Next() {
			count++
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("reconcile query %d rows err: %v", ran+1, err)
		}
		rows.Close()
		if count == 0 {
			t.Errorf("reconcile query %d returned 0 rows; expected fixture row(s)\nSQL:\n%s", ran+1, q)
		}
		ran++
	}
	if ran != 5 {
		t.Fatalf("ran %d reconcile queries, want 5", ran)
	}
}
