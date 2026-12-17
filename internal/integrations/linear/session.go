package linear

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
)

// SessionInbox retains notifications for a configured installation. A created
// session can also come from a mention, so receipt alone never authorizes work.
type SessionInbox struct {
	DB           *sql.DB
	ConnectionID string
}

func (inbox SessionInbox) Receive(ctx context.Context, deliveryID string, raw []byte) error {
	var event struct {
		Type, Action, OrganizationID, AppUserID string
		AgentSession                            struct{ ID, IssueID string }
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return err
	}
	if event.Type != "AgentSessionEvent" || event.Action != "created" {
		return nil
	}
	if event.AgentSession.IssueID == "" { // Sessions can be unrelated to an issue.
		return nil
	}
	if event.OrganizationID == "" || event.AppUserID == "" || event.AgentSession.ID == "" {
		return errors.New("incomplete agent session")
	}
	_, err := inbox.DB.ExecContext(ctx, `INSERT INTO session_deliveries
		(connection_id, delivery_id, issue_id, session_id, app_user_id)
		SELECT id, $3, $4, $5, $6 FROM integration_connections
		WHERE id = $1 AND external_account_id = $2 AND provider = 'linear' AND role = 'tracker'
		ON CONFLICT (connection_id, delivery_id) DO NOTHING`,
		inbox.ConnectionID, event.OrganizationID, deliveryID, event.AgentSession.IssueID,
		event.AgentSession.ID, event.AppUserID)
	return err
}
