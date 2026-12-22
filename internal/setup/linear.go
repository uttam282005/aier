package setup

import (
	"bytes"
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
	"strings"
	"sync"
	"time"
)

// LinearConfig configures the local Linear OAuth installation helper.
type LinearConfig struct {
	PublicURL   string // base public HTTPS URL (e.g. https://aier.example.com)
	CallbackURL string // local redirect_url receiving ?code=...&state=...
	EnvFile     string // optional .env file updated with AIER_LINEAR_* keys
	AuthBase    string // defaults to https://linear.app
	TokenURL    string // defaults to https://api.linear.app/oauth/token
	GraphQLURL  string // defaults to https://api.linear.app/graphql
	HTTP        *http.Client
}

// LinearResult holds the exchanged OAuth credentials and discovered workspace org ID.
type LinearResult struct {
	ClientID     string
	ClientSecret string
	AccessToken  string
	RefreshToken string
	OrgID        string
	OrgName      string
}

type linearPending struct {
	clientID     string
	clientSecret string
	state        string
}

// LinearHandler returns an HTTP handler serving:
//   - GET  /setup/linear          (guided setup page)
//   - POST /setup/linear/start    (redirects to Linear OAuth authorize)
//   - GET  /setup/linear/callback (exchanges code, queries viewer org, updates .env)
func LinearHandler(cfg LinearConfig, done chan<- LinearResult) http.Handler {
	authBase := strings.TrimRight(cfg.AuthBase, "/")
	if authBase == "" {
		authBase = "https://linear.app"
	}
	tokenURL := cfg.TokenURL
	if tokenURL == "" {
		tokenURL = "https://api.linear.app/oauth/token"
	}
	graphqlURL := cfg.GraphQLURL
	if graphqlURL == "" {
		graphqlURL = "https://api.linear.app/graphql"
	}
	httpClient := cfg.HTTP
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 15 * time.Second}
	}
	pub := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	if pub == "" {
		pub = "https://example.com"
	}

	var mu sync.Mutex
	var pending linearPending

	mux := http.NewServeMux()
	mux.HandleFunc("GET /setup/linear", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Connect Linear to aier</title>
<style>body{font-family:system-ui,sans-serif;max-width:640px;margin:4rem auto;padding:0 1rem;line-height:1.5}
label{display:block;margin-top:.8rem;font-weight:600}
input{width:100%%;padding:.45rem;margin-top:.2rem;box-sizing:border-box}
button{margin-top:1rem;background:#5e6ad2;color:#fff;border:0;border-radius:6px;padding:.7rem 1.2rem;font-size:1rem;cursor:pointer}
code{background:#f6f8fa;padding:.15rem .35rem;border-radius:4px}</style></head>
<body><h1>Connect Linear to <code>aier</code></h1>
<ol>
  <li>In Linear go to <strong>Settings &rarr; API &rarr; OAuth Applications &rarr; New</strong>.</li>
  <li>Set Redirect URL to: <code>%s</code></li>
  <li>Enable webhooks and set Webhook URL to: <code>%s/webhooks/linear</code></li>
  <li>Select event: <strong>Agent Session events</strong>.</li>
</ol>
<form action="/setup/linear/start" method="post">
  <label>Client ID <input name="client_id" required></label>
  <label>Client Secret <input name="client_secret" type="password" required></label>
  <button type="submit">Authorize with Linear</button>
</form></body></html>`, html.EscapeString(cfg.CallbackURL), html.EscapeString(pub))
	})

	mux.HandleFunc("POST /setup/linear/start", func(w http.ResponseWriter, r *http.Request) {
		clientID := strings.TrimSpace(r.FormValue("client_id"))
		clientSecret := strings.TrimSpace(r.FormValue("client_secret"))
		if clientID == "" || clientSecret == "" {
			http.Error(w, "client_id and client_secret are required", http.StatusBadRequest)
			return
		}
		var b [16]byte
		_, _ = rand.Read(b[:])
		state := hex.EncodeToString(b[:])

		mu.Lock()
		pending = linearPending{clientID: clientID, clientSecret: clientSecret, state: state}
		mu.Unlock()

		q := url.Values{
			"client_id":     {clientID},
			"redirect_uri":  {cfg.CallbackURL},
			"response_type": {"code"},
			"scope":         {"read,write,app:assignable,app:mentionable"},
			"actor":         {"app"},
			"state":         {state},
		}
		http.Redirect(w, r, authBase+"/oauth/authorize?"+q.Encode(), http.StatusFound)
	})

	mux.HandleFunc("GET /setup/linear/callback", func(w http.ResponseWriter, r *http.Request) {
		code := r.URL.Query().Get("code")
		state := r.URL.Query().Get("state")
		mu.Lock()
		p := pending
		mu.Unlock()
		if code == "" || state == "" || p.state == "" || state != p.state {
			http.Error(w, "invalid OAuth callback state or missing code", http.StatusBadRequest)
			return
		}
		res, err := exchangeLinearCode(r.Context(), httpClient, tokenURL, graphqlURL, cfg.CallbackURL, p.clientID, p.clientSecret, code)
		if err != nil {
			http.Error(w, "Linear OAuth exchange failed: "+err.Error(), http.StatusBadGateway)
			return
		}
		if cfg.EnvFile != "" {
			updates := map[string]string{
				"AIER_LINEAR_CLIENT_ID":     res.ClientID,
				"AIER_LINEAR_CLIENT_SECRET": res.ClientSecret,
			}
			if res.RefreshToken != "" {
				updates["AIER_LINEAR_REFRESH_TOKEN"] = res.RefreshToken
			}
			if err := UpsertEnvFile(cfg.EnvFile, updates); err != nil {
				http.Error(w, "failed updating env file: "+err.Error(), http.StatusInternalServerError)
				return
			}
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><title>Linear Connected</title>
<style>body{font-family:system-ui,sans-serif;max-width:640px;margin:4rem auto;padding:0 1rem;line-height:1.5}
code{background:#f6f8fa;padding:.15rem .35rem;border-radius:4px}</style></head>
<body><h1>Linear connected!</h1>
<p>Workspace: <strong>%s</strong> (<code>%s</code>)</p>
<p>Next step: run <code>aier setup-linear %s &lt;project-id&gt;</code> (or restart with the updated <code>.env</code>).</p>
<p>You can close this tab and return to your terminal.</p></body></html>`,
			html.EscapeString(res.OrgName), html.EscapeString(res.OrgID), html.EscapeString(res.OrgID))
		if done != nil {
			select {
			case done <- res:
			default:
			}
		}
	})

	return mux
}

