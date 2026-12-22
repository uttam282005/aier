package github_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"testing"
)

func TestCheckRepo(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	goodWF := base64.StdEncoding.EncodeToString([]byte("name: ci\npermissions:\n  contents: read\n"))
	badWF := base64.StdEncoding.EncodeToString([]byte("name: lint\non: pull_request\n"))
	listJSON, _ := json.Marshal([]map[string]string{
		{"name": "ci.yml", "path": ".github/workflows/ci.yml", "type": "file"},
		{"name": "lint.yml", "path": ".github/workflows/lint.yml", "type": "file"},
	})
	app, _ := fakeGitHub(t, key, map[string]string{
		"GET /repos/o/r": `{"default_branch":"main","allow_auto_merge":true}`,
		"GET /repos/o/r/branches/main/protection":            `{"required_status_checks":{"contexts":["ci"]}}`,
		"GET /repos/o/r/contents/.github/workflows":          string(listJSON),
		"GET /repos/o/r/contents/.github/workflows/ci.yml":   `{"encoding":"base64","content":"` + goodWF + `"}`,
		"GET /repos/o/r/contents/.github/workflows/lint.yml": `{"encoding":"base64","content":"` + badWF + `"}`,
	})

	h, err := app.CheckRepo(context.Background(), "o/r")
	if err != nil {
		t.Fatalf("CheckRepo: %v", err)
	}
	if !h.AutoMergeEnabled || !h.BranchProtected || h.DefaultBranch != "main" {
		t.Fatalf("unexpected health: %+v", h)
	}
	if len(h.RequiredChecks) != 1 || h.RequiredChecks[0] != "ci" {
		t.Fatalf("required checks = %v; want [ci]", h.RequiredChecks)
	}
	if h.WorkflowFilesChecked != 2 || len(h.UnscopedWorkflows) != 1 || h.UnscopedWorkflows[0] != ".github/workflows/lint.yml" {
		t.Fatalf("workflow check = checked:%d unscoped:%v", h.WorkflowFilesChecked, h.UnscopedWorkflows)
	}
}
