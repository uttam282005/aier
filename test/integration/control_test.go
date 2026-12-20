package integration_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/runner"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

var (
	reResumeCmd   = regexp.MustCompile("`resume ([^`]+)`")
	reHandbackCmd = regexp.MustCompile("`handback ([^`]+)`")
	reApproveCmd  = regexp.MustCompile("`approve ([^`]+)`")
)

func extractID(t *testing.T, re *regexp.Regexp, text string) string {
	t.Helper()
	m := re.FindStringSubmatch(text)
	if len(m) != 2 {
		t.Fatalf("pattern %s not found in %q", re, text)
	}
	return m[1]
}

func TestApprovalsAndHumanControl(t *testing.T) {
	db := emptySchema(t)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var installation, linearConn string
	if err := db.QueryRow(`INSERT INTO installations DEFAULT VALUES RETURNING id`).Scan(&installation); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`INSERT INTO integration_connections
		(installation_id, provider, role, external_account_id, allowed_project_ids, authorized_actor_ids)
		VALUES ($1, 'linear', 'tracker', 'org', '{p1}', '{}') RETURNING id`, installation).Scan(&linearConn); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO integration_connections
		(installation_id, provider, role, external_account_id)
		VALUES ($1, 'github', 'code_host', 'inst-1')`, installation); err != nil {
		t.Fatal(err)
	}

	st := store.Store{DB: db}
	delegated := linear.Delegation{AppID: "app", DelegateID: "app", ProjectID: "p1"}
	lin := newFakeLinear(map[string]linear.Delegation{})
	gh := newFakeGitHub()
	proceed := runner.Plan{Decision: "proceed", IntendedBehavior: "change", AcceptanceCriteria: []string{"works"}}
	agent := &fakeAgent{plan: proceed, result: runner.Result{Patch: "diff --git a/x b/x\n", Summary: "Changed x."}}
	intake := &app.Intake{
		Store:      st,
		Linear:     lin,
		GitHub:     gh,
		Agent:      agent,
		Repository: "o/r",
		LeasePoll:  10 * time.Millisecond,
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}

	drain := func() {
		intake.Wait()
		for intake.RunDue(ctx) {
		}
	}
	delegate := func(issue string) {
		t.Helper()
		lin.delegations[issue] = delegated
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: "session-" + issue, IssueID: issue}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "delivery-"+issue, e); err != nil {
			t.Fatal(err)
		}
		drain()
	}
	sendCmd := func(issue, deliveryID, actorID, body string) {
		t.Helper()
		e := linear.SessionEvent{Action: linear.Prompted, OrganizationID: "org", SessionID: "session-" + issue, ActorID: actorID, Body: body}
		if err := intake.ReceiveLinearSession(ctx, linearConn, deliveryID, e); err != nil {
			t.Fatal(err)
		}
		drain()
	}
	lifecycle := func(issue string) (l string) {
		t.Helper()
		if err := db.QueryRow(`SELECT w.lifecycle FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.external_id = $1`, issue).Scan(&l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	workflowID := func(issue string) (id string) {
		t.Helper()
		if err := db.QueryRow(`SELECT w.id FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.external_id = $1`, issue).Scan(&id); err != nil {
			t.Fatal(err)
		}
		return id
	}

	t.Run("unauthorized actor is rejected (fail-closed empty allowlist and unknown actor)", func(t *testing.T) {
		delegate("c1")
		if pr, ok := gh.pr("aier/c1"); !ok || !pr.AutoMerge {
			t.Fatalf("PR %+v found=%t; want open with auto-merge", pr, ok)
		}
		// Empty authorized_actor_ids rejects even a named actor.
		sendCmd("c1", "cmd-unauth-1", "actor-admin", "pause")
		if pr, _ := gh.pr("aier/c1"); !pr.AutoMerge || lifecycle("c1") != "active" {
			t.Fatalf("auto-merge %t, lifecycle %q; want unchanged after empty-allowlist denial", pr.AutoMerge, lifecycle("c1"))
		}
		if !strings.Contains(strings.ToLower(lin.replies["session-c1"]), "not authorized") {
			t.Fatalf("reply %q; want unauthorized message", lin.replies["session-c1"])
		}
		// Now allow only actor-admin.
		if _, err := db.Exec(`UPDATE integration_connections SET authorized_actor_ids = '{actor-admin}' WHERE id = $1`, linearConn); err != nil {
			t.Fatal(err)
		}
		sendCmd("c1", "cmd-unauth-2", "actor-other", "takeover")
		if pr, _ := gh.pr("aier/c1"); !pr.AutoMerge || lifecycle("c1") != "active" {
			t.Fatalf("auto-merge %t, lifecycle %q; want unchanged after wrong-actor denial", pr.AutoMerge, lifecycle("c1"))
		}
	})

	t.Run("pause resume takeover stale resume rejected handback resumes", func(t *testing.T) {
		// Pause via Linear command.
		sendCmd("c1", "cmd-pause-1", "actor-admin", "pause")
		pr, _ := gh.pr("aier/c1")
		if pr.AutoMerge || lifecycle("c1") != "paused" {
			t.Fatalf("auto-merge %t, lifecycle %q; want off and paused", pr.AutoMerge, lifecycle("c1"))
		}
		pauseID := extractID(t, reResumeCmd, lin.replies["session-c1"])

		// Duplicate delivery of pause is ignored (no new suspension).
		var susBefore int
		if err := db.QueryRow(`SELECT count(*) FROM suspensions WHERE workflow_id = $1`, workflowID("c1")).Scan(&susBefore); err != nil {
			t.Fatal(err)
		}
		sendCmd("c1", "cmd-pause-1", "actor-admin", "pause")
		var susAfter int
		if err := db.QueryRow(`SELECT count(*) FROM suspensions WHERE workflow_id = $1`, workflowID("c1")).Scan(&susAfter); err != nil {
			t.Fatal(err)
		}
		if susAfter != susBefore {
			t.Fatalf("suspensions %d -> %d; want duplicate delivery ignored", susBefore, susAfter)
		}

		// Resume with matching pause ID.
		sendCmd("c1", "cmd-resume-1", "actor-admin", "resume "+pauseID)
		if pr, _ := gh.pr("aier/c1"); !pr.AutoMerge || lifecycle("c1") != "active" {
			t.Fatalf("auto-merge %t, lifecycle %q; want back on and active", pr.AutoMerge, lifecycle("c1"))
		}

		// Simulate an in-flight job holding a lease before takeover.
		var staleJobID, staleToken string
		if err := db.QueryRow(`INSERT INTO jobs (workflow_id, job_key, kind, params)
			VALUES ($1, 'late-worker-test', 'publish_change', '{}') RETURNING id`, workflowID("c1")).Scan(&staleJobID); err != nil {
			t.Fatal(err)
		}
		staleJob, ok, err := st.ClaimJob(ctx, staleJobID, time.Minute)
		if err != nil || !ok {
			t.Fatalf("claim stale job: %t, %v", ok, err)
		}
		staleToken = staleJob.Token

		// Take over.
		sendCmd("c1", "cmd-takeover-1", "actor-admin", "takeover")
		if pr, _ := gh.pr("aier/c1"); pr.AutoMerge || lifecycle("c1") != "takeover" {
			t.Fatalf("auto-merge %t, lifecycle %q; want off and takeover", pr.AutoMerge, lifecycle("c1"))
		}
		takeoverID := extractID(t, reHandbackCmd, lin.replies["session-c1"])
		if takeoverID == pauseID {
			t.Fatal("takeover reused old pause suspension ID")
		}

		// Late worker result cannot pass Guard after takeover invalidated its lease.
		wrote := false
		err = st.Guard(ctx, store.Job{ID: staleJobID, Token: staleToken, WorkflowID: workflowID("c1")}, func() error {
			wrote = true
			return nil
		})
		if !errors.Is(err, store.ErrLeaseLost) || wrote {
			t.Fatalf("Guard after takeover = %v, wrote=%t; want ErrLeaseLost", err, wrote)
		}

		// Delayed resume for old pause ID is rejected cleanly; takeover stays active.
		sendCmd("c1", "cmd-resume-stale", "actor-admin", "resume "+pauseID)
		if pr, _ := gh.pr("aier/c1"); pr.AutoMerge || lifecycle("c1") != "takeover" {
			t.Fatalf("auto-merge %t, lifecycle %q; want takeover still active after stale resume", pr.AutoMerge, lifecycle("c1"))
		}

		// Wrong verb (resume with takeover ID) is also rejected.
		sendCmd("c1", "cmd-resume-wrong-kind", "actor-admin", "resume "+takeoverID)
		if pr, _ := gh.pr("aier/c1"); pr.AutoMerge || lifecycle("c1") != "takeover" {
			t.Fatalf("auto-merge %t, lifecycle %q; want takeover still active after wrong-verb resume", pr.AutoMerge, lifecycle("c1"))
		}

		// Handback with current takeover ID resumes and re-enables auto-merge.
		sendCmd("c1", "cmd-handback-1", "actor-admin", "handback "+takeoverID)
		if pr, _ := gh.pr("aier/c1"); !pr.AutoMerge || lifecycle("c1") != "active" {
			t.Fatalf("auto-merge %t, lifecycle %q; want back on and active after handback", pr.AutoMerge, lifecycle("c1"))
		}
	})

	t.Run("consequential patch blocks auto-merge until approve", func(t *testing.T) {
		agent.result = runner.Result{
			Patch:   "diff --git a/migrations/0011_cleanup.sql b/migrations/0011_cleanup.sql\n+++ b/migrations/0011_cleanup.sql\n+DELETE FROM sessions;\n",
			Summary: "Delete stale sessions.",
		}
		delegate("c2")
		pr, ok := gh.pr("aier/c2")
		if !ok || pr.AutoMerge {
			t.Fatalf("PR %+v found=%t; want PR open with auto-merge blocked pending approval", pr, ok)
		}
		approvalID := extractID(t, reApproveCmd, lin.replies["session-c2"])

		// Unauthorized approve does not enable auto-merge.
		sendCmd("c2", "cmd-appr-unauth", "actor-other", "approve "+approvalID)
		if pr, _ := gh.pr("aier/c2"); pr.AutoMerge {
			t.Fatal("unauthorized approve enabled auto-merge")
		}

		// Authorized approve enables auto-merge.
		sendCmd("c2", "cmd-appr-ok", "actor-admin", "approve "+approvalID)
		if pr, _ := gh.pr("aier/c2"); !pr.AutoMerge {
			t.Fatal("auto-merge not enabled after authorized approval")
		}
		var status string
		if err := db.QueryRow(`SELECT status FROM approvals WHERE id = $1`, approvalID).Scan(&status); err != nil || status != "approved" {
			t.Fatalf("approval status %q (%v), want approved", status, err)
		}
	})

	t.Run("push after approval invalidates old approval and blocks merge", func(t *testing.T) {
		agent.result = runner.Result{
			Patch:   "diff --git a/internal/auth/guard.go b/internal/auth/guard.go\n--- a/internal/auth/guard.go\n+++ b/internal/auth/guard.go\n-checkAuth()\n",
			Summary: "Update auth guard.",
		}
		delegate("c3")
		pr, ok := gh.pr("aier/c3")
		if !ok || pr.AutoMerge {
			t.Fatalf("PR %+v found=%t; want auto-merge blocked", pr, ok)
		}
		approvalID := extractID(t, reApproveCmd, lin.replies["session-c3"])

		// Simulate a new push before approve arrives.
		gh.mu.Lock()
		for _, p := range gh.prs {
			if strings.HasSuffix(p.URL, "aier/c3") {
				p.HeadSHA = "pushed-new-head"
			}
		}
		gh.mu.Unlock()

		sendCmd("c3", "cmd-appr-stale", "actor-admin", "approve "+approvalID)
		if pr, _ := gh.pr("aier/c3"); pr.AutoMerge {
			t.Fatal("auto-merge enabled after head moved")
		}
		var status string
		if err := db.QueryRow(`SELECT status FROM approvals WHERE id = $1`, approvalID).Scan(&status); err != nil || status != "invalidated" {
			t.Fatalf("approval status %q (%v), want invalidated", status, err)
		}

		// Also verify watch invalidates an already-approved approval if head moves later.
		agent.result = runner.Result{
			Patch:   "diff --git a/internal/auth/guard2.go b/internal/auth/guard2.go\n--- a/internal/auth/guard2.go\n+++ b/internal/auth/guard2.go\n-checkAuth2()\n",
			Summary: "Update auth guard 2.",
		}
		delegate("c4")
		approval4 := extractID(t, reApproveCmd, lin.replies["session-c4"])
		sendCmd("c4", "cmd-appr-4", "actor-admin", "approve "+approval4)
		if pr, _ := gh.pr("aier/c4"); !pr.AutoMerge {
			t.Fatal("expected auto-merge on c4 after approval")
		}
		gh.mu.Lock()
		for _, p := range gh.prs {
			if strings.HasSuffix(p.URL, "aier/c4") {
				p.HeadSHA = "post-approval-push"
			}
		}
		gh.mu.Unlock()
		if _, err := db.Exec(`UPDATE jobs SET ready_at = now() WHERE kind = 'watch_pull_request' AND status = 'pending' AND workflow_id = $1`, workflowID("c4")); err != nil {
			t.Fatal(err)
		}
		drain()
		if err := db.QueryRow(`SELECT status FROM approvals WHERE id = $1`, approval4).Scan(&status); err != nil || status != "invalidated" {
			t.Fatalf("c4 approval status %q (%v) after post-approval push, want invalidated", status, err)
		}
	})
}
