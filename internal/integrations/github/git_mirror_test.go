package github

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func initTestOriginRepo(t *testing.T) (remoteURL, workDir string, firstSHA string) {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()
	bareDir := filepath.Join(base, "origin.git")
	workDir = filepath.Join(base, "work")
	if _, err := git(ctx, base, nil, "init", "--bare", "-q", bareDir); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, base, nil, "clone", "-q", "file://"+bareDir, workDir); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	}
	if err := os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, workDir, nil, "add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, workDir, env, "commit", "-q", "-m", "v1"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, workDir, nil, "push", "-q", "origin", "HEAD"); err != nil {
		t.Fatal(err)
	}
	firstSHA, err := git(ctx, workDir, nil, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	return "file://" + bareDir, workDir, firstSHA
}

func TestCheckoutViaMirror(t *testing.T) {
	ctx := context.Background()
	remoteURL, originWork, firstSHA := initTestOriginRepo(t)
	mirrorDir := filepath.Join(t.TempDir(), "mirrors")
	app := &App{MirrorDir: mirrorDir}

	// 1. Cold mirror create + checkout HEAD.
	co1 := filepath.Join(t.TempDir(), "co1")
	got1, err := app.checkoutViaMirror(ctx, "o/r", remoteURL, co1, "HEAD", nil)
	if err != nil || got1 != firstSHA {
		t.Fatalf("cold checkout = %q, %v; want %q", got1, err, firstSHA)
	}
	// Verify .git is a self-contained directory (not a worktree file) with no alternates.
	if info, err := os.Stat(filepath.Join(co1, ".git")); err != nil || !info.IsDir() {
		t.Fatalf(".git must be a directory: %v", err)
	}
	if _, err := os.Stat(filepath.Join(co1, ".git", "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("checkout must not use alternates: %v", err)
	}
	// Verify origin remains the remote URL (so Push stays unchanged).
	gotOrigin, err := git(ctx, co1, nil, "remote", "get-url", "origin")
	if err != nil || gotOrigin != remoteURL {
		t.Fatalf("origin URL = %q, %v; want %q", gotOrigin, err, remoteURL)
	}

	// 2. Push a new commit to origin -> incremental mirror fetch picks it up.
	env := []string{
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t",
		"GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t",
	}
	if err := os.WriteFile(filepath.Join(originWork, "a.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, originWork, nil, "add", "a.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, originWork, env, "commit", "-q", "-m", "v2"); err != nil {
		t.Fatal(err)
	}
	if _, err := git(ctx, originWork, nil, "push", "-q", "origin", "HEAD"); err != nil {
		t.Fatal(err)
	}
	secondSHA, err := git(ctx, originWork, nil, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}

	co2 := filepath.Join(t.TempDir(), "co2")
	got2, err := app.checkoutViaMirror(ctx, "o/r", remoteURL, co2, "HEAD", nil)
	if err != nil || got2 != secondSHA {
		t.Fatalf("warm checkout = %q, %v; want %q", got2, err, secondSHA)
	}
	data, _ := os.ReadFile(filepath.Join(co2, "a.txt"))
	if string(data) != "v2\n" {
		t.Fatalf("co2/a.txt = %q; want v2", string(data))
	}

	// 3. Checkout older commit SHA cleanly even after origin advanced.
	co3 := filepath.Join(t.TempDir(), "co3")
	got3, err := app.checkoutViaMirror(ctx, "o/r", remoteURL, co3, firstSHA, nil)
	if err != nil || got3 != firstSHA {
		t.Fatalf("old sha checkout = %q, %v; want %q", got3, err, firstSHA)
	}

	// 4. Concurrent checkouts of the same repo succeed under -race.
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for i := range 4 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			d := filepath.Join(t.TempDir(), "conc")
			sha, err := app.checkoutViaMirror(ctx, "o/r", remoteURL, d, "HEAD", nil)
			if err != nil {
				errs <- err
				return
			}
			if sha != secondSHA {
				t.Errorf("worker %d got sha %q, want %q", idx, sha, secondSHA)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent checkout failed: %v", err)
	}
}
