package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/uttam282005/aier/internal/integrations/github"
	"github.com/uttam282005/aier/internal/store"
)

// Command is a parsed human control command sent in a Linear session prompt.
type Command struct {
	Verb string
	Arg  string
}

// ParseCommand parses a control command from the first line of a prompted body.
// Supported verbs (case-insensitive): pause, cancel, takeover, resume <id>,
// handback <id>, approve <id>.
func ParseCommand(body string) (Command, bool) {
	line := strings.TrimSpace(strings.SplitN(strings.TrimSpace(body), "\n", 2)[0])
	if len(line) >= 2 && strings.HasPrefix(line, "`") && strings.HasSuffix(line, "`") {
		line = strings.TrimSpace(line[1 : len(line)-1])
	}
	fields := strings.Fields(line)
	if len(fields) == 0 {
		return Command{}, false
	}
	verb := strings.ToLower(fields[0])
	switch len(fields) {
	case 1:
		switch verb {
		case "pause", "cancel", "takeover":
			return Command{Verb: verb}, true
		}
	case 2:
		switch verb {
		case "resume", "handback", "approve":
			return Command{Verb: verb, Arg: fields[1]}, true
		}
	}
	return Command{}, false
}

var (
	reAccessSQL    = regexp.MustCompile(`(?i)\b(REVOKE\s+|DROP\s+POLICY\b)`)
	reMigrationSQL = regexp.MustCompile(`(?i)\b(DROP\s+|DELETE\s+|TRUNCATE\s+|UPDATE\s+)`)
	reAlterDropSQL = regexp.MustCompile(`(?i)\bALTER\s+TABLE\b.*\bDROP\b`)
	reSensitive    = regexp.MustCompile(`(?i)(^|/)(schema|auth|rbac|permissions?)([._/-]|$)`)
)

// ClassifyConsequential inspects a unified diff for changes that require
// explicit human approval tied to the PR head SHA before auto-merge is enabled.
func ClassifyConsequential(patch string) (kind, reason string, ok bool) {
	var file string
	var isMigration, isSensitive bool
	for _, line := range strings.Split(patch, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			file, isMigration, isSensitive = "", false, false
			fields := strings.Fields(line)
			if len(fields) >= 4 {
				p := stripDiffPrefix(fields[3])
				if p == "/dev/null" {
					p = stripDiffPrefix(fields[2])
				}
				file = path.Clean(p)
				isMigration = (strings.HasPrefix(file, "migrations/") || strings.Contains(file, "/migrations/")) && strings.HasSuffix(file, ".sql")
				isSensitive = reSensitive.MatchString(file)
			}
			continue
		}
		if file == "" {
			continue
		}
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++ ") {
			added := strings.TrimPrefix(line, "+")
			sqlLine := stripSQLComment(added)
			if m := reAccessSQL.FindString(sqlLine); m != "" {
				return "access_change", fmt.Sprintf("change in %s modifies access controls (%s)", file, strings.TrimSpace(m)), true
			}
			if isMigration {
				if m := reAlterDropSQL.FindString(sqlLine); m != "" {
					return "data_migration", fmt.Sprintf("migration %s alters or drops existing schema/data (%s)", file, strings.TrimSpace(m)), true
				}
				if m := reMigrationSQL.FindString(sqlLine); m != "" {
					return "data_migration", fmt.Sprintf("migration %s transforms or deletes existing data (%s)", file, strings.TrimSpace(m)), true
				}
			}
		}
		if isSensitive && strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "--- ") {
			removed := strings.TrimSpace(strings.TrimPrefix(line, "-"))
			if removed != "" && !strings.HasPrefix(removed, "--") && !strings.HasPrefix(removed, "//") && !strings.HasPrefix(removed, "#") {
				return "breaking_or_access_change", fmt.Sprintf("change removes lines from sensitive file %s", file), true
			}
		}
	}
	return "", "", false
}

