package share

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/testutil"
	"github.com/tomasz-tomczyk/crit/internal/userdirs"
)

// crit share sends repo_name only from inside a repository: outside one it
// must not send a folder name such as the home folder's.
func TestCurrentRepoName(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	t.Run("outside a repository", func(t *testing.T) {
		t.Chdir(t.TempDir())
		if got := currentRepoName(); got != "" {
			t.Fatalf("currentRepoName = %q, want empty", got)
		}
	})
	t.Run("inside a repository subfolder", func(t *testing.T) {
		repo := filepath.Join(t.TempDir(), "widget")
		if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
			t.Fatalf("git init: %v\n%s", err, out)
		}
		sub := filepath.Join(repo, "sub")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Chdir(sub)
		if got := currentRepoName(); got != "widget" {
			t.Fatalf("currentRepoName = %q, want widget", got)
		}
	})
}

func gitInitRepo(t *testing.T, name string) string {
	t.Helper()
	repo := filepath.Join(t.TempDir(), name)
	if out, err := exec.Command("git", "init", "-q", repo).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return repo
}

func writeReviewWithCWD(t *testing.T, critPath, cwd string) {
	t.Helper()
	if err := os.MkdirAll(critPath, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"version": 4, "files": map[string]any{}, "cwd": cwd})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(critPath, "review.json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// crit share sends the same repo_name as the Share button
// (Session.ShareRepoName): none for a plan review, else the repository of
// the directory the review's daemon ran in, not the current directory's.
func TestReviewRepoName(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	home := t.TempDir()
	testutil.SetFreshHome(t, home)
	t.Chdir(gitInitRepo(t, "other"))

	t.Run("plan review", func(t *testing.T) {
		critPath := filepath.Join(userdirs.StateDir(home), "plans", "my-plan", ".crit")
		writeReviewWithCWD(t, critPath, gitInitRepo(t, "widget"))
		if got := reviewRepoName(critPath); got != "" {
			t.Fatalf("reviewRepoName = %q, want empty for a plan review", got)
		}
	})
	t.Run("review recorded in another repository", func(t *testing.T) {
		critPath := filepath.Join(t.TempDir(), "reviews", "abc")
		writeReviewWithCWD(t, critPath, gitInitRepo(t, "widget"))
		if got := reviewRepoName(critPath); got != "widget" {
			t.Fatalf("reviewRepoName = %q, want widget", got)
		}
	})
	t.Run("review recorded outside a repository", func(t *testing.T) {
		critPath := filepath.Join(t.TempDir(), "reviews", "def")
		writeReviewWithCWD(t, critPath, t.TempDir())
		if got := reviewRepoName(critPath); got != "" {
			t.Fatalf("reviewRepoName = %q, want empty", got)
		}
	})
}
