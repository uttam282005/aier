package linear_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/uttam282005/aier/internal/integrations/linear"
)

func TestAcknowledge(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		reply   string
		wantErr bool
	}{
		{"created", 200, `{"data":{"agentActivityCreate":{"success":true}}}`, false},
		{"not created", 200, `{"data":{"agentActivityCreate":{"success":false}}}`, true},
		{"GraphQL error", 200, `{"errors":[{"message":"Entity not found"}]}`, true},
		{"server error", 500, ``, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Variables struct {
						Input struct {
							AgentSessionID string `json:"agentSessionId"`
							Content        struct{ Type, Body string }
						}
					}
				}
				if r.Header.Get("Authorization") != "Bearer tok" || json.NewDecoder(r.Body).Decode(&req) != nil ||
					req.Variables.Input.AgentSessionID != "session-1" || req.Variables.Input.Content.Type != "thought" {
					t.Errorf("unexpected request: %s %+v", r.Header.Get("Authorization"), req)
				}
				w.WriteHeader(tc.status)
				w.Write([]byte(tc.reply))
			}))
			defer srv.Close()
			err := linear.Client{Token: "tok", Endpoint: srv.URL, HTTP: srv.Client()}.Acknowledge(context.Background(), "session-1")
			if (err != nil) != tc.wantErr {
				t.Errorf("Acknowledge = %v, want error %t", err, tc.wantErr)
			}
		})
	}
}
