package linear

import (
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const defaultGraphQLEndpoint = "https://api.linear.app/graphql"

// ClientRegistry resolves a Linear Client for a given connection ID.
// Explicit entries in Clients take precedence, followed by per-connection
// environment variables, and finally Default.
type ClientRegistry struct {
	Default   Client
	Clients   map[string]Client
	LookupEnv func(string) string

	mu       sync.Mutex
	resolved map[string]Client
}

// For returns the Linear Client for connectionID.
//
// Resolution order:
//  1. Explicit entry in Clients[connectionID] (when connectionID != "").
//  2. Cached env-backed client resolved earlier for connectionID.
//  3. Env OAuth credentials AIER_LINEAR_CLIENT_ID_<SUFFIX> and
//     AIER_LINEAR_CLIENT_SECRET_<SUFFIX> (with optional
//     AIER_LINEAR_REFRESH_TOKEN_<SUFFIX> and AIER_LINEAR_SCOPES_<SUFFIX>).
//  4. Env static token AIER_LINEAR_TOKEN_<SUFFIX>.
//  5. Default.
//
// <SUFFIX> is connectionID uppercased with any non-ASCII-alphanumeric rune
// replaced by '_' (for example, "conn-1" becomes "CONN_1").
func (r *ClientRegistry) For(connectionID string) Client {
	if r == nil {
		return Client{}
	}
	if connectionID == "" {
		return r.Default
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if c, ok := r.Clients[connectionID]; ok {
		return c
	}
	if c, ok := r.resolved[connectionID]; ok {
		return c
	}

	lookup := r.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	suffix := envSuffix(connectionID)

	endpoint := r.Default.Endpoint
	if endpoint == "" {
		endpoint = defaultGraphQLEndpoint
	}
	httpClient := r.Default.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 10 * time.Second}
	}

	var c Client
	var ok bool

	clientID := lookup("AIER_LINEAR_CLIENT_ID_" + suffix)
	clientSecret := lookup("AIER_LINEAR_CLIENT_SECRET_" + suffix)
	if clientID != "" && clientSecret != "" {
		c = Client{
			TokenSource: &OAuthTokenSource{
				ClientID:     clientID,
				ClientSecret: clientSecret,
				RefreshToken: lookup("AIER_LINEAR_REFRESH_TOKEN_" + suffix),
				Scopes:       lookup("AIER_LINEAR_SCOPES_" + suffix),
				HTTP:         httpClient,
			},
			Endpoint: endpoint,
			HTTP:     httpClient,
		}
		ok = true
	} else if token := lookup("AIER_LINEAR_TOKEN_" + suffix); token != "" {
		c = Client{
			Token:    token,
			Endpoint: endpoint,
			HTTP:     httpClient,
		}
		ok = true
	}

	if !ok {
		return r.Default
	}
	if r.resolved == nil {
		r.resolved = make(map[string]Client)
	}
	r.resolved[connectionID] = c
	return c
}

func envSuffix(connectionID string) string {
	var b strings.Builder
	b.Grow(len(connectionID))
	for _, r := range strings.ToUpper(connectionID) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	return b.String()
}
