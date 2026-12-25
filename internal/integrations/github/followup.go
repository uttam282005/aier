package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// FollowUpEvent is a normalized CI failure or PR review comment webhook.
type FollowUpEvent struct {
	InstallationID string
	Repository     string // owner/name
	Kind           string // "ci_fix" or "review_fix"
	ExternalID     string // deduplication key within (workflow, kind)
	PRNumber       int    // 0 when GitHub omits pull_requests on a check_run
	HeadSHA        string
	CommentID      int64 // top-level REST comment ID for threaded replies (review_fix)
	Author         string
	Path           string
	Context        string // check failure output or review comment text
}

// ParseFollowUpEvent parses check_run (failed/timed_out) and
// pull_request_review_comment (created, non-bot) webhooks. It returns ok=false
// for events that need no follow-up.
func ParseFollowUpEvent(event string, raw []byte) (f FollowUpEvent, ok bool, err error) {
	switch event {
	case "check_run":
		return parseCheckRunFailure(raw)
	case "pull_request_review_comment":
		return parseReviewComment(raw)
	case "pull_request_review":
		return parsePullRequestReview(raw)
	case "issue_comment":
		return parseIssueComment(raw)
	default:
		return f, false, nil
	}
}

func parseIssueComment(raw []byte) (f FollowUpEvent, ok bool, err error) {
	var e struct {
		Action  string `json:"action"`
		Comment struct {
			ID   int64  `json:"id"`
			Body string `json:"body"`
			User struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"user"`
		} `json:"comment"`
		Issue struct {
			Number      int       `json:"number"`
			PullRequest *struct{} `json:"pull_request"`
		} `json:"issue"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation struct {
			ID json.Number `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return f, false, err
	}
	body := strings.TrimSpace(e.Comment.Body)
	if e.Action != "created" || e.Issue.PullRequest == nil ||
		e.Comment.User.Type == "Bot" || strings.HasSuffix(e.Comment.User.Login, "[bot]") ||
		!mentionsAier(body) {
		return f, false, nil
	}
	f = FollowUpEvent{
		InstallationID: e.Installation.ID.String(),
		Repository:     e.Repository.FullName,
		Kind:           "review_fix",
		ExternalID:     "ic:" + strconv.FormatInt(e.Comment.ID, 10),
		PRNumber:       e.Issue.Number,
		Author:         e.Comment.User.Login,
		Context:        body,
	}
	if f.InstallationID == "" || f.Repository == "" || e.Issue.Number == 0 || e.Comment.ID == 0 {
		return FollowUpEvent{}, false, fmt.Errorf("incomplete GitHub issue_comment event")
	}
	return f, true, nil
}

// mentionsAier reports whether a PR conversation comment invokes the agent via
// `/aier` (preferred, avoids tagging real GitHub users named @aier).
func mentionsAier(body string) bool {
	for field := range strings.FieldsSeq(strings.ToLower(body)) {
		if field == "/aier" || strings.HasPrefix(field, "/aier:") {
			return true
		}
	}
	return false
}

func parseCheckRunFailure(raw []byte) (f FollowUpEvent, ok bool, err error) {
	var e struct {
		Action   string `json:"action"`
		CheckRun struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			HeadSHA    string `json:"head_sha"`
			Conclusion string `json:"conclusion"`
			DetailsURL string `json:"details_url"`
			Output     struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
				Text    string `json:"text"`
			} `json:"output"`
			PullRequests []struct {
				Number int `json:"number"`
			} `json:"pull_requests"`
		} `json:"check_run"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation struct {
			ID json.Number `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return f, false, err
	}
	if e.Action != "completed" || (e.CheckRun.Conclusion != "failure" && e.CheckRun.Conclusion != "timed_out") {
		return f, false, nil
	}
	f = FollowUpEvent{
		InstallationID: e.Installation.ID.String(),
		Repository:     e.Repository.FullName,
		Kind:           "ci_fix",
		ExternalID:     fmt.Sprintf("%d:%s", e.CheckRun.ID, e.CheckRun.HeadSHA),
		HeadSHA:        e.CheckRun.HeadSHA,
	}
	if len(e.CheckRun.PullRequests) > 0 {
		f.PRNumber = e.CheckRun.PullRequests[0].Number
	}
	var parts []string
	parts = append(parts, fmt.Sprintf("Check %q %s", e.CheckRun.Name, e.CheckRun.Conclusion))
	if e.CheckRun.DetailsURL != "" {
		parts = append(parts, "Details: "+e.CheckRun.DetailsURL)
	}
	for _, s := range []string{e.CheckRun.Output.Title, e.CheckRun.Output.Summary, e.CheckRun.Output.Text} {
		if s = strings.TrimSpace(s); s != "" {
			parts = append(parts, s)
		}
	}
	f.Context = strings.Join(parts, "\n\n")
	if f.InstallationID == "" || f.Repository == "" || e.CheckRun.ID == 0 || f.HeadSHA == "" {
		return FollowUpEvent{}, false, fmt.Errorf("incomplete GitHub check_run event")
	}
	return f, true, nil
}

func parseReviewComment(raw []byte) (f FollowUpEvent, ok bool, err error) {
	var e struct {
		Action  string `json:"action"`
		Comment struct {
			ID          int64  `json:"id"`
			InReplyToID int64  `json:"in_reply_to_id"`
			CommitID    string `json:"commit_id"`
			Path        string `json:"path"`
			Body        string `json:"body"`
			User        struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"user"`
		} `json:"comment"`
		PullRequest struct {
			Number int `json:"number"`
			Head   struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation struct {
			ID json.Number `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return f, false, err
	}
	if e.Action != "created" || e.Comment.User.Type == "Bot" || strings.HasSuffix(e.Comment.User.Login, "[bot]") {
		return f, false, nil
	}
	commentID := e.Comment.ID
	if e.Comment.InReplyToID != 0 {
		commentID = e.Comment.InReplyToID
	}
	headSHA := e.PullRequest.Head.SHA
	if headSHA == "" {
		headSHA = e.Comment.CommitID
	}
	f = FollowUpEvent{
		InstallationID: e.Installation.ID.String(),
		Repository:     e.Repository.FullName,
		Kind:           "review_fix",
		ExternalID:     strconv.FormatInt(e.Comment.ID, 10),
		PRNumber:       e.PullRequest.Number,
		HeadSHA:        headSHA,
		CommentID:      commentID,
		Author:         e.Comment.User.Login,
		Path:           e.Comment.Path,
		Context:        strings.TrimSpace(e.Comment.Body),
	}
	if f.InstallationID == "" || f.Repository == "" || f.PRNumber == 0 || e.Comment.ID == 0 || headSHA == "" {
		return FollowUpEvent{}, false, fmt.Errorf("incomplete GitHub pull_request_review_comment event")
	}
	if f.Context == "" {
		return FollowUpEvent{}, false, nil
	}
	return f, true, nil
}

func parsePullRequestReview(raw []byte) (f FollowUpEvent, ok bool, err error) {
	var e struct {
		Action string `json:"action"`
		Review struct {
			ID       int64  `json:"id"`
			State    string `json:"state"`
			Body     string `json:"body"`
			CommitID string `json:"commit_id"`
			User     struct {
				Login string `json:"login"`
				Type  string `json:"type"`
			} `json:"user"`
		} `json:"review"`
		PullRequest struct {
			Number int `json:"number"`
			Head   struct {
				SHA string `json:"sha"`
			} `json:"head"`
		} `json:"pull_request"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Installation struct {
			ID json.Number `json:"id"`
		} `json:"installation"`
	}
	if err := json.Unmarshal(raw, &e); err != nil {
		return f, false, err
	}
	state := strings.ToLower(e.Review.State)
	if e.Action != "submitted" || (state != "commented" && state != "changes_requested") {
		return f, false, nil
	}
	if e.Review.User.Type == "Bot" || strings.HasSuffix(e.Review.User.Login, "[bot]") {
		return f, false, nil
	}
	body := strings.TrimSpace(e.Review.Body)
	if body == "" {
		return f, false, nil
	}
	headSHA := e.PullRequest.Head.SHA
	if headSHA == "" {
		headSHA = e.Review.CommitID
	}
	f = FollowUpEvent{
		InstallationID: e.Installation.ID.String(),
		Repository:     e.Repository.FullName,
		Kind:           "review_fix",
		ExternalID:     fmt.Sprintf("review:%d", e.Review.ID),
		PRNumber:       e.PullRequest.Number,
		HeadSHA:        headSHA,
		Author:         e.Review.User.Login,
		Context:        body,
	}
	if f.InstallationID == "" || f.Repository == "" || f.PRNumber == 0 || e.Review.ID == 0 || headSHA == "" {
		return FollowUpEvent{}, false, fmt.Errorf("incomplete GitHub pull_request_review event")
	}
	return f, true, nil
}

// PostPRComment posts a top-level comment on a PR conversation (used when
// responding to a pull_request_review that has no inline thread).
func (a *App) PostPRComment(ctx context.Context, repo string, prNumber int, body string) error {
	var out struct{}
	return a.rest(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/issues/%d/comments", repo, prNumber),
		map[string]string{"body": body}, &out)
}

// ReplyToReviewComment posts a reply inside an existing PR review comment thread.
func (a *App) ReplyToReviewComment(ctx context.Context, repo string, prNumber int, replyToID int64, body string) error {
	var out struct{}
	return a.rest(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/pulls/%d/comments/%d/replies", repo, prNumber, replyToID),
		map[string]string{"body": body}, &out)
}

// FindReviewThread looks up the GraphQL review thread ID containing commentID.
func (a *App) FindReviewThread(ctx context.Context, repo string, prNumber int, commentID int64) (string, bool, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return "", false, fmt.Errorf("invalid repository %q", repo)
	}
	var out struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewThreads struct {
						Nodes []struct {
							ID       string `json:"id"`
							Comments struct {
								Nodes []struct {
									DatabaseID int64 `json:"databaseId"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct{ Message string } `json:"errors"`
	}
	err := a.rest(ctx, http.MethodPost, "/graphql", map[string]any{
		"query": `query($owner: String!, $name: String!, $number: Int!) {
			repository(owner: $owner, name: $name) {
				pullRequest(number: $number) {
					reviewThreads(first: 100) {
						nodes { id comments(first: 50) { nodes { databaseId } } }
					}
				}
			}
		}`,
		"variables": map[string]any{"owner": owner, "name": name, "number": prNumber},
	}, &out)
	if err != nil {
		return "", false, err
	}
	if len(out.Errors) > 0 {
		return "", false, fmt.Errorf("GitHub GraphQL: %s", out.Errors[0].Message)
	}
	for _, t := range out.Data.Repository.PullRequest.ReviewThreads.Nodes {
		for _, c := range t.Comments.Nodes {
			if c.DatabaseID == commentID {
				return t.ID, true, nil
			}
		}
	}
	return "", false, nil
}

// ResolveReviewThread marks a routine PR review thread resolved.
func (a *App) ResolveReviewThread(ctx context.Context, threadID string) error {
	return a.graphql(ctx, `mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { isResolved } } }`,
		map[string]any{"id": threadID})
}

// ReviewStatus summarizes whether all review threads on a PR are resolved,
// whether GitHub requires approving review before merge, and which non-bot
// human reviewers participated (excluding the PR author).
type ReviewStatus struct {
	AllResolved    bool
	ReviewRequired bool
	Reviewers      []string
}

// GetReviewStatus reads a PR's review threads, reviews, and reviewDecision in
// one GraphQL call.
func (a *App) GetReviewStatus(ctx context.Context, repo string, prNumber int) (ReviewStatus, error) {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok {
		return ReviewStatus{}, fmt.Errorf("invalid repository %q", repo)
	}
	var out struct {
		Data struct {
			Repository struct {
				PullRequest struct {
					ReviewDecision string `json:"reviewDecision"`
					Author         *struct {
						Login string `json:"login"`
					} `json:"author"`
					ReviewThreads struct {
						Nodes []struct {
							IsResolved bool `json:"isResolved"`
							Comments   struct {
								Nodes []struct {
									Author *struct {
										TypeName string `json:"__typename"`
										Login    string `json:"login"`
									} `json:"author"`
								} `json:"nodes"`
							} `json:"comments"`
						} `json:"nodes"`
					} `json:"reviewThreads"`
					Reviews struct {
						Nodes []struct {
							Author *struct {
								TypeName string `json:"__typename"`
								Login    string `json:"login"`
							} `json:"author"`
						} `json:"nodes"`
					} `json:"reviews"`
				} `json:"pullRequest"`
			} `json:"repository"`
		} `json:"data"`
		Errors []struct{ Message string } `json:"errors"`
	}
	err := a.rest(ctx, http.MethodPost, "/graphql", map[string]any{
		"query": `query($owner: String!, $name: String!, $number: Int!) {
			repository(owner: $owner, name: $name) {
				pullRequest(number: $number) {
					reviewDecision
					author { login }
					reviewThreads(first: 100) {
						nodes {
							isResolved
							comments(first: 50) { nodes { author { __typename login } } }
						}
					}
					reviews(first: 100) {
						nodes { author { __typename login } }
					}
				}
			}
		}`,
		"variables": map[string]any{"owner": owner, "name": name, "number": prNumber},
	}, &out)
	if err != nil {
		return ReviewStatus{}, err
	}
	if len(out.Errors) > 0 {
		return ReviewStatus{}, fmt.Errorf("GitHub GraphQL: %s", out.Errors[0].Message)
	}
	pr := out.Data.Repository.PullRequest
	prAuthor := ""
	if pr.Author != nil {
		prAuthor = pr.Author.Login
	}
	seen := map[string]bool{}
	var reviewers []string
	add := func(typeName, login string) {
		if login == "" || login == prAuthor || typeName == "Bot" || strings.HasSuffix(login, "[bot]") || seen[login] {
			return
		}
		seen[login] = true
		reviewers = append(reviewers, login)
	}
	allResolved := true
	for _, t := range pr.ReviewThreads.Nodes {
		if !t.IsResolved {
			allResolved = false
		}
		for _, c := range t.Comments.Nodes {
			if c.Author != nil {
				add(c.Author.TypeName, c.Author.Login)
			}
		}
	}
	for _, r := range pr.Reviews.Nodes {
		if r.Author != nil {
			add(r.Author.TypeName, r.Author.Login)
		}
	}
	reviewRequired := pr.ReviewDecision == "REVIEW_REQUIRED" || pr.ReviewDecision == "CHANGES_REQUESTED"
	return ReviewStatus{
		AllResolved:    allResolved,
		ReviewRequired: reviewRequired,
		Reviewers:      reviewers,
	}, nil
}

// RequestReviewers requests PR reviews from the given GitHub logins.
func (a *App) RequestReviewers(ctx context.Context, repo string, prNumber int, reviewers []string) error {
	if len(reviewers) == 0 {
		return nil
	}
	var out struct{}
	return a.rest(ctx, http.MethodPost,
		fmt.Sprintf("/repos/%s/pulls/%d/requested_reviewers", repo, prNumber),
		map[string][]string{"reviewers": reviewers}, &out)
}
