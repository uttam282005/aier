package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strings"

	"github.com/uttam282005/aier/internal/integrations/github"
	"github.com/uttam282005/aier/internal/runner"
	"github.com/uttam282005/aier/internal/store"
)

const maxFollowUpAttempts = 3

// ReceiveFollowUp is the GitHub ingress receiver for CI failures and PR review
// comments. It only persists the event and job; the worker runs coding attempts.
func (a *Intake) ReceiveFollowUp(ctx context.Context, connectionID, deliveryID string, f github.FollowUpEvent) error {
	_, err := a.Store.ReceiveFollowUp(ctx, connectionID, deliveryID, f)
	return err
}

// followUp handles a failed CI check or PR review comment on the current PR
// branch head, keeping the accepted plan and previous attempt summary as handoff.
func (a *Intake) followUp(ctx context.Context, job store.Job, p store.SessionParams) error {
	if job.Attempts > maxTries {
		return a.stop(ctx, job, p, "followup_failed", fmt.Sprintf("The follow-up attempt failed %d times, so I stopped. An operator can check the worker log.", maxTries))
	}
	ev, err := a.Store.LoadFollowUp(ctx, p.TriggerID)
	if err != nil {
		return err
	}
	c, err := a.Store.LoadChange(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	pr, err := a.GitHub.GetPullRequest(ctx, c.Repository, c.PRNumber)
	if err != nil {
		return err
	}
	if pr.Merged || pr.State != "open" {
		return a.Store.MarkFollowUpSkipped(ctx, job, "pr_not_open", ev.ID)
	}
	// A new commit invalidates old CI failure logs, whereas an unresolved review
	// comment should still be addressed on the live PR branch head.
	if ev.Kind == "ci_fix" && pr.HeadSHA != ev.HeadSHA {
		return a.Store.MarkFollowUpSkipped(ctx, job, "stale_head", ev.ID)
	}
	count, err := a.Store.FollowUpCount(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	if count >= maxFollowUpAttempts {
		msg := fmt.Sprintf("I reached the follow-up attempt limit (%d) on %s and stopped. Please review the remaining failure or comment.", maxFollowUpAttempts, pr.URL)
		if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, msg); err != nil {
			return err
		}
		return a.Store.CompleteFollowUpNoCode(ctx, job, "budget_exhausted", ev.ID, "escalate", "", ev.Replied, true)
	}
	if a.MaxTicketTokens > 0 {
		inTok, outTok, err := a.Store.WorkflowTokens(ctx, job.WorkflowID)
		if err != nil {
			return err
		}
		if total := inTok + outTok; total >= a.MaxTicketTokens {
			msg := fmt.Sprintf("I reached the token budget (%d/%d tokens) on %s and stopped. Please review the remaining failure or comment.", total, a.MaxTicketTokens, pr.URL)
			return a.stopFollowUp(ctx, job, p, ev, "token_budget_exceeded", msg)
		}
	}
	issue, err := a.linear(p.ConnectionID).ReadIssue(ctx, p.IssueID)
	if err != nil {
		return err
	}
	scope, err := a.Store.AcceptedScope(ctx, job.WorkflowID)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(os.Getenv("AIER_SCRATCH_DIR"), "aier-followup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	base, err := a.GitHub.Checkout(ctx, c.Repository, dir, pr.HeadSHA)
	if err != nil {
		return err
	}
	prompt := runner.FollowUpPrompt(issue.Identifier, issue.Title, issue.Description, scope, c.Summary, ev.Kind, ev.Path, ev.Context)
	if ev.Kind == "review_fix" {
		return a.followUpReview(ctx, job, p, ev, c.Repository, pr, dir, base, prompt)
	}
	return a.followUpCI(ctx, job, p, ev, pr, dir, base, prompt)
}

func (a *Intake) followUpCI(ctx context.Context, job store.Job, p store.SessionParams, ev store.FollowUpEvent, pr github.PullRequest, dir, base, prompt string) error {
	res, err := a.Agent.Run(ctx, dir, prompt)
	if err != nil {
		if errors.Is(err, runner.ErrTransient) && job.Attempts < maxAgentRuns {
			return err
		}
		return a.stopFollowUp(ctx, job, p, ev, "agent_failed", "The coding agent failed while fixing CI on "+pr.URL+". Last error: "+err.Error())
	}
	if result, msg, blocked := validatePatch(res.Patch, res.Summary); blocked {
		return a.stopFollowUp(ctx, job, p, ev, result, msg)
	}
	attempt := store.Attempt{BaseSHA: base, Patch: res.Patch, Summary: res.Summary, Usage: res.Usage}
	return a.Store.CompleteFollowUpAttempt(ctx, job, p, attempt, "ci_fix", "", "")
}

func (a *Intake) followUpReview(ctx context.Context, job store.Job, p store.SessionParams, ev store.FollowUpEvent, repo string, pr github.PullRequest, dir, base, prompt string) error {
	res, err := a.Agent.RunReview(ctx, dir, prompt)
	if err != nil {
		if errors.Is(err, runner.ErrTransient) && job.Attempts < maxAgentRuns {
			return err
		}
		return a.stopFollowUp(ctx, job, p, ev, "agent_failed", "The coding agent failed while addressing a review comment on "+pr.URL+". Last error: "+err.Error())
	}
	action := res.Outcome.Action
	if action == "reply_only" || action == "escalate" || res.Patch == "" {
		if action == "fix_and_resolve" {
			action = "reply_only" // never resolve a thread when no code change was made
		}
		replied := ev.Replied
		if !replied {
			if ev.CommentID != 0 {
				if err := a.GitHub.ReplyToReviewComment(ctx, repo, pr.Number, ev.CommentID, res.Outcome.Reply); err != nil {
					return err
				}
			} else if err := a.GitHub.PostPRComment(ctx, repo, pr.Number, res.Outcome.Reply); err != nil {
				return err
			}
			replied = true
		}
		suspend := action == "escalate"
		if suspend {
			if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, "Review comment on "+pr.URL+" needs a decision: "+res.Outcome.Reply); err != nil {
				return err
			}
		}
		return a.Store.CompleteFollowUpNoCode(ctx, job, action, ev.ID, action, res.Outcome.Reply, replied, suspend)
	}
	if result, msg, blocked := validatePatch(res.Patch, res.Outcome.Summary); blocked {
		return a.stopFollowUp(ctx, job, p, ev, result, msg)
	}
	attempt := store.Attempt{BaseSHA: base, Patch: res.Patch, Summary: res.Outcome.Summary, Usage: res.Usage}
	return a.Store.CompleteFollowUpAttempt(ctx, job, p, attempt, "review_fix", "fix_and_resolve", res.Outcome.Reply)
}

func (a *Intake) stopFollowUp(ctx context.Context, job store.Job, p store.SessionParams, ev store.FollowUpEvent, result, reply string) error {
	if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, reply); err != nil {
		return err
	}
	return a.Store.CompleteFollowUpNoCode(ctx, job, result, ev.ID, "escalate", "", ev.Replied, true)
}

