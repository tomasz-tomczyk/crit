package vcs

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHasGitDirAt(t *testing.T) {
	dir := InitTestRepo(t)
	if !hasGitDirAtForTest(dir) {
		t.Error("git repo should have .git directory")
	}
	if hasGitDirAtForTest(t.TempDir()) {
		t.Error("empty dir should not have .git")
	}
}

func TestTryGitFetch_FetchesMissingCommit(t *testing.T) {
	// Bare remote with two commits; clone only has the first.
	bare := t.TempDir()
	GitRun(t, bare, "init", "--bare")
	origin := InitTestRepo(t)
	firstSHA := GitRun(t, origin, "rev-parse", "HEAD")
	GitRun(t, origin, "remote", "add", "bare", bare)
	GitRun(t, origin, "push", "bare", "main")

	cloneDir := t.TempDir()
	GitRun(t, cloneDir, "clone", bare, ".")
	GitRun(t, cloneDir, "checkout", firstSHA)

	secondSHA := CommitAtForTest(t, origin, "second.txt", "2", "second")
	GitRun(t, origin, "push", "bare", "main")

	if HasObject(secondSHA, cloneDir) {
		t.Fatal("setup: clone should not have second commit yet")
	}
	if err := tryGitFetchForTest(cloneDir, "origin", secondSHA); err != nil {
		t.Fatalf("tryGitFetch: %v", err)
	}
	if !HasObject(secondSHA, cloneDir) {
		t.Fatal("second commit should be present after fetch")
	}
}

func TestEnsureSHAFetched_Git_FetchesFromOrigin(t *testing.T) {
	bare := t.TempDir()
	GitRun(t, bare, "init", "--bare")
	origin := InitTestRepo(t)
	firstSHA := GitRun(t, origin, "rev-parse", "HEAD")
	GitRun(t, origin, "remote", "add", "bare", bare)
	GitRun(t, origin, "push", "bare", "main")

	cloneDir := t.TempDir()
	GitRun(t, cloneDir, "clone", bare, ".")
	GitRun(t, cloneDir, "checkout", firstSHA)

	secondSHA := CommitAtForTest(t, origin, "fetch.txt", "x", "fetch me")
	GitRun(t, origin, "push", "bare", "main")

	g := &GitVCS{}
	if err := ensureSHAFetched(g, secondSHA, cloneDir, ""); err != nil {
		t.Fatalf("EnsureSHAFetched: %v", err)
	}
	if !g.HasObject(secondSHA, cloneDir) {
		t.Fatal("commit should be reachable after EnsureSHAFetched")
	}
}

func TestEnsureSHAFetched_Git_ForkURLStillMissing(t *testing.T) {
	dir := InitTestRepo(t)
	g := &GitVCS{}
	err := ensureSHAFetched(g, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", dir, "https://github.com/example/fork.git")
	if err == nil {
		t.Fatal("expected error when commit still missing after fetch attempts")
	}
	if !strings.Contains(err.Error(), "fork") {
		t.Errorf("error should mention fork URL, got: %v", err)
	}
}

func TestTryGitFetch_DoesNotPromptOn401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", `Basic realm="test"`)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	// Keep the developer's credential helpers and askpass programs out of the
	// test: GIT_TERMINAL_PROMPT=0 only disables the tty prompt.
	isolateGitConfig(t)
	t.Setenv("GIT_ASKPASS", "")
	t.Setenv("SSH_ASKPASS", "")

	dir := InitTestRepo(t)
	start := time.Now()
	err := tryGitFetchForTest(dir, srv.URL+"/fork.git", "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("expected error from 401 remote")
	}
	if elapsed > 10*time.Second {
		t.Fatalf("tryGitFetch took %v (likely blocked waiting for tty credentials): %v", elapsed, err)
	}
	// Without a tty (CI) git fails fast even when prompts are enabled, so the
	// timing check alone can't catch a regression. This message only appears
	// when GIT_TERMINAL_PROMPT=0 is in effect.
	if !strings.Contains(err.Error(), "terminal prompts disabled") {
		t.Fatalf("expected GIT_TERMINAL_PROMPT=0 to be in effect, got: %v", err)
	}
}

func TestTryGitFetch_RejectsOptionLikeRemote(t *testing.T) {
	dir := InitTestRepo(t)
	marker := filepath.Join(t.TempDir(), "pwned")
	err := tryGitFetchForTest(dir, "--upload-pack=touch "+marker, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef")
	if err == nil {
		t.Fatal("expected error for option-like remote")
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("option-like remote was interpreted as a git flag")
	}
}

func TestEnsureSHAFetchedJJ_ColocatedGitRepo(t *testing.T) {
	dir := InitTestRepo(t)
	// Simulate colocated JJ by only checking git fetch path — JJVCS name triggers JJ path.
	j := &JJVCS{}
	err := ensureSHAFetchedJJ(j, "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef", dir, "")
	if err == nil {
		t.Fatal("expected error for missing commit")
	}
	if !strings.Contains(err.Error(), "fetch") {
		t.Errorf("expected fetch guidance in error, got: %v", err)
	}
}

func TestEnsureSHAFetchedJJ_PureJJWithFork(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	j := &JJVCS{}
	err := ensureSHAFetchedJJ(j, "abc123", dir, "https://github.com/fork/repo")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "fork") {
		t.Errorf("expected fork mention, got: %v", err)
	}
}

func TestEnsureSHAFetchedSapling_MissingCommit(t *testing.T) {
	dir := InitTestRepo(t) // has .git for fallback path
	sl := &SaplingVCS{}
	err := ensureSHAFetchedSapling(sl, "deadbeef", dir, "")
	if err == nil {
		t.Fatal("expected error when commit missing")
	}
	if !strings.Contains(err.Error(), "sl pull") && !strings.Contains(err.Error(), "fetch") {
		t.Errorf("expected sl pull or fetch in error, got: %v", err)
	}
}

func TestEnsureSHAFetchedSapling_ForkURL(t *testing.T) {
	dir := t.TempDir()
	sl := &SaplingVCS{}
	err := ensureSHAFetchedSapling(sl, "abc", dir, "https://github.com/fork/repo")
	if err == nil {
		t.Fatal("expected error")
	}
	if !strings.Contains(err.Error(), "fork") {
		t.Errorf("expected fork mention, got: %v", err)
	}
}
