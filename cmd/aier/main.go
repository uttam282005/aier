package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lib/pq"
	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/ingress"
	"github.com/uttam282005/aier/internal/integrations/github"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/report"
	"github.com/uttam282005/aier/internal/runner"
	"github.com/uttam282005/aier/internal/setup"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

var version = "dev"

const usage = `usage: aier migrate | serve | worker | report | doctor | check-repo <owner/name> | init-github [flags] | init-linear [flags]
       aier pause|resume|cancel <issue> | pause-all|resume-all [installation-id]
       aier setup-linear <org-id> <project-id> | setup-github <gh-inst-id> [inst-id] | map-repo <project-id> <owner/name> | allow-actor <actor-id>
       aier --version

  migrate       apply database migrations (AIER_DATABASE_URL)
  serve         receive webhooks and expose /healthz, /readyz, /metrics
                (adds AIER_LINEAR_WEBHOOK_SECRET, AIER_GITHUB_WEBHOOK_SECRET,
                optional AIER_LISTEN_ADDR, default :8080)
  worker        run due and abandoned jobs in concurrent fast/slow lanes (adds optional
                AIER_FAST_WORKERS, default 2, AIER_SLOW_WORKERS, default 2,
                AIER_RUNNER_IMAGE, default aier-runner:dev, optional OPENAI_API_KEY
                (preferred over AIER_CODEX_AUTH_FILE), AIER_RUNNER_NETWORK,
                AIER_SCRATCH_DIR, AIER_GIT_MIRROR_DIR, AIER_MAX_TICKET_TOKENS,
                and AIER_CODEX_AUTH_FILE, default ~/.codex/auth.json)
  report        print pilot outcome summary for the first 20 delegated tickets (AIER_DATABASE_URL only)
  doctor        run preflight checks (DB, Linear, GitHub, repo, Docker, runner image, disk, network)
  check-repo    verify auto-merge, branch protection, and workflow permissions on owner/name
  init-github   create a GitHub App via 1-click Manifest flow (no DB required)
                flags: --url, --org, --name, --out-dir, --env-file, --addr
  init-linear   connect Linear OAuth app and discover org ID (no DB required)
                flags: --url, --env-file, --project-id, --addr
  pause         stop a ticket's work and turn off auto-merge on its PR (issue: ENG-12 or its ID)
  resume        continue a paused ticket from its existing change, re-checking the PR head
  cancel        stop a ticket for good
  pause-all     pause an entire installation (AIER_DATABASE_URL only)
  resume-all    resume an entire installation (AIER_DATABASE_URL only)
  setup-linear  register/update a Linear connection and allowed project (AIER_DATABASE_URL only)
  setup-github  register a GitHub App installation connection (AIER_DATABASE_URL only)
  map-repo      map a Linear project ID to a GitHub repository owner/name (AIER_DATABASE_URL only)
  allow-actor   authorize a Linear actor UUID for text commands (AIER_DATABASE_URL only)

serve, worker, pause, resume, and cancel need AIER_DATABASE_URL, either AIER_LINEAR_TOKEN or
AIER_LINEAR_CLIENT_ID+AIER_LINEAR_CLIENT_SECRET (optional AIER_LINEAR_REFRESH_TOKEN, AIER_LINEAR_SCOPES),
AIER_GITHUB_APP_ID, AIER_GITHUB_INSTALLATION_ID, AIER_GITHUB_PRIVATE_KEY_FILE, and AIER_GITHUB_REPOSITORY (owner/name).`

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
	if len(args) == 1 && (args[0] == "-v" || args[0] == "--version" || args[0] == "version") {
		fmt.Println(version)
		return nil
	}
	if len(args) >= 1 && args[0] == "init-github" {
		return runInitGitHub(ctx, args[1:])
	}
	if len(args) >= 1 && args[0] == "init-linear" {
		return runInitLinear(ctx, args[1:])
	}
	if len(args) == 1 && args[0] == "doctor" {
		return runDoctor(ctx)
	}
	if len(args) == 2 && args[0] == "check-repo" {
		return runCheckRepo(ctx, args[1])
	}
	control := len(args) == 2 && (args[0] == "pause" || args[0] == "resume" || args[0] == "cancel")
	installControl := (len(args) == 1 || len(args) == 2) && (args[0] == "pause-all" || args[0] == "resume-all")
	onboarding := len(args) >= 2 && ((args[0] == "setup-linear" && len(args) == 3) ||
		(args[0] == "setup-github" && (len(args) == 2 || len(args) == 3)) ||
		(args[0] == "map-repo" && len(args) == 3) ||
		(args[0] == "allow-actor" && len(args) == 2))
	if !control && !installControl && !onboarding && (len(args) != 1 || (args[0] != "migrate" && args[0] != "serve" && args[0] != "worker" && args[0] != "report")) {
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
	if args[0] == "report" {
		outcomes, err := report.PilotReport(ctx, db, 20)
		if err != nil {
			return err
		}
		fmt.Print(report.FormatPilotSummary(outcomes))
		return nil
	}
	if installControl {
		id := ""
		if len(args) == 2 {
			id = args[1]
		}
		if err := (store.Store{DB: db}).SetInstallationPaused(ctx, id, args[0] == "pause-all"); err != nil {
			return err
		}
		fmt.Println(args[0] + ": done")
		return nil
	}
	if onboarding {
		return runOnboarding(ctx, store.Store{DB: db}, args)
	}
	lc, err := linearClient()
	if err != nil {
		return err
	}
	reg := &linear.ClientRegistry{Default: lc}
	gh, repo, err := gitHubApp()
	if err != nil {
		return err
	}
	ghReg := &github.AppRegistry{Default: gh}
	maxTokens, err := optionalNonNegativeInt64("AIER_MAX_TICKET_TOKENS")
	if err != nil {
		return err
	}
	home, _ := os.UserHomeDir()
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	intake := &app.Intake{
		Store:           store.Store{DB: db},
		Linear:          lc,
		LinearFor:       func(connectionID string) app.Linear { return reg.For(connectionID) },
		GitHub:          gh,
		GitHubFor:       func(installationID string) app.CodeHost { return ghReg.For(installationID) },
		Repository:      repo,
		MaxTicketTokens: maxTokens,
		Agent: runner.Codex{
			Image:      envOr("AIER_RUNNER_IMAGE", "aier-runner:dev"),
			AuthFile:   envOr("AIER_CODEX_AUTH_FILE", filepath.Join(home, ".codex", "auth.json")),
			APIKey:     os.Getenv("OPENAI_API_KEY"),
			Network:    os.Getenv("AIER_RUNNER_NETWORK"),
			ScratchDir: os.Getenv("AIER_SCRATCH_DIR"),
		},
		Log: log,
	}
	if control {
		if err := intake.Control(ctx, args[1], args[0]); err != nil {
			return err
		}
		fmt.Println(args[0], args[1]+": done")
		return nil
	}
	if args[0] == "worker" {
		fast, err := workerCount("AIER_FAST_WORKERS", 2)
		if err != nil {
			return err
		}
		slow, err := workerCount("AIER_SLOW_WORKERS", 2)
		if err != nil {
			return err
		}
		scratchDir := os.Getenv("AIER_SCRATCH_DIR")
		if _, warn := runner.ValidateScratchDir(scratchDir); warn != "" {
			log.Warn("scratch dir check", "warning", warn)
		}
		if os.Getenv("AIER_RUNNER_NETWORK") == "" {
			log.Warn("AIER_RUNNER_NETWORK is unset; runner containers will use default Docker bridge (run `sudo deploy/runner/setup-egress.sh --apply` and set AIER_RUNNER_NETWORK=aier-runner-egress)")
		}
		if n, serr := runner.SweepOrphanScratchDirs(scratchDir, time.Hour); serr != nil {
			log.Warn("sweep orphan scratch dirs failed", "error", serr)
		} else if n > 0 {
			log.Info("swept orphan scratch dirs", "count", n)
		}
		log.Info("working", "fast_workers", fast, "slow_workers", slow)
		intake.WorkConcurrent(ctx, fast, slow)
		return nil
	}
	return serve(ctx, db, intake, log)
}

