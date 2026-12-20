package github_test

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uttam282005/aier/internal/integrations/github"
)

// fakeGitHub checks the App JWT on the token endpoint and the installation
// token everywhere else.
func fakeGitHub(t *testing.T, key *rsa.PrivateKey, routes map[string]string) (*github.App, *atomic.Int32) {
	t.Helper()
	var tokens atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		route := r.Method + " " + r.URL.Path
		if route == "POST /app/installations/77/access_tokens" {
			parts := strings.Split(auth, ".")
			sig, _ := base64.RawURLEncoding.DecodeString(parts[len(parts)-1])
			sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
			if len(parts) != 3 || rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig) != nil || !strings.Contains(string(claims), `"iss":"12"`) {
				http.Error(w, `{"message":"bad jwt"}`, http.StatusUnauthorized)
				return
			}
			tokens.Add(1)
			json.NewEncoder(w).Encode(map[string]any{"token": "inst-token", "expires_at": time.Now().Add(time.Hour)})
			return
		}
		if auth != "inst-token" {
			http.Error(w, `{"message":"bad token"}`, http.StatusUnauthorized)
			return
		}
		if r.URL.RawQuery != "" {
			route += "?" + r.URL.RawQuery
		}
		body, ok := routes[route]
		if !ok {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return &github.App{ID: "12", Key: key, InstallationID: "77", API: srv.URL, HTTP: srv.Client()}, &tokens
}

func TestApp(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	open := `{"number":3,"node_id":"PR_3","html_url":"https://github.com/o/r/pull/3","state":"open","merged_at":null,
		"merge_commit_sha":"test-merge","auto_merge":null,"mergeable_state":"behind","head":{"sha":"abc"}}`
	merged := `{"number":3,"node_id":"PR_3","state":"closed","merged_at":"2026-12-18T00:00:00Z",
		"merge_commit_sha":"m1","auto_merge":{"merge_method":"squash"},"head":{"sha":"abc"}}`
	app, tokens := fakeGitHub(t, key, map[string]string{
		"GET /repos/o/r/pulls?head=o%3Aaier%2FAIR-2&state=all": "[" + open + "]",
		"GET /repos/o/r/pulls?head=o%3Anone&state=all":         "[]",
		"GET /repos/o/r/pulls/3":                               merged,
		"PUT /repos/o/r/pulls/3/update-branch":                 `{"message":"Updating pull request branch.","sha":"updated-sha"}`,
		"POST /graphql":                                        `{"errors":[{"message":"Pull request is in clean status"}]}`,
	})

	pr, found, err := app.FindPullRequest(ctx, "o/r", "aier/AIR-2")
	if err != nil || !found || pr.NodeID != "PR_3" || pr.HeadSHA != "abc" || pr.Merged || pr.MergeSHA != "" || pr.MergeableState != "behind" {
		t.Fatalf("find open PR: %+v %t %v (an unmerged PR must not report GitHub's test merge SHA)", pr, found, err)
	}
	if sha, err := app.UpdateBranch(ctx, "o/r", 3, "abc"); err != nil || sha != "updated-sha" {
		t.Fatalf("UpdateBranch: sha=%q err=%v", sha, err)
	}
	if _, found, err := app.FindPullRequest(ctx, "o/r", "none"); err != nil || found {
		t.Fatalf("missing PR: found=%t err=%v", found, err)
	}
	pr, err = app.GetPullRequest(ctx, "o/r", 3)
	if err != nil || !pr.Merged || pr.MergeSHA != "m1" || !pr.AutoMerge {
		t.Fatalf("merged PR: %+v %v", pr, err)
	}
	if n := tokens.Load(); n != 1 {
		t.Fatalf("%d installation tokens minted; the first should be reused", n)
	}
	if err := app.EnableAutoMerge(ctx, "PR_3", "abc"); !errors.Is(err, github.ErrNothingToWaitFor) {
		t.Fatalf("auto-merge on a PR that can merge now: %v", err)
	}

	stranger, _ := rsa.GenerateKey(rand.Reader, 2048)
	if _, err := (&github.App{ID: "12", Key: stranger, InstallationID: "77", API: app.API, HTTP: app.HTTP}).Token(ctx); err == nil {
		t.Fatal("token minted with the wrong private key")
	}
}

func TestParseKey(t *testing.T) {
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	pkcs8, _ := x509.MarshalPKCS8PrivateKey(key)
	for name, block := range map[string]*pem.Block{
		"PKCS#1, as GitHub issues it": {Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)},
		"PKCS#8":                      {Type: "PRIVATE KEY", Bytes: pkcs8},
	} {
		if got, err := github.ParseKey(pem.EncodeToMemory(block)); err != nil || !got.Equal(key) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := github.ParseKey([]byte("not a key")); err == nil {
		t.Error("accepted a non-PEM key")
	}
}

func TestVerify(t *testing.T) {
	secret, body := []byte("s3cret"), []byte(`{"action":"closed"}`)
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	valid := "sha256=" + hex.EncodeToString(mac.Sum(nil))
	for name, tc := range map[string]struct {
		secret []byte
		body   []byte
		header string
		ok     bool
	}{
		"valid":         {secret, body, valid, true},
		"tampered body": {secret, []byte(`{"action":"opened"}`), valid, false},
		"wrong secret":  {[]byte("other"), body, valid, false},
		"empty secret":  {nil, body, "sha256=" + hex.EncodeToString(hmac.New(sha256.New, nil).Sum(nil)), false},
		"no prefix":     {secret, body, strings.TrimPrefix(valid, "sha256="), false},
		"malformed":     {secret, body, "sha256=zz", false},
	} {
		err := github.Verify(tc.secret, tc.body, tc.header)
		if tc.ok != (err == nil) || (err != nil && !errors.Is(err, github.ErrBadSignature)) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestParseMergedPullRequest(t *testing.T) {
	event := func(action string, merged bool) []byte {
		return []byte(`{"action":"` + action + `","pull_request":{"number":3,"merged":` + strconv.FormatBool(merged) +
			`,"merge_commit_sha":"m1"},"repository":{"full_name":"o/r"},"installation":{"id":194558081}}`)
	}
	m, ok, err := github.ParseMergedPullRequest(event("closed", true))
	if err != nil || !ok || m != (github.MergedPullRequest{InstallationID: "194558081", Repository: "o/r", Number: 3, MergeSHA: "m1"}) {
		t.Fatalf("merged: %+v %t %v", m, ok, err)
	}
	for _, raw := range [][]byte{event("closed", false), event("opened", false), event("synchronize", false)} {
		if _, ok, err := github.ParseMergedPullRequest(raw); ok || err != nil {
			t.Errorf("%s: ok=%t err=%v, want ignored", raw, ok, err)
		}
	}
}