func exchangeLinearCode(ctx context.Context, client *http.Client, tokenURL, graphqlURL, redirectURI, clientID, clientSecret, code string) (LinearResult, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {redirectURI},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return LinearResult{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return LinearResult{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return LinearResult{}, err
	}
	if resp.StatusCode/100 != 2 {
		return LinearResult{}, fmt.Errorf("token endpoint returned %s", resp.Status)
	}
	var tok struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil {
		return LinearResult{}, err
	}
	if tok.AccessToken == "" {
		return LinearResult{}, errors.New("token response missing access_token")
	}

	orgID, orgName := fetchLinearOrg(ctx, client, graphqlURL, tok.AccessToken)
	return LinearResult{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		AccessToken:  tok.AccessToken,
		RefreshToken: tok.RefreshToken,
		OrgID:        orgID,
		OrgName:      orgName,
	}, nil
}

func fetchLinearOrg(ctx context.Context, client *http.Client, graphqlURL, token string) (id, name string) {
	body, _ := json.Marshal(map[string]any{"query": `query { viewer { organization { id name } } }`})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, graphqlURL, bytes.NewReader(body))
	if err != nil {
		return "", ""
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return "", ""
	}
	defer resp.Body.Close()
	var out struct {
		Data struct {
			Viewer struct {
				Organization struct {
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"organization"`
			} `json:"viewer"`
		} `json:"data"`
	}
	if json.NewDecoder(resp.Body).Decode(&out) == nil {
		return out.Data.Viewer.Organization.ID, out.Data.Viewer.Organization.Name
	}
	return "", ""
}

// RunLinearServer runs the localhost-only Linear OAuth setup helper until
// authorization completes or ctx is cancelled.
func RunLinearServer(ctx context.Context, listenAddr string, cfg LinearConfig) (LinearResult, error) {
	if listenAddr == "" {
		listenAddr = "127.0.0.1:8788"
	}
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		return LinearResult{}, err
	}
	cfg.CallbackURL = "http://" + ln.Addr().String() + "/setup/linear/callback"
	done := make(chan LinearResult, 1)
	srv := &http.Server{Handler: LinearHandler(cfg, done), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	fmt.Printf("Open http://%s/setup/linear in your browser to connect Linear.\n", ln.Addr().String())

	var res LinearResult
	select {
	case res = <-done:
	case err = <-errc:
		return LinearResult{}, err
	case <-ctx.Done():
		_ = srv.Close()
		return LinearResult{}, ctx.Err()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
	return res, nil
}
