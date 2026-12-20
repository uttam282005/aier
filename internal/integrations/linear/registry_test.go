package linear

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
)

func TestClientRegistryExplicitWinsOverEnvAndDefault(t *testing.T) {
	explicit := Client{Token: "explicit-tok", Endpoint: "https://explicit.example/graphql"}
	var lookupCalls atomic.Int32
	reg := &ClientRegistry{
		Default: Client{Token: "default-tok", Endpoint: "https://default.example/graphql"},
		Clients: map[string]Client{"conn-1": explicit},
		LookupEnv: func(key string) string {
			lookupCalls.Add(1)
			if key == "AIER_LINEAR_TOKEN_CONN_1" {
				return "env-tok"
			}
			return ""
		},
	}

	got := reg.For("conn-1")
	if got.Token != explicit.Token || got.Endpoint != explicit.Endpoint {
		t.Fatalf("got %+v, want %+v", got, explicit)
	}
	if lookupCalls.Load() != 0 {
		t.Fatalf("LookupEnv called %d times for explicit client, want 0", lookupCalls.Load())
	}
}

func TestClientRegistryEnvStaticToken(t *testing.T) {
	hc := &http.Client{}
	reg := &ClientRegistry{
		Default: Client{Token: "default-tok", Endpoint: "https://custom.example/graphql", HTTP: hc},
		LookupEnv: func(key string) string {
			if key == "AIER_LINEAR_TOKEN_CONN_1" {
				return "static-conn-1"
			}
			return ""
		},
	}

	got := reg.For("conn-1")
	if got.Token != "static-conn-1" {
		t.Fatalf("got token %q, want %q", got.Token, "static-conn-1")
	}
	if got.TokenSource != nil {
		t.Fatalf("expected nil TokenSource for static token client")
	}
	if got.Endpoint != "https://custom.example/graphql" {
		t.Fatalf("got endpoint %q, want default endpoint", got.Endpoint)
	}
	if got.HTTP != hc {
		t.Fatalf("expected shared Default.HTTP client")
	}
}

func TestClientRegistryEnvOAuthTokenSourceAndCaching(t *testing.T) {
	hc := &http.Client{}
	var lookups atomic.Int32
	env := map[string]string{
		"AIER_LINEAR_CLIENT_ID_ACME_PROD":     "cid",
		"AIER_LINEAR_CLIENT_SECRET_ACME_PROD": "csecret",
		"AIER_LINEAR_REFRESH_TOKEN_ACME_PROD": "rtok",
		"AIER_LINEAR_SCOPES_ACME_PROD":        "read write",
		"AIER_LINEAR_TOKEN_ACME_PROD":         "should-not-win",
	}
	reg := &ClientRegistry{
		Default: Client{Endpoint: "https://custom.example/graphql", HTTP: hc},
		LookupEnv: func(key string) string {
			lookups.Add(1)
			return env[key]
		},
	}

	c1 := reg.For("acme-prod")
	ts1, ok := c1.TokenSource.(*OAuthTokenSource)
	if !ok || ts1 == nil {
		t.Fatalf("expected *OAuthTokenSource, got %T", c1.TokenSource)
	}
	if ts1.ClientID != "cid" || ts1.ClientSecret != "csecret" || ts1.RefreshToken != "rtok" || ts1.Scopes != "read write" {
		t.Fatalf("unexpected OAuthTokenSource fields: %+v", ts1)
	}
	if c1.Endpoint != "https://custom.example/graphql" {
		t.Fatalf("got endpoint %q, want default endpoint", c1.Endpoint)
	}
	if c1.HTTP != hc || ts1.HTTP != hc {
		t.Fatalf("expected shared Default.HTTP on client and token source")
	}
	afterFirst := lookups.Load()

	c2 := reg.For("acme-prod")
	ts2, ok := c2.TokenSource.(*OAuthTokenSource)
	if !ok || ts2 != ts1 {
		t.Fatalf("expected cached *OAuthTokenSource pointer on repeated For call")
	}
	if lookups.Load() != afterFirst {
		t.Fatalf("expected LookupEnv not to be called again for cached client (was %d, now %d)", afterFirst, lookups.Load())
	}
}

func TestClientRegistryFallbackToDefault(t *testing.T) {
	def := Client{Token: "default-tok", Endpoint: "https://default.example/graphql"}
	reg := &ClientRegistry{
		Default:   def,
		LookupEnv: func(string) string { return "" },
	}

	if got := reg.For(""); got.Token != def.Token || got.Endpoint != def.Endpoint {
		t.Fatalf("For(\"\") = %+v, want %+v", got, def)
	}
	if got := reg.For("unknown-conn"); got.Token != def.Token || got.Endpoint != def.Endpoint {
		t.Fatalf("For(\"unknown-conn\") = %+v, want %+v", got, def)
	}
}

func TestClientRegistryDefaultsWhenDefaultEmpty(t *testing.T) {
	reg := &ClientRegistry{
		LookupEnv: func(key string) string {
			if key == "AIER_LINEAR_TOKEN_CONN_2" {
				return "tok-2"
			}
			return ""
		},
	}

	got := reg.For("conn-2")
	if got.Endpoint != defaultGraphQLEndpoint {
		t.Fatalf("got endpoint %q, want %q", got.Endpoint, defaultGraphQLEndpoint)
	}
	if got.HTTP == nil {
		t.Fatalf("expected non-nil default HTTP client")
	}
}

func TestClientRegistryConcurrentFor(t *testing.T) {
	reg := &ClientRegistry{
		Default: Client{Token: "default-tok"},
		Clients: map[string]Client{"explicit": {Token: "exp-tok"}},
		LookupEnv: func(key string) string {
			switch key {
			case "AIER_LINEAR_CLIENT_ID_OAUTH_1":
				return "cid"
			case "AIER_LINEAR_CLIENT_SECRET_OAUTH_1":
				return "csec"
			case "AIER_LINEAR_TOKEN_STATIC_1":
				return "stok"
			default:
				return ""
			}
		},
	}

	const goroutines = 32
	results := make([]*OAuthTokenSource, goroutines)
	var wg sync.WaitGroup
	wg.Add(goroutines)
	for i := range goroutines {
		go func() {
			defer wg.Done()
			for range 10 {
				if c := reg.For("explicit"); c.Token != "exp-tok" {
					t.Errorf("explicit token = %q", c.Token)
				}
				if c := reg.For("static-1"); c.Token != "stok" {
					t.Errorf("static token = %q", c.Token)
				}
				if c := reg.For("missing"); c.Token != "default-tok" {
					t.Errorf("default token = %q", c.Token)
				}
				c := reg.For("oauth-1")
				ts, ok := c.TokenSource.(*OAuthTokenSource)
				if !ok || ts == nil {
					t.Errorf("expected *OAuthTokenSource, got %T", c.TokenSource)
					return
				}
				results[i] = ts
			}
		}()
	}
	wg.Wait()

	for i := 1; i < goroutines; i++ {
		if results[i] != results[0] {
			t.Fatalf("goroutine %d got different *OAuthTokenSource instance", i)
		}
	}
}