func linearClient() (linear.Client, error) {
	const endpoint = "https://api.linear.app/graphql"
	httpClient := &http.Client{Timeout: 10 * time.Second}
	id, secret := os.Getenv("AIER_LINEAR_CLIENT_ID"), os.Getenv("AIER_LINEAR_CLIENT_SECRET")
	if id != "" || secret != "" {
		if id == "" || secret == "" {
			return linear.Client{}, errors.New("AIER_LINEAR_CLIENT_ID and AIER_LINEAR_CLIENT_SECRET must both be set")
		}
		return linear.Client{
			TokenSource: &linear.OAuthTokenSource{
				ClientID:     id,
				ClientSecret: secret,
				RefreshToken: os.Getenv("AIER_LINEAR_REFRESH_TOKEN"),
				Scopes:       os.Getenv("AIER_LINEAR_SCOPES"),
				HTTP:         httpClient,
			},
			Endpoint: endpoint,
			HTTP:     httpClient,
		}, nil
	}
	token := os.Getenv("AIER_LINEAR_TOKEN")
	if token == "" {
		return linear.Client{}, errors.New("AIER_LINEAR_TOKEN or AIER_LINEAR_CLIENT_ID/AIER_LINEAR_CLIENT_SECRET is required")
	}
	return linear.Client{Token: token, Endpoint: endpoint, HTTP: httpClient}, nil
}

