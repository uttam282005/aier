package integration_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

type fakeLinear struct {
	mu   sync.Mutex
	acks []string
	err  error
}

func (f *fakeLinear) Acknowledge(_ context.Context, sessionID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.acks = append(f.acks, sessionID)
	return f.err
}

func (f *fakeLinear) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.acks)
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
	for _, org := range []string{"org-1", "org-2"} {
		if _, err := db.Exec(`INSERT INTO integration_connections (installation_id, provider, role, external_account_id)
			VALUES ($1, 'linear', 'tracker', $2)`, installation, org); err != nil {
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

	fake := &fakeLinear{}
	intake := &app.Intake{Store: st, Linear: fake, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	count := func(query string, args ...any) (n int) {
		t.Helper()
		if err := db.QueryRow(query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	sess := linear.SessionCreated{OrganizationID: "org-1", AppUserID: "app", SessionID: "session-1", IssueID: "issue-1"}

	t.Run("concurrent replay of one delivery", func(t *testing.T) {
		var wg sync.WaitGroup
		errs := make(chan error, 10)
		for range 10 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs <- intake.ReceiveLinearSession(ctx, conn1, "delivery-1", sess)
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
		if d, w, c, j := count("SELECT count(*) FROM deliveries"), count("SELECT count(*) FROM workflows"),
			count("SELECT count(*) FROM ticket_conversations"), count("SELECT count(*) FROM jobs"); d != 1 || w != 1 || c != 1 || j != 1 {
			t.Fatalf("deliveries %d, workflows %d, conversations %d, jobs %d; want 1 each", d, w, c, j)
		}
		if fake.count() != 1 || count("SELECT count(*) FROM jobs WHERE status = 'done'") != 1 {
			t.Fatalf("acks %d; want one acknowledgement recorded as done", fake.count())
		}
	})

	t.Run("second session on the same issue", func(t *testing.T) {
		second := sess
		second.SessionID = "session-2"
		if err := intake.ReceiveLinearSession(ctx, conn1, "delivery-2", second); err != nil {
			t.Fatal(err)
		}
		intake.Wait()
		if w, c := count("SELECT count(*) FROM workflows"), count("SELECT count(*) FROM ticket_conversations"); w != 1 || c != 2 {
			t.Fatalf("workflows %d, conversations %d; want 1, 2", w, c)
		}
		if fake.count() != 2 {
			t.Fatalf("acks %d, want 2", fake.count())
		}
	})

	t.Run("same IDs on another workspace", func(t *testing.T) {
		if err := intake.ReceiveLinearSession(ctx, conn2, "delivery-1", sess); err != nil {
			t.Fatal(err)
		}
		intake.Wait()
		if w := count("SELECT count(*) FROM workflows"); w != 2 {
			t.Fatalf("workflows %d, want 2", w)
		}
	})

	t.Run("failed acknowledgement stays pending for retry", func(t *testing.T) {
		fake.err = errors.New("Linear unavailable")
		failing := sess
		failing.SessionID, failing.IssueID = "session-3", "issue-3"
		if err := intake.ReceiveLinearSession(ctx, conn1, "delivery-3", failing); err != nil {
			t.Fatal(err)
		}
		intake.Wait()
		var jobID string
		if err := db.QueryRow(`SELECT id FROM jobs WHERE status = 'pending' AND last_error = 'Linear unavailable'
			AND ready_at > now() AND lease_token IS NULL`).Scan(&jobID); err != nil {
			t.Fatalf("pending retry not found: %v", err)
		}
		before := fake.count()
		intake.RunJob(jobID) // not due yet
		if fake.count() != before {
			t.Fatal("ran a job before its retry time")
		}
		fake.err = nil
		if _, err := db.Exec("UPDATE jobs SET ready_at = now() WHERE id = $1", jobID); err != nil {
			t.Fatal(err)
		}
		intake.RunJob(jobID)
		if count("SELECT count(*) FROM jobs WHERE id = $1 AND status = 'done'", jobID) != 1 {
			t.Fatal("retried acknowledgement not recorded")
		}
	})

	t.Run("only the lease holder records an outcome", func(t *testing.T) {
		var jobID string
		if err := db.QueryRow(`INSERT INTO jobs (job_key, kind, params) VALUES ('lease-test', 'acknowledge_session', '{}')
			RETURNING id`).Scan(&jobID); err != nil {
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
		if err := st.CompleteJob(ctx, stale, "ok"); !errors.Is(err, store.ErrLeaseLost) {
			t.Fatalf("stale token completed the job: %v", err)
		}
		if err := st.CompleteJob(ctx, job, "ok"); err != nil {
			t.Fatal(err)
		}
	})
}
