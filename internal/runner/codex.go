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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Codex runs the Codex CLI in the runner image. The container sees only the
// checkout and a copy of the model credential: no GitHub token, database, or
// service secrets.
type Codex struct {
	Image    string // e.g. aier-runner:dev, built from deploy/runner
	AuthFile string // Codex auth.json, copied into each attempt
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
	home, err := os.MkdirTemp("", "aier-agent-home-")
	if err != nil {
		return "", nil, err
	}
	defer os.RemoveAll(home)
	auth, err := os.ReadFile(c.AuthFile)
	if err != nil {
		return "", nil, fmt.Errorf("read Codex credential: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		return "", nil, err
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), auth, 0o600); err != nil {
		return "", nil, err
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
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", name,
		// Run as the service's own user, so files the agent writes stay ours.
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-e", "HOME=/agent", "-e", "CODEX_HOME=/agent/.codex",
		"-v", dir+":/work", "-v", home+":/agent",
		c.Image, "codex")
	cmd.Args = append(append(cmd.Args, args...), prompt)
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
			return "", nil, fmt.Errorf("agent stopped: %w", ctx.Err())
		}
		return "", nil, fmt.Errorf("agent failed: %w: %s", err, tail(stderr.String(), 500))
	}
	summary, _ := os.ReadFile(filepath.Join(home, "summary.md"))
	return strings.TrimSpace(string(summary)), events.Bytes(), nil
}

// diff stages everything the agent left, new files included, and returns it as a binary-safe patch.
func diff(ctx context.Context, dir string) (string, error) {
	for _, args := range [][]string{{"add", "-A"}, {"diff", "--cached", "--binary"}} {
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

func bullets(items []string) string {
	if len(items) == 0 {
		return "- (none given)"
	}
	return "- " + strings.Join(items, "\n- ")
}
