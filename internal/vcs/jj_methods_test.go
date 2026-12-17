package vcs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// These tests drive the real jj binary via the contributor's helpers
// (initTestJJRepoWithLocalMain, initTestJJCloneWithOriginMain, runJJ). They
// skip cleanly when jj/git are unavailable.

func TestJJVCS_RepoRoot(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	withCwd(t, dir)

	j := &JJVCS{}
	root, err := j.RepoRoot()
	if err != nil {
		t.Fatalf("RepoRoot: %v", err)
	}
	// On macOS /private/var vs /var, etc. — compare resolved paths.
	gotResolved, _ := filepath.EvalSymlinks(root)
	wantResolved, _ := filepath.EvalSymlinks(dir)
	if gotResolved != wantResolved {
		t.Errorf("RepoRoot() = %q (resolved %q), want %q", root, gotResolved, wantResolved)
	}
}

func TestResolveCommitOID_JJBookmark(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	oid, err := ResolveCommitOID(&JJVCS{}, "main", dir)
	if err != nil {
		t.Fatalf("ResolveCommitOID(main): %v", err)
	}
	if len(oid) < 12 {
		t.Fatalf("ResolveCommitOID(main) = %q, want full commit id", oid)
	}
}

func TestJJVCS_CurrentBranch_BookmarkAndChangeIDFallback(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	withCwd(t, dir)

	j := &JJVCS{}
	// Working copy starts on a fresh empty change with no bookmarks at @ —
	// expect the change-id fallback (non-empty short id).
	got := j.CurrentBranch()
	if got == "" {
		t.Fatal("CurrentBranch() = empty, want change-id fallback")
	}
	if strings.ContainsAny(got, " \t\n") {
		t.Errorf("change-id should be a single token, got %q", got)
	}

	// Now place a bookmark at @ — expect the bookmark name to win.
	runJJ(t, dir, "bookmark", "create", "feature", "-r", "@")
	if got := j.CurrentBranch(); got != "feature" {
		t.Errorf("CurrentBranch() with bookmark at @ = %q, want feature", got)
	}
}

