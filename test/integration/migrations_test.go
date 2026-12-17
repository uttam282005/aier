package integration_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/uttam282005/aier/migrations"
)

func TestMigrations(t *testing.T) {
	dsn := os.Getenv("AIER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set AIER_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("AIER_TEST_DATABASE_URL must be a PostgreSQL URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	admin, err := sql.Open("postgres", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer admin.Close()
	schema := fmt.Sprintf("aier_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	if _, err := admin.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanupCtx, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if _, err := admin.ExecContext(cleanupCtx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("clean up test schema: %v", err)
		}
	}()
	query := u.Query()
	query.Set("search_path", schema)
	u.RawQuery = query.Encode()
	db, err := sql.Open("postgres", u.String())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Force a failure on the last CREATE TABLE in the first migration.
	// Earlier tables and the ledger must roll back before a retry.
	if _, err := db.ExecContext(ctx, "CREATE TABLE resource_references (id integer)"); err != nil {
		t.Fatal(err)
	}
	if err := migrations.Apply(ctx, db); err == nil {
		t.Fatal("expected the conflicting table to prevent migration")
	}
	var rolledBack bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('schema_migrations') IS NULL
		AND to_regclass('installations') IS NULL AND to_regclass('integration_connections') IS NULL`).Scan(&rolledBack); err != nil || !rolledBack {
		t.Fatalf("migration rolled back = %t, error = %v", rolledBack, err)
	}
	if _, err := db.ExecContext(ctx, "DROP TABLE resource_references"); err != nil {
		t.Fatal(err)
	}

	results := make(chan error, 2)
	for i := 0; i < 2; i++ {
		go func() { results <- migrations.Apply(ctx, db) }()
	}
	for i := 0; i < 2; i++ {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	if t.Failed() {
		return
	}
	var count int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations WHERE filename = '0001_connections.sql'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("initial migration ledger entries = %d, error = %v", count, err)
	}

	var installation string
	if err := db.QueryRowContext(ctx, "INSERT INTO installations DEFAULT VALUES RETURNING id").Scan(&installation); err != nil {
		t.Fatal(err)
	}
	const addRef = "INSERT INTO resource_references (connection_id, resource_kind, external_id) VALUES ($1, 'issue', 'DEMO-1')"
	for _, account := range []string{"workspace-a", "workspace-b"} {
		var connection string
		if err := db.QueryRowContext(ctx, `INSERT INTO integration_connections
			(installation_id, provider, role, external_account_id) VALUES ($1, 'linear', 'tracker', $2) RETURNING id`,
			installation, account).Scan(&connection); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, addRef, connection); err != nil {
			t.Fatal(err)
		}
		_, err := db.ExecContext(ctx, addRef, connection)
		var pgErr *pq.Error
		if !errors.As(err, &pgErr) || pgErr.Code != "23505" {
			t.Fatalf("expected a duplicate-key error within one connection, got %v", err)
		}
	}
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM resource_references").Scan(&count); err != nil || count != 2 {
		t.Fatalf("resource references after rerun = %d, error = %v", count, err)
	}
}
