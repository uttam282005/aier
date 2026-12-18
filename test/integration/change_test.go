package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/integrations/github"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/runner"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

type fakeAgent struct {
	result runner.Result
	err    error
}

func (a fakeAgent) Run(context.Context, string, string) (runner.Result, error) {
	return a.result, a.err
}

// fakeGitHub keeps branches and PRs in memory. Commits are a hash of their
// inputs, like git's, so the same patch at the same time gives the same SHA.
type fakeGitHub struct {
	mu                 sync.Mutex
	heads              map[string]string // checkout dir -> HEAD
	branches           map[string]string // branch -> SHA
	prs                map[int]*github.PullRequest
	pushes             int
	loseCreateResponse bool
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{heads: map[string]string{}, branches: map[string]string{}, prs: map[int]*github.PullRequest{}}
}

func (g *fakeGitHub) Checkout(_ context.Context, _, dir, ref string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if ref == "HEAD" {
		ref = "base-sha"
	}
	g.heads[dir] = ref
	return ref, nil
}

func (g *fakeGitHub) Commit(_ context.Context, dir, patch, message string, at time.Time) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	sum := sha256.Sum256([]byte(g.heads[dir] + patch + message + at.UTC().String()))
	g.heads[dir] = hex.EncodeToString(sum[:8])
	return g.heads[dir], nil
}

func (g *fakeGitHub) Push(_ context.Context, dir, branch string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if sha, ok := g.branches[branch]; ok && sha != g.heads[dir] {
		return errors.New("rejected: non-fast-forward")
	}
	g.branches[branch] = g.heads[dir]
	g.pushes++
	return nil
}

func (g *fakeGitHub) DefaultBranch(context.Context, string) (string, error) { return "master", nil }

func (g *fakeGitHub) FindPullRequest(_ context.Context, _, branch string) (github.PullRequest, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, pr := range g.prs {
		if pr.URL == "https://github.com/o/r/pull/"+branch {
			return *pr, true, nil
		}
	}
	return github.PullRequest{}, false, nil
}

func (g *fakeGitHub) CreatePullRequest(_ context.Context, _ string, n github.NewPullRequest) (github.PullRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	number := len(g.prs) + 1
	pr := &github.PullRequest{Number: number, NodeID: fmt.Sprint("PR_", number), URL: "https://github.com/o/r/pull/" + n.Head,
		State: "open", HeadSHA: g.branches[n.Head]}
	g.prs[number] = pr
	if g.loseCreateResponse {
		g.loseCreateResponse = false
		return github.PullRequest{}, errors.New("response lost")
	}
	return *pr, nil
}

func (g *fakeGitHub) GetPullRequest(_ context.Context, _ string, number int) (github.PullRequest, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return *g.prs[number], nil
}

func (g *fakeGitHub) EnableAutoMerge(_ context.Context, nodeID, headSHA string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, pr := range g.prs {
		if pr.NodeID == nodeID {
			if pr.HeadSHA != headSHA {
				return errors.New("head moved")
			}
			pr.AutoMerge = true
		}
	}
	return nil
}

func (g *fakeGitHub) Merge(context.Context, string, int, string) error { return errors.New("not used") }

// merge is GitHub merging the PR once checks pass.
func (g *fakeGitHub) merge(branch string) github.PullRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, pr := range g.prs {
		if pr.URL == "https://github.com/o/r/pull/"+branch {
			pr.State, pr.Merged, pr.MergeSHA = "closed", true, "merge-"+pr.HeadSHA
			return *pr
		}
	}
	panic("no PR for " + branch)
}

func (g *fakeGitHub) pr(branch string) (github.PullRequest, bool) {
	pr, ok, _ := g.FindPullRequest(context.Background(), "", branch)
	return pr, ok
}

