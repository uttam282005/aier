package setup

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestBuildManifest(t *testing.T) {
	raw, err := BuildManifest(ManifestConfig{
		AppName:     "my-aier",
		PublicURL:   "https://aier.example.com/",
		CallbackURL: "http://127.0.0.1:8787/setup/github/callback",
	})
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Name               string            `json:"name"`
		URL                string            `json:"url"`
		RedirectURL        string            `json:"redirect_url"`
		Public             bool              `json:"public"`
		HookAttributes     map[string]any    `json:"hook_attributes"`
		DefaultPermissions map[string]string `json:"default_permissions"`
		DefaultEvents      []string          `json:"default_events"`
	}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if m.Name != "my-aier" || m.URL != "https://aier.example.com" || m.Public {
		t.Fatalf("unexpected header: %+v", m)
	}
	if m.HookAttributes["url"] != "https://aier.example.com/webhooks/github" {
		t.Fatalf("unexpected webhook url: %v", m.HookAttributes["url"])
	}
	wantPerms := map[string]string{
		"contents":      "write",
		"pull_requests": "write",
		"checks":        "read",
		"statuses":      "read",
		"actions":       "read",
		"metadata":      "read",
	}
	for k, v := range wantPerms {
		if m.DefaultPermissions[k] != v {
			t.Errorf("permission %s = %q, want %q", k, m.DefaultPermissions[k], v)
		}
	}
	if len(m.DefaultEvents) != 4 {
		t.Fatalf("expected 4 events, got %v", m.DefaultEvents)
	}
}

func TestHandlerCallbackWritesPEMAndEnv(t *testing.T) {
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/app-manifests/test-code/conversions" {
			t.Errorf("unexpected conversion call: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":             123456,
			"slug":           "my-aier",
			"html_url":       "https://github.com/apps/my-aier",
			"pem":            "FAKE-PEM-BODY\n",
			"webhook_secret": "whsec_test_123",
		})
	}))
	defer apiSrv.Close()

	dir := t.TempDir()
	envPath := filepath.Join(dir, ".env")
	if err := os.WriteFile(envPath, []byte("# existing\nAIER_GITHUB_APP_ID=old\nKEEP_ME=yes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan AppCredentials, 1)
	h, err := Handler(ManifestConfig{
		AppName:     "my-aier",
		Org:         "acme",
		PublicURL:   "https://aier.example.com",
		CallbackURL: "http://127.0.0.1:8787/setup/github/callback",
		OutDir:      dir,
		EnvFile:     envPath,
		APIBase:     apiSrv.URL,
		HTTP:        apiSrv.Client(),
	}, done)
	if err != nil {
		t.Fatal(err)
	}

	// Verify GET /setup/github renders org action URL.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/setup/github", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "/organizations/acme/settings/apps/new") {
		t.Fatalf("unexpected setup page: %d %s", rec.Code, rec.Body.String())
	}

	// Verify callback converts code, writes 0600 pem, and updates .env.
	cbRec := httptest.NewRecorder()
	h.ServeHTTP(cbRec, httptest.NewRequest(http.MethodGet, "/setup/github/callback?code=test-code", nil))
	if cbRec.Code != http.StatusOK {
		t.Fatalf("callback status %d: %s", cbRec.Code, cbRec.Body.String())
	}
	creds := <-done
	if creds.AppID != 123456 || creds.InstallURL != "https://github.com/apps/my-aier/installations/new" {
		t.Fatalf("unexpected creds: %+v", creds)
	}
	info, err := os.Stat(creds.PEMPath)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("pem mode = %v, err=%v; want 0600", info.Mode().Perm(), err)
	}
	envBytes, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	envText := string(envBytes)
	for _, want := range []string{
		"# existing",
		"KEEP_ME=yes",
		"AIER_GITHUB_APP_ID=123456",
		"AIER_GITHUB_WEBHOOK_SECRET=whsec_test_123",
		"AIER_GITHUB_PRIVATE_KEY_FILE=" + creds.PEMPath,
	} {
		if !strings.Contains(envText, want) {
			t.Errorf(".env missing %q:\n%s", want, envText)
		}
	}
}
