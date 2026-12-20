package integration_test

import (
	"context"
	"io"
	"log/slog"
	"slices"
	"sync"
	"testing"

	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/runner"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

type recordingGitHub struct {
	*fakeGitHub
	mu            sync.Mutex
	checkoutRepos []string
}

func (g *recordingGitHub) Checkout(ctx context.Context, repo, dir, ref string) (string, error) {
	g.mu.Lock()
	g.checkoutRepos = append(g.checkoutRepos, repo)
	g.mu.Unlock()
	return g.fakeGitHub.Checkout(ctx, repo, dir, ref)
}

func (g *recordingGitHub) repos() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.checkoutRepos)
}

func TestProjectRepositories(t *testing.T) {
	db := emptySchema(t)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var linearConn string
	if err := db.QueryRow(`WITH i AS (INSERT INTO installations DEFAULT VALUES RETURNING id)
		INSERT INTO integration_connections (installation_id, provider, role, external_account_id, allowed_project_ids)
		SELECT id, 'linear', 'tracker', 'org', '{p-mapped,p-unmapped}' FROM i RETURNING id`).Scan(&linearConn); err != nil {
		t.Fatal(err)
	}
	st := store.Store{DB: db}

	// Empty projectID and unset project return ("", false, nil).
	if repo, found, err := st.ProjectRepository(ctx, linearConn, ""); err != nil || found || repo != "" {
		t.Fatalf("empty projectID: got (%q, %t, %v), want (\"\", false, nil)", repo, found, err)
	}
	if repo, found, err := st.ProjectRepository(ctx, linearConn, "p-mapped"); err != nil || found || repo != "" {
		t.Fatalf("unset project: got (%q, %t, %v), want (\"\", false, nil)", repo, found, err)
	}

	// SetProjectRepository inserts and upserts.
	if err := st.SetProjectRepository(ctx, linearConn, "p-mapped", "acme/old"); err != nil {
		t.Fatal(err)
	}
	if repo, found, err := st.ProjectRepository(ctx, linearConn, "p-mapped"); err != nil || !found || repo != "acme/old" {
		t.Fatalf("after insert: got (%q, %t, %v), want (\"acme/old\", true, nil)", repo, found, err)
	}
	if err := st.SetProjectRepository(ctx, linearConn, "p-mapped", "acme/mapped"); err != nil {
		t.Fatal(err)
	}
	if repo, found, err := st.ProjectRepository(ctx, linearConn, "p-mapped"); err != nil || !found || repo != "acme/mapped" {
		t.Fatalf("after upsert: got (%q, %t, %v), want (\"acme/mapped\", true, nil)", repo, found, err)
	}

	changeRepo := func(issueID string) string {
		t.Helper()
		var repo string
		if err := db.QueryRowContext(ctx, `SELECT c.repository FROM changes c
			JOIN workflows w ON w.id = c.workflow_id
			JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.connection_id = $1 AND r.external_id = $2`, linearConn, issueID).Scan(&repo); err != nil {
			t.Fatalf("query changes.repository for %s: %v", issueID, err)
		}
		return repo
	}

	runTicket := func(issueID, sessionID, deliveryID, projectID string) []string {
		t.Helper()
		gh := &recordingGitHub{fakeGitHub: newFakeGitHub()}
		intake := &app.Intake{
			Store: st,
			Linear: newFakeLinear(map[string]linear.Delegation{
				issueID: {AppID: "app", DelegateID: "app", ProjectID: projectID},
			}),
			GitHub: gh,
			Agent: &fakeAgent{
				plan:   runner.Plan{Decision: "proceed", IntendedBehavior: "Fix bug", AcceptanceCriteria: []string{"passes"}},
				result: runner.Result{Patch: "diff --git a/x b/x\n", Summary: "Fixed bug"},
			},
			Repository: "acme/default",
			Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
		}
		ev := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: sessionID, IssueID: issueID}
		if err := intake.ReceiveLinearSession(ctx, linearConn, deliveryID, ev); err != nil {
			t.Fatal(err)
		}
		intake.Wait()
		for intake.RunDue(ctx) {
		}
		return gh.repos()
	}

	t.Run("mapped project uses mapped repo", func(t *testing.T) {
		repos := runTicket("issue-mapped", "session-mapped", "del-mapped", "p-mapped")
		want := []string{"acme/mapped", "acme/mapped", "acme/mapped"} // plan, attempt, publish
		if !slices.Equal(repos, want) {
			t.Fatalf("checkout repos = %v, want %v", repos, want)
		}
		if got := changeRepo("issue-mapped"); got != "acme/mapped" {
			t.Fatalf("changes.repository = %q, want %q", got, "acme/mapped")
		}
	})

	t.Run("unmapped project falls back to default repo", func(t *testing.T) {
		repos := runTicket("issue-unmapped", "session-unmapped", "del-unmapped", "p-unmapped")
		want := []string{"acme/default", "acme/default", "acme/default"} // plan, attempt, publish
		if !slices.Equal(repos, want) {
			t.Fatalf("checkout repos = %v, want %v", repos, want)
		}
		if got := changeRepo("issue-unmapped"); got != "acme/default" {
			t.Fatalf("changes.repository = %q, want %q", got, "acme/default")
		}
	})
}
