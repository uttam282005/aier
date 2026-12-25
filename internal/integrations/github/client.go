// Package github holds the GitHub App credentials, API calls, and webhook rules.
package github

import (
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// App calls GitHub as one installation of a GitHub App. Use it by pointer: it
// caches the installation token.
type App struct {
	ID             string // App ID, the JWT issuer
	Key            *rsa.PrivateKey
	InstallationID string
	API            string // https://api.github.com
	HTTP           *http.Client
	MirrorDir      string // optional host directory holding per-repo bare git mirrors

	mu                sync.Mutex
	token             string
	expires           time.Time
	botName, botEmail string
	mirrorMu          map[string]*sync.Mutex
}

// ParseKey reads the PEM private key GitHub issues for an App.
func ParseKey(data []byte) (*rsa.PrivateKey, error) {
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, errors.New("no PEM block in GitHub App key")
	}
	if key, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return key, nil
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parse GitHub App key: %w", err)
	}
	rsaKey, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("GitHub App key is not RSA")
	}
	return rsaKey, nil
}

// jwt signs the short-lived token that authenticates as the App itself.
func (a *App) jwt(now time.Time) (string, error) {
	enc := base64.RawURLEncoding
	claims, _ := json.Marshal(map[string]any{
		"iat": now.Add(-time.Minute).Unix(), // GitHub allows for clock drift this way
		"exp": now.Add(9 * time.Minute).Unix(),
		"iss": a.ID,
	})
	unsigned := enc.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + enc.EncodeToString(claims)
	sum := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPKCS1v15(rand.Reader, a.Key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return unsigned + "." + enc.EncodeToString(sig), nil
}

// Token returns an installation access token, refreshing it five minutes
// before it expires. git pushes use it too.
func (a *App) Token(ctx context.Context) (string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && time.Until(a.expires) > 5*time.Minute {
		return a.token, nil
	}
	jwt, err := a.jwt(time.Now())
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := a.call(ctx, jwt, http.MethodPost, "/app/installations/"+a.InstallationID+"/access_tokens", nil, &out); err != nil {
		if isRevokedTokenErr(err) {
			return "", fmt.Errorf("installation token: %w: %v", ErrRevoked, err)
		}
		return "", fmt.Errorf("installation token: %w", err)
	}
	a.token, a.expires = out.Token, out.ExpiresAt
	return a.token, nil
}

// PullRequest is the state the workflow reads from a PR.
type PullRequest struct {
	Number         int
	NodeID         string // GraphQL ID, needed for auto-merge
	URL            string
	State          string // open or closed
	Merged         bool
	HeadSHA        string
	MergeSHA       string
	AutoMerge      bool
	MergeableState string // e.g. "behind", "clean", "blocked", "dirty"
}

type restPR struct {
	Number         int       `json:"number"`
	NodeID         string    `json:"node_id"`
	HTMLURL        string    `json:"html_url"`
	State          string    `json:"state"`
	MergedAt       *string   `json:"merged_at"`
	MergeSHA       string    `json:"merge_commit_sha"`
	AutoMerge      *struct{} `json:"auto_merge"`
	MergeableState string    `json:"mergeable_state"`
	Head           struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

func (p restPR) normalize() PullRequest {
	pr := PullRequest{Number: p.Number, NodeID: p.NodeID, URL: p.HTMLURL, State: p.State,
		Merged: p.MergedAt != nil, HeadSHA: p.Head.SHA, AutoMerge: p.AutoMerge != nil, MergeableState: p.MergeableState}
	if pr.Merged {
		pr.MergeSHA = p.MergeSHA // before merge GitHub fills this with a test merge
	}
	return pr
}

// FindPullRequest returns the PR whose head is branch in repo ("owner/name"),
// open or closed. A retry uses it to find a PR whose creation response was lost.
func (a *App) FindPullRequest(ctx context.Context, repo, branch string) (PullRequest, bool, error) {
	owner, _, _ := strings.Cut(repo, "/")
	var out []restPR
	q := url.Values{"head": {owner + ":" + branch}, "state": {"all"}}
	if err := a.rest(ctx, http.MethodGet, "/repos/"+repo+"/pulls?"+q.Encode(), nil, &out); err != nil {
		return PullRequest{}, false, err
	}
	if len(out) == 0 {
		return PullRequest{}, false, nil
	}
	return out[0].normalize(), true, nil
}

// NewPullRequest is what CreatePullRequest needs.
type NewPullRequest struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Head  string `json:"head"`
	Base  string `json:"base"`
}

// CreatePullRequest opens a PR as the App.
func (a *App) CreatePullRequest(ctx context.Context, repo string, pr NewPullRequest) (PullRequest, error) {
	var out restPR
	err := a.rest(ctx, http.MethodPost, "/repos/"+repo+"/pulls", pr, &out)
	return out.normalize(), err
}

// GetPullRequest reads a PR's current state.
func (a *App) GetPullRequest(ctx context.Context, repo string, number int) (PullRequest, error) {
	var out restPR
	err := a.rest(ctx, http.MethodGet, fmt.Sprintf("/repos/%s/pulls/%d", repo, number), nil, &out)
	return out.normalize(), err
}

// UpdateBranch asks GitHub to merge the latest base branch into the PR head
// when it is behind under a strict up-to-date branch protection rule, returning
// the new head SHA when GitHub includes it.
func (a *App) UpdateBranch(ctx context.Context, repo string, number int, expectedHeadSHA string) (string, error) {
	var body any
	if expectedHeadSHA != "" {
		body = map[string]string{"expected_head_sha": expectedHeadSHA}
	}
	var out struct {
		SHA string `json:"sha"`
	}
	err := a.rest(ctx, http.MethodPut, fmt.Sprintf("/repos/%s/pulls/%d/update-branch", repo, number), body, &out)
	return out.SHA, err
}

// DefaultBranch returns the branch PRs merge into.
func (a *App) DefaultBranch(ctx context.Context, repo string) (string, error) {
	var out struct {
		DefaultBranch string `json:"default_branch"`
	}
	err := a.rest(ctx, http.MethodGet, "/repos/"+repo, nil, &out)
	return out.DefaultBranch, err
}

// ErrNothingToWaitFor means GitHub refused auto-merge because the PR can
// already merge: no required check or review is pending.
var ErrNothingToWaitFor = errors.New("pull request can merge now")

// Merge squash-merges the PR if its head is still headSHA. It is the fallback
// when auto-merge has nothing to wait for; GitHub still enforces its rules.
func (a *App) Merge(ctx context.Context, repo string, number int, headSHA string) error {
	var out struct{}
	return a.rest(ctx, http.MethodPut, fmt.Sprintf("/repos/%s/pulls/%d/merge", repo, number),
		map[string]string{"sha": headSHA, "merge_method": "squash"}, &out)
}

// EnableAutoMerge asks GitHub to squash-merge the PR once its rules pass, but
// only while its head is still headSHA, so a later push is never merged on
// earlier evidence.
func (a *App) EnableAutoMerge(ctx context.Context, nodeID, headSHA string) error {
	err := a.graphql(ctx, `mutation($id: ID!, $sha: GitObjectID!) {
		enablePullRequestAutoMerge(input: {pullRequestId: $id, expectedHeadOid: $sha, mergeMethod: SQUASH}) { clientMutationId } }`,
		map[string]any{"id": nodeID, "sha": headSHA})
	if err != nil && strings.Contains(err.Error(), "clean status") {
		return ErrNothingToWaitFor
	}
	return err
}

// DisableAutoMerge turns auto-merge off, as a pause requires.
func (a *App) DisableAutoMerge(ctx context.Context, nodeID string) error {
	return a.graphql(ctx, `mutation($id: ID!) { disablePullRequestAutoMerge(input: {pullRequestId: $id}) { clientMutationId } }`,
		map[string]any{"id": nodeID})
}

func (a *App) graphql(ctx context.Context, query string, variables map[string]any) error {
	var out struct {
		Errors []struct{ Message string } `json:"errors"`
	}
	if err := a.rest(ctx, http.MethodPost, "/graphql", map[string]any{"query": query, "variables": variables}, &out); err != nil {
		return err
	}
	if len(out.Errors) > 0 {
		return fmt.Errorf("GitHub GraphQL: %s", out.Errors[0].Message)
	}
	return nil
}

func (a *App) rest(ctx context.Context, method, path string, in, out any) error {
	token, err := a.Token(ctx)
	if err != nil {
		return err
	}
	return a.call(ctx, token, method, path, in, out)
}

// call sends one request. Errors include GitHub's message, never the token.
func (a *App) call(ctx context.Context, token, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		raw, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.API+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := a.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode/100 != 2 {
		var e struct{ Message string }
		_ = json.Unmarshal(raw, &e)
		return &apiError{
			Method:     method,
			Path:       strings.SplitN(path, "?", 2)[0],
			Status:     resp.Status,
			Code:       resp.StatusCode,
			Message:    e.Message,
			RetryDelay: parseRetryDelay(resp.StatusCode, resp.Header, time.Now()),
		}
	}
	return json.Unmarshal(raw, out)
}

// ErrBadSignature means a webhook's X-Hub-Signature-256 does not match its body.
var ErrBadSignature = errors.New("invalid GitHub signature")

// Verify checks a webhook's "sha256=<hex>" signature over the raw body.
func Verify(secret, raw []byte, header string) error {
	got, err := hex.DecodeString(strings.TrimPrefix(header, "sha256="))
	mac := hmac.New(sha256.New, secret)
	mac.Write(raw)
	if len(secret) == 0 || !strings.HasPrefix(header, "sha256=") || err != nil || !hmac.Equal(mac.Sum(nil), got) {
		return ErrBadSignature
	}
	return nil
}
