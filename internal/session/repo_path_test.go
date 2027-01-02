package session

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

func initTestGitRepoForBrowse(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "unchanged.go"), []byte("package main\n\nfunc caller() {}\nfunc other() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "changed.go"), []byte("package main\n\nfunc v1() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "unchanged.go", "changed.go")
	run("commit", "-m", "initial")

	// Modify changed.go on a feature branch; leave unchanged.go untouched.
	run("checkout", "-b", "feat/test")
	if err := os.WriteFile(filepath.Join(dir, "changed.go"), []byte("package main\n\nfunc v2() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestValidateRepoPath_Security(t *testing.T) {
	repo := t.TempDir()
	outside := t.TempDir()

	if err := os.MkdirAll(filepath.Join(repo, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sub", "ok.go"), []byte("package sub\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".git", "config"), []byte("[core]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	outsideSecret := filepath.Join(outside, "secret.txt")
	if err := os.WriteFile(outsideSecret, []byte("top-secret\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideSecret, filepath.Join(repo, "escape_link.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, "sub", "ok.go"), filepath.Join(repo, "internal_link.go")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(repo, ".git", "config"), filepath.Join(repo, "git_config_link.txt")); err != nil {
		t.Fatal(err)
	}

	// Valid path
	resolved, clean, err := ValidateRepoPath(repo, "sub/ok.go")
	if err != nil {
		t.Fatalf("expected valid path, got err=%v", err)
	}
	if clean != "sub/ok.go" {
		t.Errorf("clean = %q, want sub/ok.go", clean)
	}
	if resolved == "" {
		t.Error("expected non-empty resolved path")
	}

	// Valid internal symlink
	if _, _, err := ValidateRepoPath(repo, "internal_link.go"); err != nil {
		t.Fatalf("expected internal symlink to succeed, got %v", err)
	}

	// Rejected cases
	cases := []struct {
		name    string
		path    string
		wantErr error
	}{
		{"empty", "", ErrInvalidRepoPath},
		{"dot", ".", ErrInvalidRepoPath},
		{"parent traversal", "../secret.txt", ErrInvalidRepoPath},
		{"nested traversal", "sub/../../secret.txt", ErrInvalidRepoPath},
		{"absolute path", "/etc/passwd", ErrInvalidRepoPath},
		{"nul byte", "sub/ok.go\x00.txt", ErrInvalidRepoPath},
		{"git config", ".git/config", ErrInvalidRepoPath},
		{"git dir", ".git", ErrInvalidRepoPath},
		{"symlink to git config", "git_config_link.txt", ErrInvalidRepoPath},
		{"directory", "sub", ErrNotRegularFile},
		{"escaping symlink", "escape_link.txt", ErrSymlinkEscape},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, _, err := ValidateRepoPath(repo, tc.path)
			if err == nil {
				t.Fatalf("ValidateRepoPath(%q) succeeded, want error %v", tc.path, tc.wantErr)
			}
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("ValidateRepoPath(%q) err = %v, want %v", tc.path, err, tc.wantErr)
			}
		})
	}
}

