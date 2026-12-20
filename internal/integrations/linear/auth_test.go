package linear_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/integrations/linear"
)

func TestStaticToken(t *testing.T) {
	tok, err := linear.StaticToken("static-tok").Token(context.Background())
	if err != nil || tok != "static-tok" {
		t.Fatalf("StaticToken = %q, %v; want static-tok, nil", tok, err)
	}
}

func TestOAuthTokenSourceClientCredentialsCachingAndExpiry(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if r.PostForm.Get("grant_type") != "client_credentials" ||
			r.PostForm.Get("client_id") != "cid" ||
			r.PostForm.Get("client_secret") != "csecret" ||
			r.PostForm.Get("scope") != linear.DefaultOAuthScopes {
			t.Errorf("unexpected form: %v", r.PostForm)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "tok-" + string(rune('0'+n)),
			"expires_in":   3600,
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ts := &linear.OAuthTokenSource{
		ClientID:     "cid",
		ClientSecret: "csecret",
		Endpoint:     srv.URL,
		HTTP:         srv.Client(),
		Now:          func() time.Time { return now },
	}
	ctx := context.Background()

	got1, err := ts.Token(ctx)
	if err != nil || got1 != "tok-1" || calls.Load() != 1 {
		t.Fatalf("first token = %q, %v, calls=%d", got1, err, calls.Load())
	}
	// Still more than 5 minutes before expiry -> cached.
	now = now.Add(54 * time.Minute)
	got2, err := ts.Token(ctx)
	if err != nil || got2 != "tok-1" || calls.Load() != 1 {
		t.Fatalf("cached token = %q, %v, calls=%d", got2, err, calls.Load())
	}
	// Within 5 minutes of expiry -> refreshes.
	now = now.Add(2 * time.Minute)
	got3, err := ts.Token(ctx)
	if err != nil || got3 != "tok-2" || calls.Load() != 2 {
		t.Fatalf("refreshed token = %q, %v, calls=%d", got3, err, calls.Load())
	}
	// Explicit Invalidate forces refresh even before expiry.
	ts.Invalidate()
	got4, err := ts.Token(ctx)
	if err != nil || got4 != "tok-3" || calls.Load() != 3 {
		t.Fatalf("invalidated token = %q, %v, calls=%d", got4, err, calls.Load())
	}
}

func TestOAuthTokenSourceRefreshRotation(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		if r.PostForm.Get("grant_type") != "refresh_token" {
			t.Errorf("grant_type = %q, want refresh_token", r.PostForm.Get("grant_type"))
		}
		rt := r.PostForm.Get("refresh_token")
		mu.Lock()
		seen = append(seen, rt)
		n := len(seen)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-" + string(rune('0'+n)),
			"refresh_token": "refresh-" + string(rune('0'+n)),
			"expires_in":    600,
		})
	}))
	defer srv.Close()

	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	ts := &linear.OAuthTokenSource{
		ClientID:     "cid",
		ClientSecret: "csecret",
		RefreshToken: "refresh-initial",
		Endpoint:     srv.URL,
		HTTP:         srv.Client(),
		Now:          func() time.Time { return now },
	}
	ctx := context.Background()

	tok1, err := ts.Token(ctx)
	if err != nil || tok1 != "access-1" {
		t.Fatalf("first refresh = %q, %v", tok1, err)
	}
	now = now.Add(6 * time.Minute)
	tok2, err := ts.Token(ctx)
	if err != nil || tok2 != "access-2" {
		t.Fatalf("second refresh = %q, %v", tok2, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) != 2 || seen[0] != "refresh-initial" || seen[1] != "refresh-1" {
		t.Fatalf("refresh tokens sent = %v; want [refresh-initial refresh-1]", seen)
	}
}

func TestOAuthTokenSourceRedactsSecretsInErrors(t *testing.T) {
	const (
		secret = "super-secret-client-secret"
		rt     = "super-secret-refresh-token"
		at     = "super-secret-access-token"
	)
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{"http error echoes secrets", http.StatusBadRequest, secret + " " + rt + " " + at},
		{"bad json echoes secrets", http.StatusOK, `{` + secret + ` ` + rt},
		{"empty access token", http.StatusOK, `{"expires_in":3600}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			ts := &linear.OAuthTokenSource{
				ClientID:     "cid",
				ClientSecret: secret,
				RefreshToken: rt,
				Endpoint:     srv.URL,
				HTTP:         srv.Client(),
			}
			_, err := ts.Token(context.Background())
			if err == nil {
				t.Fatal("expected error")
			}
			for _, leak := range []string{secret, rt, at} {
				if strings.Contains(err.Error(), leak) {
					t.Fatalf("error leaked secret: %v", err)
				}
			}
		})
	}
	if _, err := (&linear.OAuthTokenSource{}).Token(context.Background()); err == nil {
		t.Fatal("expected error for missing credentials")
	}
}

func TestClientRetriesOnceOn401WithTokenSource(t *testing.T) {
	var tokenCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := tokenCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": map[int32]string{1: "stale", 2: "fresh"}[n],
			"expires_in":   3600,
		})
	}))
	defer oauthSrv.Close()

	var apiCalls atomic.Int32
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer fresh" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":{"agentActivityCreate":{"success":true}}}`))
	}))
	defer apiSrv.Close()

	ts := &linear.OAuthTokenSource{
		ClientID:     "cid",
		ClientSecret: "csecret",
		Endpoint:     oauthSrv.URL,
		HTTP:         oauthSrv.Client(),
	}
	c := linear.Client{TokenSource: ts, Endpoint: apiSrv.URL, HTTP: apiSrv.Client()}
	if err := c.Acknowledge(context.Background(), "s1"); err != nil {
		t.Fatalf("Acknowledge = %v, want nil after 401 refresh", err)
	}
	if tokenCalls.Load() != 2 || apiCalls.Load() != 2 {
		t.Fatalf("tokenCalls=%d apiCalls=%d; want 2, 2", tokenCalls.Load(), apiCalls.Load())
	}

	// Static Token (TokenSource == nil) must not retry on 401.
	apiCalls.Store(0)
	static := linear.Client{Token: "stale", Endpoint: apiSrv.URL, HTTP: apiSrv.Client()}
	err := static.Acknowledge(context.Background(), "s1")
	if err == nil || apiCalls.Load() != 1 || errors.Is(err, context.Canceled) {
		t.Fatalf("static 401: err=%v apiCalls=%d; want single attempt error", err, apiCalls.Load())
	}
}

func TestClientStopsAfterSecond401(t *testing.T) {
	var tokenCalls, apiCalls atomic.Int32
	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokenCalls.Add(1)
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "bad", "expires_in": 3600})
	}))
	defer oauthSrv.Close()
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		apiCalls.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer apiSrv.Close()

	ts := &linear.OAuthTokenSource{
		ClientID:     "cid",
		ClientSecret: "csecret",
		Endpoint:     oauthSrv.URL,
		HTTP:         oauthSrv.Client(),
	}
	err := linear.Client{TokenSource: ts, Endpoint: apiSrv.URL, HTTP: apiSrv.Client()}.Acknowledge(context.Background(), "s1")
	if err == nil || tokenCalls.Load() != 2 || apiCalls.Load() != 2 {
		t.Fatalf("err=%v tokenCalls=%d apiCalls=%d; want error after 2 attempts", err, tokenCalls.Load(), apiCalls.Load())
	}
}
