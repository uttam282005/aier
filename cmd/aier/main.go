package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/lib/pq"
	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/ingress"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

const usage = `usage: aier migrate | serve

  migrate  apply database migrations (AIER_DATABASE_URL)
  serve    receive webhooks (AIER_DATABASE_URL, AIER_LINEAR_WEBHOOK_SECRET,
           AIER_LINEAR_TOKEN, optional AIER_LISTEN_ADDR, default :8080)`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "aier:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 1 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Println(usage)
		return nil
	}
	if len(args) != 1 || (args[0] != "migrate" && args[0] != "serve") {
		return errors.New(usage)
	}
	db, err := openDB()
	if err != nil {
		return err
	}
	defer db.Close()
	if args[0] == "migrate" {
		if err := migrations.Apply(ctx, db); err != nil {
			return err
		}
		fmt.Println("database migrations are up to date")
		return nil
	}
	return serve(ctx, db)
}

func openDB() (*sql.DB, error) {
	dsn := os.Getenv("AIER_DATABASE_URL")
	if dsn == "" {
		return nil, errors.New("AIER_DATABASE_URL is required")
	}
	connector, err := pq.NewConnector(dsn)
	if err != nil {
		return nil, errors.New("invalid AIER_DATABASE_URL")
	}
	return sql.OpenDB(connector), nil
}

func serve(ctx context.Context, db *sql.DB) error {
	secret, token := os.Getenv("AIER_LINEAR_WEBHOOK_SECRET"), os.Getenv("AIER_LINEAR_TOKEN")
	if secret == "" || token == "" {
		return errors.New("AIER_LINEAR_WEBHOOK_SECRET and AIER_LINEAR_TOKEN are required")
	}
	addr := os.Getenv("AIER_LISTEN_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	st := store.Store{DB: db}
	intake := &app.Intake{
		Store:  st,
		Linear: linear.Client{Token: token, Endpoint: "https://api.linear.app/graphql", HTTP: &http.Client{Timeout: 10 * time.Second}},
		Log:    log,
	}

	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/linear", ingress.Linear([]byte(secret), st.LinearConnection, intake.ReceiveLinearSession, log))
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		}
	})
	// Linear gives up after five seconds, so slow clients get no longer than that.
	srv := &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second}

	errc := make(chan error, 1)
	go func() { errc <- srv.ListenAndServe() }()
	log.Info("serving", "addr", addr)
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := srv.Shutdown(shutdown)
	intake.Wait() // let in-flight acknowledgements record their outcome
	return err
}
