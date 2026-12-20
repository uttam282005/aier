package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/uttam282005/aier/internal/integrations/github"
	"github.com/uttam282005/aier/internal/runner"
	"github.com/uttam282005/aier/internal/store"
)

// longJobs get more time than jobTimeout, with a lease extended to match.
// shortcut: the worker runs one job at a time, so an attempt delays other
// worker jobs; acknowledgements and answers still run at once in serve.
var longJobs = map[string]time.Duration{
	"plan_change":    10 * time.Minute,
	"run_attempt":    25 * time.Minute,
	"run_followup":   25 * time.Minute,
	"publish_change": 3 * time.Minute,
}

const (
	maxAgentRuns = 2       // an agent failure is retried once, then reported
	maxTries     = 5       // any other failure, such as saving the result, reruns the agent this often at most
	maxPatch     = 1 << 20 // larger changes are out of scope for one pilot PR
)

// CodeHost is the GitHub API the change workflow uses.
type CodeHost interface {
	Checkout(ctx context.Context, repo, dir, ref string) (string, error)
	Commit(ctx context.Context, dir, patch, message string, at time.Time) (string, error)
	Push(ctx context.Context, dir, branch string) error
	DefaultBranch(ctx context.Context, repo string) (string, error)
	FindPullRequest(ctx context.Context, repo, branch string) (github.PullRequest, bool, error)
	CreatePullRequest(ctx context.Context, repo string, pr github.NewPullRequest) (github.PullRequest, error)
	GetPullRequest(ctx context.Context, repo string, number int) (github.PullRequest, error)
	UpdateBranch(ctx context.Context, repo string, number int, expectedHeadSHA string) (string, error)
	EnableAutoMerge(ctx context.Context, nodeID, headSHA string) error
	DisableAutoMerge(ctx context.Context, nodeID string) error
	Merge(ctx context.Context, repo string, number int, headSHA string) error
	PostPRComment(ctx context.Context, repo string, prNumber int, body string) error
	ReplyToReviewComment(ctx context.Context, repo string, prNumber int, replyToID int64, body string) error
	FindReviewThread(ctx context.Context, repo string, prNumber int, commentID int64) (string, bool, error)
	ResolveReviewThread(ctx context.Context, threadID string) error
	GetReviewStatus(ctx context.Context, repo string, prNumber int) (github.ReviewStatus, error)
	RequestReviewers(ctx context.Context, repo string, prNumber int, reviewers []string) error
}

// Agent plans and makes a change on a checkout.
type Agent interface {
	Plan(ctx context.Context, dir, prompt string) (runner.Plan, error)
	Run(ctx context.Context, dir, prompt string) (runner.Result, error)
	RunReview(ctx context.Context, dir, prompt string) (runner.ReviewResult, error)
}

// repoForIssue returns the GitHub repository mapped to the issue's Linear
// project, falling back to the default Repository when unmapped.
func (a *Intake) repoForIssue(ctx context.Context, p store.SessionParams) (string, error) {
	d, err := a.linear(p.ConnectionID).ReadDelegation(ctx, p.IssueID)
	if err != nil {
		return "", err
	}
	repo, found, err := a.Store.ProjectRepository(ctx, p.ConnectionID, d.ProjectID)
	if err != nil {
		return "", err
	}
	if found {
		return repo, nil
	}
	return a.Repository, nil
}

