package share

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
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
