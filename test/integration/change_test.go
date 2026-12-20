package integration_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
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
	plan           runner.Plan
	result         runner.Result
	reviewResult   runner.ReviewResult
	err            error
	planPrompt     string // the latest plan prompt
	followUpPrompt string // the latest follow-up prompt
	onRun          func(context.Context)
	onPlan         func(context.Context)
	runFn          func(context.Context, string, string) (runner.Result, error)
}

func (a *fakeAgent) Plan(ctx context.Context, _, prompt string) (runner.Plan, error) {
	a.planPrompt = prompt
	if a.onPlan != nil {
		a.onPlan(ctx)
	}
	return a.plan, a.err
}

func (a *fakeAgent) Run(ctx context.Context, dir, prompt string) (runner.Result, error) {
	a.followUpPrompt = prompt
	if a.runFn != nil {
		return a.runFn(ctx, dir, prompt)
	}
	if a.onRun != nil {
		a.onRun(ctx)
	}
	return a.result, a.err
}

func (a *fakeAgent) RunReview(_ context.Context, _, prompt string) (runner.ReviewResult, error) {
	a.followUpPrompt = prompt
	return a.reviewResult, a.err
}

// fakeGitHub keeps branches and PRs in memory. Commits are a hash of their
// inputs, like git's, so the same patch at the same time gives the same SHA.
type fakeGitHub struct {
	mu                 sync.Mutex
	heads              map[string]string // checkout dir -> HEAD
	parents            map[string]string // commit SHA -> parent SHA
	branches           map[string]string // branch -> SHA
	prs                map[int]*github.PullRequest
	pushes             int
	loseCreateResponse bool
	onCreate           func() // runs after the PR exists, as if something happened meanwhile
	lastBody           string
	replies            map[int64][]string // commentID -> reply bodies
	prComments         []string           // top-level PR conversation comments
	resolvedThreads    []string
	reviewStatus       github.ReviewStatus
	requestedReviewers []string
	updatedBranches    []string
}

func newFakeGitHub() *fakeGitHub {
	return &fakeGitHub{
		heads:    map[string]string{},
		parents:  map[string]string{},
		branches: map[string]string{},
		prs:      map[int]*github.PullRequest{},
		replies:  map[int64][]string{},
	}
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
	parent := g.heads[dir]
	sum := sha256.Sum256([]byte(parent + patch + message + at.UTC().String()))
	sha := hex.EncodeToString(sum[:8])
	g.parents[sha] = parent
	g.heads[dir] = sha
	return sha, nil
}