// plan has the agent assess the ticket against the code before any change,
// then posts the intended behavior and acceptance criteria, a question, a
// smaller scope, or the reason to hand the ticket back.
func (a *Intake) plan(ctx context.Context, job store.Job, p store.SessionParams) error {
	if job.Attempts > maxTries {
		return a.stop(ctx, job, p, "plan_failed", fmt.Sprintf("Planning failed %d times, so I stopped. An operator can check the worker log.", maxTries))
	}
	issue, err := a.linear(p.ConnectionID).ReadIssue(ctx, p.IssueID)
	if err != nil {
		return err
	}
	if err := a.Store.SetIssueIdentifier(ctx, job.WorkflowID, issue.Identifier); err != nil {
		return err
	}
	repo, err := a.repoForIssue(ctx, p)
	if err != nil {
		return err
	}
	conversation, err := a.Store.Conversation(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	if job.Attempts <= 1 {
		if err := a.linear(p.ConnectionID).Think(ctx, p.SessionID, "Reading "+issue.Identifier+" and the code to plan the change."); err != nil {
			return err
		}
	}
	dir, err := os.MkdirTemp("", "aier-plan-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := a.GitHub.Checkout(ctx, repo, dir, "HEAD"); err != nil {
		return err
	}
	plan, err := a.Agent.Plan(ctx, dir, runner.PlanPrompt(issue.Identifier, issue.Title, issue.Description, conversation))
	if err != nil {
		if job.Attempts < maxAgentRuns {
			return err
		}
		return a.stop(ctx, job, p, "agent_failed", "The coding agent failed twice while planning, so I stopped. Last error: "+err.Error())
	}
	post, reply := a.linear(p.ConnectionID).Respond, plan.Message
	switch plan.Decision {
	case "proceed": // a thought, so the session stays active while the change is made
		post, reply = a.linear(p.ConnectionID).Think, planText(plan)
	case "clarify", "too_large":
		reply += "\n\nReply here and I will plan again with your answer."
	}
	// shortcut: a lost response can repeat the post on retry; it is rare and harmless.
	if err := post(ctx, p.SessionID, reply); err != nil {
		return err
	}
	return a.Store.CompletePlan(ctx, job, p, plan)
}

func planText(p runner.Plan) string {
	return "Plan\n\n**Intended behavior:** " + p.IntendedBehavior +
		"\n\n**Acceptance criteria:**\n- " + strings.Join(p.AcceptanceCriteria, "\n- ")
}

// attempt runs the agent on a fresh checkout of the default branch and keeps
// its patch. The checkout never holds a GitHub credential.
func (a *Intake) attempt(ctx context.Context, job store.Job, p store.SessionParams) error {
	if job.Attempts > maxTries {
		return a.stop(ctx, job, p, "attempt_failed", fmt.Sprintf("The coding attempt failed %d times, so I stopped. An operator can check the worker log.", maxTries))
	}
	issue, err := a.linear(p.ConnectionID).ReadIssue(ctx, p.IssueID)
	if err != nil {
		return err
	}
	repo, err := a.repoForIssue(ctx, p)
	if err != nil {
		return err
	}
	scope, err := a.Store.AcceptedScope(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	if err := a.linear(p.ConnectionID).MoveIssue(ctx, p.IssueID, "started"); err != nil {
		return err
	}
	// shortcut: a retried attempt posts this progress note again.
	if err := a.linear(p.ConnectionID).Think(ctx, p.SessionID, "Working on "+issue.Identifier+": the coding agent is making the change."); err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "aier-attempt-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	base, err := a.GitHub.Checkout(ctx, repo, dir, "HEAD")
	if err != nil {
		return err
	}
	res, err := a.Agent.Run(ctx, dir, runner.Prompt(issue.Identifier, issue.Title, issue.Description, scope))
	if err != nil {
		if job.Attempts < maxAgentRuns {
			return err
		}
		return a.stop(ctx, job, p, "agent_failed", "The coding agent failed twice, so I stopped. Last error: "+err.Error())
	}
	if result, msg, blocked := validatePatch(res.Patch, res.Summary); blocked {
		return a.stop(ctx, job, p, result, msg)
	}
	attempt := store.Attempt{BaseSHA: base, Patch: res.Patch, Summary: res.Summary, Usage: res.Usage}
	return a.Store.CompleteAttempt(ctx, job, p, attempt, repo, "aier/"+strings.ToLower(issue.Identifier))
}

// stop tells the session why the work stopped and suspends the workflow.
func (a *Intake) stop(ctx context.Context, job store.Job, p store.SessionParams, result, reply string) error {
	if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, reply); err != nil {
		return err
	}
	return a.Store.StopWorkflow(ctx, job, result)
}

// publish pushes the attempt's commit, opens or finds its PR, links it in
// Linear, and turns on auto-merge pinned to that commit. Every step checks
// what already happened, so a retry after a lost response repeats nothing.
func (a *Intake) publish(ctx context.Context, job store.Job, p store.SessionParams) error {
	c, err := a.Store.LoadChange(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	issue, err := a.linear(p.ConnectionID).ReadIssue(ctx, p.IssueID)
	if err != nil {
		return err
	}
	scope, err := a.Store.AcceptedScope(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "aier-publish-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if _, err := a.GitHub.Checkout(ctx, c.Repository, dir, c.BaseSHA); err != nil {
		return err
	}
	// The commit time is the attempt's, so this is the same SHA on every retry.
	commitMsg := issue.Identifier + ": " + issue.Title
	switch c.AttemptKind {
	case "ci_fix":
		commitMsg = issue.Identifier + ": Fix CI failure"
	case "review_fix":
		commitMsg = issue.Identifier + ": Address review comment"
	}
	head, err := a.GitHub.Commit(ctx, dir, c.Patch, commitMsg, c.AttemptAt)
	if err != nil {
		return err
	}

	pr, found, err := a.GitHub.FindPullRequest(ctx, c.Repository, c.Branch)
	if err != nil {
		return err
	}
	pushed := false
	if c.AttemptKind != "" && c.AttemptKind != "initial" {
		if !found || pr.State != "open" {
			return a.Store.CompletePublish(ctx, job, p)
		}
		switch pr.HeadSHA {
		case head:
			// Already pushed on an earlier try of this follow-up.
		case c.BaseSHA:
			if err := a.GitHub.Push(ctx, dir, c.Branch); err != nil {
				return err
			}
			pushed, pr.HeadSHA = true, head
		default:
			// Someone pushed while the follow-up ran: never overwrite it.
			if _, err := a.Store.InvalidateStaleApprovals(ctx, job.WorkflowID, pr.HeadSHA); err != nil {
				return err
			}
			count, err := a.Store.FollowUpCount(ctx, job.WorkflowID)
			if err != nil {
				return err
			}
			if count < maxFollowUpAttempts && c.TriggerID != "" {
				return a.Store.RescheduleFollowUpForMovedHead(ctx, job, p, pr.HeadSHA)
			}
			return a.stop(ctx, job, p, "head_moved", fmt.Sprintf(
				"Someone pushed to %s while I was working on a follow-up and I reached the attempt limit (%d), so I stopped: %s",
				c.Branch, maxFollowUpAttempts, pr.URL))
		}
	} else {
		if found && pr.HeadSHA != head {
			if _, err := a.Store.InvalidateStaleApprovals(ctx, job.WorkflowID, pr.HeadSHA); err != nil {
				return err
			}
			return a.stop(ctx, job, p, "head_moved", fmt.Sprintf(
				"Someone pushed to %s after my change, so I won't merge it on my earlier checks: %s", c.Branch, pr.URL))
		}
		if !found {
			if err := a.GitHub.Push(ctx, dir, c.Branch); err != nil {
				return err
			}
			base, err := a.GitHub.DefaultBranch(ctx, c.Repository)
			if err != nil {
				return err
			}
			if pr, err = a.GitHub.CreatePullRequest(ctx, c.Repository, github.NewPullRequest{
				Title: issue.Identifier + ": " + issue.Title,
				Body:  c.Summary + "\n\n" + planText(scope) + "\n\n---\nLinear: " + issue.URL + "\nOpened by aier. GitHub merges it once the required checks pass.",
				Head:  c.Branch, Base: base,
			}); err != nil {
				return err
			}
		}
	}
	if err := a.Store.RecordPullRequest(ctx, job.WorkflowID, pr, head); err != nil {
		return err
	}
	if c.AttemptKind != "" && c.AttemptKind != "initial" {
		if err := a.finishFollowUp(ctx, c, pr); err != nil {
			return err
		}
	} else if posted, err := a.linear(p.ConnectionID).Posted(ctx, p.SessionID, pr.URL); err != nil {
		return err
	} else if !posted {
		if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, "Opened "+pr.URL+". GitHub merges it once CI passes.\n\n"+c.Summary); err != nil {
			return err
		}
	}
	if pr.State == "open" {
		allowed, err := a.checkApproval(ctx, job, p, c, pr, head)
		if err != nil {
			return err
		}
		if !allowed {
			return a.Store.CompletePublish(ctx, job, p)
		}
	}
	// A resumed ticket's PR may have merged or closed meanwhile; watching reports it.
	if pr.State == "open" && (!pr.AutoMerge || pushed) {
		if pushed {
			// Wait briefly (outside Guard) for GitHub to index the new head before pinning auto-merge.
			for range 5 {
				cur, err := a.GitHub.GetPullRequest(ctx, c.Repository, pr.Number)
				if err == nil && cur.HeadSHA == head {
					break
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(time.Second):
				}
			}
		}
		if err := a.Store.Guard(ctx, job, func() error {
			err := a.GitHub.EnableAutoMerge(ctx, pr.NodeID, head)
			if errors.Is(err, github.ErrNothingToWaitFor) {
				err = a.GitHub.Merge(ctx, c.Repository, pr.Number, head)
			}
			return err
		}); err != nil {
			return err
		}
	}
	return a.Store.CompletePublish(ctx, job, p)
}

// watch polls the PR in case its merge webhook never arrives.
func (a *Intake) watch(ctx context.Context, job store.Job, p store.SessionParams) error {
	c, err := a.Store.LoadChange(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	pr, err := a.GitHub.GetPullRequest(ctx, c.Repository, c.PRNumber)
	if err != nil {
		return err
	}
	switch {
	case pr.Merged:
		return a.Store.CompleteWatch(ctx, job, p, true)
	case pr.State == "closed":
		if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, pr.URL+" was closed without merging, so I stopped."); err != nil {
			return err
		}
		return a.Store.CompleteWatch(ctx, job, p, false)
	}
	if pr.State == "open" && c.HeadSHA != "" && pr.HeadSHA != c.HeadSHA {
		if err := a.Store.MarkHumanCodeDetected(ctx, job.WorkflowID); err != nil {
			return err
		}
		if _, err := a.Store.InvalidateStaleApprovals(ctx, job.WorkflowID, pr.HeadSHA); err != nil {
			return err
		}
	}
	if pr.State == "open" && pr.MergeableState == "behind" {
		var newHead string
		if err := a.Store.Guard(ctx, job, func() error {
			var uerr error
			newHead, uerr = a.GitHub.UpdateBranch(ctx, c.Repository, c.PRNumber, pr.HeadSHA)
			return uerr
		}); err != nil {
			return err
		}
		if newHead != "" {
			if err := a.Store.SetChangeHeadSHA(ctx, job.WorkflowID, newHead); err != nil {
				return err
			}
		}
	}
	delay := 2 * time.Minute
	if pr.State == "open" && pr.MergeableState == "unknown" {
		delay = 15 * time.Second
	}
	return a.Store.DeferJob(ctx, job, delay)
}

// completeChange confirms the merge with GitHub, then posts the evidence,
// then sets the issue to Done, in that order.
func (a *Intake) completeChange(ctx context.Context, job store.Job, p store.SessionParams) error {
	c, err := a.Store.LoadChange(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	pr, err := a.GitHub.GetPullRequest(ctx, c.Repository, c.PRNumber)
	if err != nil {
		return err
	}
	if !pr.Merged {
		return fmt.Errorf("GitHub does not show %s as merged yet", pr.URL)
	}
	marker := "Merged " + pr.URL
	if posted, err := a.linear(p.ConnectionID).Posted(ctx, p.SessionID, marker); err != nil {
		return err
	} else if !posted {
		if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, fmt.Sprintf("%s as %.7s after CI passed. Moving this issue to Done.", marker, pr.MergeSHA)); err != nil {
			return err
		}
	}
	if err := a.linear(p.ConnectionID).MoveIssue(ctx, p.IssueID, "completed"); err != nil {
		return err
	}
	return a.Store.CompleteMerge(ctx, job, pr.MergeSHA)
}

// ReceivePullRequestMerged is the GitHub ingress receiver. It commits the
// delivery and completion job, then completes the ticket without waiting for a worker.
func (a *Intake) ReceivePullRequestMerged(ctx context.Context, connectionID, deliveryID string, m github.MergedPullRequest) error {
	jobID, err := a.Store.ReceivePullRequestMerged(ctx, connectionID, deliveryID, m)
	if err != nil || jobID == "" {
		return err
	}
	a.wg.Add(1)
	go func() {
		defer a.wg.Done()
		a.RunJob(jobID)
	}()
	return nil
}

// Control pauses, resumes, or cancels a ticket, named by its Linear ID or
// identifier, and reports the change in Linear before returning.
func (a *Intake) Control(ctx context.Context, issue, action string) error {
	i, err := a.Linear.ReadIssue(ctx, issue)
	if err != nil {
		return err
	}
	jobID, err := a.Store.Control(ctx, i.ID, action)
	if err != nil || jobID == "" {
		return err
	}
	a.RunJob(jobID) // if it fails, it stays pending for a worker
	return nil
}

// halt reports a pause or cancel. It first turns off auto-merge on an open
// PR, so nothing merges; a PR that already merged is reported, not undone.
func (a *Intake) halt(ctx context.Context, job store.Job, p store.SessionParams, word string) error {
	issue, err := a.linear(p.ConnectionID).ReadIssue(ctx, p.IssueID)
	if err != nil {
		return err
	}
	msg := word + "."
	merged := false
	c, err := a.Store.LoadChange(ctx, job.WorkflowID)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if c.PRNumber != 0 {
		pr, err := a.GitHub.GetPullRequest(ctx, c.Repository, c.PRNumber)
		if err != nil {
			return err
		}
		switch {
		case pr.Merged:
			merged = true
			msg = fmt.Sprintf("%s, but %s had already merged as %.7s.", word, pr.URL, pr.MergeSHA)
		case pr.State == "open":
			if pr.AutoMerge {
				if err := a.GitHub.DisableAutoMerge(ctx, pr.NodeID); err != nil {
					return err
				}
			}
			msg = word + ". Auto-merge is off on " + pr.URL + ", so nothing merges."
		}
	}
	if !merged && (job.Kind == "pause_change" || job.Kind == "takeover_change") {
		susID := p.SuspensionID
		if susID == "" {
			if sus, found, serr := a.Store.ActiveSuspension(ctx, job.WorkflowID); serr == nil && found {
				susID = sus.ID
			}
		}
		if job.Kind == "pause_change" {
			if susID != "" {
				msg += fmt.Sprintf(" Resume with `resume %s` (CLI: `aier resume %s`).", susID, issue.Identifier)
			} else {
				msg += " Resume with `aier resume " + issue.Identifier + "`."
			}
		} else if susID != "" {
			msg += fmt.Sprintf(" Hand back with `handback %s`.", susID)
		}
	}
	// shortcut: a lost response can repeat the report on retry; it is rare and harmless.
	if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, msg); err != nil {
		return err
	}
	return a.Store.CompleteControl(ctx, job)
}

// resumeNote posts a resume update. When a PR already exists, it uses a
// response so Linear ends the turn instead of staying stuck on a thought
// spinner while waiting for checks/reviews.
func (a *Intake) resumeNote(ctx context.Context, job store.Job, p store.SessionParams) error {
	_, changed, err := a.Store.WorkflowState(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	post, msg := a.linear(p.ConnectionID).Think, "Resumed. Planning the change."
	if changed {
		post, msg = a.linear(p.ConnectionID).Respond, "Resumed. Re-checking the pull request."
	}
	// shortcut: a lost response can repeat the note on retry; it is rare and harmless.
	if err := post(ctx, p.SessionID, msg); err != nil {
		return err
	}
	return a.Store.CompleteControl(ctx, job)
}
