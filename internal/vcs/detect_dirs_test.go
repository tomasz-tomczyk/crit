package vcs

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHasJJDirFrom(t *testing.T) {
	dir := t.TempDir()
	if hasJJDirFromTest(dir) {
		t.Error("expected false")
	}
	if err := os.Mkdir(filepath.Join(dir, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !hasJJDirFromTest(dir) {
		t.Error("expected true with .jj present")
	}
}

func TestHasSLDirFrom(t *testing.T) {
	dir := t.TempDir()
	if hasSLDirFromTest(dir) {
		t.Error("expected false")
	}
	if err := os.Mkdir(filepath.Join(dir, ".sl"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !hasSLDirFromTest(dir) {
		t.Error("expected true with .sl present")
	}
}

func TestHasGitSLDir_UnderCwd(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".git", "sl"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chdir(orig); err != nil {
			t.Errorf("restore cwd: %v", err)
		}
	})
	if !hasGitSLDirTest() {
		t.Error("expected true when .git/sl exists under cwd")
	}
}

// DetectVCSQuiet finds the same backend as DetectVCS but never prints the
// Sapling hint: it runs on agent-facing paths such as `crit comment`.
func TestDetectVCSQuiet_NoSaplingHint(t *testing.T) {
	dir := t.TempDir()
	if out, err := exec.Command("git", "init", "-q", dir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	if err := os.MkdirAll(filepath.Join(dir, ".git", "sl"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	tests := []struct {
		name     string
		detect   func(string) VCS
		wantHint bool
	}{
		{name: "DetectVCS hints", detect: DetectVCS, wantHint: true},
		{name: "DetectVCSQuiet is silent", detect: DetectVCSQuiet, wantHint: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var v VCS
			out := captureStderrVCS(t, func() { v = tt.detect("") })
			if _, isGit := v.(*GitVCS); !isGit {
				t.Fatalf("detected %T, want *GitVCS", v)
			}
			if gotHint := strings.Contains(out, "Sapling detected"); gotHint != tt.wantHint {
				t.Fatalf("hint printed = %v, want %v (stderr %q)", gotHint, tt.wantHint, out)
			}
		})
	}
}

func captureStderrVCS(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	fn()
	os.Stderr = orig
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