func workerCount(name string, fallback int) (int, error) {
	v := os.Getenv(name)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 {
		return 0, fmt.Errorf("%s must be a positive integer", name)
	}
	return n, nil
}

func optionalNonNegativeInt64(name string) (int64, error) {
	v := os.Getenv(name)
	if v == "" {
		return 0, nil
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("%s must be a non-negative integer", name)
	}
	return n, nil
}

func gitHubApp() (*github.App, string, error) {
	vars := map[string]string{}
	for _, name := range []string{"AIER_GITHUB_APP_ID", "AIER_GITHUB_INSTALLATION_ID", "AIER_GITHUB_PRIVATE_KEY_FILE", "AIER_GITHUB_REPOSITORY"} {
		if vars[name] = os.Getenv(name); vars[name] == "" {
			return nil, "", fmt.Errorf("%s is required", name)
		}
	}
	pem, err := os.ReadFile(vars["AIER_GITHUB_PRIVATE_KEY_FILE"])
	if err != nil {
		return nil, "", fmt.Errorf("read GitHub App key: %w", err)
	}
	key, err := github.ParseKey(pem)
	if err != nil {
		return nil, "", err
	}
	return &github.App{
		ID:             vars["AIER_GITHUB_APP_ID"],
		Key:            key,
		InstallationID: vars["AIER_GITHUB_INSTALLATION_ID"],
		API:            "https://api.github.com",
		HTTP:           &http.Client{Timeout: 20 * time.Second},
		MirrorDir:      os.Getenv("AIER_GIT_MIRROR_DIR"),
	}, vars["AIER_GITHUB_REPOSITORY"], nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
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

func serve(ctx context.Context, db *sql.DB, intake *app.Intake, log *slog.Logger) error {
	secret := os.Getenv("AIER_LINEAR_WEBHOOK_SECRET")
	if secret == "" {
		return errors.New("AIER_LINEAR_WEBHOOK_SECRET is required")
	}
	ghSecret := os.Getenv("AIER_GITHUB_WEBHOOK_SECRET")
	if ghSecret == "" {
		return errors.New("AIER_GITHUB_WEBHOOK_SECRET is required")
	}
	addr := os.Getenv("AIER_LISTEN_ADDR")
	if addr == "" {
		if port := os.Getenv("PORT"); port != "" {
			addr = ":" + port
		} else {
			addr = ":8080"
		}
	}
	mux := http.NewServeMux()
	mux.Handle("POST /webhooks/linear", ingress.Linear([]byte(secret), intake.Store.LinearConnection, intake.ReceiveLinearSession, log))
	mux.Handle("POST /webhooks/github", ingress.GitHub([]byte(ghSecret), intake.Store.GitHubConnection, intake.ReceivePullRequestMerged, log, intake.ReceiveFollowUp))
	mux.HandleFunc("GET /healthz", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := db.PingContext(r.Context()); err != nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
		}
	})
	mux.Handle("GET /metrics", ingress.Metrics(func(ctx context.Context) (report.Metrics, error) {
		return report.Snapshot(ctx, db)
	}))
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

