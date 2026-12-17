// Package linear holds the Linear payload formats and signature rules.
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

// SessionCreated is a new Agent Session on an issue. Linear creates one for a
// delegation or a mention without saying which, so it never authorizes work by
// itself: intake reads the issue's current delegate.
type SessionCreated struct {
	OrganizationID, AppUserID, SessionID, IssueID string
}

// ParseSessionCreated returns ok=false for other events and for sessions that
// are not attached to an issue.
func ParseSessionCreated(raw []byte) (s SessionCreated, ok bool, err error) {
	var event struct {
		Type           string `json:"type"`
		Action         string `json:"action"`
		OrganizationID string `json:"organizationId"`
		AppUserID      string `json:"appUserId"`
		AgentSession   struct {
			ID    string `json:"id"`
			Issue *struct {
				ID string `json:"id"`
			} `json:"issue"`
		} `json:"agentSession"`
	}
	if err := json.Unmarshal(raw, &event); err != nil {
		return s, false, err
	}
	if event.Type != "AgentSessionEvent" || event.Action != "created" || event.AgentSession.Issue == nil {
		return s, false, nil
	}
	s = SessionCreated{event.OrganizationID, event.AppUserID, event.AgentSession.ID, event.AgentSession.Issue.ID}
	if s.OrganizationID == "" || s.AppUserID == "" || s.SessionID == "" || s.IssueID == "" {
		return SessionCreated{}, false, errors.New("incomplete Linear agent session")
	}
	return s, true, nil
}
