// Package linear holds the Linear payload formats, signature rules, and API calls.
package linear

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"
)

// replayWindow follows Linear's guidance to accept deliveries sent within a
// minute. Linear does not document whether retries carry a fresh timestamp.
const replayWindow = time.Minute

var (
	ErrBadSignature = errors.New("invalid Linear signature")
	ErrStale        = errors.New("Linear delivery outside replay window")
)

// Verify checks the hex HMAC-SHA256 Linear-Signature over the raw body, then
// the signed webhookTimestamp.
func Verify(secret, raw []byte, signature string, now time.Time) error {
	if len(secret) == 0 { // An empty key would accept signatures anyone can compute.
		return ErrBadSignature
	}
	got, err := hex.DecodeString(signature)
	mac := hmac.New(sha256.New, secret)
	mac.Write(raw)
	if err != nil || !hmac.Equal(mac.Sum(nil), got) {
		return ErrBadSignature
	}
	var envelope struct {
		WebhookTimestamp int64 `json:"webhookTimestamp"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.WebhookTimestamp == 0 {
		return ErrStale
	}
	if age := now.Sub(time.UnixMilli(envelope.WebhookTimestamp)); age < -replayWindow || age > replayWindow {
		return ErrStale
	}
	return nil
}

const (
	Created  = "created"  // a new session on an issue, from a delegation or a mention
	Prompted = "prompted" // a follow-up message in an existing session
	Stop     = "stop"     // the signal on a prompt when someone clicks Stop in the session
)

// SessionEvent is an Agent Session event the service acts on. A created
// session never authorizes work by itself: Linear does not say whether it came
// from a delegation or a mention, so intake reads the issue's delegate.
type SessionEvent struct {
	Action, OrganizationID, SessionID string
	IssueID                           string // created only
	ActivityID, Body, Signal          string // prompted only
	ActorID                           string // user/actor ID from agentActivity or top-level fallback
}

// ParseSessionEvent returns ok=false for other events and for created
// sessions that are not attached to an issue.
func ParseSessionEvent(raw []byte) (e SessionEvent, ok bool, err error) {
	var event struct {
		Type           string `json:"type"`
		Action         string `json:"action"`
		OrganizationID string `json:"organizationId"`
		Actor          *struct {
			ID string `json:"id"`
		} `json:"actor"`
		AgentSession struct {
			ID    string `json:"id"`
			Issue *struct {
				ID string `json:"id"`
			} `json:"issue"`
		} `json:"agentSession"`
		AgentActivity struct {
			ID     string `json:"id"`
			Signal string `json:"signal"`
			UserID string `json:"userId"`
			User   *struct {
				ID string `json:"id"`
			} `json:"user"`
			Actor *struct {
				ID string `json:"id"`
			} `json:"actor"`
			Content struct {
				Body string `json:"body"`
			} `json:"content"`
		} `json:"agentActivity"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return e, false, err
	}
	if event.Type != "AgentSessionEvent" {
		return e, false, nil
	}
	e = SessionEvent{Action: event.Action, OrganizationID: event.OrganizationID, SessionID: event.AgentSession.ID}
	switch {
	case event.AgentActivity.UserID != "":
		e.ActorID = event.AgentActivity.UserID
	case event.AgentActivity.User != nil && event.AgentActivity.User.ID != "":
		e.ActorID = event.AgentActivity.User.ID
	case event.AgentActivity.Actor != nil && event.AgentActivity.Actor.ID != "":
		e.ActorID = event.AgentActivity.Actor.ID
	case event.Actor != nil && event.Actor.ID != "":
		e.ActorID = event.Actor.ID
	}
	switch {
	case event.Action == Created && event.AgentSession.Issue != nil:
		e.IssueID = event.AgentSession.Issue.ID
		if e.IssueID == "" {
			return SessionEvent{}, false, errors.New("incomplete Linear agent session")
		}
	case event.Action == Prompted:
		e.ActivityID, e.Body, e.Signal = event.AgentActivity.ID, event.AgentActivity.Content.Body, event.AgentActivity.Signal
	default:
		return SessionEvent{}, false, nil
	}
	if e.OrganizationID == "" || e.SessionID == "" {
		return SessionEvent{}, false, errors.New("incomplete Linear agent session")
	}
	return e, true, nil
}