func TestReadRepoFile_TextBinaryAndOversized(t *testing.T) {
	repo := t.TempDir()
	if err := os.WriteFile(filepath.Join(repo, "hello.txt"), []byte("hello world\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "img.bin"), []byte{0x89, 0x50, 0x4e, 0x47, 0x00, 0x01, 0x02}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "huge.txt"), bytes.Repeat([]byte("a"), 2048), 0o644); err != nil {
		t.Fatal(err)
	}

	// Text file
	res, err := ReadRepoFile(repo, "hello.txt", 1024)
	if err != nil {
		t.Fatalf("ReadRepoFile(hello.txt): %v", err)
	}
	if res.Binary || res.TooLarge || res.Content != "hello world\n" || res.FileHash == "" {
		t.Errorf("unexpected text result: %+v", res)
	}

	// Binary file
	res, err = ReadRepoFile(repo, "img.bin", 1024)
	if err != nil {
		t.Fatalf("ReadRepoFile(img.bin): %v", err)
	}
	if !res.Binary || res.Content != "" {
		t.Errorf("expected binary guard, got %+v", res)
	}

	// Oversized file
	res, err = ReadRepoFile(repo, "huge.txt", 1024)
	if err != nil {
		t.Fatalf("ReadRepoFile(huge.txt): %v", err)
	}
	if !res.TooLarge || res.Content != "" || res.Size != 2048 {
		t.Errorf("expected too_large guard, got %+v", res)
	}
}

func TestUnchangedFileCommentPersistenceAndReload(t *testing.T) {
	repo := initTestGitRepoForBrowse(t)
	reviewPath := filepath.Join(t.TempDir(), "review")

	s := &Session{
		Mode:           "git",
		RepoRoot:       repo,
		BaseRef:        "main",
		Branch:         "feat/test",
		VCS:            &vcs.GitVCS{},
		ReviewFilePath: reviewPath,
		Files: []*FileEntry{
			{
				Path:     "changed.go",
				AbsPath:  filepath.Join(repo, "changed.go"),
				Status:   "modified",
				FileType: "code",
				Content:  "package main\n\nfunc v2() {}\n",
			},
		},
	}

	if ok := s.EnsureFileEntry("unchanged.go"); !ok {
		t.Fatal("EnsureFileEntry(unchanged.go) returned false")
	}

	fe := s.fileByPathLocked("unchanged.go")
	if fe == nil {
		t.Fatal("expected unchanged.go in session.Files")
	}
	if fe.Status != "unchanged" {
		t.Errorf("unchanged.go Status = %q, want unchanged", fe.Status)
	}

	c, ok := s.AddComment("unchanged.go", 3, 4, "", "Update caller for new signature", "", "alice", "")
	if !ok {
		t.Fatal("AddComment on unchanged.go failed")
	}
	if c.StartLine != 3 || c.EndLine != 4 {
		t.Errorf("comment lines = %d-%d, want 3-4", c.StartLine, c.EndLine)
	}

	s.WriteFiles()

	// Verify persisted review.json contains unchanged.go with status "unchanged" and exact line range.
	data, err := os.ReadFile(ReviewPathsFor(reviewPath).Review)
	if err != nil {
		t.Fatalf("reading review.json: %v", err)
	}
	var cj CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		t.Fatalf("unmarshaling review.json: %v", err)
	}
	persisted, ok := cj.Files["unchanged.go"]
	if !ok {
		t.Fatalf("unchanged.go missing from persisted review.json; got keys %v", cj.Files)
	}
	if persisted.Status != "unchanged" {
		t.Errorf("persisted status = %q, want unchanged", persisted.Status)
	}
	if len(persisted.Comments) != 1 || persisted.Comments[0].StartLine != 3 || persisted.Comments[0].EndLine != 4 {
		t.Errorf("persisted comments = %+v", persisted.Comments)
	}

	// Simulate reloading a fresh session (only changed.go is in the diff) and restoring comments.
	s2 := &Session{
		Mode:           "git",
		RepoRoot:       repo,
		BaseRef:        "main",
		Branch:         "feat/test",
		VCS:            &vcs.GitVCS{},
		ReviewFilePath: reviewPath,
		Files: []*FileEntry{
			{
				Path:     "changed.go",
				AbsPath:  filepath.Join(repo, "changed.go"),
				Status:   "modified",
				FileType: "code",
			},
		},
	}
	s2.restoreOrphanedComments()

	restored := s2.fileByPathLocked("unchanged.go")
	if restored == nil {
		t.Fatal("unchanged.go not restored on reload")
	}
	if restored.Orphaned {
		t.Error("expected restored unchanged.go to have Orphaned=false (live file)")
	}
	if restored.Status != "unchanged" {
		t.Errorf("restored Status = %q, want unchanged", restored.Status)
	}
	if len(restored.Comments) != 1 || restored.Comments[0].Body != "Update caller for new signature" {
		t.Errorf("restored comments = %+v", restored.Comments)
	}
	// Verify lazy load works on the restored unchanged entry.
	snap, ok := s2.GetFileSnapshot("unchanged.go")
	if !ok || snap["content"] == "" {
		t.Errorf("GetFileSnapshot on restored unchanged.go failed: ok=%v snap=%+v", ok, snap)
	}

	// RefreshFileList must preserve commented unchanged entries instead of dropping them.
	s2.RefreshFileList()
	afterRefresh := s2.fileByPathLocked("unchanged.go")
	if afterRefresh == nil {
		t.Fatal("RefreshFileList dropped commented unchanged.go")
	}
	if afterRefresh.Orphaned || afterRefresh.Status != "unchanged" || len(afterRefresh.Comments) != 1 {
		t.Errorf("after RefreshFileList: got status=%q orphaned=%v comments=%d", afterRefresh.Status, afterRefresh.Orphaned, len(afterRefresh.Comments))
	}

	// GetSessionInfoScoped("all", "") must keep commented unchanged entries live (Orphaned=false).
	scoped := s2.GetSessionInfoScoped("all", "")
	var scopedUnchanged *SessionFileInfo
	for i := range scoped.Files {
		if scoped.Files[i].Path == "unchanged.go" {
			scopedUnchanged = &scoped.Files[i]
			break
		}
	}
	if scopedUnchanged == nil {
		t.Fatalf("GetSessionInfoScoped(all) missing unchanged.go: %+v", scoped.Files)
	}
	if scopedUnchanged.Orphaned || scopedUnchanged.Status != "unchanged" {
		t.Errorf("GetSessionInfoScoped(all) unchanged.go = %+v, want Orphaned=false Status=unchanged", scopedUnchanged)
	}

	// ChangeBaseBranch must keep commented unchanged entries live (not orphaned removed phantoms).
	t.Chdir(repo)
	if err := s2.ChangeBaseBranch("main"); err != nil {
		t.Fatalf("ChangeBaseBranch(main): %v", err)
	}
	afterBase := s2.fileByPathLocked("unchanged.go")
	if afterBase == nil {
		t.Fatal("ChangeBaseBranch dropped commented unchanged.go")
	}
	if afterBase.Orphaned || afterBase.Status != "unchanged" || len(afterBase.Comments) != 1 {
		t.Errorf("after ChangeBaseBranch: got status=%q orphaned=%v comments=%d", afterBase.Status, afterBase.Orphaned, len(afterBase.Comments))
	}
}
