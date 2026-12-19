package ingress_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/uttam282005/aier/internal/ingress"
	"github.com/uttam282005/aier/internal/integrations/github"
)

func TestGitHubWebhook(t *testing.T) {
	merged := `{"action":"closed","pull_request":{"number":3,"merged":true,"merge_commit_sha":"m1"},` +
		`"repository":{"full_name":"o/r"},"installation":{"id":77}}`
	unknown := strings.Replace(merged, `"id":77`, `"id":78`, 1)
	for _, tc := range []struct {
		name, event, body, signWith string
		receiveErr                  error
		wantStatus, wantReceived    int
	}{
		{name: "merged PR", event: "pull_request", body: merged, wantStatus: 200, wantReceived: 1},
		{name: "bad signature", event: "pull_request", body: merged, signWith: "other", wantStatus: 401},
		{name: "other event", event: "check_run", body: `{"action":"completed"}`, wantStatus: 200},
		{name: "closed unmerged", event: "pull_request", body: strings.Replace(merged, `"merged":true`, `"merged":false`, 1), wantStatus: 200},
		{name: "unknown installation", event: "pull_request", body: unknown, wantStatus: 200},
		{name: "store down", event: "pull_request", body: merged, receiveErr: errors.New("down"), wantStatus: 503, wantReceived: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := secret
			if tc.signWith != "" {
				key = tc.signWith
			}
			mac := hmac.New(sha256.New, []byte(key))
			mac.Write([]byte(tc.body))
			req := httptest.NewRequest("POST", "/webhooks/github", strings.NewReader(tc.body))
			req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
			req.Header.Set("X-GitHub-Delivery", "d-1")
			req.Header.Set("X-GitHub-Event", tc.event)
			received := 0
			h := ingress.GitHub([]byte(secret),
				func(_ context.Context, installation string) (string, bool, error) {
					return "conn-1", installation == "77", nil
				},
				func(_ context.Context, conn, delivery string, m github.MergedPullRequest) error {
					received++
					if conn != "conn-1" || delivery != "d-1" || m.Number != 3 {
						t.Errorf("received %s %s %+v", conn, delivery, m)
					}
					return tc.receiveErr
				}, slog.New(slog.NewTextHandler(io.Discard, nil)))
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus || received != tc.wantReceived {
				t.Fatalf("status %d received %d; want %d and %d", rec.Code, received, tc.wantStatus, tc.wantReceived)
			}
		})
	}

	t.Run("routes CI failures and review comments to follow-up receiver", func(t *testing.T) {
		body := `{"action":"completed","check_run":{"id":5,"name":"ci","head_sha":"h1","conclusion":"failure","pull_requests":[{"number":3}]},` +
			`"repository":{"full_name":"o/r"},"installation":{"id":77}}`
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write([]byte(body))
		req := httptest.NewRequest("POST", "/webhooks/github", strings.NewReader(body))
		req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
		req.Header.Set("X-GitHub-Delivery", "d-fu")
		req.Header.Set("X-GitHub-Event", "check_run")
		got := 0
		h := ingress.GitHub([]byte(secret),
			func(_ context.Context, installation string) (string, bool, error) {
				return "conn-1", installation == "77", nil
			},
			func(context.Context, string, string, github.MergedPullRequest) error {
				t.Fatal("unexpected merge event")
				return nil
			},
			slog.New(slog.NewTextHandler(io.Discard, nil)),
			func(_ context.Context, conn, delivery string, f github.FollowUpEvent) error {
				got++
				if conn != "conn-1" || delivery != "d-fu" || f.Kind != "ci_fix" || f.PRNumber != 3 {
					t.Errorf("got %s %s %+v", conn, delivery, f)
				}
				return nil
			})
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != 200 || got != 1 {
			t.Fatalf("status %d got %d; want 200 and 1", rec.Code, got)
		}
	})
}
