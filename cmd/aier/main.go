package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/lib/pq"
	"github.com/uttam282005/aier/migrations"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "aier:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	const usage = "usage: aier migrate  (requires AIER_DATABASE_URL)"
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println(usage)
		return nil
	}
	if len(args) != 1 || args[0] != "migrate" {
		return errors.New(usage)
	}
	dsn := os.Getenv("AIER_DATABASE_URL")
	if dsn == "" {
		return errors.New("AIER_DATABASE_URL is required")
	}
	connector, err := pq.NewConnector(dsn)
	if err != nil {
		return errors.New("invalid AIER_DATABASE_URL")
	}
	db := sql.OpenDB(connector)
	defer db.Close()
	if err := migrations.Apply(ctx, db); err != nil {
		return err
	}
	fmt.Println("database migrations are up to date")
	return nil
}