func stripSQLComment(s string) string {
	if i := strings.Index(s, "--"); i >= 0 {
		return s[:i]
	}
	return s
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

const unauthorizedCommandReply = "You are not authorized to run control commands on this connection. No change was made."

func (a *Intake) handleCommand(ctx context.Context, job store.Job, p store.SessionParams, cmd Command) error {
	if p.ActorID == "" && p.ActivityID != "" {
		actorID, err := a.linear(p.ConnectionID).ReadActivityActor(ctx, p.ActivityID)
		if err != nil {
			return err
		}
		p.ActorID = actorID
	}
	allowed, err := a.Store.ActorAuthorized(ctx, p.ConnectionID, p.ActorID)
	if err != nil {
		return err
	}
	if !allowed {
		return a.replyAndCompleteAnswer(ctx, job, p, unauthorizedCommandReply)
	}
	if job.WorkflowID == "" {
		return a.replyAndCompleteAnswer(ctx, job, p, "No workflow is linked to this session, so no change was made.")
	}
	switch cmd.Verb {
	case "pause", "cancel", "takeover":
		reportJobID, err := a.Store.ApplyControlCommand(ctx, job, cmd.Verb, "", p.SessionID, p.ActorID, p.DeliveryID)
		if errors.Is(err, store.ErrNotControllable) {
			return a.replyAndCompleteAnswer(ctx, job, p, fmt.Sprintf("Cannot %s this issue right now: %v.", cmd.Verb, err))
		}
		if err != nil {
			return err
		}
		if reportJobID != "" {
			a.RunJob(reportJobID)
		}
		return nil
	case "resume", "handback":
		reportJobID, err := a.Store.ApplyControlCommand(ctx, job, cmd.Verb, cmd.Arg, p.SessionID, p.ActorID, p.DeliveryID)
		if errors.Is(err, store.ErrStaleSuspension) {
			sus, found, serr := a.Store.ActiveSuspension(ctx, job.WorkflowID)
			if serr != nil {
				return serr
			}
			msg := fmt.Sprintf("Rejected `%s %s`: no active suspension matches that ID.", cmd.Verb, cmd.Arg)
			if found {
				wantVerb := "resume"
				if sus.Kind == "takeover" {
					wantVerb = "handback"
				}
				msg = fmt.Sprintf("Rejected `%s %s`: current active %s is `%s`. Use `%s %s`.", cmd.Verb, cmd.Arg, sus.Kind, sus.ID, wantVerb, sus.ID)
			}
			return a.replyAndCompleteAnswer(ctx, job, p, msg)
		}
		if errors.Is(err, store.ErrNotControllable) {
			return a.replyAndCompleteAnswer(ctx, job, p, fmt.Sprintf("Cannot %s this issue right now: %v.", cmd.Verb, err))
		}
		if err != nil {
			return err
		}
		if reportJobID != "" {
			a.RunJob(reportJobID)
		}
		return nil
	case "approve":
		return a.handleApprove(ctx, job, p, cmd.Arg)
	default:
		return a.replyAndCompleteAnswer(ctx, job, p, followUpReply)
	}
}

func (a *Intake) handleApprove(ctx context.Context, job store.Job, p store.SessionParams, approvalID string) error {
	appr, found, err := a.Store.GetApproval(ctx, approvalID)
	if err != nil {
		return err
	}
	if !found || appr.WorkflowID != job.WorkflowID {
		return a.replyAndCompleteAnswer(ctx, job, p, fmt.Sprintf("Approval `%s` was not found for this issue.", approvalID))
	}
	if appr.Status != "pending" {
		return a.replyAndCompleteAnswer(ctx, job, p, fmt.Sprintf("Approval `%s` is %s and cannot be approved.", appr.ID, appr.Status))
	}
	c, err := a.Store.LoadChange(ctx, job.WorkflowID)
	if errors.Is(err, sql.ErrNoRows) || c.PRNumber == 0 {
		return a.replyAndCompleteAnswer(ctx, job, p, fmt.Sprintf("No pull request is recorded for approval `%s`.", appr.ID))
	}
	if err != nil {
		return err
	}
	pr, err := a.GitHub.GetPullRequest(ctx, c.Repository, c.PRNumber)
	if err != nil {
		return err
	}
	if pr.State != "open" {
		return a.replyAndCompleteAnswer(ctx, job, p, fmt.Sprintf("%s is no longer open, so approval `%s` was not applied.", pr.URL, appr.ID))
	}
	if pr.HeadSHA != appr.HeadSHA {
		if _, err := a.Store.InvalidateStaleApprovals(ctx, job.WorkflowID, pr.HeadSHA); err != nil {
			return err
		}
		return a.replyAndCompleteAnswer(ctx, job, p, fmt.Sprintf(
			"Approval `%s` was for %s, but %s is now at %s. The old approval is invalidated; fresh approval is required.",
			appr.ID, shortSHA(appr.HeadSHA), pr.URL, shortSHA(pr.HeadSHA)))
	}
	publishJobID, err := a.Store.ApproveCommand(ctx, job, p, appr.ID, pr.HeadSHA)
	if errors.Is(err, store.ErrNotControllable) || errors.Is(err, store.ErrApprovalInvalid) {
		return a.replyAndCompleteAnswer(ctx, job, p, fmt.Sprintf("Could not apply approval `%s`: %v.", appr.ID, err))
	}
	if err != nil {
		return err
	}
	if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, fmt.Sprintf("Approved `%s` for %s at %s. Re-checking the pull request to enable merge.", appr.ID, pr.URL, shortSHA(pr.HeadSHA))); err != nil {
		return err
	}
	if publishJobID != "" {
		a.RunJob(publishJobID)
	}
	return nil
}

// checkApproval ensures consequential changes have an explicit approval tied to
// the current PR head SHA before auto-merge is enabled or a merge is attempted.
func (a *Intake) checkApproval(ctx context.Context, job store.Job, p store.SessionParams, c store.Change, pr github.PullRequest, head string) (allowed bool, err error) {
	if _, err := a.Store.InvalidateStaleApprovals(ctx, job.WorkflowID, head); err != nil {
		return false, err
	}
	kind, reason, consequential := ClassifyConsequential(c.Patch)
	existing, found, err := a.Store.GetApprovalForHead(ctx, job.WorkflowID, head)
	if err != nil {
		return false, err
	}
	if !consequential && !found {
		return true, nil
	}
	if found && existing.Status == "approved" {
		return true, nil
	}
	var appr store.Approval
	if found {
		appr = existing
	} else {
		appr, err = a.Store.EnsureApproval(ctx, job.WorkflowID, kind, reason, head)
		if err != nil {
			return false, err
		}
	}
	if pr.AutoMerge {
		if err := a.GitHub.DisableAutoMerge(ctx, pr.NodeID); err != nil {
			return false, err
		}
	}
	if posted, err := a.linear(p.ConnectionID).Posted(ctx, p.SessionID, appr.ID); err != nil {
		return false, err
	} else if !posted {
		msg := fmt.Sprintf("Approval required for %s (%s): %s\n\nHead SHA: `%s`\nApprove with `approve %s`.",
			pr.URL, appr.RequestKind, appr.Reason, shortSHA(head), appr.ID)
		if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, msg); err != nil {
			return false, err
		}
	}
	return false, nil
}

func (a *Intake) replyAndCompleteAnswer(ctx context.Context, job store.Job, p store.SessionParams, reply string) error {
	if err := a.linear(p.ConnectionID).Respond(ctx, p.SessionID, reply); err != nil {
		return err
	}
	return a.Store.CompleteAnswer(ctx, job)
}