func TestTicketToMerge(t *testing.T) {
	db := emptySchema(t)
	ctx := context.Background()
	if err := migrations.Apply(ctx, db); err != nil {
		t.Fatal(err)
	}
	var linearConn, githubConn string
	if err := db.QueryRow(`WITH i AS (INSERT INTO installations DEFAULT VALUES RETURNING id),
		l AS (INSERT INTO integration_connections (installation_id, provider, role, external_account_id, allowed_project_ids)
			SELECT id, 'linear', 'tracker', 'org', '{p1}' FROM i RETURNING id),
		g AS (INSERT INTO integration_connections (installation_id, provider, role, external_account_id)
			SELECT id, 'github', 'code_host', 'inst-1' FROM i RETURNING id)
		SELECT (SELECT id FROM l), (SELECT id FROM g)`).Scan(&linearConn, &githubConn); err != nil {
		t.Fatal(err)
	}
	st := store.Store{DB: db}
	if id, ok, err := st.GitHubConnection(ctx, "inst-1"); err != nil || !ok || id != githubConn {
		t.Fatalf("GitHub connection: %s %t %v", id, ok, err)
	}

	delegated := linear.Delegation{AppID: "app", DelegateID: "app", ProjectID: "p1"}
	lin := newFakeLinear(map[string]linear.Delegation{})
	gh := newFakeGitHub()
	agent := &fakeAgent{result: runner.Result{Patch: "diff --git a/x b/x\n", Summary: "Changed x."}}
	intake := &app.Intake{Store: st, Linear: lin, GitHub: gh, Agent: agent, Repository: "o/r",
		Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	intake.Agent = agentFunc(func() (runner.Result, error) { return agent.result, agent.err })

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
	lifecycle := func(issue string) (l string) {
		t.Helper()
		if err := db.QueryRow(`SELECT w.lifecycle FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.external_id = $1`, issue).Scan(&l); err != nil {
			t.Fatal(err)
		}
		return l
	}
	makeDue := func(kind string) {
		t.Helper()
		if _, err := db.Exec(`UPDATE jobs SET ready_at = now() WHERE kind = $1 AND status = 'pending'`, kind); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("delegated ticket merges through auto-merge and closes after GitHub confirms", func(t *testing.T) {
		delegate("t1")
		pr, ok := gh.pr("aier/t1")
		if !ok || !pr.AutoMerge || pr.HeadSHA == "" || gh.branches["aier/t1"] != pr.HeadSHA {
			t.Fatalf("PR %+v found=%t; want auto-merge on the pushed head", pr, ok)
		}
		if lin.states["t1"] != "started" || !strings.Contains(lin.replies["session-t1"], pr.URL) {
			t.Fatalf("state %q, reply %q; want started and the PR link", lin.states["t1"], lin.replies["session-t1"])
		}
		var head string
		if err := db.QueryRow(`SELECT head_sha FROM changes WHERE branch = 'aier/t1'`).Scan(&head); err != nil || head != pr.HeadSHA {
			t.Fatalf("recorded head %q (%v), want %q", head, err, pr.HeadSHA)
		}

		merged := gh.merge("aier/t1")
		m := github.MergedPullRequest{InstallationID: "inst-1", Repository: "o/r", Number: merged.Number, MergeSHA: merged.MergeSHA}
		for range 2 { // GitHub redelivers
			if err := intake.ReceivePullRequestMerged(ctx, githubConn, "gh-delivery-1", m); err != nil {
				t.Fatal(err)
			}
		}
		drain()
		if lifecycle("t1") != "completed" || lin.states["t1"] != "completed" {
			t.Fatalf("lifecycle %q, Linear state %q; want completed", lifecycle("t1"), lin.states["t1"])
		}
		evidence, done := -1, -1
		for i, e := range lin.events {
			if strings.HasPrefix(e, "respond Merged "+pr.URL) {
				evidence = i
			}
			if e == "move t1 completed" {
				done = i
			}
		}
		if evidence < 0 || done < evidence {
			t.Fatalf("events %q; want the merge evidence before Done", lin.events)
		}
	})

	t.Run("a lost PR creation response recovers the same PR", func(t *testing.T) {
		gh.loseCreateResponse = true
		delegate("t2")
		if _, ok := gh.pr("aier/t2"); !ok {
			t.Fatal("PR not created")
		}
		makeDue("publish_change")
		drain()
		prs := 0
		for _, pr := range gh.prs {
			if strings.HasSuffix(pr.URL, "aier/t2") {
				prs++
			}
		}
		if pr, _ := gh.pr("aier/t2"); prs != 1 || !pr.AutoMerge {
			t.Fatalf("%d PRs, auto-merge %t; want one PR with auto-merge", prs, pr.AutoMerge)
		}
	})

	t.Run("a missed merge webhook is caught by polling", func(t *testing.T) {
		gh.merge("aier/t2")
		makeDue("watch_pull_request")
		drain()
		if lifecycle("t2") != "completed" || lin.states["t2"] != "completed" {
			t.Fatalf("lifecycle %q, state %q; want completed without a webhook", lifecycle("t2"), lin.states["t2"])
		}
	})

	t.Run("an outside push after verification is never merged", func(t *testing.T) {
		gh.loseCreateResponse = true
		delegate("t3")
		gh.mu.Lock()
		for _, pr := range gh.prs {
			if strings.HasSuffix(pr.URL, "aier/t3") {
				pr.HeadSHA = "someone-else" // a push between our PR creation and the retry
			}
		}
		gh.mu.Unlock()
		makeDue("publish_change")
		drain()
		if pr, _ := gh.pr("aier/t3"); pr.AutoMerge {
			t.Fatal("auto-merge enabled on a head the service did not verify")
		}
		if lifecycle("t3") != "suspended" || !strings.Contains(lin.replies["session-t3"], "pushed") {
			t.Fatalf("lifecycle %q, reply %q; want suspended with an explanation", lifecycle("t3"), lin.replies["session-t3"])
		}
	})

	t.Run("an attempt with no change stops and explains", func(t *testing.T) {
		agent.result = runner.Result{Summary: "The ticket does not say which page."}
		delegate("t4")
		if _, ok := gh.pr("aier/t4"); ok || lifecycle("t4") != "suspended" ||
			!strings.Contains(lin.replies["session-t4"], "which page") {
			t.Fatalf("lifecycle %q, reply %q; want no PR, suspended, the agent's explanation", lifecycle("t4"), lin.replies["session-t4"])
		}
	})
}

type agentFunc func() (runner.Result, error)

func (f agentFunc) Run(context.Context, string, string) (runner.Result, error) { return f() }
