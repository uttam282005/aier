package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLastUsage(t *testing.T) {
	events := `{"type":"thread.started"}
{"type":"item.completed","item":{"type":"agent_message"}}
{"type":"turn.completed","usage":{"input_tokens":10,"output_tokens":2}}
`
	if got := string(lastUsage([]byte(events))); got != `{"input_tokens":10,"output_tokens":2}` {
		t.Fatalf("usage %s", got)
	}
}

func TestDiffIncludesNewFiles(t *testing.T) {
	dir := t.TempDir()
	run := func(args ...string) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v %s", args, err, out)
		}
	}
	run("init", "-q")
	os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n"), 0o644)
	run("add", "-A")
	run("commit", "-q", "-m", "base")

	if patch, err := diff(context.Background(), dir); err != nil || patch != "" {
		t.Fatalf("untouched checkout: %q %v", patch, err)
	}
	os.WriteFile(filepath.Join(dir, "a.go"), []byte("package a\n\nvar V = 1\n"), 0o644)
	os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package a\n"), 0o644)
	patch, err := diff(context.Background(), dir)
	if err != nil || !strings.Contains(patch, "var V = 1") || !strings.Contains(patch, "new file mode") {
		t.Fatalf("patch missing the edit or the new file: %v\n%s", err, patch)
	}
}

func TestParsePlan(t *testing.T) {
	p, err := parsePlan(`{"decision":"proceed","intended_behavior":"Says hello","acceptance_criteria":["GET /hello returns hello"],"message":""}`)
	if err != nil || p.Decision != "proceed" || len(p.AcceptanceCriteria) != 1 {
		t.Fatalf("proceed plan = %+v, %v", p, err)
	}
	for _, bad := range []string{
		`not json`,
		`{"decision":"ship it","intended_behavior":"x","acceptance_criteria":[],"message":""}`,
		`{"decision":"proceed","intended_behavior":"","acceptance_criteria":[],"message":""}`,
		`{"decision":"clarify","intended_behavior":"","acceptance_criteria":[],"message":""}`,
	} {
		if _, err := parsePlan(bad); err == nil {
			t.Errorf("parsePlan(%s) accepted", bad)
		}
	}
}

func TestParseReviewOutcome(t *testing.T) {
	cases := []struct {
		in string
		ok bool
	}{
		{`{"action":"fix_and_resolve","reply":"Fixed nil check.","summary":"Added nil guard."}`, true},
		{`{"action":"reply_only","reply":"Needs explicit sign-off.","summary":""}`, true},
		{`{"action":"escalate","reply":"Conflicts with accepted scope.","summary":""}`, true},
		{`{"action":"fix_and_resolve","reply":"","summary":"missing reply"}`, false},
		{`{"action":"merge","reply":"bad action","summary":""}`, false},
		{`not json`, false},
	}
	for _, tc := range cases {
		_, err := parseReviewOutcome(tc.in)
		if (err == nil) != tc.ok {
			t.Errorf("parseReviewOutcome(%q): err=%v, want ok=%t", tc.in, err, tc.ok)
		}
	}
}

func TestDockerArgsHardening(t *testing.T) {
	c := Codex{Image: "aier-runner:dev", APIKey: "sk-secret-value", Network: "aier-egress"}
	args := c.dockerArgs("aier-attempt-1", "/tmp/work", "/tmp/home", 1000, 1000)
	joined := strings.Join(args, " ")

	for _, want := range []string{
		"--cap-drop ALL",
		"--security-opt no-new-privileges",
		"-e OPENAI_API_KEY",
		"--network aier-egress",
		"-v /tmp/work:/work",
		"-v /tmp/home:/agent",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("dockerArgs missing %q: %s", want, joined)
		}
	}
	if strings.Contains(joined, "sk-secret-value") {
		t.Fatalf("API key leaked into docker argv: %s", joined)
	}

	// Without APIKey or Network, neither flag should appear.
	plain := strings.Join((Codex{Image: "aier-runner:dev"}).dockerArgs("aier-attempt-2", "/w", "/h", 1000, 1000), " ")
	if strings.Contains(plain, "OPENAI_API_KEY") || strings.Contains(plain, "--network") {
		t.Fatalf("unexpected optional flags in plain dockerArgs: %s", plain)
	}
}

func TestRemoveTempTreeRemovesReadOnlyGoCache(t *testing.T) {
	root := t.TempDir()
	modDir := filepath.Join(root, "go", "pkg", "mod", "example.com@v1.0.0")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	f := filepath.Join(modDir, "mod.go")
	if err := os.WriteFile(f, []byte("package m\n"), 0o444); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(modDir, 0o555); err != nil {
		t.Fatal(err)
	}
	removeTempTree(root)
	if _, err := os.Stat(root); !os.IsNotExist(err) {
		t.Fatalf("removeTempTree left %s behind: err=%v", root, err)
	}
}

func TestSweepOrphanScratchDirs(t *testing.T) {
	parent := t.TempDir()
	oldDir := filepath.Join(parent, "aier-agent-home-old")
	freshDir := filepath.Join(parent, "aier-agent-home-fresh")
	otherDir := filepath.Join(parent, "unrelated-old")
	for _, d := range []string{oldDir, freshDir, otherDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	twoHoursAgo := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(oldDir, twoHoursAgo, twoHoursAgo)
	_ = os.Chtimes(otherDir, twoHoursAgo, twoHoursAgo)

	removed, err := SweepOrphanScratchDirs(parent, time.Hour)
	if err != nil || removed != 1 {
		t.Fatalf("SweepOrphanScratchDirs = %d, %v; want 1, nil", removed, err)
	}
	if _, err := os.Stat(oldDir); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be removed", oldDir)
	}
	for _, keep := range []string{freshDir, otherDir} {
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("expected %s to be kept: %v", keep, err)
		}
	}
}
