package linear

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultOAuthEndpoint is Linear's OAuth 2.0 token endpoint.
	DefaultOAuthEndpoint = "https://api.linear.app/oauth/token"
	// DefaultOAuthScopes are the default app-actor scopes for client_credentials.
	DefaultOAuthScopes = "read write app:assignable app:mentionable"
	tokenRefreshSkew   = 5 * time.Minute
)

// TokenSource supplies OAuth bearer tokens for Linear API calls.
type TokenSource interface {
	Token(ctx context.Context) (string, error)
}

type staticToken string

func (t staticToken) Token(context.Context) (string, error) { return string(t), nil }

// StaticToken wraps a fixed access token as a TokenSource.
func StaticToken(tok string) TokenSource { return staticToken(tok) }

// OAuthTokenSource fetches and caches Linear OAuth access tokens using either
// client_credentials or refresh_token (when RefreshToken is set).
type OAuthTokenSource struct {
	ClientID     string
	ClientSecret string
	RefreshToken string           // optional; selects grant_type=refresh_token
	Scopes       string           // optional; defaults to DefaultOAuthScopes for client_credentials
	Endpoint     string           // optional; defaults to DefaultOAuthEndpoint
	HTTP         *http.Client     // optional; defaults to a 10s-timeout client
	Now          func() time.Time // optional; defaults to time.Now

	mu           sync.Mutex
	accessToken  string
	refreshToken string
	refreshAt    time.Time
}

// Token returns a cached access token when still valid, otherwise fetches a new one.
func (s *OAuthTokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := time.Now()
	if s.Now != nil {
		now = s.Now()
	}
	if s.accessToken != "" && now.Before(s.refreshAt) {
		return s.accessToken, nil
	}
	return s.fetchLocked(ctx, now)
}

// Invalidate clears the cached access token so the next Token call refreshes it.
func (s *OAuthTokenSource) Invalidate() {
	s.mu.Lock()
	s.accessToken = ""
	s.refreshAt = time.Time{}
	s.mu.Unlock()
}

func (s *OAuthTokenSource) fetchLocked(ctx context.Context, now time.Time) (string, error) {
	if s.ClientID == "" || s.ClientSecret == "" {
		return "", errors.New("Linear OAuth requires client ID and client secret")
	}
	form := url.Values{
		"client_id":     {s.ClientID},
		"client_secret": {s.ClientSecret},
	}
	rt := s.refreshToken
	if rt == "" {
		rt = s.RefreshToken
	}
	if rt != "" {
		form.Set("grant_type", "refresh_token")
		form.Set("refresh_token", rt)
	} else {
		scopes := s.Scopes
		if scopes == "" {
			scopes = DefaultOAuthScopes
		}
		form.Set("grant_type", "client_credentials")
		form.Set("scope", scopes)
	}

	endpoint := s.Endpoint
	if endpoint == "" {
		endpoint = DefaultOAuthEndpoint
	}
	httpClient := s.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("build Linear OAuth token request")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request Linear OAuth token: %w", redactURLErr(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", errors.New("read Linear OAuth token response")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("Linear OAuth token endpoint returned %s", resp.Status)
	}

	var out struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return "", errors.New("decode Linear OAuth token response")
	}
	if out.AccessToken == "" {
		return "", errors.New("Linear OAuth response contained no access_token")
	}

	s.accessToken = out.AccessToken
	if out.RefreshToken != "" {
		s.refreshToken = out.RefreshToken
	}
	if out.ExpiresIn > 0 {
		s.refreshAt = now.Add(time.Duration(out.ExpiresIn)*time.Second - tokenRefreshSkew)
	} else {
		s.refreshAt = time.Time{}
	}
	return s.accessToken, nil
}

func redactURLErr(err error) error {
	if ue, ok := errors.AsType[*url.Error](err); ok {
		return ue.Err
	}
	return err
}
