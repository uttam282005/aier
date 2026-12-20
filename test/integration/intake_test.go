package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

// fakeLinear records calls. With loseAckResponse set, Acknowledge posts the
// activity but reports failure, as when Linear's response is lost.
type fakeLinear struct {
	mu              sync.Mutex
	posts           int // acknowledgements
	acked           map[string]bool
	replies         map[string]string // latest response per session
	activities      map[string][]string
	delegations     map[string]linear.Delegation
	states          map[string]string // issue -> state type
	events          []string          // responses and state moves, in order
	activityActors  map[string]string // activityID -> userID for ReadActivityActor
	ackErr          error
	loseAckResponse bool
}

func newFakeLinear(delegations map[string]linear.Delegation) *fakeLinear {
	return &fakeLinear{acked: map[string]bool{}, replies: map[string]string{}, activities: map[string][]string{},
		delegations: delegations, states: map[string]string{}}
}

func (f *fakeLinear) Acknowledge(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.ackErr != nil && !f.loseAckResponse {
		return f.ackErr
	}
	f.posts++
	f.acked[sessionID] = true
	return f.ackErr
}

func (f *fakeLinear) Posted(_ context.Context, sessionID, marker string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if marker == linear.AckBody {
		return f.acked[sessionID], nil
	}
	for _, body := range f.activities[sessionID] {
		if strings.Contains(body, marker) {
			return true, nil
		}
	}
	return false, nil
}

func (f *fakeLinear) Think(_ context.Context, sessionID, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.activities[sessionID] = append(f.activities[sessionID], body)
	return nil
}

func (f *fakeLinear) Respond(_ context.Context, sessionID, body string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.replies[sessionID] = body
	f.activities[sessionID] = append(f.activities[sessionID], body)
	f.events = append(f.events, "respond "+body)
	return nil
}

func (f *fakeLinear) ReadIssue(_ context.Context, issueID string) (linear.Issue, error) {
	return linear.Issue{ID: issueID, Identifier: strings.ToUpper(issueID), Title: "Fix " + issueID, Description: "Details",
		URL: "https://linear.app/t/issue/" + issueID}, nil
}

func (f *fakeLinear) MoveIssue(_ context.Context, issueID, stateType string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.states[issueID] = stateType
	f.events = append(f.events, "move "+issueID+" "+stateType)
	return nil
}

func (f *fakeLinear) ReadDelegation(_ context.Context, issueID string) (linear.Delegation, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.delegations[issueID], nil
}

func (f *fakeLinear) ReadActivityActor(_ context.Context, activityID string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.activityActors[activityID], nil
}

func (f *fakeLinear) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posts
}

