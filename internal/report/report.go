// Package report provides read-only operational metrics and pilot outcome
// summaries directly from the PostgreSQL schema.
package report

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
)

const ackLatencyNote = "Derived from acknowledge_session.created_at to paired assess_session.created_at because jobs has no updated_at/completed_at column."

// Metrics captures a point-in-time operational snapshot of queues, workflows,
// attempts, and token usage.
type Metrics struct {
	PendingJobs          int            `json:"pending_jobs"`
	OverdueJobs          int            `json:"overdue_jobs"`
	OldestPendingSeconds float64        `json:"oldest_pending_seconds"`
	FailedJobCount       int            `json:"failed_job_count"`
	AvgAckSeconds        float64        `json:"avg_ack_seconds"`
	MaxAckSeconds        float64        `json:"max_ack_seconds"`
	AckLatencyNote       string         `json:"ack_latency_note"`
	WorkflowsByLifecycle map[string]int `json:"workflows_by_lifecycle"`
	AttemptsByKind       map[string]int `json:"attempts_by_kind"`
	InputTokens          int64          `json:"input_tokens"`
	OutputTokens         int64          `json:"output_tokens"`
}

// TicketOutcome summarizes one delegated ticket for pilot evaluation.
// HumanCodeInvolvement defaults to "unknown" and is never assumed to be "none".
type TicketOutcome struct {
	IssueID              string  `json:"issue_id"`
	IssueIdentifier      string  `json:"issue_identifier"`
	Lifecycle            string  `json:"lifecycle"`
	Eligibility          string  `json:"eligibility"`
	ScopeDecision        string  `json:"scope_decision"`
	PRURL                string  `json:"pr_url"`
	PRNumber             int     `json:"pr_number"`
	Merged               bool    `json:"merged"`
	Attempts             int     `json:"attempts"`
	FollowUps            int     `json:"follow_ups"`
	Clarifications       int     `json:"clarifications"`
	InputTokens          int64   `json:"input_tokens"`
	OutputTokens         int64   `json:"output_tokens"`
	ElapsedSeconds       float64 `json:"elapsed_seconds"`
	HumanCodeInvolvement string  `json:"human_code_involvement"`
}

