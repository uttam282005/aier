// Package runner runs a coding agent on a checkout in an isolated container
// and returns its work as a patch.
package runner

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

// Codex runs the Codex CLI in the runner image. The container sees only the
// checkout and the model credential: no GitHub token, database, or service secrets.
// Prefer APIKey over AuthFile so concurrent containers never share rotating OAuth refresh tokens.
type Codex struct {
	Image      string // e.g. aier-runner:dev, built from deploy/runner
	AuthFile   string // Codex auth.json, copied into each attempt when APIKey is empty
	APIKey     string // optional OPENAI_API_KEY passed via env (never argv or auth.json)
	Network    string // optional Docker network name for egress-restricted attempts
	ScratchDir string // optional parent dir for per-attempt scratch homes (defaults to os.TempDir())
}

// Result is an attempt's output.
type Result struct {
	Patch   string          // git diff of every change, including new files; empty if none
	Summary string          // the agent's final message
	Usage   json.RawMessage // token usage of the last turn, as Codex reports it
}

// Run lets Codex work on the git checkout at dir until it finishes or ctx ends.
func (c Codex) Run(ctx context.Context, dir, prompt string) (Result, error) {
	summary, events, err := c.exec(ctx, dir, prompt, "")
	if err != nil {
		return Result{}, err
	}
	patch, err := diff(ctx, dir)
	if err != nil {
		return Result{}, err
	}
	return Result{Patch: patch, Summary: summary, Usage: lastUsage(events)}, nil
}

// Plan is the agent's assessment of a ticket before any code changes.
type Plan struct {
	Decision           string   `json:"decision"` // one of Decisions
	IntendedBehavior   string   `json:"intended_behavior"`
	AcceptanceCriteria []string `json:"acceptance_criteria"`
	Message            string   `json:"message"` // the question, the smaller scope, or the reason to redirect
}

// Decisions a plan can make.
var Decisions = []string{"proceed", "clarify", "too_large", "redirect", "incident"}

// planSchema makes Codex's final message a Plan. Structured output needs
// every property required and no others.
const planSchema = `{"type":"object","additionalProperties":false,
"required":["decision","intended_behavior","acceptance_criteria","message"],
"properties":{
 "decision":{"type":"string","enum":["proceed","clarify","too_large","redirect","incident"]},
 "intended_behavior":{"type":"string"},
 "acceptance_criteria":{"type":"array","items":{"type":"string"}},
 "message":{"type":"string"}}}`

// ErrTransient marks a temporary runner/infrastructure failure (container
// crash, timeout, or transient CLI error) distinct from a failing test or code problem.
var ErrTransient = errors.New("transient runner failure")

// ReviewOutcome is the structured decision for a PR review comment follow-up.
type ReviewOutcome struct {
	Action  string `json:"action"`  // "fix_and_resolve", "reply_only", or "escalate"
	Reply   string `json:"reply"`   // concise reply posted in the original review thread
	Summary string `json:"summary"` // what changed and how it was verified
}

// ReviewActions lists allowed review follow-up actions.
var ReviewActions = []string{"fix_and_resolve", "reply_only", "escalate"}

const reviewSchema = `{"type":"object","additionalProperties":false,
"required":["action","reply","summary"],
"properties":{
 "action":{"type":"string","enum":["fix_and_resolve","reply_only","escalate"]},
 "reply":{"type":"string"},
 "summary":{"type":"string"}}}`

// ReviewResult combines the structured review outcome with any patch left in dir.
type ReviewResult struct {
	Outcome ReviewOutcome
	Patch   string
	Usage   json.RawMessage
}

// RunReview runs Codex on a PR review comment and returns both its patch and
// structured action/reply decision.
func (c Codex) RunReview(ctx context.Context, dir, prompt string) (ReviewResult, error) {
	summary, events, err := c.exec(ctx, dir, prompt, reviewSchema)
	if err != nil {
		return ReviewResult{}, err
	}
	outcome, err := parseReviewOutcome(summary)
	if err != nil {
		return ReviewResult{}, err
	}
	patch, err := diff(ctx, dir)
	if err != nil {
		return ReviewResult{}, err
	}
	return ReviewResult{Outcome: outcome, Patch: patch, Usage: lastUsage(events)}, nil
}