func TestJJVCS_MergeBase(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	withCwd(t, dir)

	j := &JJVCS{}
	mainSHA := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")

	// Add a working-copy edit so @ diverges from main.
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("base\nedit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	mb, err := j.MergeBase("main")
	if err != nil {
		t.Fatalf("MergeBase: %v", err)
	}
	if mb != mainSHA {
		t.Errorf("MergeBase(main) = %q, want %q", mb, mainSHA)
	}

	if _, err := j.MergeBase(""); err == nil {
		t.Error("MergeBase(empty) should return an error")
	}
	if _, err := j.MergeBase("does-not-exist-bookmark"); err == nil {
		t.Error("MergeBase(unknown) should return an error")
	}
}

func TestJJVCS_ChangedFilesScoped(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("base\nedit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withCwd(t, dir)

	// JJ has no staging area: staged/unstaged must return (nil, nil).
	for _, scope := range []string{"staged", "unstaged", "anything-else"} {
		t.Run(scope, func(t *testing.T) {
			changes, err := j.ChangedFilesScoped(scope, base)
			if err != nil {
				t.Errorf("ChangedFilesScoped(%q) error: %v", scope, err)
			}
			if changes != nil {
				t.Errorf("ChangedFilesScoped(%q) = %v, want nil", scope, changes)
			}
		})
	}

	// "branch" delegates to ChangedFilesFromBaseInDir.
	t.Run("branch delegates", func(t *testing.T) {
		got, err := j.ChangedFilesScoped("branch", base)
		if err != nil {
			t.Fatalf("ChangedFilesScoped(branch): %v", err)
		}
		assertFileChangesEqual(t, got, []FileChange{{Path: "app.txt", Status: "modified"}})
	})
}

func TestJJVCS_FileDiffScoped(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("base\nedit\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withCwd(t, dir)

	// Non-branch scopes return (nil, nil).
	hunks, err := j.FileDiffScoped("app.txt", "staged", base, dir, false)
	if err != nil || hunks != nil {
		t.Errorf("FileDiffScoped(staged) = (%v, %v), want (nil, nil)", hunks, err)
	}

	// "branch" delegates and produces hunks.
	hunks, err = j.FileDiffScoped("app.txt", "branch", base, dir, false)
	if err != nil {
		t.Fatalf("FileDiffScoped(branch): %v", err)
	}
	if len(hunks) == 0 {
		t.Error("FileDiffScoped(branch) returned no hunks for a modified file")
	}
}

func TestJJVCS_FileDiffForCommit_AndChangedFilesForCommit(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	// Make a new commit on top of main with another change.
	if err := os.WriteFile(filepath.Join(dir, "feature.txt"), []byte("hi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runJJ(t, dir, "file", "track", "feature.txt")
	runJJWithUser(t, dir, "commit", "-m", "add feature")
	commitSHA := runJJ(t, dir, "log", "-r", "@-", "--no-graph", "-T", "commit_id")

	changes, err := j.ChangedFilesForCommit(commitSHA, dir)
	if err != nil {
		t.Fatalf("ChangedFilesForCommit: %v", err)
	}
	assertFileChangesEqual(t, changes, []FileChange{{Path: "feature.txt", Status: "added"}})

	hunks, err := j.FileDiffForCommit("feature.txt", commitSHA, dir, false)
	if err != nil {
		t.Fatalf("FileDiffForCommit: %v", err)
	}
	if len(hunks) == 0 {
		t.Error("FileDiffForCommit returned no hunks")
	}

	// Unknown sha errors on resolve.
	if _, err := j.FileDiffForCommit("feature.txt", "deadbeefdeadbeef", dir, false); err == nil {
		t.Error("FileDiffForCommit on unknown sha should error")
	}
	if _, err := j.ChangedFilesForCommit("deadbeefdeadbeef", dir); err == nil {
		t.Error("ChangedFilesForCommit on unknown sha should error")
	}
}

func TestJJVCS_FileDiffUnifiedCtx_Cancellation(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("base\nedit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel() // cancel before invoking — jj subprocess exits with cancellation error.

	_, err := j.FileDiffUnifiedCtx(ctx, "app.txt", base, dir, false)
	if err == nil {
		t.Fatal("FileDiffUnifiedCtx with cancelled ctx should error")
	}
	if !errors.Is(err, context.Canceled) && !strings.Contains(err.Error(), "context canceled") {
		t.Errorf("expected cancellation error, got: %v", err)
	}
}

func TestJJVCS_FileDiffUnifiedCtx_DeadlineExceeded(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("base\nedit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Nanosecond)
	defer cancel()
	_, err := j.FileDiffUnifiedCtx(ctx, "app.txt", base, dir, false)
	if err == nil {
		t.Fatal("FileDiffUnifiedCtx with expired deadline should error")
	}
}

func TestJJVCS_FileDiffUnifiedNewFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "new.txt")
	content := "line one\nline two\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	j := &JJVCS{}
	hunks, err := j.FileDiffUnifiedNewFile(path)
	if err != nil {
		t.Fatalf("FileDiffUnifiedNewFile: %v", err)
	}
	if len(hunks) == 0 {
		t.Fatal("expected at least one hunk for a synthetic new-file diff")
	}

	if _, err := j.FileDiffUnifiedNewFile(filepath.Join(dir, "missing.txt")); err == nil {
		t.Error("missing file should error")
	}
}

func TestJJVCS_CommitLog(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}

	// Empty baseRef → returns (nil, nil) per implementation.
	commits, err := j.CommitLog("", "", dir)
	if err != nil || commits != nil {
		t.Errorf("CommitLog(empty base) = (%v, %v), want (nil, nil)", commits, err)
	}

	// Add a commit on top of main so there is something to enumerate.
	if err := os.WriteFile(filepath.Join(dir, "extra.txt"), []byte("extra\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runJJ(t, dir, "file", "track", "extra.txt")
	runJJWithUser(t, dir, "commit", "-m", "add extra")

	base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")
	commits, err = j.CommitLog(base, "", dir)
	if err != nil {
		t.Fatalf("CommitLog: %v", err)
	}
	if len(commits) == 0 {
		t.Fatal("CommitLog returned no commits")
	}
	// Subjects come from description.first_line(); we wrote "add extra".
	found := false
	for _, c := range commits {
		if strings.Contains(c.Message, "add extra") {
			found = true
		}
	}
	if !found {
		t.Errorf("CommitLog did not surface our commit subject; got %+v", commits)
	}

	if _, err := j.CommitLog("does-not-exist", "", dir); err == nil {
		t.Error("CommitLog with unknown base should error")
	}
}

func TestJJVCS_WorkingTreeFingerprint_ChangesWithEdits(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	withCwd(t, dir)

	j := &JJVCS{}
	first := j.WorkingTreeFingerprint()
	if first == "" {
		t.Fatal("WorkingTreeFingerprint returned empty for a valid repo")
	}

	if err := os.WriteFile(filepath.Join(dir, "fingerprint.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runJJ(t, dir, "file", "track", "fingerprint.txt")

	second := j.WorkingTreeFingerprint()
	if second == first {
		t.Error("WorkingTreeFingerprint did not change after a working-copy edit")
	}
}

func TestJJVCS_UntrackedFiles_AlwaysNil(t *testing.T) {
	j := &JJVCS{}
	got, err := j.UntrackedFiles("anywhere")
	if err != nil || got != nil {
		t.Errorf("UntrackedFiles = (%v, %v), want (nil, nil)", got, err)
	}
}

func TestJJVCS_AllTrackedFiles(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	files, err := j.AllTrackedFiles(dir)
	if err != nil {
		t.Fatalf("AllTrackedFiles: %v", err)
	}
	found := false
	for _, f := range files {
		if f == "app.txt" {
			found = true
		}
	}
	if !found {
		t.Errorf("AllTrackedFiles did not include app.txt; got %v", files)
	}
}

func TestJJVCS_RemoteBranches_FromOriginClone(t *testing.T) {
	work := initTestJJCloneWithOriginMain(t)
	j := &JJVCS{}
	branches, err := j.RemoteBranches(work)
	if err != nil {
		t.Fatalf("RemoteBranches: %v", err)
	}
	// "main" is on origin in the seed; "git" remote (the colocated bridge)
	// must be filtered out so we don't see duplicates.
	if len(branches) != 1 || branches[0] != "main" {
		t.Errorf("RemoteBranches = %v, want [main]", branches)
	}
}

func TestJJVCS_RemoteBranches_LocalOnlyReturnsNil(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	branches, err := j.RemoteBranches(dir)
	if err != nil {
		t.Fatalf("RemoteBranches: %v", err)
	}
	if len(branches) != 0 {
		t.Errorf("RemoteBranches on local-only = %v, want empty", branches)
	}
}

func TestJJVCS_FileStatusInRepo(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")
	if err := os.WriteFile(filepath.Join(dir, "app.txt"), []byte("base\nedit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if got := j.FileStatusInRepo("app.txt", base, dir); got != "modified" {
		t.Errorf("FileStatusInRepo(app.txt) = %q, want modified", got)
	}
	if got := j.FileStatusInRepo("not-changed.txt", base, dir); got != "" {
		t.Errorf("FileStatusInRepo(not-changed) = %q, want empty", got)
	}
}

func TestJJVCS_ChangedFilesAndDiffBetweenSHAs(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	mainSHA := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")

	if err := os.WriteFile(filepath.Join(dir, "between.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runJJ(t, dir, "file", "track", "between.txt")
	runJJWithUser(t, dir, "commit", "-m", "add between")
	headSHA := runJJ(t, dir, "log", "-r", "@-", "--no-graph", "-T", "commit_id")

	changes, err := j.ChangedFilesBetweenSHAs(mainSHA, headSHA, dir)
	if err != nil {
		t.Fatalf("ChangedFilesBetweenSHAs: %v", err)
	}
	assertFileChangesEqual(t, changes, []FileChange{{Path: "between.txt", Status: "added"}})

	hunks, err := j.FileDiffBetweenSHAs("between.txt", "", mainSHA, headSHA, dir, false)
	if err != nil {
		t.Fatalf("FileDiffBetweenSHAs: %v", err)
	}
	if len(hunks) == 0 {
		t.Error("FileDiffBetweenSHAs returned no hunks")
	}
}

func TestJJVCS_HasObject(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	mainSHA := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")
	if !j.HasObject(mainSHA, dir) {
		t.Error("HasObject for known sha = false")
	}
	if j.HasObject("0123456789abcdef0123456789abcdef01234567", dir) {
		t.Error("HasObject for fabricated sha = true")
	}
}

func TestJJVCS_DiffNumstat(t *testing.T) {
	config := filepath.Join(t.TempDir(), "config.toml")
	writeFile(t, config, "diff.git.show-path-prefix = false\n")
	t.Setenv("JJ_CONFIG", config)
	t.Setenv("COLUMNS", "40")
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	if got, err := j.DiffNumstat("", dir); err != nil || got != nil {
		t.Errorf("DiffNumstat(empty) = (%v, %v), want (nil, nil)", got, err)
	}

	base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")
	longPath := filepath.Join("sub", strings.Repeat("long name ", 6)+"file.txt")
	writeFile(t, filepath.Join(dir, longPath), strings.Repeat("added\n", 500))
	writeFile(t, filepath.Join(dir, "app.txt"), "changed\nagain\n")
	want := map[string]NumstatEntry{
		"app.txt": {Additions: 2, Deletions: 1},
		longPath:  {Additions: 500},
	}
	got, err := j.DiffNumstat(base, dir)
	if err != nil {
		t.Fatalf("DiffNumstat: %v", err)
	}
	assertNumstatEqual(t, got, want)

	runJJWithUser(t, dir, "commit", "-m", "large edit")
	writeFile(t, filepath.Join(dir, "app.txt"), "base\n")
	got, err = j.DiffNumstatBetweenSHAs(base, "@-", dir)
	if err != nil {
		t.Fatal(err)
	}
	assertNumstatEqual(t, got, want)
}

func TestJJVCS_DiffNumstatBetweenSHAsRequiresBoth(t *testing.T) {
	j := &JJVCS{}
	if _, err := j.DiffNumstatBetweenSHAs("", "abc", t.TempDir()); err == nil {
		t.Fatal("expected error for empty base")
	}
	if _, err := j.DiffNumstatBetweenSHAs("abc", "  ", t.TempDir()); err == nil {
		t.Fatal("expected error for empty head")
	}
}

func TestJJVCS_DiffNumstatBetweenSHAsWithFakeJJ(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake jj shim is a POSIX shell script")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "jj")
	script := `#!/bin/sh
# Drop jj global flags then dispatch on the subcommand.
while [ $# -gt 0 ]; do
  case "$1" in
    --no-pager|--color) shift; [ "$1" = "never" ] && shift; continue ;;
    *) break ;;
  esac
done
case "$1" in
  log) echo "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa" ;;
  diff) printf '%s\n' 'diff --git a/app.txt b/app.txt' '--- a/app.txt' '+++ b/app.txt' '@@ -1,0 +2 @@' '+new' ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	got, err := (&JJVCS{}).DiffNumstatBetweenSHAs(
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		t.TempDir(),
	)
	if err != nil {
		t.Fatal(err)
	}
	if entry, ok := got["app.txt"]; !ok || entry.Additions != 1 {
		t.Fatalf("got %#v, want app.txt +1", got)
	}
}

func TestJJVCS_DiffNumstatBetweenSHAsResolveError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake jj shim is a POSIX shell script")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "jj")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if _, err := (&JJVCS{}).DiffNumstatBetweenSHAs("deadbeef", "cafebabe", t.TempDir()); err == nil {
		t.Fatal("expected resolve/diff error from failing jj")
	}
}

func TestJJVCS_FileContentAtRef(t *testing.T) {
	dir := initTestJJRepoWithLocalMain(t)
	j := &JJVCS{}
	base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")

	got, err := j.FileContentAtRef("app.txt", base, dir)
	if err != nil {
		t.Fatalf("FileContentAtRef: %v", err)
	}
	if got != "base\n" {
		t.Errorf("FileContentAtRef = %q, want %q", got, "base\n")
	}

	// Missing file at a valid commit returns "" with nil error (matches ReadFileAtSHA).
	got, err = j.FileContentAtRef("missing.txt", base, dir)
	if err != nil || got != "" {
		t.Errorf("FileContentAtRef(missing) = (%q, %v), want (\"\", nil)", got, err)
	}
}

func TestIsJJRootCommitID(t *testing.T) {
	if !isJJRootCommitID("0000000000000000000000000000000000000000") {
		t.Error("expected true for canonical root commit id")
	}
	if !isJJRootCommitID("  0000000000000000000000000000000000000000  ") {
		t.Error("expected trim before compare")
	}
	if isJJRootCommitID("deadbeef") {
		t.Error("expected false for non-root")
	}
	if isJJRootCommitID("") {
		t.Error("expected false for empty")
	}
}

func TestLooksLikeHexPrefix(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"abcd", true},
		{"ABCDEF1234", true},
		{"abc", false},  // too short
		{"abcg", false}, // non-hex
		{"main", false}, // bookmark name
		{"", false},
		{"abc-def", false},
	}
	for _, c := range cases {
		if got := looksLikeHexPrefix(c.in); got != c.want {
			t.Errorf("looksLikeHexPrefix(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestIsSimpleJJBookmarkName(t *testing.T) {
	cases := []struct {
		in   string
		want bool
	}{
		{"main", true},
		{"feature/x", true},
		{"name with space", false},
		{"name@remote", false},
		{"a|b", false},
		{"a&b", false},
		{"a~b", false},
		{"a:b", false},
		{"(parens)", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isSimpleJJBookmarkName(c.in); got != c.want {
			t.Errorf("isSimpleJJBookmarkName(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

// Regression test for issue #858. Both operators are covered because they
// failed differently: "(" errored, "[" matched nothing and returned no diff
// with no error at all.
func TestJJVCS_PathsWithFilesetOperators(t *testing.T) {
	for _, dirName := range []string{"(group)", "[dynamic]", "(group)/[dynamic]"} {
		t.Run(dirName, func(t *testing.T) {
			dir := initTestJJRepoWithLocalMain(t)
			j := &JJVCS{}
			base := runJJ(t, dir, "log", "-r", "bookmarks(exact:\"main\")", "--no-graph", "-T", "commit_id")

			rel := filepath.Join("src", dirName, "page.tsx")
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, rel)), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, rel), []byte("export const a = 1;\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			withCwd(t, dir)

			changes, err := j.ChangedFilesFromBaseInDir(base, dir)
			if err != nil {
				t.Fatalf("ChangedFilesFromBaseInDir: %v", err)
			}
			if len(changes) == 0 {
				t.Fatalf("no changed files reported for %q", rel)
			}

			hunks, err := j.FileDiffUnified(rel, base, dir, false)
			if err != nil {
				t.Fatalf("FileDiffUnified(%q): %v", rel, err)
			}
			if len(hunks) == 0 {
				t.Errorf("FileDiffUnified(%q) returned no hunks; the path was parsed as a fileset expression", rel)
			}
		})
	}
}

func TestJJFileset(t *testing.T) {
	cases := map[string]string{
		"src/plain/page.tsx":      `file:"src/plain/page.tsx"`,
		"src/(group)/page.tsx":    `file:"src/(group)/page.tsx"`,
		"src/[slug]/page.tsx":     `file:"src/[slug]/page.tsx"`,
		`src/od"d/page.tsx`:       `file:"src/od\"d/page.tsx"`,
		`src/back\slash/page.tsx`: `file:"src/back\\slash/page.tsx"`,
	}
	for in, want := range cases {
		if got := jjFileset(in); got != want {
			t.Errorf("jjFileset(%q) = %q, want %q", in, got, want)
		}
	}
}

// fakeJJLogging puts a POSIX jj shim first on PATH that appends each
// subcommand line to a log, answers `log` with commitID, and answers `diff`
// with a one-line change to each requested file, except files whose name
// contains "nodiff". It returns the log path.
func fakeJJLogging(t *testing.T, commitID string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("fake jj shim is a POSIX shell script")
	}
	bin := t.TempDir()
	logPath := filepath.Join(bin, "calls.log")
	script := `#!/bin/sh
while [ $# -gt 0 ]; do
  case "$1" in
    --no-pager|--color) shift; [ "$1" = "never" ] && shift; continue ;;
    *) break ;;
  esac
done
echo "$*" >> "` + logPath + `"
case "$1" in
  log) echo "` + commitID + `" ;;
  diff)
    while [ $# -gt 0 ] && [ "$1" != "--" ]; do shift; done
    shift
    for a; do
      f=${a#file:}; f=$(echo "$f" | tr -d '"')
      case "$f" in *nodiff*) continue ;; esac
      printf '%s\n' "diff --git a/$f b/$f" "--- a/$f" "+++ b/$f" "@@ -1 +1 @@" "-old $f" "+new $f"
    done ;;
  *) echo "unexpected: $*" >&2; exit 1 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "jj"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

// countFakeJJCalls returns how many logged jj calls start with prefix.
func countFakeJJCalls(t *testing.T, logPath, prefix string) int {
	t.Helper()
	data, err := os.ReadFile(logPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

func TestResolveJJRevisionToCommitID_ReusesIDsJJPrinted(t *testing.T) {
	const id = "0123456789abcdef0123456789abcdef01234567"
	logPath := fakeJJLogging(t, id)
	dir := t.TempDir()

	got, err := jjCommitIDForRevset(dir, "trunk()")
	if err != nil || got != id {
		t.Fatalf("jjCommitIDForRevset = %q, %v; want %q", got, err, id)
	}
	for i := 0; i < 3; i++ {
		if got, err := ResolveJJRevisionToCommitID(dir, id); err != nil || got != id {
			t.Fatalf("ResolveJJRevisionToCommitID(%q) = %q, %v", id, got, err)
		}
	}
	if n := countFakeJJCalls(t, logPath, "log"); n != 1 {
		t.Fatalf("jj log ran %d times, want 1 (the id jj printed must not be looked up again)", n)
	}

	// A revset can move, so it is always asked of jj.
	if _, err := ResolveJJRevisionToCommitID(dir, "@"); err != nil {
		t.Fatal(err)
	}
	if n := countFakeJJCalls(t, logPath, "log"); n != 2 {
		t.Fatalf("jj log ran %d times after resolving @, want 2", n)
	}

	// Known ids are per directory: another repo must still ask jj.
	if _, err := ResolveJJRevisionToCommitID(t.TempDir(), id); err != nil {
		t.Fatal(err)
	}
	if n := countFakeJJCalls(t, logPath, "log"); n != 3 {
		t.Fatalf("jj log ran %d times after another dir, want 3", n)
	}
}

func TestJJVCS_FileDiffUnifiedResolvesBaseOncePerSession(t *testing.T) {
	const base = "89abcdef0123456789abcdef0123456789abcdef"
	logPath := fakeJJLogging(t, base)
	dir := t.TempDir()
	j := &JJVCS{}

	// Session start learns the base from a revset (merge base), then diffs
	// each eager file against it.
	if _, err := jjCommitIDForRevset(dir, "heads(ancestors(@) & ancestors(trunk()))"); err != nil {
		t.Fatal(err)
	}
	files := []string{"a.go", "b.go", "c.go", "d.go", "e.go"}
	for _, f := range files {
		hunks, err := j.FileDiffUnifiedCtx(context.Background(), f, base, dir, false)
		if err != nil {
			t.Fatalf("FileDiffUnifiedCtx(%s): %v", f, err)
		}
		if len(hunks) != 1 {
			t.Fatalf("FileDiffUnifiedCtx(%s) = %d hunks, want 1", f, len(hunks))
		}
	}
	if n := countFakeJJCalls(t, logPath, "log"); n != 1 {
		t.Errorf("jj log ran %d times for %d files, want 1", n, len(files))
	}
	if n := countFakeJJCalls(t, logPath, "diff --git"); n != len(files) {
		t.Errorf("jj diff --git ran %d times, want %d", n, len(files))
	}
}

func TestJJVCS_FileDiffsUnifiedCtxRunsOneDiff(t *testing.T) {
	const base = "89abcdef0123456789abcdef0123456789abcdef"
	logPath := fakeJJLogging(t, base)
	dir := t.TempDir()
	j := &JJVCS{}

	files := []string{"a.go", "b.go", "app/(group)/[id].tsx", "d.go", "e.go"}
	got, err := j.FileDiffsUnifiedCtx(context.Background(), files, base, dir, false)
	if err != nil {
		t.Fatalf("FileDiffsUnifiedCtx: %v", err)
	}
	if n := countFakeJJCalls(t, logPath, "diff --git"); n != 1 {
		t.Errorf("jj diff --git ran %d times for %d files, want 1", n, len(files))
	}
	if n := countFakeJJCalls(t, logPath, "log"); n > 1 {
		t.Errorf("jj log ran %d times, want at most 1 (one base lookup)", n)
	}
	for _, f := range files {
		want, err := j.FileDiffUnifiedCtx(context.Background(), f, base, dir, false)
		if err != nil {
			t.Fatalf("FileDiffUnifiedCtx(%s): %v", f, err)
		}
		if len(want) != 1 || !reflect.DeepEqual(got[f], want) {
			t.Errorf("%s: batched hunks %+v, want %+v (the single-file diff)", f, got[f], want)
		}
	}
}

// A file the batched output has no chunk for is left out, so the caller
// diffs it on its own.
func TestJJVCS_FileDiffsUnifiedCtxOmitsFilesWithoutAChunk(t *testing.T) {
	const base = "89abcdef0123456789abcdef0123456789abcdef"
	fakeJJLogging(t, base)
	got, err := (&JJVCS{}).FileDiffsUnifiedCtx(context.Background(), []string{"a.go", "nodiff.go"}, base, t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := got["a.go"]; !ok {
		t.Error("a.go missing from the batch result")
	}
	if _, ok := got["nodiff.go"]; ok {
		t.Error("nodiff.go is in the batch result, want it left out for the caller to diff alone")
	}
}

// More paths than one command takes are split across several jj diffs.
func TestJJVCS_FileDiffsUnifiedCtxSplitsLongPathLists(t *testing.T) {
	const base = "89abcdef0123456789abcdef0123456789abcdef"
	logPath := fakeJJLogging(t, base)
	files := make([]string, jjBatchDiffMaxPaths+1)
	for i := range files {
		files[i] = fmt.Sprintf("f%03d.go", i)
	}
	got, err := (&JJVCS{}).FileDiffsUnifiedCtx(context.Background(), files, base, t.TempDir(), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(files) {
		t.Errorf("got hunks for %d files, want %d", len(got), len(files))
	}
	if n := countFakeJJCalls(t, logPath, "diff --git"); n != 2 {
		t.Errorf("jj diff --git ran %d times, want 2", n)
	}
}