func runOnboarding(ctx context.Context, s store.Store, args []string) error {
	switch args[0] {
	case "setup-linear":
		instID, connID, err := s.SetupLinear(ctx, args[1], args[2])
		if err != nil {
			return err
		}
		fmt.Printf("installation_id=%s connection_id=%s project_id=%s\n", instID, connID, args[2])
	case "setup-github":
		instID := ""
		if len(args) == 3 {
			instID = args[2]
		}
		connID, err := s.SetupGitHub(ctx, instID, args[1])
		if err != nil {
			return err
		}
		fmt.Printf("connection_id=%s github_installation_id=%s\n", connID, args[1])
	case "map-repo":
		if err := s.MapProjectRepository(ctx, args[1], args[2]); err != nil {
			return err
		}
		fmt.Printf("mapped project_id=%s repository=%s\n", args[1], args[2])
	case "allow-actor":
		if err := s.AllowActor(ctx, "", args[1]); err != nil {
			return err
		}
		fmt.Printf("authorized actor_id=%s\n", args[1])
	}
	return nil
}

func runInitGitHub(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("init-github", flag.ContinueOnError)
	publicURL := fs.String("url", "", "public base HTTPS URL (e.g. https://aier.example.com)")
	org := fs.String("org", "", "optional GitHub organization slug")
	name := fs.String("name", "", "optional GitHub App name")
	outDir := fs.String("out-dir", ".", "directory where github-app.pem is written (mode 0600)")
	envFile := fs.String("env-file", "", "optional .env file to update with AIER_GITHUB_* keys")
	addr := fs.String("addr", "127.0.0.1:8787", "local listen address for setup UI")
	if err := fs.Parse(args); err != nil {
		return err
	}
	creds, err := setup.RunManifestServer(ctx, *addr, setup.ManifestConfig{
		AppName:   *name,
		Org:       *org,
		PublicURL: *publicURL,
		OutDir:    *outDir,
		EnvFile:   *envFile,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Created GitHub App %q (AIER_GITHUB_APP_ID=%d)\n", creds.Slug, creds.AppID)
	fmt.Printf("Private key written (mode 0600): %s\n", creds.PEMPath)
	fmt.Printf("Install the App on your repository/repositories: %s\n", creds.InstallURL)
	if *envFile != "" {
		fmt.Printf("Updated %s with AIER_GITHUB_APP_ID, AIER_GITHUB_PRIVATE_KEY_FILE, and AIER_GITHUB_WEBHOOK_SECRET.\n", *envFile)
	}
	return nil
}

func runInitLinear(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("init-linear", flag.ContinueOnError)
	publicURL := fs.String("url", "", "public base HTTPS URL (e.g. https://aier.example.com)")
	envFile := fs.String("env-file", "", "optional .env file to update with AIER_LINEAR_* keys")
	projectID := fs.String("project-id", "", "optional Linear project ID to register automatically via AIER_DATABASE_URL")
	addr := fs.String("addr", "127.0.0.1:8788", "local listen address for setup UI")
	if err := fs.Parse(args); err != nil {
		return err
	}
	res, err := setup.RunLinearServer(ctx, *addr, setup.LinearConfig{
		PublicURL: *publicURL,
		EnvFile:   *envFile,
	})
	if err != nil {
		return err
	}
	fmt.Printf("Connected Linear workspace %q (org_id=%s)\n", res.OrgName, res.OrgID)
	if *envFile != "" {
		fmt.Printf("Updated %s with AIER_LINEAR_CLIENT_ID, AIER_LINEAR_CLIENT_SECRET", *envFile)
		if res.RefreshToken != "" {
			fmt.Print(", and AIER_LINEAR_REFRESH_TOKEN")
		}
		fmt.Println(".")
	}
	if *projectID != "" && res.OrgID != "" && os.Getenv("AIER_DATABASE_URL") != "" {
		db, err := openDB()
		if err != nil {
			return err
		}
		defer db.Close()
		instID, connID, err := (store.Store{DB: db}).SetupLinear(ctx, res.OrgID, *projectID)
		if err != nil {
			return err
		}
		fmt.Printf("Registered installation_id=%s connection_id=%s project_id=%s\n", instID, connID, *projectID)
	} else if res.OrgID != "" {
		fmt.Printf("Next step: aier setup-linear %s <project-id>\n", res.OrgID)
	}
	return nil
}

func runCheckRepo(ctx context.Context, repo string) error {
	gh, _, err := gitHubApp()
	if err != nil {
		return err
	}
	checks := repoHealthChecks(ctx, gh, repo)
	out, failed := setup.FormatChecks(checks)
	fmt.Print(out)
	if failed {
		return errors.New("repository check found one or more failing requirements")
	}
	return nil
}

func repoHealthChecks(ctx context.Context, gh *github.App, repo string) []setup.CheckResult {
	h, err := gh.CheckRepo(ctx, repo)
	if err != nil {
		return []setup.CheckResult{{Name: "github.repo(" + repo + ")", Status: setup.StatusFail, Detail: err.Error()}}
	}
	var out []setup.CheckResult
	if h.AutoMergeEnabled {
		out = append(out, setup.CheckResult{Name: "repo.auto_merge", Status: setup.StatusOK, Detail: repo + " allows auto-merge"})
	} else {
		out = append(out, setup.CheckResult{Name: "repo.auto_merge", Status: setup.StatusFail, Detail: fmt.Sprintf("enable 'Allow auto-merge' in GitHub Settings -> General on %s", repo)})
	}
	switch {
	case h.ProtectionCheckNote != "":
		out = append(out, setup.CheckResult{Name: "repo.branch_protection", Status: setup.StatusWarn, Detail: h.ProtectionCheckNote})
	case h.BranchProtected && len(h.RequiredChecks) > 0:
		out = append(out, setup.CheckResult{Name: "repo.branch_protection", Status: setup.StatusOK, Detail: fmt.Sprintf("%s requires checks: %s", h.DefaultBranch, strings.Join(h.RequiredChecks, ", "))})
	case h.BranchProtected:
		out = append(out, setup.CheckResult{Name: "repo.branch_protection", Status: setup.StatusWarn, Detail: fmt.Sprintf("%s is protected but has no required status checks listed", h.DefaultBranch)})
	}
	if h.WorkflowFilesChecked == 0 {
		out = append(out, setup.CheckResult{Name: "repo.workflow_permissions", Status: setup.StatusWarn, Detail: "no .github/workflows/*.yml files inspected"})
	} else if len(h.UnscopedWorkflows) == 0 {
		out = append(out, setup.CheckResult{Name: "repo.workflow_permissions", Status: setup.StatusOK, Detail: fmt.Sprintf("all %d workflow file(s) declare explicit permissions", h.WorkflowFilesChecked)})
	} else {
		out = append(out, setup.CheckResult{Name: "repo.workflow_permissions", Status: setup.StatusWarn, Detail: fmt.Sprintf("add 'permissions: contents: read' to: %s", strings.Join(h.UnscopedWorkflows, ", "))})
	}
	return out
}

func runDoctor(ctx context.Context) error {
	var checks []setup.CheckResult

	// 1. Database + migrations.
	db, err := openDB()
	if err != nil {
		checks = append(checks, setup.CheckResult{Name: "database", Status: setup.StatusFail, Detail: err.Error()})
	} else {
		defer db.Close()
		if err := db.PingContext(ctx); err != nil {
			checks = append(checks, setup.CheckResult{Name: "database", Status: setup.StatusFail, Detail: err.Error()})
		} else {
			checks = append(checks, setup.CheckResult{Name: "database", Status: setup.StatusOK, Detail: "connected"})
			var count int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&count); err != nil {
				checks = append(checks, setup.CheckResult{Name: "migrations", Status: setup.StatusFail, Detail: "schema_migrations missing; run `aier migrate`"})
			} else {
				checks = append(checks, setup.CheckResult{Name: "migrations", Status: setup.StatusOK, Detail: fmt.Sprintf("%d migration(s) applied", count)})
			}
		}
	}

	// 2. Linear credentials.
	if lc, err := linearClient(); err != nil {
		checks = append(checks, setup.CheckResult{Name: "linear.auth", Status: setup.StatusFail, Detail: err.Error()})
	} else if _, err := lc.ReadDelegation(ctx, "doctor-check"); err != nil && strings.Contains(err.Error(), "401") {
		checks = append(checks, setup.CheckResult{Name: "linear.auth", Status: setup.StatusFail, Detail: err.Error()})
	} else {
		checks = append(checks, setup.CheckResult{Name: "linear.auth", Status: setup.StatusOK, Detail: "credentials configured"})
	}

	// 3. GitHub App + repo checks.
	if gh, repo, err := gitHubApp(); err != nil {
		checks = append(checks, setup.CheckResult{Name: "github.app", Status: setup.StatusFail, Detail: err.Error()})
	} else if _, err := gh.Token(ctx); err != nil {
		checks = append(checks, setup.CheckResult{Name: "github.app", Status: setup.StatusFail, Detail: err.Error()})
	} else {
		checks = append(checks, setup.CheckResult{Name: "github.app", Status: setup.StatusOK, Detail: "minted installation access token"})
		checks = append(checks, repoHealthChecks(ctx, gh, repo)...)
	}

	// 4. Docker + runner image.
	runnerImg := envOr("AIER_RUNNER_IMAGE", "aier-runner:dev")
	if out, err := exec.CommandContext(ctx, "docker", "info", "--format", "{{.ServerVersion}}").CombinedOutput(); err != nil {
		checks = append(checks, setup.CheckResult{Name: "docker", Status: setup.StatusFail, Detail: "docker daemon unreachable: " + strings.TrimSpace(string(out))})
	} else {
		checks = append(checks, setup.CheckResult{Name: "docker", Status: setup.StatusOK, Detail: "server " + strings.TrimSpace(string(out))})
		if err := exec.CommandContext(ctx, "docker", "image", "inspect", runnerImg).Run(); err != nil {
			checks = append(checks, setup.CheckResult{Name: "runner.image", Status: setup.StatusFail, Detail: fmt.Sprintf("image %q not found; run `docker pull %s` or `make runner`", runnerImg, runnerImg)})
		} else {
			checks = append(checks, setup.CheckResult{Name: "runner.image", Status: setup.StatusOK, Detail: runnerImg + " present"})
		}
	}

	// 5. Runner network.
	netName := os.Getenv("AIER_RUNNER_NETWORK")
	if netName == "" {
		checks = append(checks, setup.CheckResult{Name: "runner.network", Status: setup.StatusWarn, Detail: "AIER_RUNNER_NETWORK unset; run `sudo deploy/runner/setup-egress.sh --apply` for egress isolation"})
	} else if err := exec.CommandContext(ctx, "docker", "network", "inspect", netName).Run(); err != nil {
		checks = append(checks, setup.CheckResult{Name: "runner.network", Status: setup.StatusFail, Detail: fmt.Sprintf("network %q not found; run `sudo deploy/runner/setup-egress.sh --apply`", netName)})
	} else {
		checks = append(checks, setup.CheckResult{Name: "runner.network", Status: setup.StatusOK, Detail: netName + " exists"})
	}

	// 6. Scratch dir disk space.
	scratchDir := os.Getenv("AIER_SCRATCH_DIR")
	freeBytes, warn := runner.ValidateScratchDir(scratchDir)
	if warn != "" {
		checks = append(checks, setup.CheckResult{Name: "scratch_dir", Status: setup.StatusWarn, Detail: warn})
	} else {
		checks = append(checks, setup.CheckResult{Name: "scratch_dir", Status: setup.StatusOK, Detail: fmt.Sprintf("%.1f GiB free", float64(freeBytes)/(1<<30))})
	}

	out, failed := setup.FormatChecks(checks)
	fmt.Print(out)
	if failed {
		return errors.New("doctor found one or more failing checks")
	}
	return nil
}
