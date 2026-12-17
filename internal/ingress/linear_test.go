package ingress_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/ingress"
	"github.com/uttam282005/aier/internal/integrations/linear"
)

const secret = "test-only"

func session(org string, withIssue bool) string {
	issue := ""
	if withIssue {
		issue = `,"issue":{"id":"issue-1"}`
	}
	return fmt.Sprintf(`{"type":"AgentSessionEvent","action":"created","organizationId":%q,"appUserId":"app-1",`+
		`"webhookTimestamp":%d,"agentSession":{"id":"session-1"%s}}`, org, time.Now().UnixMilli(), issue)
}

func TestLinearWebhook(t *testing.T) {
	storeDown := errors.New("store unavailable")
	for _, tc := range []struct {
		name, body, signWith, deliveryID string
		resolveErr, receiveErr           error
		wantStatus, wantReceived         int
	}{
		{name: "delegation from configured workspace", body: session("org-1", true), wantStatus: 200, wantReceived: 1},
		{name: "bad signature", body: session("org-1", true), signWith: "other-key", wantStatus: 401},
		{name: "missing delivery ID", body: session("org-1", true), deliveryID: "-", wantStatus: 400},
		{name: "unknown workspace", body: session("org-unknown", true), wantStatus: 200},
		{name: "session without issue", body: session("org-1", false), wantStatus: 200},
		{name: "connection lookup fails", body: session("org-1", true), resolveErr: storeDown, wantStatus: 503},
		{name: "receipt fails", body: session("org-1", true), receiveErr: storeDown, wantStatus: 503, wantReceived: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, id := secret, "delivery-1"
			if tc.signWith != "" {
				key = tc.signWith
			}
			if tc.deliveryID == "-" {
				id = ""
			}
			mac := hmac.New(sha256.New, []byte(key))
			mac.Write([]byte(tc.body))
			req := httptest.NewRequest(http.MethodPost, "/webhooks/linear", strings.NewReader(tc.body))
			req.Header.Set("Linear-Signature", hex.EncodeToString(mac.Sum(nil)))
			req.Header.Set("Linear-Delivery", id)

			received := 0
			resolve := func(_ context.Context, org string) (string, bool, error) {
				return "conn-1", org == "org-1", tc.resolveErr
			}
			receive := func(_ context.Context, conn, delivery string, s linear.SessionCreated) error {
				received++
				if conn != "conn-1" || delivery != "delivery-1" || s.IssueID != "issue-1" || s.SessionID != "session-1" {
					t.Errorf("received %s %s %+v", conn, delivery, s)
				}
				return tc.receiveErr
			}
			rec := httptest.NewRecorder()
			ingress.Linear([]byte(secret), resolve, receive, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus || received != tc.wantReceived {
				t.Errorf("status %d, received %d; want %d, %d", rec.Code, received, tc.wantStatus, tc.wantReceived)
			}
		})
	}
}
