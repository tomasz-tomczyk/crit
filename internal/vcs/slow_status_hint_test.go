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
		raw     string // appended to .git/config as is
		sub     string // run from this subdirectory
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
		{name: "manyFiles but untrackedCache false", minSize: 1, goos: "darwin", config: [][2]string{{"feature.manyFiles", "true"}, {"core.untrackedCache", "false"}}, want: "core.untrackedCache true"},
		{name: "manyFiles but untrackedCache false, fsmonitor on", minSize: 1, goos: "darwin", config: [][2]string{{"feature.manyFiles", "true"}, {"core.untrackedCache", "false"}, {"core.fsmonitor", "true"}}},
		{name: "manyFiles false, untrackedCache true", minSize: 1, goos: "darwin", config: [][2]string{{"feature.manyFiles", "false"}, {"core.untrackedCache", "true"}}},
		{name: "empty value means false", minSize: 1, goos: "darwin", config: [][2]string{{"core.untrackedCache", ""}, {"core.fsmonitor", ""}}, want: "core.untrackedCache true"},
		{name: "bare key means true", minSize: 1, goos: "darwin", raw: "[core]\n\tfsmonitor\n"},
		{name: "run from a subdirectory", minSize: 1, goos: "linux", sub: "a/b", want: "core.untrackedCache true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := initTestRepo(t)
			for _, kv := range tt.config {
				gitT(t, dir, "config", "--add", kv[0], kv[1])
			}
			if tt.raw != "" {
				appendFile(t, filepath.Join(dir, ".git", "config"), tt.raw)
			}
			from := dir
			if tt.sub != "" {
				from = filepath.Join(dir, tt.sub)
				if err := os.MkdirAll(from, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			got := slowStatusHint(from, tt.minSize, tt.goos)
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

func TestAbsGitDir(t *testing.T) {
	ClearGitEnvForTest(t)
	dir := initTestRepo(t)
	sub := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	wt := filepath.Join(t.TempDir(), "wt")
	gitT(t, dir, "worktree", "add", "-b", "wt-branch", wt)

	tests := []struct {
		name, from, want string
	}{
		{"repo root", dir, filepath.Join(dir, ".git")},
		{"subdirectory", sub, filepath.Join(dir, ".git")},
		{"linked worktree", wt, filepath.Join(dir, ".git", "worktrees", "wt")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := absGitDir(tt.from)
			if err != nil {
				t.Fatal(err)
			}
			if !sameDir(t, got, tt.want) {
				t.Errorf("absGitDir(%s) = %s, want %s", tt.from, got, tt.want)
			}
		})
	}
	if _, err := absGitDir(t.TempDir()); err == nil {
		t.Error("absGitDir outside a repo: want an error")
	}
}

func sameDir(t *testing.T, a, b string) bool {
	t.Helper()
	ra, err := filepath.EvalSymlinks(a)
	if err != nil {
		t.Fatal(err)
	}
	rb, err := filepath.EvalSymlinks(b)
	if err != nil {
		t.Fatal(err)
	}
	return ra == rb
}

func appendFile(t *testing.T, path, content string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(content); err != nil {
		t.Fatal(err)
	}
}
