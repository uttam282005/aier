package integration_test

import (
	"context"
	"testing"

	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

func TestOnboardingHelpers(t *testing.T) {
	db := emptySchema(t)
	s := store.Store{DB: db}
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	instID, connID, err := s.SetupLinear(ctx, "org-1", "proj-1")
	if err != nil || instID == "" || connID == "" {
		t.Fatalf("SetupLinear: inst=%q conn=%q err=%v", instID, connID, err)
	}
	// Idempotent second call + adds second project.
	inst2, conn2, err := s.SetupLinear(ctx, "org-1", "proj-2")
	if err != nil || inst2 != instID || conn2 != connID {
		t.Fatalf("second SetupLinear: inst=%q conn=%q err=%v", inst2, conn2, err)
	}
	if ok, err := s.ProjectAllowed(ctx, connID, "proj-1"); err != nil || !ok {
		t.Fatalf("proj-1 allowed = %t, %v", ok, err)
	}
	if ok, err := s.ProjectAllowed(ctx, connID, "proj-2"); err != nil || !ok {
		t.Fatalf("proj-2 allowed = %t, %v", ok, err)
	}

	ghConn, err := s.SetupGitHub(ctx, "", "99999")
	if err != nil || ghConn == "" {
		t.Fatalf("SetupGitHub: conn=%q err=%v", ghConn, err)
	}
	ghConn2, err := s.SetupGitHub(ctx, instID, "99999")
	if err != nil || ghConn2 != ghConn {
		t.Fatalf("idempotent SetupGitHub: conn=%q err=%v", ghConn2, err)
	}

	if err := s.AllowActor(ctx, "", "actor-1"); err != nil {
		t.Fatalf("AllowActor: %v", err)
	}
	if err := s.AllowActor(ctx, "", "actor-1"); err != nil {
		t.Fatalf("idempotent AllowActor: %v", err)
	}

	if err := s.MapProjectRepository(ctx, "proj-1", "owner/repo"); err != nil {
		t.Fatalf("MapProjectRepository: %v", err)
	}
	repo, found, err := s.ProjectRepository(ctx, connID, "proj-1")
	if err != nil || !found || repo != "owner/repo" {
		t.Fatalf("ProjectRepository = %q, %t, %v; want owner/repo, true, nil", repo, found, err)
	}
}
