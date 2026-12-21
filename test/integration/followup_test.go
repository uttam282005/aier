package integration_test

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/app"
	"github.com/uttam282005/aier/internal/integrations/github"
	"github.com/uttam282005/aier/internal/integrations/linear"
	"github.com/uttam282005/aier/internal/runner"
	"github.com/uttam282005/aier/internal/store"
	"github.com/uttam282005/aier/migrations"
)

func TestFollowUpLoop(t *testing.T) {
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
	delegated := linear.Delegation{AppID: "app", DelegateID: "app", ProjectID: "p1"}
	lin := newFakeLinear(map[string]linear.Delegation{})
	gh := newFakeGitHub()
	proceed := runner.Plan{Decision: "proceed", IntendedBehavior: "fix bug", AcceptanceCriteria: []string{"tests pass"}}
	agent := &fakeAgent{plan: proceed, result: runner.Result{Patch: "diff --git a/a.go b/a.go\n+init\n", Summary: "Initial handoff summary."}}
	intake := &app.Intake{Store: st, Linear: lin, GitHub: gh, Agent: agent, Repository: "o/r",
		LeasePoll: 10 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}

	drain := func() {
		intake.Wait()
		for intake.RunDue(ctx) {
		}
	}
	openPR := func(issue string) github.PullRequest {
		t.Helper()
		agent.result = runner.Result{Patch: "diff --git a/a.go b/a.go\n+init-" + issue + "\n", Summary: "Initial handoff for " + issue}
		lin.delegations[issue] = delegated
		e := linear.SessionEvent{Action: linear.Created, OrganizationID: "org", SessionID: "session-" + issue, IssueID: issue}
		if err := intake.ReceiveLinearSession(ctx, linearConn, "del-"+issue, e); err != nil {
			t.Fatal(err)
		}
		drain()
		pr, ok := gh.pr("aier/" + issue)
		if !ok {
			t.Fatalf("PR not opened for %s", issue)
		}
		return pr
	}
	lifecycle := func(issue string) (l string) {
		t.Helper()
		if err := db.QueryRow(`SELECT w.lifecycle FROM workflows w JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.external_id = $1`, issue).Scan(&l); err != nil {
			t.Fatal(err)
		}
		return l
	}

	t.Run("failed CI check fixes the same PR with handoff and merges", func(t *testing.T) {
		pr := openPR("f1")
		origHead := pr.HeadSHA

		agent.result = runner.Result{Patch: "diff --git a/a.go b/a.go\n+fixed-ci\n", Summary: "Fixed failing test."}
		ev := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "ci_fix",
			ExternalID: "10:" + origHead, PRNumber: pr.Number, HeadSHA: origHead,
			Context: "Check \"ci\" failure\n\nTestFoo failed",
		}
		// Duplicate delivery schedules only one follow-up.
		if err := intake.ReceiveFollowUp(ctx, githubConn, "ci-f1-a", ev); err != nil {
			t.Fatal(err)
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "ci-f1-a", ev); err != nil {
			t.Fatal(err)
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "ci-f1-b", ev); err != nil {
			t.Fatal(err)
		}
		drain()

		if !strings.Contains(agent.followUpPrompt, "Initial handoff for f1") || !strings.Contains(agent.followUpPrompt, "TestFoo failed") {
			t.Fatalf("follow-up prompt missing handoff or failure:\n%s", agent.followUpPrompt)
		}
		updated, _ := gh.pr("aier/f1")
		if updated.Number != pr.Number || updated.HeadSHA == origHead || !updated.AutoMerge {
			t.Fatalf("PR after CI fix = %+v (origHead=%s); want same PR, new head, auto-merge re-pinned", updated, origHead)
		}
		// Simulate merge of updated head -> ticket completes to Done.
		m := gh.merge("aier/f1")
		if err := intake.ReceivePullRequestMerged(ctx, githubConn, "merged-f1",
			github.MergedPullRequest{InstallationID: "inst-1", Repository: "o/r", Number: m.Number, MergeSHA: m.MergeSHA}); err != nil {
			t.Fatal(err)
		}
		drain()
		if lifecycle("f1") != "completed" || lin.states["f1"] != "completed" {
			t.Fatalf("lifecycle=%q linear=%q; want completed", lifecycle("f1"), lin.states["f1"])
		}
		var count int
		db.QueryRow(`SELECT count(*) FROM attempts a JOIN workflows w ON w.id = a.workflow_id
			JOIN resource_references r ON r.id = w.ticket_reference_id WHERE r.external_id = 'f1' AND a.kind = 'ci_fix'`).Scan(&count)
		if count != 1 {
			t.Fatalf("ci_fix attempts = %d; want 1", count)
		}
		var pendingWatchers int
		db.QueryRow(`SELECT count(*) FROM jobs j JOIN workflows w ON w.id = j.workflow_id
			JOIN resource_references r ON r.id = w.ticket_reference_id
			WHERE r.external_id = 'f1' AND j.kind = 'watch_pull_request' AND j.status = 'pending'`).Scan(&pendingWatchers)
		if pendingWatchers != 1 {
			t.Fatalf("pending watch_pull_request jobs = %d; want 1 (older watcher superseded)", pendingWatchers)
		}
	})

	t.Run("routine review comment replies and resolves thread, sign-off stays open", func(t *testing.T) {
		pr := openPR("f2")
		origHead := pr.HeadSHA

		// Routine comment: code change + reply + resolve.
		agent.reviewResult = runner.ReviewResult{
			Outcome: runner.ReviewOutcome{Action: "fix_and_resolve", Reply: "Renamed variable and ran tests.", Summary: "Renamed variable."},
			Patch:   "diff --git a/a.go b/a.go\n+renamed\n",
		}
		c1 := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "101", PRNumber: pr.Number, HeadSHA: origHead,
			CommentID: 101, Author: "alice", Path: "a.go", Context: "Please rename v to count.",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f2-1", c1); err != nil {
			t.Fatal(err)
		}
		drain()
		if !slices.Contains(gh.replies[101], "Renamed variable and ran tests.") {
			t.Fatalf("replies[101] = %v; want reply", gh.replies[101])
		}
		if !slices.Contains(gh.resolvedThreads, "PRRT_101") {
			t.Fatalf("resolved = %v; want PRRT_101", gh.resolvedThreads)
		}

		// Sign-off / reply-only comment: reply posted, thread stays OPEN, no new commit.
		pr2, _ := gh.pr("aier/f2")
		agent.reviewResult = runner.ReviewResult{
			Outcome: runner.ReviewOutcome{Action: "reply_only", Reply: "Leaving open for your explicit sign-off."},
		}
		c2 := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "102", PRNumber: pr2.Number, HeadSHA: pr2.HeadSHA,
			CommentID: 102, Author: "alice", Path: "a.go", Context: "Can you confirm this matches the spec?",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f2-2", c2); err != nil {
			t.Fatal(err)
		}
		drain()
		if !slices.Contains(gh.replies[102], "Leaving open for your explicit sign-off.") {
			t.Fatalf("replies[102] = %v; want reply", gh.replies[102])
		}
		if slices.Contains(gh.resolvedThreads, "PRRT_102") {
			t.Fatalf("thread PRRT_102 was resolved; want left open")
		}
		if pr3, _ := gh.pr("aier/f2"); pr3.HeadSHA != pr2.HeadSHA {
			t.Fatalf("head moved from %s to %s on reply_only", pr2.HeadSHA, pr3.HeadSHA)
		}

		// Escalate comment: reply posted, thread left OPEN, workflow suspended.
		agent.reviewResult = runner.ReviewResult{
			Outcome: runner.ReviewOutcome{Action: "escalate", Reply: "This asks to drop the API field, which is outside accepted scope."},
		}
		c3 := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "103", PRNumber: pr2.Number, HeadSHA: pr2.HeadSHA,
			CommentID: 103, Author: "bob", Path: "api.go", Context: "Drop this field.",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f2-3", c3); err != nil {
			t.Fatal(err)
		}
		drain()
		if slices.Contains(gh.resolvedThreads, "PRRT_103") || lifecycle("f2") != "suspended" {
			t.Fatalf("resolved=%v lifecycle=%q; want open and suspended", gh.resolvedThreads, lifecycle("f2"))
		}
	})

	t.Run("human push during follow-up is never overwritten and triggers retry on new head", func(t *testing.T) {
		pr := openPR("f3")
		origHead := pr.HeadSHA
		humanHead := "human-sha-1"
		movedOnce := false
		agent.runFn = func(_ context.Context, _ string, _ string) (runner.Result, error) {
			if !movedOnce {
				movedOnce = true
				gh.mu.Lock()
				gh.branches["aier/f3"] = humanHead
				gh.prs[pr.Number].HeadSHA = humanHead
				gh.mu.Unlock()
				return runner.Result{Patch: "diff --git a/a.go b/a.go\n+stale\n", Summary: "Stale attempt."}, nil
			}
			return runner.Result{Patch: "diff --git a/a.go b/a.go\n+on-human\n", Summary: "Built on human head."}, nil
		}
		defer func() { agent.runFn = nil }()

		ev := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "ci_fix",
			ExternalID: "30:" + origHead, PRNumber: pr.Number, HeadSHA: origHead,
			Context: "Check \"ci\" failure",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "ci-f3", ev); err != nil {
			t.Fatal(err)
		}
		drain()

		updated, _ := gh.pr("aier/f3")
		if gh.parents[updated.HeadSHA] != humanHead || !updated.AutoMerge {
			t.Fatalf("parent of %s = %q, autoMerge=%t; want commit built on %s with auto-merge",
				updated.HeadSHA, gh.parents[updated.HeadSHA], updated.AutoMerge, humanHead)
		}
	})

	t.Run("transient runner error retries without burning follow-up budget", func(t *testing.T) {
		pr := openPR("f4")
		origHead := pr.HeadSHA
		calls := 0
		agent.runFn = func(context.Context, string, string) (runner.Result, error) {
			calls++
			if calls == 1 {
				return runner.Result{}, fmt.Errorf("%w: docker timeout", runner.ErrTransient)
			}
			return runner.Result{Patch: "diff --git a/a.go b/a.go\n+recovered\n", Summary: "Recovered."}, nil
		}
		defer func() { agent.runFn = nil }()

		ev := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "ci_fix",
			ExternalID: "40:" + origHead, PRNumber: pr.Number, HeadSHA: origHead,
			Context: "Check \"ci\" failure",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "ci-f4", ev); err != nil {
			t.Fatal(err)
		}
		intake.RunDue(ctx) // first try hits ErrTransient and schedules backoff
		db.Exec(`UPDATE jobs SET ready_at = now() WHERE kind = 'run_followup' AND status = 'pending'`)
		drain()

		if calls != 2 || lifecycle("f4") != "active" {
			t.Fatalf("calls=%d lifecycle=%q; want 2 calls and active", calls, lifecycle("f4"))
		}
		var count int
		db.QueryRow(`SELECT count(*) FROM attempts a JOIN workflows w ON w.id = a.workflow_id
			JOIN resource_references r ON r.id = w.ticket_reference_id WHERE r.external_id = 'f4' AND a.kind = 'ci_fix'`).Scan(&count)
		if count != 1 {
			t.Fatalf("ci_fix attempt count = %d; want 1", count)
		}
	})

	t.Run("follow-up budget stops with a visible blocker in Linear", func(t *testing.T) {
		pr := openPR("f5")
		for i := 1; i <= 4; i++ {
			cur, _ := gh.pr("aier/f5")
			agent.result = runner.Result{Patch: fmt.Sprintf("diff --git a/a.go b/a.go\n+try-%d\n", i), Summary: fmt.Sprintf("Try %d", i)}
			ev := github.FollowUpEvent{
				InstallationID: "inst-1", Repository: "o/r", Kind: "ci_fix",
				ExternalID: fmt.Sprintf("50-%d:%s", i, cur.HeadSHA), PRNumber: pr.Number, HeadSHA: cur.HeadSHA,
				Context: "Check \"ci\" failure",
			}
			if err := intake.ReceiveFollowUp(ctx, githubConn, fmt.Sprintf("ci-f5-%d", i), ev); err != nil {
				t.Fatal(err)
			}
			drain()
		}
		if lifecycle("f5") != "suspended" || !strings.Contains(lin.replies["session-f5"], "attempt limit (3)") {
			t.Fatalf("lifecycle=%q reply=%q; want suspended with budget blocker", lifecycle("f5"), lin.replies["session-f5"])
		}
	})

	t.Run("privileged config edit routes to maintainer review before publishing", func(t *testing.T) {
		pr := openPR("f6")
		origHead := pr.HeadSHA
		agent.result = runner.Result{Patch: "diff --git a/.github/actions/x/action.yml b/.github/actions/x/action.yml\n+name: x\n", Summary: "Edited action."}
		ev := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "ci_fix",
			ExternalID: "60:" + origHead, PRNumber: pr.Number, HeadSHA: origHead,
			Context: "Check \"ci\" failure",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "ci-f6", ev); err != nil {
			t.Fatal(err)
		}
		drain()
		if updated, _ := gh.pr("aier/f6"); updated.HeadSHA != origHead {
			t.Fatalf("privileged patch was pushed: head %s != %s", updated.HeadSHA, origHead)
		}
		if lifecycle("f6") != "suspended" || !strings.Contains(lin.replies["session-f6"], ".github/actions/x/action.yml") {
			t.Fatalf("lifecycle=%q reply=%q; want suspended naming privileged file", lifecycle("f6"), lin.replies["session-f6"])
		}
	})

	t.Run("pull_request_review replies on PR conversation without resolving a thread", func(t *testing.T) {
		pr := openPR("f7")
		origHead := pr.HeadSHA
		gh.prComments = nil
		agent.reviewResult = runner.ReviewResult{
			Outcome: runner.ReviewOutcome{Action: "fix_and_resolve", Reply: "Added comments above each test.", Summary: "Documented tests."},
			Patch:   "diff --git a/a.go b/a.go\n+// comment\n",
		}
		ev := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "review:701", PRNumber: pr.Number, HeadSHA: origHead,
			CommentID: 0, Author: "alice", Context: "Add a comment above each test.",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f7", ev); err != nil {
			t.Fatal(err)
		}
		drain()
		if !slices.Contains(gh.prComments, "Added comments above each test.") {
			t.Fatalf("prComments = %v; want top-level PR reply", gh.prComments)
		}
		if updated, _ := gh.pr("aier/f7"); updated.HeadSHA == origHead || !updated.AutoMerge {
			t.Fatalf("PR after review fix = %+v (origHead=%s); want new head and auto-merge re-pinned", updated, origHead)
		}
	})

	t.Run("queued review comment still runs after an earlier follow-up moves PR head", func(t *testing.T) {
		pr := openPR("f8")
		origHead := pr.HeadSHA
		// First follow-up moves the PR head.
		agent.reviewResult = runner.ReviewResult{
			Outcome: runner.ReviewOutcome{Action: "fix_and_resolve", Reply: "First comment fixed.", Summary: "Fixed first."},
			Patch:   "diff --git a/a.go b/a.go\n+first\n",
		}
		ev1 := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "801", PRNumber: pr.Number, HeadSHA: origHead,
			CommentID: 801, Author: "alice", Path: "a.go", Context: "First comment.",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f8-1", ev1); err != nil {
			t.Fatal(err)
		}
		drain()
		afterFirst, _ := gh.pr("aier/f8")
		if afterFirst.HeadSHA == origHead {
			t.Fatal("expected first follow-up to move head")
		}
		// Second comment was posted on origHead before first pushed, and must still run on afterFirst.HeadSHA.
		agent.reviewResult = runner.ReviewResult{
			Outcome: runner.ReviewOutcome{Action: "fix_and_resolve", Reply: "Second comment fixed.", Summary: "Fixed second."},
			Patch:   "diff --git a/a.go b/a.go\n+second\n",
		}
		ev2 := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "802", PRNumber: pr.Number, HeadSHA: origHead,
			CommentID: 802, Author: "alice", Path: "a.go", Context: "Second comment.",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f8-2", ev2); err != nil {
			t.Fatal(err)
		}
		drain()
		if !slices.Contains(gh.resolvedThreads, "PRRT_801") || !slices.Contains(gh.resolvedThreads, "PRRT_802") {
			t.Fatalf("resolvedThreads = %v; want both PRRT_801 and PRRT_802", gh.resolvedThreads)
		}
	})

	t.Run("requests re-review only when all threads resolved and approval required", func(t *testing.T) {
		pr := openPR("f9")
		agent.reviewResult = runner.ReviewResult{
			Outcome: runner.ReviewOutcome{Action: "fix_and_resolve", Reply: "Fixed.", Summary: "Fixed."},
			Patch:   "diff --git a/a.go b/a.go\n+r1\n",
		}
		// 1. Open thread remaining -> do NOT request review.
		gh.requestedReviewers = nil
		gh.reviewStatus = github.ReviewStatus{AllResolved: false, ReviewRequired: true, Reviewers: []string{"alice"}}
		ev1 := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "901", PRNumber: pr.Number, HeadSHA: pr.HeadSHA,
			CommentID: 901, Author: "alice", Path: "a.go", Context: "Comment 1.",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f9-1", ev1); err != nil {
			t.Fatal(err)
		}
		drain()
		if len(gh.requestedReviewers) != 0 {
			t.Fatalf("requested reviewers while threads open: %v", gh.requestedReviewers)
		}

		// 2. All resolved, but approval NOT required -> do NOT request review.
		gh.reviewStatus = github.ReviewStatus{AllResolved: true, ReviewRequired: false, Reviewers: []string{"alice"}}
		cur, _ := gh.pr("aier/f9")
		agent.reviewResult.Patch = "diff --git a/a.go b/a.go\n+r2\n"
		ev2 := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "902", PRNumber: pr.Number, HeadSHA: cur.HeadSHA,
			CommentID: 902, Author: "alice", Path: "a.go", Context: "Comment 2.",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f9-2", ev2); err != nil {
			t.Fatal(err)
		}
		drain()
		if len(gh.requestedReviewers) != 0 {
			t.Fatalf("requested reviewers when approval not required: %v", gh.requestedReviewers)
		}

		// 3. All resolved AND approval required -> request review from involved humans.
		gh.reviewStatus = github.ReviewStatus{AllResolved: true, ReviewRequired: true, Reviewers: []string{"alice", "bob"}}
		cur, _ = gh.pr("aier/f9")
		agent.reviewResult.Patch = "diff --git a/a.go b/a.go\n+r3\n"
		ev3 := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "review_fix",
			ExternalID: "903", PRNumber: pr.Number, HeadSHA: cur.HeadSHA,
			CommentID: 903, Author: "bob", Path: "a.go", Context: "Comment 3.",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "rev-f9-3", ev3); err != nil {
			t.Fatal(err)
		}
		drain()
		if !slices.Equal(gh.requestedReviewers, []string{"alice", "bob"}) {
			t.Fatalf("requestedReviewers = %v; want [alice bob]", gh.requestedReviewers)
		}
	})

	t.Run("auto-updates behind PR branch during watch", func(t *testing.T) {
		pr := openPR("f10")
		gh.mu.Lock()
		gh.updatedBranches = nil
		gh.prs[pr.Number].MergeableState = "behind"
		gh.mu.Unlock()

		var jobID string
		if err := db.QueryRowContext(ctx, `UPDATE jobs SET ready_at = now()
			WHERE kind = 'watch_pull_request' AND status = 'pending'
			  AND workflow_id = (SELECT workflow_id FROM changes WHERE pr_number = $1)
			RETURNING id`, pr.Number).Scan(&jobID); err != nil {
			t.Fatal(err)
		}
		intake.RunJob(jobID)

		gh.mu.Lock()
		got := slices.Clone(gh.updatedBranches)
		gh.prs[pr.Number].HeadSHA = "merged-base-" + pr.HeadSHA
		gh.prs[pr.Number].MergeableState = "clean"
		gh.updatedBranches = nil
		gh.mu.Unlock()

		want := []string{fmt.Sprintf("%d:%s", pr.Number, pr.HeadSHA)}
		if !slices.Equal(got, want) {
			t.Fatalf("updatedBranches = %v; want %v", got, want)
		}

		// Clean branch at the UpdateBranch SHA must neither call UpdateBranch nor flag human_code_detected.
		if _, err := db.ExecContext(ctx, `UPDATE jobs SET ready_at = now() WHERE id = $1`, jobID); err != nil {
			t.Fatal(err)
		}
		intake.RunJob(jobID)
		gh.mu.Lock()
		after := slices.Clone(gh.updatedBranches)
		gh.mu.Unlock()
		if len(after) != 0 {
			t.Fatalf("updatedBranches on clean PR = %v; want empty", after)
		}
		var humanDetected bool
		if err := db.QueryRowContext(ctx, `SELECT human_code_detected FROM changes WHERE pr_number = $1`, pr.Number).Scan(&humanDetected); err != nil {
			t.Fatal(err)
		}
		if humanDetected {
			t.Fatal("automatic UpdateBranch commit was falsely flagged as human_code_detected")
		}
	})

	t.Run("stops follow-up when token budget is exceeded", func(t *testing.T) {
		pr := openPR("f11")
		if _, err := db.ExecContext(ctx, `UPDATE attempts SET usage = '{"input_tokens": 900, "output_tokens": 200}'::jsonb
			WHERE workflow_id = (SELECT workflow_id FROM changes WHERE pr_number = $1)`, pr.Number); err != nil {
			t.Fatal(err)
		}
		prev := intake.MaxTicketTokens
		intake.MaxTicketTokens = 1000
		defer func() { intake.MaxTicketTokens = prev }()

		ev := github.FollowUpEvent{
			InstallationID: "inst-1", Repository: "o/r", Kind: "ci_fix",
			ExternalID: "1101", PRNumber: pr.Number, HeadSHA: pr.HeadSHA,
			Context: "ci failed",
		}
		if err := intake.ReceiveFollowUp(ctx, githubConn, "ci-f11-1", ev); err != nil {
			t.Fatal(err)
		}
		drain()

		var result string
		if err := db.QueryRowContext(ctx, `SELECT result FROM jobs WHERE kind = 'run_followup'
			AND workflow_id = (SELECT workflow_id FROM changes WHERE pr_number = $1)
			ORDER BY created_at DESC LIMIT 1`, pr.Number).Scan(&result); err != nil {
			t.Fatal(err)
		}
		if result != "token_budget_exceeded" {
			t.Fatalf("follow-up result = %q; want token_budget_exceeded", result)
		}
	})
}
