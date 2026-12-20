package linear_test

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/integrations/linear"
)

const fixtureTime = 1767225600000

func sign(key string, raw []byte) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(raw)
	return hex.EncodeToString(mac.Sum(nil))
}

func TestVerify(t *testing.T) {
	raw, err := os.ReadFile("testdata/agent_session_created.json")
	if err != nil {
		t.Fatal(err)
	}
	sent := time.UnixMilli(fixtureTime)
	for _, tc := range []struct {
		name, secret, signedWith string
		now                      time.Time
		want                     error
	}{
		{"valid", "test-only", "test-only", sent.Add(30 * time.Second), nil},
		{"wrong key", "test-only", "other-key", sent, linear.ErrBadSignature},
		{"empty secret", "", "", sent, linear.ErrBadSignature},
		{"stale", "test-only", "test-only", sent.Add(2 * time.Minute), linear.ErrStale},
		{"from the future", "test-only", "test-only", sent.Add(-2 * time.Minute), linear.ErrStale},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := linear.Verify([]byte(tc.secret), raw, sign(tc.signedWith, raw), tc.now); !errors.Is(err, tc.want) {
				t.Errorf("Verify = %v, want %v", err, tc.want)
			}
		})
	}
	tampered := bytes.Replace(raw, []byte("DEMO-1"), []byte("DEMO-2"), 1)
	if err := linear.Verify([]byte("test-only"), tampered, sign("test-only", raw), sent); !errors.Is(err, linear.ErrBadSignature) {
		t.Errorf("tampered body: Verify = %v", err)
	}
	if err := linear.Verify([]byte("test-only"), raw, "not-hex", sent); !errors.Is(err, linear.ErrBadSignature) {
		t.Errorf("malformed signature: Verify = %v", err)
	}
}

func TestParseSessionEvent(t *testing.T) {
	raw, err := os.ReadFile("testdata/agent_session_created.json")
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := linear.ParseSessionEvent(raw)
	want := linear.SessionEvent{
		Action:         linear.Created,
		OrganizationID: "00000000-0000-4000-8000-000000000001",
		SessionID:      "00000000-0000-4000-8000-000000000002",
		IssueID:        "00000000-0000-4000-8000-000000000003",
	}
	if err != nil || !ok || got != want {
		t.Fatalf("fixture = %+v, %t, %v", got, ok, err)
	}
	prompted := `{"type":"AgentSessionEvent","action":"prompted","organizationId":"o","agentSession":{"id":"s"},"agentActivity":{"content":{"type":"prompt","body":"pause"}}}`
	got, ok, err = linear.ParseSessionEvent([]byte(prompted))
	if err != nil || !ok || got != (linear.SessionEvent{Action: linear.Prompted, OrganizationID: "o", SessionID: "s", Body: "pause"}) {
		t.Fatalf("prompted = %+v, %t, %v", got, ok, err)
	}
	stop := `{"type":"AgentSessionEvent","action":"prompted","organizationId":"o","agentSession":{"id":"s"},"agentActivity":{"signal":"stop","content":{"type":"prompt","body":"Stop"}}}`
	if got, ok, err = linear.ParseSessionEvent([]byte(stop)); err != nil || !ok || got.Signal != linear.Stop {
		t.Fatalf("stop = %+v, %t, %v", got, ok, err)
	}
	for _, tc := range []struct {
		name, body, wantActor string
	}{
		{"activity actor", `{"type":"AgentSessionEvent","action":"prompted","organizationId":"o","actor":{"id":"top"},"agentSession":{"id":"s"},"agentActivity":{"actor":{"id":"act"},"content":{"type":"prompt","body":"pause"}}}`, "act"},
		{"top-level actor fallback", `{"type":"AgentSessionEvent","action":"prompted","organizationId":"o","actor":{"id":"top"},"agentSession":{"id":"s"},"agentActivity":{"content":{"type":"prompt","body":"pause"}}}`, "top"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := linear.ParseSessionEvent([]byte(tc.body))
			if err != nil || !ok || got.ActorID != tc.wantActor {
				t.Fatalf("actor = %+v, %t, %v; want ActorID %q", got, ok, err, tc.wantActor)
			}
		})
	}
	noAppUser := `{"type":"AgentSessionEvent","action":"created","organizationId":"o","agentSession":{"id":"s","issue":{"id":"i"}}}`
	if _, ok, err := linear.ParseSessionEvent([]byte(noAppUser)); !ok || err != nil {
		t.Fatalf("created session without appUserId = %t, %v; want accepted", ok, err)
	}
	userIDPayload := `{"type":"AgentSessionEvent","action":"prompted","organizationId":"o","agentSession":{"id":"s"},"agentActivity":{"id":"act-1","userId":"u-99","content":{"body":"pause"}}}`
	if got, ok, err := linear.ParseSessionEvent([]byte(userIDPayload)); !ok || err != nil || got.ActivityID != "act-1" || got.ActorID != "u-99" {
		t.Fatalf("userId payload = %+v, %t, %v; want ActivityID=act-1 ActorID=u-99", got, ok, err)
	}
	ts := strconv.Itoa(fixtureTime)
	for _, tc := range []struct {
		name, body string
		wantErr    bool
	}{
		{"other event type", `{"type":"Issue","action":"create","webhookTimestamp":` + ts + `}`, false},
		{"unknown session action", `{"type":"AgentSessionEvent","action":"archived","organizationId":"o","agentSession":{"id":"s"}}`, false},
		{"session without issue", `{"type":"AgentSessionEvent","action":"created","organizationId":"o","appUserId":"a","agentSession":{"id":"s"}}`, false},
		{"missing organization", `{"type":"AgentSessionEvent","action":"created","appUserId":"a","agentSession":{"id":"s","issue":{"id":"i"}}}`, true},
		{"prompted without session", `{"type":"AgentSessionEvent","action":"prompted","organizationId":"o","agentActivity":{"content":{"type":"prompt","body":"hi"}}}`, true},
		{"not JSON", `{`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok, err := linear.ParseSessionEvent([]byte(tc.body))
			if ok || (err != nil) != tc.wantErr {
				t.Errorf("ok %t, err %v; want ok false, err %t", ok, err, tc.wantErr)
			}
		})
	}
}