func (a *Intake) finishFollowUp(ctx context.Context, c store.Change, pr github.PullRequest) error {
	if c.TriggerID == "" {
		return nil
	}
	ev, err := a.Store.LoadFollowUp(ctx, c.TriggerID)
	if err != nil {
		return err
	}
	if ev.Kind == "review_fix" {
		if !ev.Replied && ev.ReplyBody != "" {
			if ev.CommentID != 0 {
				if err := a.GitHub.ReplyToReviewComment(ctx, c.Repository, pr.Number, ev.CommentID, ev.ReplyBody); err != nil {
					return err
				}
			} else if err := a.GitHub.PostPRComment(ctx, c.Repository, pr.Number, ev.ReplyBody); err != nil {
				return err
			}
			if err := a.Store.MarkFollowUpReplied(ctx, ev.ID); err != nil {
				return err
			}
		}
		if ev.CommentID != 0 && !ev.Resolved && ev.Action == "fix_and_resolve" {
			if threadID, found, err := a.GitHub.FindReviewThread(ctx, c.Repository, pr.Number, ev.CommentID); err != nil {
				return err
			} else if found {
				if err := a.GitHub.ResolveReviewThread(ctx, threadID); err != nil {
					return err
				}
			}
			if err := a.Store.MarkFollowUpResolved(ctx, ev.ID); err != nil {
				return err
			}
		}
		if ev.Action == "fix_and_resolve" {
			if err := a.maybeRequestReReview(ctx, c.Repository, pr.Number); err != nil {
				return err
			}
		}
	}
	return a.Store.MarkFollowUpDone(ctx, ev.ID)
}

// maybeRequestReReview asks involved human reviewers to re-review the PR once
// all review threads are resolved and GitHub still requires an approval.
func (a *Intake) maybeRequestReReview(ctx context.Context, repo string, prNumber int) error {
	status, err := a.GitHub.GetReviewStatus(ctx, repo, prNumber)
	if err != nil {
		return err
	}
	if !status.AllResolved || !status.ReviewRequired || len(status.Reviewers) == 0 {
		return nil
	}
	return a.GitHub.RequestReviewers(ctx, repo, prNumber, status.Reviewers)
}

func validatePatch(patch, summary string) (result, msg string, blocked bool) {
	switch {
	case patch == "":
		return "no_change", strings.TrimSpace(summary + "\n\nI made no code change, so there is nothing to review."), true
	case len(patch) > maxPatch:
		return "patch_too_large", "The change came out larger than one pull request should be, so I stopped.", true
	}
	if file, ok := touchesPrivilegedConfig(patch); ok {
		return "privileged_config", fmt.Sprintf("The change edits privileged build/CI configuration (%s), which requires maintainer review before publishing, so I stopped.", file), true
	}
	return "", "", false
}

// touchesPrivilegedConfig inspects diff headers for CI, workflow, or ownership
// files that must be routed to maintainer review before publishing.
func touchesPrivilegedConfig(patch string) (string, bool) {
	for _, line := range strings.Split(patch, "\n") {
		if !strings.HasPrefix(line, "diff --git ") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}
		for _, raw := range fields[2:4] {
			p := stripDiffPrefix(raw)
			if isPrivilegedPath(p) {
				return p, true
			}
		}
	}
	return "", false
}

// stripDiffPrefix removes standard (a/, b/) and git mnemonic (c/, i/, w/, o/) diff prefixes.
func stripDiffPrefix(raw string) string {
	for _, prefix := range []string{"a/", "b/", "c/", "i/", "w/", "o/"} {
		if strings.HasPrefix(raw, prefix) {
			return strings.TrimPrefix(raw, prefix)
		}
	}
	return raw
}

func isPrivilegedPath(p string) bool {
	p = path.Clean(p)
	switch {
	case strings.HasPrefix(p, ".github/workflows/"),
		strings.HasPrefix(p, ".github/actions/"),
		strings.HasPrefix(p, ".circleci/"),
		p == "CODEOWNERS",
		p == ".github/CODEOWNERS",
		p == ".github/dependabot.yml",
		p == ".github/dependabot.yaml",
		p == "renovate.json",
		p == ".github/renovate.json",
		p == ".gitlab-ci.yml":
		return true
	}
	return false
}
