package integration_test

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/runner"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

func TestWorkerLanesIsolationAndPause(t *testing.T) {
	db := emptySchema(t)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var installID, connID string
	if err := db.QueryRow(`INSERT INTO installations DEFAULT VALUES RETURNING id`).Scan(&installID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`INSERT INTO integration_connections
		(installation_id, provider, role, external_account_id, allowed_project_ids)
		VALUES ($1, 'linear', 'tracker', 'org-lanes', '{p1}') RETURNING id`, installID).Scan(&connID); err != nil {
		t.Fatal(err)
	}
	st := store.Store{DB: db}

	newWorkflow := func(issueID, sessionID string) string {
		t.Helper()
		if _, err := st.ReceiveSessionCreated(ctx, connID, "del-"+issueID, linear.SessionEvent{
			Action: linear.Created, OrganizationID: "org-lanes", SessionID: sessionID, IssueID: issueID,
		}); err != nil {
			t.Fatal(err)
		}
		var wfID string
		if err := db.QueryRow(`SELECT w.id FROM workflows w
			JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.connection_id = $1 AND r.external_id = $2`, connID, issueID).Scan(&wfID); err != nil {
			t.Fatal(err)
		}
		// Mark the auto-created acknowledge_session job done so tests control exact queued jobs.
		if _, err := db.Exec(`UPDATE jobs SET status = 'done' WHERE workflow_id = $1`, wfID); err != nil {
			t.Fatal(err)
		}
		return wfID
	}

	insertJob := func(wfID, key, kind, issueID, sessionID string) string {
		t.Helper()
		var jobID string
		params := `{"connection_id":"` + connID + `","session_id":"` + sessionID + `","issue_id":"` + issueID + `"}`
		if err := db.QueryRow(`INSERT INTO jobs (workflow_id, job_key, kind, params, priority, ready_at)
			VALUES ($1, $2, $3, $4, 10, now()) RETURNING id`, wfID, key, kind, params).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		return jobID
	}

	t.Run("blocked slow job does not block fast lane", func(t *testing.T) {
		slowWF := newWorkflow("issue-slow", "session-slow")
		fastWF := newWorkflow("issue-fast", "session-fast")

		slowStarted := make(chan struct{})
		releaseSlow := make(chan struct{})
		agent := &fakeAgent{
			result: runner.Result{Patch: "diff --git a/a b/a\n", Summary: "ok"},
			onRun: func(ctx context.Context) {
				close(slowStarted)
				select {
				case <-releaseSlow:
				case <-ctx.Done():
				}
			},
		}
		lin := newFakeLinear(map[string]linear.Delegation{})
		intake := &app.Intake{
			Store:      st,
			Linear:     lin,
			GitHub:     newFakeGitHub(),
			Agent:      agent,
			Repository: "o/r",
			Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		}

		// Queue the slow job (with an accepted scope so attempt reaches Agent.Run) before starting workers.
		if _, err := db.Exec(`INSERT INTO scopes (workflow_id, decision, intended_behavior, acceptance_criteria, message)
			VALUES ($1, 'proceed', 'do work', '{}', '')`, slowWF); err != nil {
			t.Fatal(err)
		}
		insertJob(slowWF, "slow-1", "run_attempt", "issue-slow", "session-slow")

		workCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() {
			defer close(done)
			intake.WorkConcurrent(workCtx, 1, 1)
		}()

		select {
		case <-slowStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("slow job did not start in slow lane")
		}

		// Enqueue a fast control job while the only slow worker is blocked.
		fastJobID := insertJob(fastWF, "fast-1", "pause_change", "issue-fast", "session-fast")

		deadline := time.Now().Add(5 * time.Second)
		var status string
		for time.Now().Before(deadline) {
			if err := db.QueryRow(`SELECT status FROM jobs WHERE id = $1`, fastJobID).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status == "done" {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
		if status != "done" {
			close(releaseSlow)
			cancel()
			<-done
			t.Fatalf("fast job status = %q while slow job was blocked; want done", status)
		}

		// Release the slow job and confirm WorkConcurrent shuts down cleanly.
		close(releaseSlow)
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("WorkConcurrent did not drain after cancel")
		}
	})

	t.Run("installation pause blocks mutating jobs in both lane claims", func(t *testing.T) {
		wfID := newWorkflow("issue-paused", "session-paused")
		insertJob(wfID, "paused-slow", "run_attempt", "issue-paused", "session-paused")
		insertJob(wfID, "paused-complete", "complete_change", "issue-paused", "session-paused")
		ackID := insertJob(wfID, "paused-ack", "acknowledge_session", "issue-paused", "session-paused")

		if err := st.SetInstallationPaused(ctx, installID, true); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = st.SetInstallationPaused(ctx, installID, false) })

		if _, ok, err := st.ClaimDueIn(ctx, time.Minute, store.SlowJobKinds); err != nil || ok {
			t.Fatalf("ClaimDueIn while paused = %t, %v; want false, nil", ok, err)
		}
		// Empty kinds slice in ClaimDueIn claims nothing.
		if _, ok, err := st.ClaimDueIn(ctx, time.Minute, nil); err != nil || ok {
			t.Fatalf("ClaimDueIn(nil) = %t, %v; want false, nil", ok, err)
		}
		// ClaimDueExcluding must skip complete_change (mutating) and claim acknowledge_session.
		got, ok, err := st.ClaimDueExcluding(ctx, time.Minute, store.SlowJobKinds)
		if err != nil || !ok || got.ID != ackID {
			t.Fatalf("ClaimDueExcluding while paused = (%+v, %t, %v); want ack job %s", got, ok, err, ackID)
		}
		// With acknowledge_session leased, complete_change remains blocked.
		if _, ok, err := st.ClaimDueExcluding(ctx, time.Minute, store.SlowJobKinds); err != nil || ok {
			t.Fatalf("second ClaimDueExcluding while paused = %t, %v; want false, nil", ok, err)
		}
	})

	t.Run("ClaimDueIn serializes slow jobs per workflow while allowing parallel workflows", func(t *testing.T) {
		if _, err := db.Exec(`UPDATE jobs SET status = 'done' WHERE status = 'pending'`); err != nil {
			t.Fatal(err)
		}
		wf1 := newWorkflow("issue-ser-1", "session-ser-1")
		wf2 := newWorkflow("issue-ser-2", "session-ser-2")
		insertJob(wf1, "ser-wf1-a", "run_followup", "issue-ser-1", "session-ser-1")
		insertJob(wf1, "ser-wf1-b", "run_followup", "issue-ser-1", "session-ser-1")
		insertJob(wf2, "ser-wf2-a", "run_followup", "issue-ser-2", "session-ser-2")

		j1, ok, err := st.ClaimDueIn(ctx, time.Minute, store.SlowJobKinds)
		if err != nil || !ok {
			t.Fatalf("first ClaimDueIn = %t, %v", ok, err)
		}
		j2, ok, err := st.ClaimDueIn(ctx, time.Minute, store.SlowJobKinds)
		if err != nil || !ok {
			t.Fatalf("second ClaimDueIn = %t, %v", ok, err)
		}
		if j1.WorkflowID == j2.WorkflowID {
			t.Fatalf("claimed two slow jobs for same workflow %s concurrently", j1.WorkflowID)
		}
		if _, ok, err := st.ClaimDueIn(ctx, time.Minute, store.SlowJobKinds); err != nil || ok {
			t.Fatalf("third ClaimDueIn = %t, %v; want false while wf1 already has a live slow job", ok, err)
		}
	})
}
