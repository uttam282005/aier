package github_test

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"os"
	"path/filepath"
	"testing"

	"github.com/uttam282005/aier/internal/integrations/github"
)

func TestAppRegistry(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "app.pem")
	block := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	if err := os.WriteFile(keyPath, block, 0o600); err != nil {
		t.Fatal(err)
	}

	def := &github.App{ID: "default-app", InstallationID: "default-inst"}
	explicit := &github.App{ID: "explicit-app", InstallationID: "exp-1"}
	env := map[string]string{
		"AIER_GITHUB_APP_ID_INST_2":           "env-app-2",
		"AIER_GITHUB_PRIVATE_KEY_FILE_INST_2": keyPath,
	}
	reg := &github.AppRegistry{
		Default: def,
		Apps:    map[string]*github.App{"exp-1": explicit},
		LookupEnv: func(k string) string {
			return env[k]
		},
	}

	if got := reg.For(""); got != def {
		t.Fatalf("For empty = %v, want default", got)
	}
	if got := reg.For("unknown"); got != def {
		t.Fatalf("For unknown = %v, want default", got)
	}
	if got := reg.For("exp-1"); got != explicit {
		t.Fatalf("For exp-1 = %v, want explicit", got)
	}
	gotEnv := reg.For("inst-2")
	if gotEnv == nil || gotEnv.ID != "env-app-2" || gotEnv.InstallationID != "inst-2" {
		t.Fatalf("For inst-2 = %+v, want env-app-2/inst-2", gotEnv)
	}
	// Cached on second call.
	if again := reg.For("inst-2"); again != gotEnv {
		t.Fatalf("expected cached App instance for inst-2")
	}
}
