package store

import (
	"context"
	"database/sql"

	"github.com/lib/pq"
	"github.com/uttam282005/aier/internal/runner"
)

// CompletePlan records the agent's plan and acts on its decision in one
// transaction: proceed schedules the coding attempt, clarify and too_large
// wait for a reply, redirect and incident hand the ticket back to the team.
func (s Store) CompletePlan(ctx context.Context, job Job, p SessionParams, plan runner.Plan) error {
	return s.complete(ctx, job, plan.Decision, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO scopes (workflow_id, decision, intended_behavior, acceptance_criteria, message)
			VALUES ($1, $2, $3, COALESCE($4::text[], '{}'), $5)`, job.WorkflowID, plan.Decision, plan.IntendedBehavior,
			pq.Array(plan.AcceptanceCriteria), plan.Message); err != nil {
			return err
		}
		lifecycle := "suspended"
		switch plan.Decision {
		case "proceed":
			_, err := schedule(ctx, tx, &job.WorkflowID, "run_attempt", "run_attempt:"+job.WorkflowID, p, 10, 0)
			return err
		case "redirect", "incident":
			lifecycle = "redirected"
		}
		_, err := tx.ExecContext(ctx, `UPDATE workflows SET lifecycle = $2, updated_at = now() WHERE id = $1`, job.WorkflowID, lifecycle)
		return err
	})
}

// AcceptedScope returns the workflow's latest proceed plan.
func (s Store) AcceptedScope(ctx context.Context, workflowID string) (p runner.Plan, err error) {
	p.Decision = "proceed"
	err = s.DB.QueryRowContext(ctx, `SELECT intended_behavior, acceptance_criteria FROM scopes
		WHERE workflow_id = $1 AND decision = 'proceed' ORDER BY created_at DESC LIMIT 1`, workflowID).
		Scan(&p.IntendedBehavior, pq.Array(&p.AcceptanceCriteria))
	return p, err
}

// Conversation returns what aier asked and what people replied on the
// ticket, oldest first, for the next plan.
func (s Store) Conversation(ctx context.Context, workflowID string) ([]string, error) {
	rows, err := s.DB.QueryContext(ctx, `SELECT line FROM (
			SELECT created_at AS at, 'aier: ' || message AS line FROM scopes WHERE workflow_id = $1 AND message <> ''
			UNION ALL
			SELECT received_at, 'reply: ' || (context->>'body') FROM deliveries
			WHERE workflow_id = $1 AND kind = 'linear.agent_session.prompted' AND context->>'body' <> ''
		) t ORDER BY at`, workflowID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			return nil, err
		}
		lines = append(lines, line)
	}
	return lines, rows.Err()
}

// WorkflowState reports a workflow's lifecycle and whether it has a change.
func (s Store) WorkflowState(ctx context.Context, workflowID string) (lifecycle string, changed bool, err error) {
	err = s.DB.QueryRowContext(ctx, `SELECT lifecycle, EXISTS (SELECT 1 FROM changes WHERE workflow_id = w.id)
		FROM workflows w WHERE id = $1`, workflowID).Scan(&lifecycle, &changed)
	return lifecycle, changed, err
}
