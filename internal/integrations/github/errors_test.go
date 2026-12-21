package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/integrations/github"
)

func TestRevokedDetectionOnTokenEndpoint(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name        string
		status      int
		message     string
		wantRevoked bool
	}{
		{"401 bad credentials", http.StatusUnauthorized, "Bad credentials", true},
		{"403 suspended installation", http.StatusForbidden, "This installation has been suspended", true},
		{"403 revoked", http.StatusForbidden, "Integration revoked", true},
		{"403 plain forbidden on token", http.StatusForbidden, "Forbidden", true},
		{"404 uninstalled installation", http.StatusNotFound, "Not Found", true},
		{"422 validation error", http.StatusUnprocessableEntity, "Validation Failed", false},
		{"500 internal error", http.StatusInternalServerError, "Internal Server Error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": tc.message})
			}))
			defer srv.Close()

			app := &github.App{ID: "12", Key: key, InstallationID: "77", API: srv.URL, HTTP: srv.Client()}
			_, err := app.Token(context.Background())
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := github.IsRevoked(err); got != tc.wantRevoked {
				t.Fatalf("IsRevoked(%v) = %t, want %t", err, got, tc.wantRevoked)
			}
			if strings.Contains(err.Error(), "BEGIN") {
				t.Fatalf("error leaked private key material: %v", err)
			}
		})
	}
}

func TestRevokedDetectionOnRESTEndpoint(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const secretToken = "ghs_super_secret_inst_token"
	for _, tc := range []struct {
		name        string
		status      int
		message     string
		wantRevoked bool
	}{
		{"401 bad credentials", http.StatusUnauthorized, "Bad credentials", true},
		{"403 suspended", http.StatusForbidden, "Repository access suspended", true},
		{"403 revoked", http.StatusForbidden, "Token has been revoked", true},
		{"403 plain forbidden", http.StatusForbidden, "Resource not accessible by integration", false},
		{"404 missing repo", http.StatusNotFound, "Not Found", false},
		{"422 validation error", http.StatusUnprocessableEntity, "Validation Failed", false},
		{"500 internal error", http.StatusInternalServerError, "Server Error", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/app/installations/77/access_tokens" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"token":      secretToken,
						"expires_at": time.Now().Add(time.Hour),
					})
					return
				}
				w.WriteHeader(tc.status)
				_ = json.NewEncoder(w).Encode(map[string]string{"message": tc.message})
			}))
			defer srv.Close()

			app := &github.App{ID: "12", Key: key, InstallationID: "77", API: srv.URL, HTTP: srv.Client()}
			_, err := app.DefaultBranch(context.Background(), "owner/repo")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if got := github.IsRevoked(err); got != tc.wantRevoked {
				t.Fatalf("IsRevoked(%v) = %t, want %t", err, got, tc.wantRevoked)
			}
			if strings.Contains(err.Error(), secretToken) {
				t.Fatalf("error leaked installation token: %v", err)
			}
		})
	}
}

func TestRateLimitRetryAfter(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/app/installations/77/access_tokens" {
			_ = json.NewEncoder(w).Encode(map[string]any{"token": "tok", "expires_at": time.Now().Add(time.Hour)})
			return
		}
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": "rate limit exceeded"})
	}))
	defer srv.Close()

	app := &github.App{ID: "12", Key: key, InstallationID: "77", API: srv.URL, HTTP: srv.Client()}
	_, err = app.DefaultBranch(context.Background(), "owner/repo")
	var rl interface{ RetryAfter() time.Duration }
	if !errors.As(err, &rl) || rl.RetryAfter() != 30*time.Second {
		t.Fatalf("expected RetryAfter=30s, got err=%v", err)
	}
}