func parseReviewOutcome(s string) (o ReviewOutcome, err error) {
	if err := json.Unmarshal([]byte(s), &o); err != nil {
		return ReviewOutcome{}, fmt.Errorf("agent review outcome is not JSON: %w: %s", err, tail(s, 200))
	}
	if !slices.Contains(ReviewActions, o.Action) || strings.TrimSpace(o.Reply) == "" {
		return ReviewOutcome{}, fmt.Errorf("agent review outcome is incomplete: %s", tail(s, 200))
	}
	return o, nil
}

// Plan lets Codex read the checkout at dir and assess the ticket. Anything it
// changes there is ignored.
func (c Codex) Plan(ctx context.Context, dir, prompt string) (Plan, error) {
	summary, _, err := c.exec(ctx, dir, prompt, planSchema)
	if err != nil {
		return Plan{}, err
	}
	return parsePlan(summary)
}

func parsePlan(s string) (p Plan, err error) {
	if err := json.Unmarshal([]byte(s), &p); err != nil {
		return Plan{}, fmt.Errorf("agent plan is not JSON: %w: %s", err, tail(s, 200))
	}
	if !slices.Contains(Decisions, p.Decision) || (p.Decision == "proceed" && p.IntendedBehavior == "") ||
		(p.Decision != "proceed" && p.Message == "") {
		return Plan{}, fmt.Errorf("agent plan is incomplete: %s", tail(s, 200))
	}
	return p, nil
}

// exec runs Codex in the runner image and returns its final message and
// JSONL events. A non-empty schema constrains the final message.
func (c Codex) exec(ctx context.Context, dir, prompt, schema string) (string, []byte, error) {
	home, err := os.MkdirTemp(c.ScratchDir, "aier-agent-home-")
	if err != nil {
		return "", nil, err
	}
	defer removeTempTree(home)
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		return "", nil, err
	}
	if c.APIKey == "" {
		auth, err := os.ReadFile(c.AuthFile)
		if err != nil {
			return "", nil, fmt.Errorf("read Codex credential: %w", err)
		}
		if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), auth, 0o600); err != nil {
			return "", nil, err
		}
	}
	args := []string{"exec", "--dangerously-bypass-approvals-and-sandbox", // the container is the sandbox
		"--skip-git-repo-check", "--json", "-C", "/work", "-o", "/agent/summary.md"}
	if schema != "" {
		if err := os.WriteFile(filepath.Join(home, "schema.json"), []byte(schema), 0o600); err != nil {
			return "", nil, err
		}
		args = append(args, "--output-schema", "/agent/schema.json")
	}

	id := make([]byte, 6)
	rand.Read(id)
	name := "aier-attempt-" + hex.EncodeToString(id)
	dockerArgs := c.dockerArgs(name, dir, home, os.Getuid(), os.Getgid())
	dockerArgs = append(dockerArgs, "codex")
	dockerArgs = append(dockerArgs, args...)
	dockerArgs = append(dockerArgs, prompt)
	cmd := exec.CommandContext(ctx, "docker", dockerArgs...)
	if c.APIKey != "" {
		// Inherit via environment so the secret never appears in docker's argv/ps output.
		cmd.Env = append(os.Environ(), "OPENAI_API_KEY="+c.APIKey)
	}
	// Killing the docker client leaves the container running, so stop it by name.
	cmd.Cancel = func() error {
		exec.Command("docker", "kill", name).Run()
		return cmd.Process.Kill()
	}
	cmd.Stdin = strings.NewReader("") // Codex appends stdin to the prompt
	var events, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &events, &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return "", nil, fmt.Errorf("%w: agent stopped: %v", ErrTransient, ctx.Err())
		}
		return "", nil, fmt.Errorf("%w: agent failed: %v: %s", ErrTransient, err, tail(stderr.String(), 500))
	}
	summary, _ := os.ReadFile(filepath.Join(home, "summary.md"))
	return strings.TrimSpace(string(summary)), events.Bytes(), nil
}

const minRecommendedScratchBytes = 10 << 30 // 10 GiB

