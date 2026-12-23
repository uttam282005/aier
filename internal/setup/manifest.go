// Package setup implements local self-hosting helpers such as the GitHub App
// Manifest creation flow.
package setup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ManifestConfig configures the GitHub App created via the manifest flow.
type ManifestConfig struct {
	AppName     string // optional; defaults to "aier-<random>"
	Org         string // optional GitHub org slug; empty creates under user account
	PublicURL   string // base public HTTPS URL (e.g. https://aier.example.com)
	CallbackURL string // local redirect_url receiving ?code=...
	OutDir      string // directory where github-app.pem is written (mode 0600)
	EnvFile     string // optional .env file updated with the resulting AIER_GITHUB_* keys
	APIBase     string // defaults to https://api.github.com (overridable in tests)
	WebBase     string // defaults to https://github.com (overridable in tests)
	HTTP        *http.Client
}

// AppCredentials holds the non-sensitive summary plus paths written during conversion.
type AppCredentials struct {
	AppID         int64  `json:"id"`
	Slug          string `json:"slug"`
	HTMLURL       string `json:"html_url"`
	PEMPath       string
	WebhookSecret string
	InstallURL    string
}

// BuildManifest returns the JSON manifest payload required by GitHub's App
// Manifest flow, pre-filled with aier's least-privilege permissions and events.
func BuildManifest(cfg ManifestConfig) ([]byte, error) {
	name := strings.TrimSpace(cfg.AppName)
	if name == "" {
		var b [3]byte
		_, _ = rand.Read(b[:])
		name = "aier-" + hex.EncodeToString(b[:])
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if base == "" {
		base = "https://example.com"
	}
	m := map[string]any{
		"name":         name,
		"url":          base,
		"redirect_url": cfg.CallbackURL,
		"public":       false,
		"hook_attributes": map[string]any{
			"url":    base + "/webhooks/github",
			"active": true,
		},
		"default_permissions": map[string]string{
			"contents":      "write",
			"pull_requests": "write",
			"checks":        "read",
			"statuses":      "read",
			"actions":       "read",
			"metadata":      "read",
		},
		"default_events": []string{
			"pull_request",
			"check_run",
			"pull_request_review",
			"pull_request_review_comment",
			"issue_comment",
		},
	}
	return json.Marshal(m)
}

func manifestPostURL(cfg ManifestConfig) string {
	web := strings.TrimRight(cfg.WebBase, "/")
	if web == "" {
		web = "https://github.com"
	}
	if org := strings.TrimSpace(cfg.Org); org != "" {
		return web + "/organizations/" + url.PathEscape(org) + "/settings/apps/new"
	}
	return web + "/settings/apps/new"
}

// Handler returns the HTTP handler serving GET /setup/github and
// GET /setup/github/callback. When conversion succeeds, done receives the
// created AppCredentials.
func Handler(cfg ManifestConfig, done chan<- AppCredentials) (http.Handler, error) {
	manifestJSON, err := BuildManifest(cfg)
	if err != nil {
		return nil, err
	}
	postURL := manifestPostURL(cfg)
	apiBase := strings.TrimRight(cfg.APIBase, "/")
	if apiBase == "" {
		apiBase = "https://api.github.com"
	}
	httpClient := cfg.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /setup/github", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Create aier GitHub App</title>
<style>body{font-family:system-ui,sans-serif;max-width:600px;margin:4rem auto;padding:0 1rem;line-height:1.5}
button{background:#1f2328;color:#fff;border:0;border-radius:6px;padding:.7rem 1.2rem;font-size:1rem;cursor:pointer}
code{background:#f6f8fa;padding:.15rem .35rem;border-radius:4px}</style></head>
<body><h1>Create your <code>aier</code> GitHub App</h1>
<p>This sends a pre-filled manifest to GitHub with <code>contents:write</code>, <code>pull_requests:write</code>,
<code>checks:read</code>, <code>statuses:read</code>, <code>actions:read</code>, <code>metadata:read</code>,
and all 4 required webhook events.</p>
<form action="%s" method="post">
  <input type="hidden" name="manifest" value="%s">
  <button type="submit">Create GitHub App</button>
</form></body></html>`, html.EscapeString(postURL), html.EscapeString(string(manifestJSON)))
	})

	mux.HandleFunc("GET /setup/github/callback", func(w http.ResponseWriter, r *http.Request) {
		code := r.URL.Query().Get("code")
		if code == "" {
			http.Error(w, "missing code query parameter", http.StatusBadRequest)
			return
		}
		creds, err := convertManifestCode(r.Context(), httpClient, apiBase, code, cfg.OutDir, cfg.EnvFile)
		if err != nil {
			http.Error(w, "manifest conversion failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>aier GitHub App Created</title>
<style>body{font-family:system-ui,sans-serif;max-width:640px;margin:4rem auto;padding:0 1rem;line-height:1.5}
code{background:#f6f8fa;padding:.15rem .35rem;border-radius:4px}</style></head>
<body><h1>GitHub App created!</h1>
<p>App ID: <code>%d</code></p>
<p>Private key written (mode <code>0600</code>) to: <code>%s</code></p>
<p>Next step: <a href="%s">install the App on your target repository/repositories</a>, then copy the numeric
installation ID from the URL into <code>AIER_GITHUB_INSTALLATION_ID</code>.</p>
<p>You can close this tab and return to your terminal.</p></body></html>`,
			creds.AppID, html.EscapeString(creds.PEMPath), html.EscapeString(creds.InstallURL))
		if done != nil {
			select {
			case done <- creds:
			default:
			}
		}
	})
	return mux, nil
}

