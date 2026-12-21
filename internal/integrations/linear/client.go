package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// RateLimitError is returned when Linear responds with HTTP 429.
type RateLimitError struct {
	Status     string
	RetryDelay time.Duration
}

func (e *RateLimitError) Error() string { return "Linear API returned " + e.Status }

// RetryAfter implements the optional retry-delay interface checked by workers.
func (e *RateLimitError) RetryAfter() time.Duration { return e.RetryDelay }

// Client calls Linear's GraphQL API as the installed app.
type Client struct {
	Token       string      // OAuth access token issued with actor=app
	TokenSource TokenSource // optional; when set, supplies (and refreshes) the bearer token
	Endpoint    string      // https://api.linear.app/graphql
	HTTP        *http.Client
}

// AckBody marks the acknowledgement, so a retry can find it among the session's activities.
const AckBody = "Received. Reading the issue now."

// Acknowledge posts a thought activity so Linear shows the agent as present.
func (c Client) Acknowledge(ctx context.Context, sessionID string) error {
	return c.activity(ctx, sessionID, "thought", AckBody)
}

// Think posts a thought activity: progress that keeps the session active.
func (c Client) Think(ctx context.Context, sessionID, body string) error {
	return c.activity(ctx, sessionID, "thought", body)
}

// Respond posts a response activity, which ends the agent's turn in the session.
func (c Client) Respond(ctx context.Context, sessionID, body string) error {
	return c.activity(ctx, sessionID, "response", body)
}

func (c Client) activity(ctx context.Context, sessionID, kind, body string) error {
	var out struct {
		AgentActivityCreate struct{ Success bool } `json:"agentActivityCreate"`
	}
	err := c.do(ctx, `mutation($input: AgentActivityCreateInput!) { agentActivityCreate(input: $input) { success } }`,
		map[string]any{"input": map[string]any{
			"agentSessionId": sessionID,
			"content":        map[string]string{"type": kind, "body": body},
		}}, &out)
	if err == nil && !out.AgentActivityCreate.Success {
		err = errors.New("Linear did not create the activity")
	}
	return err
}

// Posted reports whether one of the session's agent activities contains
// marker, so a retry after a lost response does not post it twice.
func (c Client) Posted(ctx context.Context, sessionID, marker string) (bool, error) {
	var after *string
	for {
		var out struct {
			AgentSession struct {
				Activities struct {
					Edges []struct {
						Node struct {
							Content struct{ Body string }
						}
					}
					PageInfo struct {
						HasNextPage bool   `json:"hasNextPage"`
						EndCursor   string `json:"endCursor"`
					} `json:"pageInfo"`
				}
			} `json:"agentSession"`
		}
		vars := map[string]any{"id": sessionID}
		if after != nil {
			vars["after"] = *after
		}
		err := c.do(ctx, `query($id: String!, $after: String) { agentSession(id: $id) { activities(first: 100, after: $after) {
			edges { node { content { ... on AgentActivityThoughtContent { body } ... on AgentActivityResponseContent { body } } } }
			pageInfo { hasNextPage endCursor } } } }`,
			vars, &out)
		if err != nil {
			return false, err
		}
		for _, e := range out.AgentSession.Activities.Edges {
			if strings.Contains(e.Node.Content.Body, marker) {
				return true, nil
			}
		}
		if !out.AgentSession.Activities.PageInfo.HasNextPage || out.AgentSession.Activities.PageInfo.EndCursor == "" {
			return false, nil
		}
		cursor := out.AgentSession.Activities.PageInfo.EndCursor
		after = &cursor
	}
}

// Issue is the ticket context a coding attempt needs.
type Issue struct {
	ID, Identifier, Title, Description, URL string
}

// ReadIssue fetches the issue's ID, identifier, text, and link. issueID may
// be an ID or an identifier such as ENG-12.
func (c Client) ReadIssue(ctx context.Context, issueID string) (Issue, error) {
	var out struct{ Issue Issue }
	err := c.do(ctx, `query($id: String!) { issue(id: $id) { id identifier title description url } }`,
		map[string]any{"id": issueID}, &out)
	if err == nil && out.Issue.Identifier == "" {
		err = errors.New("Linear returned no issue")
	}
	return out.Issue, err
}