func TestLinearIntake(t *testing.T) {
	db := emptySchema(t)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var installation string
	if err := db.QueryRow("INSERT INTO installations DEFAULT VALUES RETURNING id").Scan(&installation); err != nil {
		t.Fatal(err)
	}
	// org-1 allows project p1. org-2 allows nothing.
	for org, projects := range map[string]string{"org-1": "{p1}", "org-2": "{}"} {
		if _, err := db.Exec(`INSERT INTO integration_connections
			(installation_id, provider, role, external_account_id, allowed_project_ids)
			VALUES ($1, 'linear', 'tracker', $2, $3)`, installation, org, projects); err != nil {
			t.Fatal(err)
		}
	}
	st := store.Store{DB: db}
	conn1, ok, err := st.LinearConnection(ctx, "org-1")
	if err != nil || !ok {
		t.Fatalf("org-1 connection: %t, %v", ok, err)
	}
	conn2, _, _ := st.LinearConnection(ctx, "org-2")
	if _, ok, err := st.LinearConnection(ctx, "org-unknown"); ok || err != nil {
		t.Fatalf("unknown workspace resolved: %t, %v", ok, err)
	}

	delegated := linear.Delegation{AppID: "app", DelegateID: "app", ProjectID: "p1"}
	fake := newFakeLinear(map[string]linear.Delegation{
		"issue-1":       delegated,
		"issue-mention": {AppID: "app", ProjectID: "p1"},
	})
	// Intake tests stop at planning: the agent fails, so plans wait for a retry.
	intake := &app.Intake{Store: st, Linear: fake, GitHub: newFakeGitHub(), Agent: &fakeAgent{err: errors.New("no agent in intake tests")},
		Repository: "o/r", Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if err := db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	eligibility := func(conn, issue string) string {
		t.Helper()
		var e sql.NullString
		if err := db.QueryRow(`SELECT w.eligibility FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.connection_id = $1 AND r.external_id = $2`, conn, issue).Scan(&e); err != nil {
			t.Fatal(err)
		}
		return e.String
	}
	// receive delivers one created event, then runs jobs as a worker would.
	receive := func(conn, delivery, session, issue string) {
		t.Helper()
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: session, IssueID: issue}
		if err := intake.ReceiveLinearSession(ctx, conn, delivery, e); err != nil {
			t.Fatal(err)
		}
		intake.Wait()
		for intake.RunDue(ctx) {
		}
	}

	t.Run("concurrent replay of one delivery", func(t *testing.T) {
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org-1", SessionID: "session-1", IssueID: "issue-1"}
		var wg sync.WaitGroup
		errs := make(chan error, 10)
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- intake.ReceiveLinearSession(ctx, conn1, "delivery-1", e)
			}()
		}
		wg.Wait()
		intake.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatal(err)
			}
		}
		for intake.RunDue(ctx) {
		}
		if d, w, c := count("SELECT count(*) FROM deliveries"), count("SELECT count(*) FROM workflows"),
			count("SELECT count(*) FROM ticket_conversations"); d != 1 || w != 1 || c != 1 {
			t.Fatalf("deliveries %d, workflows %d, conversations %d; want 1 each", d, w, c)
		}
		if fake.postCount() != 1 || count("SELECT count(*) FROM jobs WHERE status = 'done'") != 2 {
			t.Fatalf("acknowledgements %d; want 1, plus a done acknowledgement and assessment", fake.postCount())
		}
		if got := eligibility(conn1, "issue-1"); got != "delegated" || fake.replies["session-1"] != "" {
			t.Fatalf("eligibility %q, reply %q; want delegated with no reply", got, fake.replies["session-1"])
		}
	})

	t.Run("second session on the same issue", func(t *testing.T) {
		receive(conn1, "delivery-2", "session-2", "issue-1")
		if w, c := count("SELECT count(*) FROM workflows"), count("SELECT count(*) FROM ticket_conversations"); w != 1 || c != 2 {
			t.Fatalf("workflows %d, conversations %d; want 1, 2", w, c)
		}
	})

	t.Run("mention without delegation", func(t *testing.T) {
		receive(conn1, "delivery-m", "session-m", "issue-mention")
		if got := eligibility(conn1, "issue-mention"); got != "not_delegated" || fake.replies["session-m"] == "" {
			t.Fatalf("eligibility %q, reply %q; want not_delegated with a reply", got, fake.replies["session-m"])
		}
	})

	t.Run("same IDs on a workspace with no allowed projects", func(t *testing.T) {
		receive(conn2, "delivery-1", "session-1", "issue-1")
		if w := count("SELECT count(*) FROM workflows"); w != 3 {
			t.Fatalf("workflows %d, want 3", w)
		}
		if got := eligibility(conn2, "issue-1"); got != "project_not_allowed" {
			t.Fatalf("eligibility %q, want project_not_allowed", got)
		}
	})

	t.Run("retry after a lost acknowledgement response does not post twice", func(t *testing.T) {
		fake.delegations["issue-3"] = delegated
		fake.ackErr, fake.loseAckResponse = errors.New("response lost"), true
		receive(conn1, "delivery-3", "session-3", "issue-3")
		var jobID string
		if err := db.QueryRow(`SELECT id FROM jobs WHERE status = 'pending' AND last_error = 'response lost'
			AND ready_at > now() AND lease_token IS NULL`).Scan(&jobID); err != nil {
			t.Fatalf("pending retry not found: %v", err)
		}
		before := fake.postCount()
		if intake.RunDue(ctx) {
			t.Fatal("ran a job before its retry time")
		}
		fake.ackErr, fake.loseAckResponse = nil, false
		if _, err := db.Exec("UPDATE jobs SET ready_at = now() WHERE id = $1", jobID); err != nil {
			t.Fatal(err)
		}
		for intake.RunDue(ctx) {
		}
		if fake.postCount() != before || count("SELECT count(*) FROM jobs WHERE id = $1 AND status = 'done'", jobID) != 1 {
			t.Fatalf("posts %d (want %d); the retry should find the earlier acknowledgement and complete", fake.postCount(), before)
		}
		if got := eligibility(conn1, "issue-3"); got != "delegated" {
			t.Fatalf("eligibility %q after retry", got)
		}
	})

	t.Run("worker recovers a job whose holder stopped", func(t *testing.T) {
		fake.delegations["issue-4"] = delegated
		e := linear.SessionEvent{Action: linear.Created, SessionID: "session-4", IssueID: "issue-4"}
		jobID, err := st.ReceiveSessionCreated(ctx, conn1, "delivery-4", e)
		if err != nil {
			t.Fatal(err)
		}
		// A worker claims the job, then the process dies before recording an outcome.
		if _, ok, err := st.ClaimJob(ctx, jobID, time.Minute); err != nil || !ok {
			t.Fatalf("claim: %t, %v", ok, err)
		}
		if intake.RunDue(ctx) {
			t.Fatal("claimed a job whose lease is still live")
		}
		if _, err := db.Exec("UPDATE jobs SET lease_expires_at = now() - interval '1 second' WHERE id = $1", jobID); err != nil {
			t.Fatal(err)
		}
		before := fake.postCount()
		for intake.RunDue(ctx) {
		}
		if fake.postCount() != before+1 || eligibility(conn1, "issue-4") != "delegated" {
			t.Fatalf("posts %d (want %d), eligibility %q", fake.postCount(), before+1, eligibility(conn1, "issue-4"))
		}
		intake.RunJob(jobID) // a done job never runs again
		if fake.postCount() != before+1 {
			t.Fatal("repeated a completed acknowledgement")
		}
	})

	t.Run("an acknowledgement past Linear's stale window is skipped, assessment still runs", func(t *testing.T) {
		fake.delegations["issue-5"] = delegated
		e := linear.SessionEvent{Action: linear.Created, SessionID: "session-5", IssueID: "issue-5"}
		jobID, err := st.ReceiveSessionCreated(ctx, conn1, "delivery-5", e)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE jobs SET created_at = now() - interval '31 minutes' WHERE id = $1", jobID); err != nil {
			t.Fatal(err)
		}
		before := fake.postCount()
		for intake.RunDue(ctx) {
		}
		if fake.postCount() != before || count("SELECT count(*) FROM jobs WHERE id = $1 AND status = 'done'", jobID) != 1 {
			t.Fatalf("posts %d (want %d); a stale acknowledgement should complete without posting", fake.postCount(), before)
		}
		if got := eligibility(conn1, "issue-5"); got != "delegated" {
			t.Fatalf("eligibility %q; assessment should still run", got)
		}
	})

	t.Run("follow-up messages attach to their workflow and get one answer", func(t *testing.T) {
		for delivery, session := range map[string]string{"delivery-p1": "session-1", "delivery-p2": "session-unknown"} {
			e := linear.SessionEvent{Action: linear.Prompted, SessionID: session, Body: "pause"}
			for range 2 { // a replayed delivery must not answer twice
				if err := intake.ReceiveLinearSession(ctx, conn1, delivery, e); err != nil {
					t.Fatal(err)
				}
			}
		}
		intake.Wait()
		if n := count(`SELECT count(*) FROM jobs WHERE kind = 'answer_prompt' AND status = 'done'`); n != 2 {
			t.Fatalf("%d answered follow-ups, want 2", n)
		}
		fake.mu.Lock()
		answered := fake.replies["session-1"] != "" && fake.replies["session-unknown"] != ""
		fake.mu.Unlock()
		if !answered {
			t.Fatal("a follow-up got no reply in Linear")
		}
		if n := count(`SELECT count(*) FROM deliveries d JOIN ticket_conversations c ON c.workflow_id = d.workflow_id
			WHERE d.delivery_id = 'delivery-p1' AND d.context->>'body' = 'pause'`); n == 0 {
			t.Fatal("follow-up not attached to the session's workflow")
		}
		if n := count(`SELECT count(*) FROM deliveries WHERE delivery_id = 'delivery-p2' AND workflow_id IS NULL`); n != 1 {
			t.Fatal("follow-up for an unknown session not recorded on its own")
		}
	})

	t.Run("only the lease holder records an outcome", func(t *testing.T) {
		var jobID string
		if err := db.QueryRow(`INSERT INTO jobs (workflow_id, job_key, kind, params, ready_at)
			SELECT id, 'lease-test', 'assess_session', '{}', now() + interval '1 hour' FROM workflows LIMIT 1
			RETURNING id`).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE jobs SET ready_at = now() WHERE id = $1", jobID); err != nil {
			t.Fatal(err)
		}
		job, ok, err := st.ClaimJob(ctx, jobID, time.Minute)
		if err != nil || !ok {
			t.Fatalf("first claim: %t, %v", ok, err)
		}
		if _, ok, _ := st.ClaimJob(ctx, jobID, time.Minute); ok {
			t.Fatal("claimed a job that is already leased")
		}
		stale := job
		stale.Token = "00000000-0000-4000-8000-000000000000"
		if err := st.CompleteAssessment(ctx, stale, store.SessionParams{}, "delegated"); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("stale token completed the job: %v", err)
		}
		if err := st.CompleteAssessment(ctx, job, store.SessionParams{}, "delegated"); err != nil {
			t.Fatal(err)
		}
	})
}