// ValidateScratchDir ensures dir exists (when non-empty) and checks free disk
// space via Statfs, returning a warning when available space is under 10 GiB.
func ValidateScratchDir(dir string) (freeBytes uint64, warn string) {
	target := dir
	if target == "" {
		target = os.TempDir()
	} else if err := os.MkdirAll(target, 0o700); err != nil {
		return 0, fmt.Sprintf("could not create AIER_SCRATCH_DIR %q: %v", target, err)
	}
	var st syscall.Statfs_t
	if err := syscall.Statfs(target, &st); err != nil {
		return 0, fmt.Sprintf("could not check free disk space on %q: %v", target, err)
	}
	freeBytes = st.Bavail * uint64(st.Bsize)
	if freeBytes < minRecommendedScratchBytes {
		return freeBytes, fmt.Sprintf("scratch dir %q has only %.1f GiB free (< 10 GiB recommended; set AIER_SCRATCH_DIR to a disk-backed path)", target, float64(freeBytes)/(1<<30))
	}
	return freeBytes, ""
}

// SweepOrphanScratchDirs removes stale aier-agent-home-* and aier-attempt-*
// directories older than maxAge from dir (or os.TempDir() if empty). It uses
// removeTempTree so read-only Go module caches are cleaned cleanly.
func SweepOrphanScratchDirs(dir string, maxAge time.Duration) (int, error) {
	if dir == "" {
		dir = os.TempDir()
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !strings.HasPrefix(name, "aier-agent-home-") && !strings.HasPrefix(name, "aier-attempt-") {
			continue
		}
		info, err := entry.Info()
		if err != nil || info.ModTime().After(cutoff) {
			continue
		}
		removeTempTree(filepath.Join(dir, name))
		removed++
	}
	return removed, nil
}

// removeTempTree deletes a container scratch directory even when Go's module
// cache left read-only files/directories under $HOME/go/pkg/mod.
func removeTempTree(root string) {
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			_ = os.Chmod(p, 0o700)
		} else {
			_ = os.Chmod(p, 0o600)
		}
		return nil
	})
	_ = os.RemoveAll(root)
}

func (c Codex) dockerArgs(name, dir, home string, uid, gid int) []string {
	args := []string{
		"run", "--rm", "--name", name,
		// Drop all Linux capabilities and block privilege escalation inside the sandbox.
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		// Run as the service's own user, so files the agent writes stay ours.
		"--user", fmt.Sprintf("%d:%d", uid, gid),
		"-e", "HOME=/agent", "-e", "CODEX_HOME=/agent/.codex",
	}
	if c.APIKey != "" {
		args = append(args, "-e", "OPENAI_API_KEY")
	}
	if c.Network != "" {
		args = append(args, "--network", c.Network)
	}
	args = append(args, "-v", dir+":/work", "-v", home+":/agent", c.Image)
	return args
}

// diff stages everything the agent left, new files included, and returns it as a binary-safe patch.
func diff(ctx context.Context, dir string) (string, error) {
	for _, args := range [][]string{{"add", "-A"}, {"diff", "--cached", "--binary", "--src-prefix=a/", "--dst-prefix=b/"}} {
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %w", args[0], err)
		}
		if args[0] == "diff" {
			return string(out), nil
		}
	}
	return "", nil
}

func lastUsage(events []byte) json.RawMessage {
	var usage json.RawMessage
	sc := bufio.NewScanner(bytes.NewReader(events))
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var e struct {
			Type  string          `json:"type"`
			Usage json.RawMessage `json:"usage"`
		}
		if json.Unmarshal(sc.Bytes(), &e) == nil && e.Type == "turn.completed" && len(e.Usage) > 0 {
			usage = e.Usage
		}
	}
	return usage
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// Prompt is the instruction for one ticket's coding attempt, with the
// accepted plan. The repository's CI config tells the agent which checks must pass.
func Prompt(identifier, title, description string, plan Plan) string {
	return fmt.Sprintf(`You are resolving a Linear ticket in this repository.

Ticket %s: %s
%s

Accepted plan
Intended behavior: %s
Acceptance criteria:
%s

Rules:
- Make the smallest change that meets the accepted plan, following the code's existing style.
- Find the checks CI runs (see .github/workflows) and make sure the ones affected by your change pass.
- Do not change files under .github/workflows.
- Do not commit, push, or create branches. Leave your changes in the working tree; aier commits them
  and opens the pull request, so a ticket that asks for a pull request is asking for this change.
- If the change cannot be made in this repository after all, change nothing and explain why.
- End with a short summary for the pull request: what changed, why, and which checks you ran.
  Name files by their path from the repository root, not by an absolute path.`,
		identifier, title, strings.TrimSpace(description), plan.IntendedBehavior, bullets(plan.AcceptanceCriteria))
}

