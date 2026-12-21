package github

import (
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// AppRegistry resolves a GitHub App client for a given installation ID.
// Explicit entries in Apps take precedence, followed by per-installation
// environment variables, and finally Default.
type AppRegistry struct {
	Default   *App
	Apps      map[string]*App
	LookupEnv func(string) string

	mu       sync.Mutex
	resolved map[string]*App
}

// For returns the GitHub App for installationID.
//
// Resolution order:
//  1. Explicit entry in Apps[installationID] (when installationID != "").
//  2. Cached env-backed App resolved earlier for installationID.
//  3. Env credentials AIER_GITHUB_APP_ID_<SUFFIX> and
//     AIER_GITHUB_PRIVATE_KEY_FILE_<SUFFIX>.
//  4. Default.
//
// <SUFFIX> is installationID uppercased with any non-ASCII-alphanumeric rune
// replaced by '_' (for example, "inst-1" becomes "INST_1").
func (r *AppRegistry) For(installationID string) *App {
	if r == nil {
		return nil
	}
	if installationID == "" {
		return r.Default
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if a, ok := r.Apps[installationID]; ok {
		return a
	}
	if a, ok := r.resolved[installationID]; ok {
		return a
	}

	lookup := r.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	suffix := envSuffix(installationID)
	appID := lookup("AIER_GITHUB_APP_ID_" + suffix)
	keyFile := lookup("AIER_GITHUB_PRIVATE_KEY_FILE_" + suffix)
	if appID == "" || keyFile == "" {
		return r.Default
	}
	pem, err := os.ReadFile(keyFile)
	if err != nil {
		return r.Default
	}
	key, err := ParseKey(pem)
	if err != nil {
		return r.Default
	}

	api := "https://api.github.com"
	httpClient := &http.Client{Timeout: 15 * time.Second}
	if r.Default != nil {
		if r.Default.API != "" {
			api = r.Default.API
		}
		if r.Default.HTTP != nil {
			httpClient = r.Default.HTTP
		}
	}
	a := &App{
		ID:             appID,
		Key:            key,
		InstallationID: installationID,
		API:            api,
		HTTP:           httpClient,
	}
	if r.resolved == nil {
		r.resolved = make(map[string]*App)
	}
	r.resolved[installationID] = a
	return a
}

func envSuffix(id string) string {
	var b strings.Builder
	b.Grow(len(id))
	for _, r := range strings.ToUpper(id) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
