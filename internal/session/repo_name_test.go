package session

import (
	"path/filepath"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

func TestRepoName(t *testing.T) {
	cases := []struct {
		name, mode, root, want string
	}{
		{"git repo", "git", filepath.Join("home", "me", "my-repo"), "my-repo"},
		{"files folder", "files", filepath.Join("home", "me", "notes"), "notes"},
		{"plan session", "plan", filepath.Join("state", "plans", "slug"), ""},
		{"no root", "git", "", ""},
		{"filesystem root", "files", string(filepath.Separator), ""},
		{"dot", "files", ".", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := RepoNameFor(tc.mode, tc.root); got != tc.want {
				t.Errorf("RepoNameFor(%q, %q) = %q, want %q", tc.mode, tc.root, got, tc.want)
			}
		})
	}
}

// Shared reviews carry the repository name only inside a repository; a files
// or preview session outside one has a local folder as its root.
func TestShareRepoName(t *testing.T) {
	root := filepath.Join("home", "me", "my-repo")
	outside := &Session{Mode: "files", RepoRoot: root}
	if got := outside.ShareRepoName(); got != "" {
		t.Errorf("ShareRepoName outside a repository = %q, want empty", got)
	}
	if got := outside.RepoName(); got != "my-repo" {
		t.Errorf("RepoName = %q, want the folder name for the page header", got)
	}
	inRepo := &Session{Mode: "git", RepoRoot: root, VCS: &vcs.GitVCS{}}
	if got := inRepo.ShareRepoName(); got != "my-repo" {
		t.Errorf("ShareRepoName in a repository = %q, want my-repo", got)
	}
}
