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

func TestParseSessionCreated(t *testing.T) {
	raw, err := os.ReadFile("testdata/agent_session_created.json")
	if err != nil {
		t.Fatal(err)
	}
	got, ok, err := linear.ParseSessionCreated(raw)
	want := linear.SessionCreated{
		OrganizationID: "00000000-0000-4000-8000-000000000001",
		AppUserID:      "00000000-0000-4000-8000-000000000005",
		SessionID:      "00000000-0000-4000-8000-000000000002",
		IssueID:        "00000000-0000-4000-8000-000000000003",
	}
	if err != nil || !ok || got != want {
		t.Fatalf("fixture = %+v, %t, %v", got, ok, err)
	}
	ts := strconv.Itoa(fixtureTime)
	for _, tc := range []struct {
		name, body string
		wantOK     bool
		wantErr    bool
	}{
		{"prompted session", `{"type":"AgentSessionEvent","action":"prompted","webhookTimestamp":` + ts + `}`, false, false},
		{"other event type", `{"type":"Issue","action":"create","webhookTimestamp":` + ts + `}`, false, false},
		{"session without issue", `{"type":"AgentSessionEvent","action":"created","organizationId":"o","appUserId":"a","agentSession":{"id":"s"}}`, false, false},
		{"missing organization", `{"type":"AgentSessionEvent","action":"created","appUserId":"a","agentSession":{"id":"s","issue":{"id":"i"}}}`, false, true},
		{"not JSON", `{`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, ok, err := linear.ParseSessionCreated([]byte(tc.body))
			if ok != tc.wantOK || (err != nil) != tc.wantErr {
				t.Errorf("ok %t, err %v; want ok %t, err %t", ok, err, tc.wantOK, tc.wantErr)
			}
		})
	}
}
