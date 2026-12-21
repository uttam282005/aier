package linear_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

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

func TestPosted(t *testing.T) {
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
		{page("Opened https://github.com/o/r/pull/3 for review"), true},
		{page("Someone asked a question"), false},
		{page(), false},
	} {
		marker := linear.AckBody
		if strings.Contains(tc.reply, "pull/3") {
			marker = "https://github.com/o/r/pull/3"
		}
		got, err := replying(t, tc.reply).Posted(context.Background(), "s", marker)
		if err != nil || got != tc.want {
			t.Errorf("Posted(%s) = %t, %v; want %t", tc.reply, got, err, tc.want)
		}
	}

	// Verify cursor pagination across multiple pages.
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Variables struct {
				After *string `json:"after"`
			} `json:"variables"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		calls++
		if req.Variables.After == nil {
			io.WriteString(w, `{"data":{"agentSession":{"activities":{"edges":[{"node":{"content":{"body":"first page"}}}],"pageInfo":{"hasNextPage":true,"endCursor":"c1"}}}}}`)
			return
		}
		if *req.Variables.After != "c1" {
			t.Errorf("unexpected cursor %q", *req.Variables.After)
		}
		io.WriteString(w, `{"data":{"agentSession":{"activities":{"edges":[{"node":{"content":{"body":"Merged https://github.com/o/r/pull/9"}}}],"pageInfo":{"hasNextPage":false,"endCursor":""}}}}}`)
	}))
	defer srv.Close()
	c := linear.Client{Token: "tok", Endpoint: srv.URL, HTTP: srv.Client()}
	got, err := c.Posted(context.Background(), "s", "pull/9")
	if err != nil || !got || calls != 2 {
		t.Fatalf("paginated Posted = %t, %v (calls=%d); want true, nil, 2", got, err, calls)
	}
}

func TestMoveIssue(t *testing.T) {
	states := `{"nodes":[{"id":"done","type":"completed","position":4},{"id":"review","type":"started","position":3},
		{"id":"progress","type":"started","position":2},{"id":"todo","type":"unstarted","position":1}]}`
	for _, tc := range []struct{ current, want string }{
		{"unstarted", "progress"}, // the team's first started state, by position
		{"started", ""},           // already there: no update
	} {
		var updated string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			if strings.Contains(string(body), "issueUpdate") {
				var req struct{ Variables struct{ State string } }
				json.Unmarshal(body, &req)
				updated = req.Variables.State
				io.WriteString(w, `{"data":{"issueUpdate":{"success":true}}}`)
				return
			}
			io.WriteString(w, `{"data":{"issue":{"state":{"type":"`+tc.current+`"},"team":{"states":`+states+`}}}}`)
		}))
		c := linear.Client{Token: "tok", Endpoint: srv.URL, HTTP: srv.Client()}
		if err := c.MoveIssue(context.Background(), "i", "started"); err != nil || updated != tc.want {
			t.Errorf("from %s: updated to %q (%v), want %q", tc.current, updated, err, tc.want)
		}
		srv.Close()
	}
}

func TestReadActivityActor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":{"agentActivity":{"user":{"id":"u-42"}}}}`)
	}))
	defer srv.Close()
	c := linear.Client{Token: "tok", Endpoint: srv.URL, HTTP: srv.Client()}
	id, err := c.ReadActivityActor(context.Background(), "act-1")
	if err != nil || id != "u-42" {
		t.Fatalf("ReadActivityActor = %q, %v; want u-42, nil", id, err)
	}
}

func TestRateLimitError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "45")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	c := linear.Client{Token: "tok", Endpoint: srv.URL, HTTP: srv.Client()}
	err := c.Acknowledge(context.Background(), "s-1")
	var rl interface{ RetryAfter() time.Duration }
	if !errors.As(err, &rl) || rl.RetryAfter() != 45*time.Second {
		t.Fatalf("expected RetryAfter=45s, got err=%v", err)
	}
}
