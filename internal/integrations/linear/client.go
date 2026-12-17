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

// Acknowledge posts a thought activity so Linear shows the agent as present.
// shortcut: Linear documents no way to list a session's activities, so a lost
// response can post a second acknowledgement; add a probe if one appears.
func (c Client) Acknowledge(ctx context.Context, sessionID string) error {
	var out struct {
		AgentActivityCreate struct{ Success bool } `json:"agentActivityCreate"`
	}
	err := c.do(ctx, `mutation($input: AgentActivityCreateInput!) { agentActivityCreate(input: $input) { success } }`,
		map[string]any{"input": map[string]any{
			"agentSessionId": sessionID,
			"content":        map[string]string{"type": "thought", "body": "Received. Reading the issue now."},
		}}, &out)
	if err == nil && !out.AgentActivityCreate.Success {
		err = errors.New("Linear did not create the activity")
	}
	return err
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
