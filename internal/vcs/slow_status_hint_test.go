package vcs

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// isolateGitConfig keeps the developer's global and system git config out of
// the test, so a global core.fsmonitor does not hide the hint.
func isolateGitConfig(t *testing.T) {
	t.Helper()
	ClearGitEnvForTest(t)
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func TestSlowStatusHint(t *testing.T) {
	isolateGitConfig(t)
	tests := []struct {
		name    string
		config  [][2]string
		minSize int64
		goos    string
		want    string // "" = no hint; else every "|"-separated part must appear
		notWant string
	}{
		{name: "small index", minSize: 1 << 40, goos: "darwin"},
		{name: "large, nothing set, macOS", minSize: 1, goos: "darwin", want: "core.untrackedCache true|core.fsmonitor true"},
		{name: "large, nothing set, linux", minSize: 1, goos: "linux", want: "core.untrackedCache true", notWant: "fsmonitor"},
		{name: "untrackedCache true", minSize: 1, goos: "darwin", config: [][2]string{{"core.untrackedCache", "true"}}},
		{name: "untrackedCache keep", minSize: 1, goos: "darwin", config: [][2]string{{"core.untrackedCache", "keep"}}},
		{name: "untrackedCache false", minSize: 1, goos: "darwin", config: [][2]string{{"core.untrackedCache", "false"}}, want: "core.untrackedCache true"},
		{name: "fsmonitor true", minSize: 1, goos: "darwin", config: [][2]string{{"core.fsmonitor", "true"}}},
		{name: "fsmonitor hook path", minSize: 1, goos: "linux", config: [][2]string{{"core.fsmonitor", ".git/hooks/fsmonitor-watchman"}}},
		{name: "fsmonitor off", minSize: 1, goos: "darwin", config: [][2]string{{"core.fsmonitor", "off"}}, want: "core.fsmonitor true"},
		{name: "feature.manyFiles", minSize: 1, goos: "darwin", config: [][2]string{{"feature.manyFiles", "true"}}},
		{name: "set then unset again", minSize: 1, goos: "darwin", config: [][2]string{{"core.untrackedCache", "true"}, {"core.untrackedCache", "no"}}, want: "core.untrackedCache true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := initTestRepo(t)
			for _, kv := range tt.config {
				gitT(t, dir, "config", "--add", kv[0], kv[1])
			}
			got := slowStatusHint(dir, tt.minSize, tt.goos)
			if tt.want == "" {
				if got != "" {
					t.Errorf("got hint %q, want none", got)
				}
				return
			}
			for _, part := range strings.Split(tt.want, "|") {
				if !strings.Contains(got, part) {
					t.Errorf("hint %q does not contain %q", got, part)
				}
			}
			if tt.notWant != "" && strings.Contains(got, tt.notWant) {
				t.Errorf("hint %q should not contain %q", got, tt.notWant)
			}
		})
	}
}

func TestSlowStatusHint_NotARepo(t *testing.T) {
	isolateGitConfig(t)
	if got := slowStatusHint(t.TempDir(), 1, "darwin"); got != "" {
		t.Errorf("got hint %q outside a repo, want none", got)
	}
}

func TestGitVCS_MetadataPaths(t *testing.T) {
	ClearGitEnvForTest(t)
	dir := initTestRepo(t)
	wt := filepath.Join(t.TempDir(), "wt")
	gitT(t, dir, "worktree", "add", "-b", "wt-branch", wt)

	tests := []struct {
		name, root, wantDir string
	}{
		{"main checkout", dir, filepath.Join(dir, ".git")},
		{"linked worktree", wt, filepath.Join(dir, ".git", "worktrees", "wt")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := (&GitVCS{}).MetadataPaths(tt.root)
			if len(got) != 2 {
				t.Fatalf("MetadataPaths = %v, want index and HEAD", got)
			}
			wantDir, err := filepath.EvalSymlinks(tt.wantDir)
			if err != nil {
				t.Fatal(err)
			}
			for i, name := range []string{"index", "HEAD"} {
				gotPath, err := filepath.EvalSymlinks(got[i])
				if err != nil {
					t.Fatalf("%s: %v", got[i], err)
				}
				if want := filepath.Join(wantDir, name); gotPath != want {
					t.Errorf("path %d = %s, want %s", i, gotPath, want)
				}
			}
		})
	}
}

func TestGitVCS_MetadataPaths_NotARepo(t *testing.T) {
	ClearGitEnvForTest(t)
	if got := (&GitVCS{}).MetadataPaths(t.TempDir()); got != nil {
		t.Errorf("MetadataPaths outside a repo = %v, want nil", got)
	}
}
