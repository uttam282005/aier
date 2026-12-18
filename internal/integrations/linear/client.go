package linear

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// Client calls Linear's GraphQL API as the installed app.
type Client struct {
	Token    string // OAuth access token issued with actor=app
	Endpoint string // https://api.linear.app/graphql
	HTTP     *http.Client
}

// AckBody marks the acknowledgement, so a retry can find it among the session's activities.
const AckBody = "Received. Reading the issue now."

// Acknowledge posts a thought activity so Linear shows the agent as present.
func (c Client) Acknowledge(ctx context.Context, sessionID string) error {
	return c.activity(ctx, sessionID, "thought", AckBody)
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

// Acknowledged reports whether the session already shows the acknowledgement,
// so a retry after a lost response does not post it twice.
func (c Client) Acknowledged(ctx context.Context, sessionID string) (bool, error) {
	var out struct {
		AgentSession struct {
			Activities struct {
				Edges []struct {
					Node struct {
						Content struct{ Body string }
					}
				}
			}
		} `json:"agentSession"`
	}
	// The acknowledgement is the session's first agent activity, so the first page holds it.
	err := c.do(ctx, `query($id: String!) { agentSession(id: $id) { activities(first: 50) { edges { node {
		content { ... on AgentActivityThoughtContent { body } } } } } } }`, map[string]any{"id": sessionID}, &out)
	if err != nil {
		return false, err
	}
	for _, e := range out.AgentSession.Activities.Edges {
		if e.Node.Content.Body == AckBody {
			return true, nil
		}
	}
	return false, nil
}

// Delegation is what intake needs to decide whether it may work on an issue.
type Delegation struct {
	AppID, DelegateID, ProjectID string // empty when unset
}

// Delegated reports whether the issue is delegated to this app.
func (d Delegation) Delegated() bool { return d.DelegateID != "" && d.DelegateID == d.AppID }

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

func (c Client) do(ctx context.Context, query string, variables map[string]any, out any) error {
	body, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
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