// MoveIssue sets the issue to its team's first workflow state of stateType
// ("started" or "completed"). It does nothing when the issue already has that type.
func (c Client) MoveIssue(ctx context.Context, issueID, stateType string) error {
	var out struct {
		Issue struct {
			State struct{ Type string }
			Team  struct {
				States struct {
					Nodes []struct {
						ID       string
						Type     string
						Position float64
					}
				}
			}
		}
	}
	if err := c.do(ctx, `query($id: String!) { issue(id: $id) { state { type } team { states { nodes { id type position } } } } }`,
		map[string]any{"id": issueID}, &out); err != nil {
		return err
	}
	if out.Issue.State.Type == stateType {
		return nil
	}
	target, best := "", 0.0
	for _, s := range out.Issue.Team.States.Nodes {
		if s.Type == stateType && (target == "" || s.Position < best) {
			target, best = s.ID, s.Position
		}
	}
	if target == "" {
		return fmt.Errorf("Linear team has no %s state", stateType)
	}
	var res struct {
		IssueUpdate struct{ Success bool } `json:"issueUpdate"`
	}
	err := c.do(ctx, `mutation($id: String!, $state: String!) { issueUpdate(id: $id, input: {stateId: $state}) { success } }`,
		map[string]any{"id": issueID, "state": target}, &res)
	if err == nil && !res.IssueUpdate.Success {
		err = errors.New("Linear did not update the issue")
	}
	return err
}

// Delegation is what intake needs to decide whether it may work on an issue.
type Delegation struct {
	AppID, DelegateID, ProjectID string // empty when unset
}

// Delegated reports whether the issue is delegated to this app.
func (d Delegation) Delegated() bool { return d.DelegateID != "" && d.DelegateID == d.AppID }

// ReadActivityActor fetches the Linear user ID who created an agent activity.
// Linear's prompted webhook omits actor on some events, so control commands can
// verify the sender authoritatively against the API.
func (c Client) ReadActivityActor(ctx context.Context, activityID string) (string, error) {
	var out struct {
		AgentActivity struct {
			User *struct{ ID string }
		} `json:"agentActivity"`
	}
	if err := c.do(ctx, `query($id: String!) { agentActivity(id: $id) { user { id } } }`,
		map[string]any{"id": activityID}, &out); err != nil {
		return "", err
	}
	if out.AgentActivity.User == nil {
		return "", nil
	}
	return out.AgentActivity.User.ID, nil
}

// ReadDelegation fetches the app's own user ID (viewer) and the issue's delegate and project.
func (c Client) ReadDelegation(ctx context.Context, issueID string) (Delegation, error) {
	var out struct {
		Viewer struct{ ID string }
		Issue  struct {
			Delegate *struct{ ID string }
			Project  *struct{ ID string }
		}
	}
	err := c.do(ctx, `query($id: String!) { viewer { id } issue(id: $id) { delegate { id } project { id } } }`,
		map[string]any{"id": issueID}, &out)
	if err != nil {
		return Delegation{}, err
	}
	d := Delegation{AppID: out.Viewer.ID}
	if out.Issue.Delegate != nil {
		d.DelegateID = out.Issue.Delegate.ID
	}
	if out.Issue.Project != nil {
		d.ProjectID = out.Issue.Project.ID
	}
	if d.AppID == "" {
		return Delegation{}, errors.New("Linear returned no viewer")
	}
	return d, nil
}

func (c Client) bearerToken(ctx context.Context) (string, error) {
	if c.TokenSource != nil {
		return c.TokenSource.Token(ctx)
	}
	return c.Token, nil
}

func (c Client) do(ctx context.Context, query string, variables map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	for attempt := range 2 {
		token, err := c.bearerToken(ctx)
		if err != nil {
			return err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 && c.TokenSource != nil {
			if inv, ok := c.TokenSource.(interface{ Invalidate() }); ok {
				inv.Invalidate()
				continue
			}
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			var delay time.Duration
			if secs, perr := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); perr == nil && secs > 0 {
				delay = time.Duration(secs) * time.Second
			}
			return &RateLimitError{Status: resp.Status, RetryDelay: delay}
		}
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("Linear API returned %s", resp.Status)
		}
		var envelope struct {
			Data   json.RawMessage
			Errors []struct{ Message string }
		}
		if err := json.Unmarshal(raw, &envelope); err != nil {
			return fmt.Errorf("decode Linear response: %w", err)
		}
		if len(envelope.Errors) > 0 {
			return fmt.Errorf("Linear API: %s", envelope.Errors[0].Message)
		}
		return json.Unmarshal(envelope.Data, out)
	}
	return errors.New("Linear API returned 401 Unauthorized")
}