// Snapshot reads current queue health, acknowledgement latency, workflow and
// attempt counts, and summed token usage without mutating the database.
//
// Because the jobs table has no updated_at or completed_at column,
// acknowledgement latency is measured honestly from acknowledge_session.created_at
// to the paired assess_session.created_at inserted in the same completion
// transaction.
func Snapshot(ctx context.Context, db *sql.DB) (Metrics, error) {
	m := Metrics{
		AckLatencyNote:       ackLatencyNote,
		WorkflowsByLifecycle: map[string]int{},
		AttemptsByKind:       map[string]int{},
	}

	if err := db.QueryRowContext(ctx, `
		SELECT
			COUNT(*) FILTER (WHERE status = 'pending'),
			COUNT(*) FILTER (WHERE status = 'pending' AND ready_at <= now()),
			COALESCE(MAX(EXTRACT(EPOCH FROM (now() - created_at))) FILTER (WHERE status = 'pending'), 0),
			COUNT(*) FILTER (WHERE status = 'pending' AND last_error IS NOT NULL)
		FROM jobs`).Scan(
		&m.PendingJobs,
		&m.OverdueJobs,
		&m.OldestPendingSeconds,
		&m.FailedJobCount,
	); err != nil {
		return Metrics{}, fmt.Errorf("query job metrics: %w", err)
	}

	if err := db.QueryRowContext(ctx, `
		SELECT
			COALESCE(AVG(EXTRACT(EPOCH FROM (a.created_at - k.created_at))), 0),
			COALESCE(MAX(EXTRACT(EPOCH FROM (a.created_at - k.created_at))), 0)
		FROM jobs k
		JOIN LATERAL (
			SELECT MIN(j.created_at) AS created_at
			FROM jobs j
			WHERE j.kind = 'assess_session'
			  AND j.workflow_id = k.workflow_id
			  AND j.params->>'connection_id' = k.params->>'connection_id'
			  AND j.params->>'session_id' = k.params->>'session_id'
			  AND j.created_at >= k.created_at
		) a ON a.created_at IS NOT NULL
		WHERE k.kind = 'acknowledge_session' AND k.status = 'done'`).Scan(
		&m.AvgAckSeconds,
		&m.MaxAckSeconds,
	); err != nil {
		return Metrics{}, fmt.Errorf("query ack latency: %w", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT lifecycle, COUNT(*) FROM workflows GROUP BY lifecycle`)
	if err != nil {
		return Metrics{}, fmt.Errorf("query workflow lifecycles: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var lifecycle string
		var count int
		if err := rows.Scan(&lifecycle, &count); err != nil {
			return Metrics{}, fmt.Errorf("scan workflow lifecycle: %w", err)
		}
		m.WorkflowsByLifecycle[lifecycle] = count
	}
	if err := rows.Err(); err != nil {
		return Metrics{}, fmt.Errorf("iterate workflow lifecycles: %w", err)
	}

	arows, err := db.QueryContext(ctx, `SELECT kind, COUNT(*) FROM attempts GROUP BY kind`)
	if err != nil {
		return Metrics{}, fmt.Errorf("query attempt kinds: %w", err)
	}
	defer arows.Close()
	for arows.Next() {
		var kind string
		var count int
		if err := arows.Scan(&kind, &count); err != nil {
			return Metrics{}, fmt.Errorf("scan attempt kind: %w", err)
		}
		m.AttemptsByKind[kind] = count
	}
	if err := arows.Err(); err != nil {
		return Metrics{}, fmt.Errorf("iterate attempt kinds: %w", err)
	}

	if err := db.QueryRowContext(ctx, `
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
		FROM attempts`).Scan(&m.InputTokens, &m.OutputTokens); err != nil {
		return Metrics{}, fmt.Errorf("query token usage: %w", err)
	}

	return m, nil
}

// PilotReport returns up to limit (default 20) delegated workflows ordered by
// creation time for pilot accounting. HumanCodeInvolvement is always reported
// as "unknown" until confirmed outside the database.
func PilotReport(ctx context.Context, db *sql.DB, limit int) ([]TicketOutcome, error) {
	if limit <= 0 {
		limit = 20
	}

	rows, err := db.QueryContext(ctx, `
		SELECT
			r.external_id,
			COALESCE(w.issue_identifier, ''),
			w.lifecycle,
			COALESCE(w.eligibility, ''),
			COALESCE(ls.decision, ''),
			COALESCE(c.pr_url, ''),
			COALESCE(c.pr_number, 0),
			COALESCE(c.merge_sha, '') <> '',
			COALESCE(c.human_code_detected, false),
			COALESCE(att.cnt, 0),
			COALESCE(fu.cnt, 0),
			COALESCE(cl.cnt, 0),
			COALESCE(att.input_tokens, 0),
			COALESCE(att.output_tokens, 0),
			GREATEST(EXTRACT(EPOCH FROM (
				CASE WHEN w.lifecycle IN ('completed', 'redirected', 'cancelled')
					 THEN w.updated_at - w.created_at
					 ELSE now() - w.created_at
				END
			)), 0)
		FROM workflows w
		JOIN resource_references r ON r.id = w.ticket_reference_id
		LEFT JOIN changes c ON c.workflow_id = w.id
		LEFT JOIN LATERAL (
			SELECT s.decision
			FROM scopes s
			WHERE s.workflow_id = w.id
			ORDER BY s.created_at DESC, s.id DESC
			LIMIT 1
		) ls ON true
		LEFT JOIN LATERAL (
			SELECT
				COUNT(*) AS cnt,
				COALESCE(SUM(CASE
					WHEN jsonb_typeof(a.usage->'input_tokens') = 'number'
					 AND (a.usage->>'input_tokens') ~ '^[0-9]+$'
					THEN (a.usage->>'input_tokens')::bigint
					ELSE 0
				END), 0) AS input_tokens,
				COALESCE(SUM(CASE
					WHEN jsonb_typeof(a.usage->'output_tokens') = 'number'
					 AND (a.usage->>'output_tokens') ~ '^[0-9]+$'
					THEN (a.usage->>'output_tokens')::bigint
					ELSE 0
				END), 0) AS output_tokens
			FROM attempts a
			WHERE a.workflow_id = w.id
		) att ON true
		LEFT JOIN LATERAL (
			SELECT COUNT(*) AS cnt
			FROM followup_events f
			WHERE f.workflow_id = w.id
		) fu ON true
		LEFT JOIN LATERAL (
			SELECT COUNT(*) AS cnt
			FROM scopes s
			WHERE s.workflow_id = w.id
			  AND s.decision IN ('clarify', 'too_large')
		) cl ON true
		WHERE w.eligibility = 'delegated'
		ORDER BY w.created_at ASC, w.id ASC
		LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("query pilot report: %w", err)
	}
	defer rows.Close()

	var out []TicketOutcome
	for rows.Next() {
		var o TicketOutcome
		var humanDetected bool
		if err := rows.Scan(
			&o.IssueID,
			&o.IssueIdentifier,
			&o.Lifecycle,
			&o.Eligibility,
			&o.ScopeDecision,
			&o.PRURL,
			&o.PRNumber,
			&o.Merged,
			&humanDetected,
			&o.Attempts,
			&o.FollowUps,
			&o.Clarifications,
			&o.InputTokens,
			&o.OutputTokens,
			&o.ElapsedSeconds,
		); err != nil {
			return nil, fmt.Errorf("scan pilot outcome: %w", err)
		}
		if humanDetected {
			o.HumanCodeInvolvement = "yes"
		} else {
			o.HumanCodeInvolvement = "unknown"
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pilot outcomes: %w", err)
	}
	return out, nil
}

// FormatPilotSummary formats outcomes as a compact markdown table and summary
// line keeping redirected, suspended, paused, active, and unknown human
// involvement visible in the denominator.
func FormatPilotSummary(outcomes []TicketOutcome) string {
	var b strings.Builder
	b.WriteString("| Issue | Lifecycle | Scope | PR | Merged | Attempts | Follow-ups | Clarifications | Tokens (in/out) | Elapsed | Human Code |\n")
	b.WriteString("| --- | --- | --- | --- | --- | ---: | ---: | ---: | ---: | ---: | --- |\n")

	var merged, redirected, suspended, paused, active, unknownHuman, yesHuman int
	redirectedByScope := map[string]int{}

	for _, o := range outcomes {
		issueLabel := o.IssueIdentifier
		if issueLabel == "" {
			issueLabel = o.IssueID
		}
		scope := o.ScopeDecision
		if scope == "" {
			scope = "-"
		}
		pr := "-"
		if o.PRNumber > 0 {
			pr = fmt.Sprintf("#%d", o.PRNumber)
		}
		mergedStr := "no"
		if o.Merged {
			mergedStr = "yes"
			merged++
		}
		human := o.HumanCodeInvolvement
		if human == "" {
			human = "unknown"
		}
		switch human {
		case "unknown":
			unknownHuman++
		case "yes":
			yesHuman++
		}
		switch o.Lifecycle {
		case "redirected":
			redirected++
			redirectedByScope[scope]++
		case "suspended":
			suspended++
		case "paused":
			paused++
		case "active":
			active++
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %s | %d | %d | %d | %d/%d | %.0fs | %s |\n",
			issueLabel, o.Lifecycle, scope, pr, mergedStr,
			o.Attempts, o.FollowUps, o.Clarifications,
			o.InputTokens, o.OutputTokens, o.ElapsedSeconds, human)
	}

	total := len(outcomes)
	redirectDetail := ""
	if redirected > 0 {
		keys := make([]string, 0, len(redirectedByScope))
		for k := range redirectedByScope {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, redirectedByScope[k]))
		}
		redirectDetail = " (" + strings.Join(parts, ", ") + ")"
	}

	fmt.Fprintf(&b, "\nSummary: %d total | %d/%d merged | %d/%d redirected%s | %d/%d suspended | %d/%d paused | %d/%d active | %d/%d human_code=yes | %d/%d human_code=unknown\n",
		total,
		merged, total,
		redirected, total, redirectDetail,
		suspended, total,
		paused, total,
		active, total,
		yesHuman, total,
		unknownHuman, total,
	)
	return b.String()
}