func convertManifestCode(ctx context.Context, client *http.Client, apiBase, code, outDir, envFile string) (AppCredentials, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, apiBase+"/app-manifests/"+url.PathEscape(code)+"/conversions", nil)
	if err != nil {
		return AppCredentials{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := client.Do(req)
	if err != nil {
		return AppCredentials{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return AppCredentials{}, err
	}
	if resp.StatusCode/100 != 2 {
		return AppCredentials{}, fmt.Errorf("GitHub returned %s", resp.Status)
	}
	var out struct {
		ID            int64  `json:"id"`
		Slug          string `json:"slug"`
		HTMLURL       string `json:"html_url"`
		PEM           string `json:"pem"`
		WebhookSecret string `json:"webhook_secret"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return AppCredentials{}, err
	}
	if out.ID == 0 || out.PEM == "" {
		return AppCredentials{}, errors.New("GitHub response missing app id or private key")
	}
	if outDir == "" {
		outDir = "."
	}
	if err := os.MkdirAll(outDir, 0o700); err != nil {
		return AppCredentials{}, err
	}
	pemPath := filepath.Join(outDir, "github-app.pem")
	if err := os.WriteFile(pemPath, []byte(out.PEM), 0o600); err != nil {
		return AppCredentials{}, err
	}
	absPEM, err := filepath.Abs(pemPath)
	if err == nil {
		pemPath = absPEM
	}
	if envFile != "" {
		updates := map[string]string{
			"AIER_GITHUB_APP_ID":           strconv.FormatInt(out.ID, 10),
			"AIER_GITHUB_PRIVATE_KEY_FILE": pemPath,
		}
		if out.WebhookSecret != "" {
			updates["AIER_GITHUB_WEBHOOK_SECRET"] = out.WebhookSecret
		}
		if err := UpsertEnvFile(envFile, updates); err != nil {
			return AppCredentials{}, err
		}
	}
	installURL := strings.TrimRight(out.HTMLURL, "/") + "/installations/new"
	return AppCredentials{
		AppID:         out.ID,
		Slug:          out.Slug,
		HTMLURL:       out.HTMLURL,
		PEMPath:       pemPath,
		WebhookSecret: out.WebhookSecret,
		InstallURL:    installURL,
	}, nil
}

// UpsertEnvFile updates or appends key=value pairs in path while preserving
// existing comments and unrelated keys. It writes with mode 0600.
func UpsertEnvFile(path string, updates map[string]string) error {
	var lines []string
	if data, err := os.ReadFile(path); err == nil {
		lines = strings.Split(string(data), "\n")
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	seen := make(map[string]bool, len(updates))
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		key, _, ok := strings.Cut(strings.TrimPrefix(trimmed, "export "), "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		if val, found := updates[key]; found {
			prefix := ""
			if strings.HasPrefix(trimmed, "export ") {
				prefix = "export "
			}
			lines[i] = prefix + key + "=" + val
			seen[key] = true
		}
	}
	// Remove trailing blank line before appending new keys.
	for len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	for _, key := range []string{"AIER_GITHUB_APP_ID", "AIER_GITHUB_PRIVATE_KEY_FILE", "AIER_GITHUB_WEBHOOK_SECRET"} {
		if val, ok := updates[key]; ok && !seen[key] {
			lines = append(lines, key+"="+val)
			seen[key] = true
		}
	}
	for key, val := range updates {
		if !seen[key] {
			lines = append(lines, key+"="+val)
		}
	}
	content := strings.Join(lines, "\n") + "\n"
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// RunManifestServer starts a localhost-only server for the GitHub App Manifest
// flow, prints the setup URL, waits until conversion completes or ctx ends,
// and shuts down cleanly.
func RunManifestServer(ctx context.Context, listenAddr string, cfg ManifestConfig) (AppCredentials, error) {
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8787"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return AppCredentials{}, err
	}
	cfg.CallbackURL = "http://" + ln.Addr().String() + "/setup/github/callback"
	done := make(chan AppCredentials, 1)
	h, err := Handler(cfg, done)
	if err != nil {
		ln.Close()
		return AppCredentials{}, err
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	fmt.Printf("Open http://%s/setup/github in your browser to create the GitHub App.\n", ln.Addr().String())

	var creds AppCredentials
	select {
	case creds = <-done:
	case err = <-errc:
		return AppCredentials{}, err
	case <-ctx.Done():
		_ = srv.Close()
		return AppCredentials{}, ctx.Err()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	return creds, nil
}
