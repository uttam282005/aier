package github

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Checkout fetches ref ("HEAD" for the default branch, or a commit SHA) of
// repo into a new git repository at dir and returns the commit SHA. The token
// is never written to dir, so the checkout can be handed to an agent.
func (a *App) Checkout(ctx context.Context, repo, dir, ref string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if _, err := git(ctx, dir, nil, "init", "-q"); err != nil {
		return "", err
	}
	if _, err := git(ctx, dir, nil, "remote", "add", "origin", "https://github.com/"+repo+".git"); err != nil {
		return "", err
	}
	auth, err := a.gitAuth(ctx)
	if err != nil {
		return "", err
	}
	if _, err := git(ctx, dir, auth, "fetch", "-q", "--depth", "1", "origin", ref); err != nil {
		return "", err
	}
	if _, err := git(ctx, dir, nil, "checkout", "-q", "FETCH_HEAD"); err != nil {
		return "", err
	}
	return git(ctx, dir, nil, "rev-parse", "HEAD")
}

// Commit applies patch to the checkout at dir and commits it as the App's bot
// user at the fixed time at. A fixed time makes the SHA repeatable, so a
// retry can compute the commit it pushed before without pushing again.
func (a *App) Commit(ctx context.Context, dir, patch, message string, at time.Time) (sha string, err error) {
	name, email, err := a.botIdentity(ctx)
	if err != nil {
		return "", err
	}
	if _, err := gitIn(ctx, dir, nil, patch, "apply", "--index", "--binary", "-"); err != nil {
		return "", err
	}
	date := at.UTC().Format(time.RFC3339)
	env := []string{"GIT_AUTHOR_NAME=" + name, "GIT_AUTHOR_EMAIL=" + email, "GIT_AUTHOR_DATE=" + date,
		"GIT_COMMITTER_NAME=" + name, "GIT_COMMITTER_EMAIL=" + email, "GIT_COMMITTER_DATE=" + date}
	if _, err := git(ctx, dir, env, "commit", "-q", "--no-verify", "-m", message); err != nil {
		return "", err
	}
	return git(ctx, dir, nil, "rev-parse", "HEAD")
}

// Push pushes the checkout's HEAD to branch. Pushing the same commit again
// changes nothing; a branch someone else moved is rejected, never overwritten.
func (a *App) Push(ctx context.Context, dir, branch string) error {
	auth, err := a.gitAuth(ctx)
	if err != nil {
		return err
	}
	_, err = git(ctx, dir, auth, "push", "-q", "origin", "HEAD:refs/heads/"+branch)
	return err
}

// gitAuth passes the installation token as an HTTP header through git's
// environment config, keeping it out of argv and .git/config.
func (a *App) gitAuth(ctx context.Context) ([]string, error) {
	token, err := a.Token(ctx)
	if err != nil {
		return nil, err
	}
	basic := base64.StdEncoding.EncodeToString([]byte("x-access-token:" + token))
	return []string{"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: Basic " + basic, "GIT_TERMINAL_PROMPT=0"}, nil
}

// botIdentity returns the commit author GitHub shows as the App's bot user.
func (a *App) botIdentity(ctx context.Context) (name, email string, err error) {
	a.mu.Lock()
	name, email = a.botName, a.botEmail
	a.mu.Unlock()
	if name != "" {
		return name, email, nil
	}
	jwt, err := a.jwt(time.Now())
	if err != nil {
		return "", "", err
	}
	var app struct {
		Slug string `json:"slug"`
	}
	if err := a.call(ctx, jwt, http.MethodGet, "/app", nil, &app); err != nil {
		return "", "", err
	}
	var user struct {
		ID int64 `json:"id"`
	}
	if err := a.rest(ctx, http.MethodGet, "/users/"+app.Slug+"[bot]", nil, &user); err != nil {
		return "", "", err
	}
	name, email = app.Slug+"[bot]", fmt.Sprintf("%d+%s[bot]@users.noreply.github.com", user.ID, app.Slug)
	a.mu.Lock()
	a.botName, a.botEmail = name, email
	a.mu.Unlock()
	return name, email, nil
}

func git(ctx context.Context, dir string, env []string, args ...string) (string, error) {
	return gitIn(ctx, dir, env, "", args...)
}

func gitIn(ctx context.Context, dir string, env []string, stdin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = strings.NewReader(stdin)
	var out, errOut bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errOut
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// MergedPullRequest is a pull_request webhook for a merged PR.
type MergedPullRequest struct {
	InstallationID string
	Repository     string // owner/name
	Number         int
	MergeSHA       string
}

// ParseMergedPullRequest returns ok=false for every pull_request event other
// than a merge.
func ParseMergedPullRequest(raw []byte) (m MergedPullRequest, ok bool, err error) {
	var e struct {
		Action      string `json:"action"`
		PullRequest struct {
			Number   int    `json:"number"`
			Merged   bool   `json:"merged"`
			MergeSHA string `json:"merge_commit_sha"`
		} `json:"pull_request"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation struct {
			ID json.Number `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return m, false, err
	}
	if e.Action != "closed" || !e.PullRequest.Merged {
		return m, false, nil
	}
	m = MergedPullRequest{e.Installation.ID.String(), e.Repository.FullName, e.PullRequest.Number, e.PullRequest.MergeSHA}
	if m.InstallationID == "" || m.Repository == "" || m.Number == 0 {
		return MergedPullRequest{}, false, fmt.Errorf("incomplete GitHub pull_request event")
	}
	return m, true, nil
}
