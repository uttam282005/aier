package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/uttam282005/aier/internal/integrations/github"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

type spyLinear struct {
	Linear
	sessionID string
	reply     string
}

func (s *spyLinear) Respond(_ context.Context, sessionID, body string) error {
	s.sessionID = sessionID
	s.reply = body
	return nil
}

func TestHandleRevokedErrorNonRevokedAndNoWorkflow(t *testing.T) {
	a := &Intake{}
	ctx := context.Background()
	p := store.SessionParams{SessionID: "sess-1"}

	handled, err := a.handleRevokedError(ctx, store.Job{WorkflowID: "wf-1"}, p, errors.New("temporary 500"))
	if handled || err != nil {
		t.Fatalf("non-revoked: got (%t, %v), want (false, nil)", handled, err)
	}

	revokedErr := fmt.Errorf("installation token: %w", github.ErrRevoked)
	handled, err = a.handleRevokedError(ctx, store.Job{ID: "job-1"}, p, revokedErr)
	if handled || !errors.Is(err, github.ErrRevoked) {
		t.Fatalf("revoked without workflow: got (%t, %v), want (false, ErrRevoked)", handled, err)
	}
}

func TestHandleRevokedErrorSuspendsWorkflow(t *testing.T) {
	dsn := os.Getenv("AIER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set AIER_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("AIER_TEST_DATABASE_URL must be a PostgreSQL URL")
	}
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("aier_revoked_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})

	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var instID, connID, refID, wfID, jobID string
	if err := db.QueryRowContext(ctx, `INSERT INTO installations DEFAULT VALUES RETURNING id`).Scan(&instID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `
		INSERT INTO integration_connections (installation_id, provider, role, external_account_id)
		VALUES ($1, 'linear', 'tracker', 'ws-1')
		RETURNING id`, instID).Scan(&connID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `
		INSERT INTO resource_references (connection_id, resource_kind, external_id)
		VALUES ($1, 'issue', 'issue-1')
		RETURNING id`, connID).Scan(&refID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `
		INSERT INTO workflows (ticket_reference_id, lifecycle)
		VALUES ($1, 'active')
		RETURNING id`, refID).Scan(&wfID); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `
		INSERT INTO jobs (workflow_id, kind, job_key, params, status, attempts)
		VALUES ($1, 'publish_change', 'pub-1', '{}', 'pending', 0)
		RETURNING id`, wfID).Scan(&jobID); err != nil {
		t.Fatal(err)
	}

	st := store.Store{DB: db}
	job, ok, err := st.ClaimJob(ctx, jobID, time.Minute)
	if err != nil || !ok {
		t.Fatalf("ClaimJob: ok=%t err=%v", ok, err)
	}

	lin := &spyLinear{}
	a := &Intake{
		Store:  st,
		Linear: lin,
	}
	p := store.SessionParams{ConnectionID: connID, SessionID: "sess-revoked", IssueID: "issue-1"}

	handled, err := a.handleRevokedError(ctx, job, p, fmt.Errorf("push failed: %w", github.ErrRevoked))
	if !handled || err != nil {
		t.Fatalf("handleRevokedError: got (%t, %v), want (true, nil)", handled, err)
	}
	if lin.sessionID != "sess-revoked" || lin.reply != revokedConnectionReply {
		t.Fatalf("Linear reply = (%q, %q), want (%q, %q)", lin.sessionID, lin.reply, "sess-revoked", revokedConnectionReply)
	}
	var lifecycle string
	if err := db.QueryRowContext(ctx, `SELECT lifecycle FROM workflows WHERE id = $1`, wfID).Scan(&lifecycle); err != nil {
		t.Fatal(err)
	}
	if lifecycle != "suspended" {
		t.Fatalf("workflow lifecycle = %q, want suspended", lifecycle)
	}
	var status, result string
	if err := db.QueryRowContext(ctx, `SELECT status, result FROM jobs WHERE id = $1`, jobID).Scan(&status, &result); err != nil {
		t.Fatal(err)
	}
	if status != "done" || result != "connection_revoked" {
		t.Fatalf("job = (%q, %q), want (done, connection_revoked)", status, result)
	}
}