// PlanPrompt asks the agent to assess a ticket before coding. conversation
// holds the questions aier asked and the replies, oldest first.
func PlanPrompt(identifier, title, description string, conversation []string) string {
	thread := "(none)"
	if len(conversation) > 0 {
		thread = strings.Join(conversation, "\n")
	}
	return fmt.Sprintf(`You are planning a Linear ticket for this repository. Read the ticket and the code,
but change no files: a separate run makes the change after the plan is posted to the ticket.

Ticket %s: %s
%s

Conversation so far:
%s

Choose one decision:
- proceed: the ticket can be done as one pull request in this repository and the intended behavior is
  clear enough to verify. Give the intended behavior and concrete acceptance criteria.
- clarify: an answer from the ticket's author would change what you build. Ask one short question in message.
- too_large: the work needs more than one pull request. Propose a smaller first scope in message.
- redirect: the work needs another repository, or is not a code change. Explain why in message.
- incident: this is a production incident or an operational task for the team. Say so in message.

aier commits the change and opens the pull request itself, so a ticket that asks for a pull request is
asking for the change. Write for the ticket's author: short sentences, no file paths outside the repository.`,
		identifier, title, strings.TrimSpace(description), thread)
}

// FollowUpPrompt builds the prompt for fixing a failed CI check or responding
// to a PR review comment on the current PR branch head.
func FollowUpPrompt(identifier, title, description string, plan Plan, previousSummary, kind, path, triggerContext string) string {
	handoff := strings.TrimSpace(previousSummary)
	if handoff == "" {
		handoff = "(none)"
	}
	if kind == "review_fix" {
		location := ""
		if path != "" {
			location = "File: " + path + "\n"
		}
		return fmt.Sprintf(`You are addressing a pull request review comment for a Linear ticket on this branch.

Ticket %s: %s
%s

Accepted plan
Intended behavior: %s
Acceptance criteria:
%s

Previous attempt handoff:
%s

Review comment to address:
%s%s

Rules:
- Read the comment carefully and decide the right action:
  - fix_and_resolve: routine actionable feedback you fixed in this branch; leave changes in the working tree and verify the affected CI checks.
  - reply_only: a question, explicit sign-off request, or disagreement that needs no code change; make NO file edits and leave the thread for the reviewer.
  - escalate: feedback that conflicts with the accepted scope or requires a maintainer decision; make NO file edits and explain why.
- Do not change privileged build/CI configuration (.github/workflows, .github/actions, CODEOWNERS).
- Do not commit, push, or create branches; aier commits and pushes your edits to the same PR.
- In "reply", write a concise reply for the original GitHub review thread stating what changed and how you verified it (or answering the question). Use repo-relative file paths.
- In "summary", write a short PR update summary.`,
			identifier, title, strings.TrimSpace(description), plan.IntendedBehavior, bullets(plan.AcceptanceCriteria),
			handoff, location, strings.TrimSpace(triggerContext))
	}
	return fmt.Sprintf(`You are fixing a failing CI check on an open pull request for a Linear ticket.

Ticket %s: %s
%s

Accepted plan
Intended behavior: %s
Acceptance criteria:
%s

Previous attempt handoff:
%s

Failed check details:
%s

Rules:
- Make the smallest fix on this branch so the failing check passes while keeping the accepted plan intact.
- Run the affected checks from .github/workflows locally and verify they pass.
- Do not change privileged build/CI configuration (.github/workflows, .github/actions, CODEOWNERS).
- Do not commit, push, or create branches; aier commits and pushes your edits to the same PR.
- End with a short summary: what failed, what changed, and which checks you ran (repo-relative paths only).`,
		identifier, title, strings.TrimSpace(description), plan.IntendedBehavior, bullets(plan.AcceptanceCriteria),
		handoff, strings.TrimSpace(triggerContext))
}

func bullets(items []string) string {
	if len(items) == 0 {
		return "- (none given)"
	}
	return "- " + strings.Join(items, "\n- ")
}
