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
	home, err := os.MkdirTemp("", "aier-agent-home-")
	if err != nil {
		return Result{}, err
	}
	defer os.RemoveAll(home)
	auth, err := os.ReadFile(c.AuthFile)
	if err != nil {
		return Result{}, fmt.Errorf("read Codex credential: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".codex"), 0o700); err != nil {
		return Result{}, err
	}
	if err := os.WriteFile(filepath.Join(home, ".codex", "auth.json"), auth, 0o600); err != nil {
		return Result{}, err
	}

	id := make([]byte, 6)
	rand.Read(id)
	name := "aier-attempt-" + hex.EncodeToString(id)
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", name,
		// Run as the service's own user, so files the agent writes stay ours.
		"--user", fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		"-e", "HOME=/agent", "-e", "CODEX_HOME=/agent/.codex",
		"-v", dir+":/work", "-v", home+":/agent",
		c.Image, "codex", "exec", "--dangerously-bypass-approvals-and-sandbox", // the container is the sandbox
		"--skip-git-repo-check", "--json", "-C", "/work", "-o", "/agent/summary.md", prompt)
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
			return Result{}, fmt.Errorf("agent stopped: %w", ctx.Err())
		}
		return Result{}, fmt.Errorf("agent failed: %w: %s", err, tail(stderr.String(), 500))
	}

	summary, _ := os.ReadFile(filepath.Join(home, "summary.md"))
	patch, err := diff(ctx, dir)
	if err != nil {
		return Result{}, err
	}
	return Result{Patch: patch, Summary: strings.TrimSpace(string(summary)), Usage: lastUsage(events.Bytes())}, nil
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

// Prompt is the instruction for one ticket. The repository's CI config tells
// the agent which checks must pass.
func Prompt(identifier, title, description string) string {
	return fmt.Sprintf(`You are resolving a Linear ticket in this repository.

Ticket %s: %s
%s

Rules:
- Make the smallest change that fully resolves the ticket, following the code's existing style.
- Find the checks CI runs (see .github/workflows) and make sure the ones affected by your change pass.
- Do not change files under .github/workflows.
- Do not commit, push, or create branches. Leave your changes in the working tree; aier commits them
  and opens the pull request, so a ticket that asks for a pull request is asking for this change.
- If the ticket is unclear or cannot be done in this repository, change nothing and explain why.
- End with a short summary for the pull request: what changed, why, and which checks you ran.
  Name files by their path from the repository root, not by an absolute path.`,
		identifier, title, strings.TrimSpace(description))
}