func (g *fakeGitHub) Push(_ context.Context, dir, branch string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	head := g.heads[dir]
	if sha, ok := g.branches[branch]; ok && sha != head && g.parents[head] != sha {
		return errors.New("rejected: non-fast-forward")
	}
	g.branches[branch] = head
	for _, pr := range g.prs {
		if pr.URL == "https://github.com/o/r/pull/"+branch && pr.State == "open" && pr.HeadSHA != head {
			pr.HeadSHA = head
			pr.AutoMerge = false
		}
	}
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
	g.lastBody = n.Body
	if g.onCreate != nil {
		hook := g.onCreate
		g.onCreate = nil
		g.mu.Unlock()
		hook()
		g.mu.Lock()
	}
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

func (g *fakeGitHub) UpdateBranch(_ context.Context, _ string, number int, expectedHeadSHA string) (string, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.updatedBranches = append(g.updatedBranches, fmt.Sprintf("%d:%s", number, expectedHeadSHA))
	return "merged-base-" + expectedHeadSHA, nil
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

func (g *fakeGitHub) DisableAutoMerge(_ context.Context, nodeID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for _, pr := range g.prs {
		if pr.NodeID == nodeID {
			pr.AutoMerge = false
		}
	}
	return nil
}

func (g *fakeGitHub) Merge(context.Context, string, int, string) error { return errors.New("not used") }

func (g *fakeGitHub) PostPRComment(_ context.Context, _ string, _ int, body string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.prComments = append(g.prComments, body)
	return nil
}

func (g *fakeGitHub) ReplyToReviewComment(_ context.Context, _ string, _ int, replyToID int64, body string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.replies[replyToID] = append(g.replies[replyToID], body)
	return nil
}

func (g *fakeGitHub) FindReviewThread(_ context.Context, _ string, _ int, commentID int64) (string, bool, error) {
	return fmt.Sprintf("PRRT_%d", commentID), true, nil
}

func (g *fakeGitHub) ResolveReviewThread(_ context.Context, threadID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.resolvedThreads = append(g.resolvedThreads, threadID)
	return nil
}

func (g *fakeGitHub) GetReviewStatus(context.Context, string, int) (github.ReviewStatus, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.reviewStatus, nil
}

func (g *fakeGitHub) RequestReviewers(_ context.Context, _ string, _ int, reviewers []string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.requestedReviewers = append(g.requestedReviewers, reviewers...)
	return nil
}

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
	proceed := runner.Plan{Decision: "proceed", IntendedBehavior: "x changes", AcceptanceCriteria: []string{"x is changed"}}
	agent := &fakeAgent{plan: proceed, result: runner.Result{Patch: "diff --git a/x b/x\n", Summary: "Changed x."}}
	intake := &app.Intake{Store: st, Linear: lin, GitHub: gh, Agent: agent, Repository: "o/r",
		LeasePoll: 10 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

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

	stopIn := func(issue string) {
		t.Helper()
		e := linear.SessionEvent{Action: linear.Prompted, OrganizationID: "org", SessionID: "session-" + issue, Signal: linear.Stop}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "stop-"+issue, e); err != nil {
			t.Fatal(err)
		}
		drain()
	}

	t.Run("stop in Linear turns auto-merge off, and resume turns it back on", func(t *testing.T) {
		delegate("t5")
		if pr, _ := gh.pr("aier/t5"); !pr.AutoMerge {
			t.Fatal("auto-merge not enabled before the pause")
		}
		stopIn("t5")
		pr, _ := gh.pr("aier/t5")
		if pr.AutoMerge || lifecycle("t5") != "paused" || !strings.Contains(lin.replies["session-t5"], "Auto-merge is off") {
			t.Fatalf("auto-merge %t, lifecycle %q, reply %q; want off, paused, reported", pr.AutoMerge, lifecycle("t5"), lin.replies["session-t5"])
		}
		makeDue("watch_pull_request") // the old watcher was invalidated, so nothing completes
		drain()
		if lifecycle("t5") != "paused" {
			t.Fatalf("lifecycle %q after polling; want paused", lifecycle("t5"))
		}
		if err := intake.Control(ctx, "t5", "resume"); err != nil {
			t.Fatal(err)
		}
		drain()
		if pr, _ := gh.pr("aier/t5"); !pr.AutoMerge || lifecycle("t5") != "active" {
			t.Fatalf("auto-merge %t, lifecycle %q; want back on and active", pr.AutoMerge, lifecycle("t5"))
		}
		if !slices.Contains(lin.activities["session-t5"], "Resumed. Re-checking the pull request.") {
			t.Fatalf("activities %q; want resume thought", lin.activities["session-t5"])
		}
		if err := intake.Control(ctx, "t5", "resume"); !errors.Is(err, store.ErrNotControllable) {
			t.Fatalf("second resume = %v; want ErrNotControllable", err)
		}
	})

	t.Run("a persisted pause prevents a planned push after a restart", func(t *testing.T) {
		lin.delegations["t6"] = delegated
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: "session-t6", IssueID: "t6"}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "delivery-t6", e); err != nil {
			t.Fatal(err)
		}
		intake.Wait()
		for planned := false; !planned && intake.RunDue(ctx); {
			db.QueryRow(`SELECT EXISTS (SELECT 1 FROM jobs WHERE kind = 'publish_change' AND status = 'pending'
				AND params->>'issue_id' = 't6')`).Scan(&planned)
		}
		if err := intake.Control(ctx, "t6", "pause"); err != nil {
			t.Fatal(err)
		}
		drain() // a fresh dispatcher
		if _, pushed := gh.branches["aier/t6"]; pushed || lifecycle("t6") != "paused" {
			t.Fatalf("pushed %t, lifecycle %q; want no push while paused", pushed, lifecycle("t6"))
		}
		if err := intake.Control(ctx, "t6", "cancel"); err != nil || lifecycle("t6") != "cancelled" {
			t.Fatalf("cancel = %v, lifecycle %q", err, lifecycle("t6"))
		}
		if err := intake.Control(ctx, "t6", "resume"); !errors.Is(err, store.ErrNotControllable) {
			t.Fatalf("resume after cancel = %v; want ErrNotControllable", err)
		}
	})

	t.Run("a pause during publishing prevents auto-merge", func(t *testing.T) {
		gh.onCreate = func() {
			if err := intake.Control(ctx, "t7", "pause"); err != nil {
				t.Error(err)
			}
		}
		delegate("t7")
		pr, ok := gh.pr("aier/t7")
		if !ok || pr.AutoMerge || lifecycle("t7") != "paused" {
			t.Fatalf("PR found %t, auto-merge %t, lifecycle %q; want a PR without auto-merge", ok, pr.AutoMerge, lifecycle("t7"))
		}
	})

	t.Run("stop with nothing running says so", func(t *testing.T) {
		stopIn("t1") // completed earlier
		if lin.replies["session-t1"] != "Nothing is running on this issue, so there is nothing to stop." {
			t.Fatalf("reply %q", lin.replies["session-t1"])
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

	t.Run("re-delegating a ticket that stopped without a change plans again", func(t *testing.T) {
		// A file git diffs as text need not be UTF-8, like the PDF in AIR-5.
		agent.result = runner.Result{Patch: "diff --git a/y.pdf b/y.pdf\n-%PDF \x93\xff\n", Summary: "Changed y."}
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: "session-t4b", IssueID: "t4"}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "delivery-t4b", e); err != nil {
			t.Fatal(err)
		}
		drain()
		if pr, ok := gh.pr("aier/t4"); !ok || !pr.AutoMerge || lifecycle("t4") != "active" {
			t.Fatalf("PR found %t, lifecycle %q; want a new attempt with a PR", ok, lifecycle("t4"))
		}
	})

	t.Run("an unclear ticket gets a question, and the reply restarts planning", func(t *testing.T) {
		agent.plan = runner.Plan{Decision: "clarify", Message: "Which page should say hello?"}
		delegate("t8")
		if _, ok := gh.pr("aier/t8"); ok || lifecycle("t8") != "suspended" ||
			!strings.Contains(lin.replies["session-t8"], "Which page") || !strings.Contains(lin.replies["session-t8"], "Reply here") {
			t.Fatalf("lifecycle %q, reply %q; want the question and no PR", lifecycle("t8"), lin.replies["session-t8"])
		}
		agent.plan = proceed
		e := linear.SessionEvent{Action: linear.Prompted, OrganizationID: "org", SessionID: "session-t8", Body: "The home page"}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "reply-t8", e); err != nil {
			t.Fatal(err)
		}
		drain()
		if !strings.Contains(agent.planPrompt, "aier: Which page should say hello?\nreply: The home page") {
			t.Fatalf("plan prompt lacks the conversation:\n%s", agent.planPrompt)
		}
		if pr, ok := gh.pr("aier/t8"); !ok || !pr.AutoMerge || !strings.Contains(gh.lastBody, "x is changed") {
			t.Fatalf("PR found %t, body %q; want a PR that carries the accepted plan", ok, gh.lastBody)
		}
		if a := lin.activities["session-t8"]; !slices.Contains(a, "Got your reply. Planning again with it.") ||
			!slices.ContainsFunc(a, func(s string) bool { return strings.HasPrefix(s, "Plan\n") }) {
			t.Fatalf("activities %q; want the replan note and the posted plan", a)
		}
	})

	t.Run("a second delegation while working gets a reply", func(t *testing.T) {
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: "session-t8b", IssueID: "t8"}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "delivery-t8b", e); err != nil {
			t.Fatal(err)
		}
		drain()
		if !strings.Contains(lin.replies["session-t8b"], "already working") {
			t.Fatalf("reply %q; want a reply so the session does not hang", lin.replies["session-t8b"])
		}
	})

	t.Run("a ticket for another repository is redirected", func(t *testing.T) {
		agent.plan = runner.Plan{Decision: "redirect", Message: "This needs the API repository."}
		delegate("t9")
		if _, ok := gh.pr("aier/t9"); ok || lifecycle("t9") != "redirected" || lin.replies["session-t9"] != "This needs the API repository." {
			t.Fatalf("lifecycle %q, reply %q; want redirected with the reason", lifecycle("t9"), lin.replies["session-t9"])
		}
	})

	t.Run("stop on an older session reports to that session", func(t *testing.T) {
		agent.plan = proceed
		agent.result = runner.Result{Patch: "diff --git a/x b/x\n", Summary: "Changed x."}
		delegate("t10")
		// Open a second session on the same active issue.
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: "session-t10-new", IssueID: "t10"}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "delivery-t10-new", e); err != nil {
			t.Fatal(err)
		}
		drain()
		// Click Stop on the first session.
		stop := linear.SessionEvent{Action: linear.Prompted, OrganizationID: "org", SessionID: "session-t10", Signal: linear.Stop}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "stop-t10-old", stop); err != nil {
			t.Fatal(err)
		}
		drain()
		if !strings.Contains(lin.replies["session-t10"], "Paused.") {
			t.Fatalf("old session reply %q; want pause report", lin.replies["session-t10"])
		}
		if strings.Contains(lin.replies["session-t10-new"], "Paused.") {
			t.Fatalf("new session unexpectedly got pause report %q", lin.replies["session-t10-new"])
		}
	})

	t.Run("pausing cancels a running attempt promptly", func(t *testing.T) {
		started := make(chan struct{})
		cancelled := make(chan struct{})
		agent.onRun = func(runCtx context.Context) {
			close(started)
			<-runCtx.Done()
			close(cancelled)
		}
		defer func() { agent.onRun = nil }()

		lin.delegations["t11"] = delegated
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: "session-t11", IssueID: "t11"}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "delivery-t11", e); err != nil {
			t.Fatal(err)
		}
		intake.Wait()
		workerDone := make(chan struct{})
		go func() {
			defer close(workerDone)
			for intake.RunDue(ctx) {
			}
		}()
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("attempt did not start")
		}
		if err := intake.Control(ctx, "t11", "pause"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("running attempt was not cancelled after pause")
		}
		<-workerDone
		if lifecycle("t11") != "paused" {
			t.Fatalf("lifecycle %q; want paused", lifecycle("t11"))
		}
		// Resuming a paused ticket with no change posts a planning resume note.
		if err := intake.Control(ctx, "t11", "resume"); err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(lin.activities["session-t11"], "Resumed. Planning the change.") {
			t.Fatalf("activities %q; want planning resume thought", lin.activities["session-t11"])
		}
		agent.onRun = nil
		drain()
		if _, ok := gh.pr("aier/t11"); !ok || lifecycle("t11") != "active" {
			t.Fatalf("PR found %t, lifecycle %q; want resumed ticket to open a PR", ok, lifecycle("t11"))
		}
	})

	t.Run("maxTries caps repeated non-agent failures on attempt and plan", func(t *testing.T) {
		for _, tc := range []struct {
			issue, kind, wantResult string
		}{
			{"t12", "run_attempt", "attempt_failed"},
			{"t13", "plan_change", "plan_failed"},
		} {
			lin.delegations[tc.issue] = delegated
			e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: "session-" + tc.issue, IssueID: tc.issue}
			if err := intake.ReceiveLinearSession(ctx, linearConn, "delivery-"+tc.issue, e); err != nil {
				t.Fatal(err)
			}
			intake.Wait()
			// Fast-forward until the target job exists, then simulate 5 prior failed attempts.
			for {
				var exists bool
				db.QueryRow(`SELECT EXISTS (SELECT 1 FROM jobs WHERE kind = $1 AND status = 'pending'
					AND params->>'issue_id' = $2)`, tc.kind, tc.issue).Scan(&exists)
				if exists {
					break
				}
				if !intake.RunDue(ctx) {
					t.Fatalf("%s job never scheduled for %s", tc.kind, tc.issue)
				}
			}
			if _, err := db.Exec(`UPDATE jobs SET attempts = 5 WHERE kind = $1 AND status = 'pending'
				AND params->>'issue_id' = $2`, tc.kind, tc.issue); err != nil {
				t.Fatal(err)
			}
			drain()
			var got string
			if err := db.QueryRow(`SELECT result FROM jobs WHERE kind = $1 AND params->>'issue_id' = $2
				ORDER BY created_at DESC LIMIT 1`, tc.kind, tc.issue).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != tc.wantResult || lifecycle(tc.issue) != "suspended" {
				t.Fatalf("%s: result %q, lifecycle %q; want %q, suspended", tc.issue, got, lifecycle(tc.issue), tc.wantResult)
			}
		}
	})

	t.Run("pause omits resume hint when PR already merged", func(t *testing.T) {
		delegate("t14")
		gh.merge("aier/t14")
		if err := intake.Control(ctx, "t14", "pause"); err != nil {
			t.Fatal(err)
		}
		reply := lin.replies["session-t14"]
		if !strings.Contains(reply, "already merged") || strings.Contains(reply, "aier resume") {
			t.Fatalf("reply %q; want merged notice without resume command", reply)
		}
	})

	t.Run("installation pause blocks mutating claims and Guard without altering ticket lifecycle", func(t *testing.T) {
		var installID string
		if err := db.QueryRow(`SELECT id FROM installations LIMIT 1`).Scan(&installID); err != nil {
			t.Fatal(err)
		}
		if err := st.SetInstallationPaused(ctx, "", true); err != nil {
			t.Fatal(err)
		}
		// A delegated ticket can still be acknowledged and assessed, but plan_change stays unclaimed.
		delegate("t15")
		if lifecycle("t15") != "active" {
			t.Fatalf("lifecycle %q; want active while installation paused", lifecycle("t15"))
		}
		var planStatus string
		if err := db.QueryRow(`SELECT status FROM jobs WHERE kind = 'plan_change' AND params->>'issue_id' = 't15'`).Scan(&planStatus); err != nil {
			t.Fatal(err)
		}
		if planStatus != "pending" {
			t.Fatalf("plan_change status %q; want pending while installation paused", planStatus)
		}
		// Verify Guard refuses a write when the installation is paused.
		var wfID string
		if err := db.QueryRow(`SELECT w.id FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.external_id = 't15'`).Scan(&wfID); err != nil {
			t.Fatal(err)
		}
		var jobID, token string
		if err := db.QueryRow(`UPDATE jobs SET lease_token = gen_random_uuid(), lease_expires_at = now() + interval '1 minute'
			WHERE workflow_id = $1 AND kind = 'plan_change' RETURNING id, lease_token`, wfID).Scan(&jobID, &token); err != nil {
			t.Fatal(err)
		}
		wrote := false
		err := st.Guard(ctx, store.Job{ID: jobID, Token: token, WorkflowID: wfID}, func() error {
			wrote = true
			return nil
		})
		if !errors.Is(err, store.ErrInstallationPaused) || wrote {
			t.Fatalf("Guard = %v, wrote=%t; want ErrInstallationPaused without write", err, wrote)
		}
		// Release the synthetic lease, then resume the installation and confirm t15 proceeds to a PR.
		if _, err := db.Exec(`UPDATE jobs SET lease_token = NULL, lease_expires_at = NULL WHERE id = $1`, jobID); err != nil {
			t.Fatal(err)
		}
		if err := st.SetInstallationPaused(ctx, installID, false); err != nil {
			t.Fatal(err)
		}
		drain()
		if pr, ok := gh.pr("aier/t15"); !ok || !pr.AutoMerge || lifecycle("t15") != "active" {
			t.Fatalf("PR found %t, lifecycle %q; want PR after installation resume", ok, lifecycle("t15"))
		}
	})
}
