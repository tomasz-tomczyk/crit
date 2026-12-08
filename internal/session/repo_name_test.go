package session

import (
	"path/filepath"
	"testing"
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
