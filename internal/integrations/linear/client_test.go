package linear_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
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

func replying(t *testing.T, reply string) linear.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(reply)) }))
	t.Cleanup(srv.Close)
	return linear.Client{Token: "tok", Endpoint: srv.URL, HTTP: srv.Client()}
}

func TestReadDelegation(t *testing.T) {
	ctx := context.Background()
	d, err := replying(t, `{"data":{"viewer":{"id":"app"},"issue":{"delegate":{"id":"app"},"project":{"id":"p"}}}}`).ReadDelegation(ctx, "i")
	if err != nil || !d.Delegated() || d.ProjectID != "p" {
		t.Fatalf("delegated issue = %+v, %v", d, err)
	}
	d, err = replying(t, `{"data":{"viewer":{"id":"app"},"issue":{"delegate":null,"project":null}}}`).ReadDelegation(ctx, "i")
	if err != nil || d.Delegated() || d.ProjectID != "" {
		t.Fatalf("undelegated issue = %+v, %v", d, err)
	}
	d, _ = replying(t, `{"data":{"viewer":{"id":"app"},"issue":{"delegate":{"id":"someone-else"}}}}`).ReadDelegation(ctx, "i")
	if d.Delegated() {
		t.Fatal("issue delegated to another agent counted as ours")
	}
	if _, err := replying(t, `{"data":{"viewer":null,"issue":{}}}`).ReadDelegation(ctx, "i"); err == nil {
		t.Fatal("missing viewer accepted")
	}
}

func TestAcknowledged(t *testing.T) {
	page := func(bodies ...string) string {
		edges := ""
		for i, b := range bodies {
			if i > 0 {
				edges += ","
			}
			edges += `{"node":{"content":{"body":` + strconv.Quote(b) + `}}}`
		}
		return `{"data":{"agentSession":{"activities":{"edges":[` + edges + `]}}}}`
	}
	for _, tc := range []struct {
		reply string
		want  bool
	}{
		{page("Someone asked a question", linear.AckBody), true},
		{page("Someone asked a question"), false},
		{page(), false},
	} {
		got, err := replying(t, tc.reply).Acknowledged(context.Background(), "s")
		if err != nil || got != tc.want {
			t.Errorf("Acknowledged(%s) = %t, %v; want %t", tc.reply, got, err, tc.want)
		}
	}
}
