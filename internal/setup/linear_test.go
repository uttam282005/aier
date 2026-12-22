package setup

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinearHandlerOAuthFlow(t *testing.T) {
	tokSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]string{
			"access_token":  "lin_access_1",
			"refresh_token": "lin_refresh_1",
		})
	}))
	defer tokSrv.Close()

	gqlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{
				"viewer": map[string]any{
					"organization": map[string]string{"id": "org-123", "name": "Acme"},
				},
			},
		})
	}))
	defer gqlSrv.Close()

	envPath := filepath.Join(t.TempDir(), ".env")
	done := make(chan LinearResult, 1)
	h := LinearHandler(LinearConfig{
		PublicURL:   "https://aier.example.com",
		CallbackURL: "http://127.0.0.1:8788/setup/linear/callback",
		EnvFile:     envPath,
		AuthBase:    "https://linear.example",
		TokenURL:    tokSrv.URL,
		GraphQLURL:  gqlSrv.URL,
		HTTP:        tokSrv.Client(),
	}, done)

	// 1. Setup page renders callback + webhook instructions.
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/setup/linear", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "https://aier.example.com/webhooks/linear") {
		t.Fatalf("unexpected setup page: %d %s", rec.Code, rec.Body.String())
	}

	// 2. POST /setup/linear/start redirects to authorize with state and actor=app.
	form := url.Values{"client_id": {"cid"}, "client_secret": {"csec"}}
	startReq := httptest.NewRequest(http.MethodPost, "/setup/linear/start", strings.NewReader(form.Encode()))
	startReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	startRec := httptest.NewRecorder()
	h.ServeHTTP(startRec, startReq)
	if startRec.Code != http.StatusFound {
		t.Fatalf("start status = %d, want 302", startRec.Code)
	}
	loc, err := url.Parse(startRec.Header().Get("Location"))
	if err != nil || loc.Query().Get("actor") != "app" || loc.Query().Get("state") == "" {
		t.Fatalf("unexpected redirect: %v", startRec.Header().Get("Location"))
	}
	state := loc.Query().Get("state")

	// 3. Callback with wrong state is rejected.
	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/setup/linear/callback?code=c&state=wrong", nil))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("bad state status = %d, want 400", badRec.Code)
	}

	// 4. Valid callback exchanges token, fetches org, writes .env.
	cbRec := httptest.NewRecorder()
	h.ServeHTTP(cbRec, httptest.NewRequest(http.MethodGet, "/setup/linear/callback?code=c&state="+state, nil))
	if cbRec.Code != http.StatusOK {
		t.Fatalf("callback status = %d: %s", cbRec.Code, cbRec.Body.String())
	}
	res := <-done
	if res.OrgID != "org-123" || res.OrgName != "Acme" || res.RefreshToken != "lin_refresh_1" {
		t.Fatalf("unexpected result: %+v", res)
	}
	data, err := os.ReadFile(envPath)
	if err != nil {
		t.Fatal(err)
	}
	txt := string(data)
	for _, want := range []string{"AIER_LINEAR_CLIENT_ID=cid", "AIER_LINEAR_CLIENT_SECRET=csec", "AIER_LINEAR_REFRESH_TOKEN=lin_refresh_1"} {
		if !strings.Contains(txt, want) {
			t.Errorf(".env missing %q:\n%s", want, txt)
		}
	}
}
