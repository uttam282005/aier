package linear_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/integrations/linear"
)

func TestAgentSessionWebhook(t *testing.T) {
	fixture, err := os.ReadFile("testdata/agent_session_created.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name       string
		signingKey string
		age        time.Duration
		receiveErr error
		wantStatus int
		wantCalls  int
	}{
		{"signed fixture", "test-only", 0, nil, http.StatusOK, 1},
		{"wrong signature", "other-key", 0, nil, http.StatusUnauthorized, 0},
		{"stale signed event", "test-only", 2 * time.Minute, nil, http.StatusUnauthorized, 0},
		{"future signed event", "test-only", -2 * time.Minute, nil, http.StatusUnauthorized, 0},
		{"receipt failed", "test-only", 0, errors.New("store unavailable"), http.StatusServiceUnavailable, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Replace only the synthetic delivery time before signing the exact wire bytes.
			raw := bytes.Replace(fixture, []byte("1767225600000"),
				[]byte(strconv.FormatInt(time.Now().Add(-tc.age).UnixMilli(), 10)), 1)
			req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", bytes.NewReader(raw))
			const deliveryID = "00000000-0000-4000-8000-000000000004"
			req.Header.Set("Linear-Delivery", deliveryID)
			req.Header.Set("Content-Type", "application/json")
			mac := hmac.New(sha256.New, []byte(tc.signingKey))
			mac.Write(raw)
			req.Header.Set("Linear-Signature", hex.EncodeToString(mac.Sum(nil)))
			calls := 0
			handler := linear.NewWebhookHandler([]byte("test-only"), func(_ context.Context, id string, body []byte) error {
				calls++
				if id != deliveryID || !bytes.Equal(raw, body) {
					t.Fatal("handler changed the delivery ID or payload")
				}
				var event struct {
					Type, Action string
					AgentSession struct {
						Issue struct{ Identifier string }
					}
				}
				if err := json.Unmarshal(body, &event); err != nil {
					t.Fatal(err)
				}
				if event.Type != "AgentSessionEvent" || event.Action != "created" || event.AgentSession.Issue.Identifier != "DEMO-1" {
					t.Fatalf("unexpected fixture: %+v", event)
				}
				return tc.receiveErr
			})
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			if response.Code != tc.wantStatus || calls != tc.wantCalls {
				t.Errorf("status %d, receiver calls %d; want %d, %d", response.Code, calls, tc.wantStatus, tc.wantCalls)
			}
		})
	}
}
