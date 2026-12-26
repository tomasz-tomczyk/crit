package vcs

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

func TestParseNameStatus(t *testing.T) {
	input := "M\x00server.go\x00A\x00new.go\x00D\x00old.go\x00R100\x00old_name.go\x00new_name.go\x00" +
		"C75\x00src.go\x00copy.go\x00M\x00after.go\x00"
	changes := parseNameStatus(input)

	if len(changes) != 6 {
		t.Fatalf("expected 6 changes, got %d", len(changes))
	}
	if changes[0].Path != "server.go" || changes[0].Status != "modified" {
		t.Errorf("changes[0] = %+v", changes[0])
	}
	if changes[1].Path != "new.go" || changes[1].Status != "added" {
		t.Errorf("changes[1] = %+v", changes[1])
	}
	if changes[2].Path != "old.go" || changes[2].Status != "deleted" {
		t.Errorf("changes[2] = %+v", changes[2])
	}
	if changes[3].Path != "new_name.go" || changes[3].OldPath != "old_name.go" || changes[3].Status != "renamed" {
		t.Errorf("changes[3] = %+v", changes[3])
	}
	if changes[4].Path != "copy.go" || changes[4].OldPath != "" || changes[4].Status != "added" {
		t.Errorf("changes[4] = %+v", changes[4])
	}
	// The copy's second path must not shift the records that follow it.
	if changes[5].Path != "after.go" || changes[5].Status != "modified" {
		t.Errorf("changes[5] = %+v", changes[5])
	}
}

func TestParseNumstatOutput(t *testing.T) {
	// -z records: a rename has an empty path, then the old and new paths;
	// the old path's tabs must not be read as a record of their own.
	out := "3\t1\tmain.go\x00-\t-\timage.png\x00" +
		"2\t0\t\x00dir/a\tb\tc.md\x00dir/new.md\x00" +
		"1\t1\twith\ttab.md\x00"
	want := map[string]NumstatEntry{
		"main.go":      {Additions: 3, Deletions: 1},
		"image.png":    {},
		"dir/new.md":   {Additions: 2},
		"with\ttab.md": {Additions: 1, Deletions: 1},
	}
	if got := parseNumstatOutput([]byte(out)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseNameStatus_Empty(t *testing.T) {
	changes := parseNameStatus("")
	if len(changes) != 0 {
		t.Errorf("expected 0 changes, got %d", len(changes))
	}
}

func TestDedup(t *testing.T) {
	input := []FileChange{
		{Path: "a.go", Status: "modified"},
		{Path: "b.go", Status: "added"},
		{Path: "a.go", Status: "added"}, // duplicate
	}
	result := dedup(input)
	if len(result) != 2 {
		t.Fatalf("expected 2, got %d", len(result))
	}
	if result[0].Status != "modified" {
		t.Error("should keep first occurrence")
	}
}

func TestParseNormalUntrackedStatus(t *testing.T) {
	t.Run("returns explicit untracked files", func(t *testing.T) {
		out := []byte("1 .M N... 100644 100644 100644 abc abc tracked.go\x00? root file.txt\x00? line\nbreak.txt\x00")
		changes, needsFullScan := parseNormalUntrackedStatus(out)

		if needsFullScan {
			t.Fatal("needsFullScan = true, want false")
		}
		want := []FileChange{
			{Path: "root file.txt", Status: "untracked"},
			{Path: "line\nbreak.txt", Status: "untracked"},
		}
		if !reflect.DeepEqual(changes, want) {
			t.Fatalf("changes = %#v, want %#v", changes, want)
		}
	})

	t.Run("requests full scan for collapsed directory", func(t *testing.T) {
		changes, needsFullScan := parseNormalUntrackedStatus([]byte("? root.txt\x00? nested/\x00"))

		if !needsFullScan {
			t.Fatal("needsFullScan = false, want true")
		}
		if changes != nil {
			t.Fatalf("changes = %#v, want nil because the full scan supersedes them", changes)
		}
	})
}

func TestParseGitStatusSnapshot(t *testing.T) {
	out := []byte("1 M. N... 100644 100644 100644 head index staged file.go\x00" +
		"1 .D N... 100644 100644 000000 head index deleted.go\x00" +
		"2 R. N... 100644 100644 100644 head index R100 renamed.go\x00old.go\x00" +
		"u UU N... 100644 100644 100644 100644 one two three conflict.go\x00" +
		"? root file.txt\x00? nested/\x00")

	snapshot := parseGitStatusSnapshot(out)
	wantStaged := []FileChange{
		{Path: "staged file.go", Status: "modified"},
		{Path: "renamed.go", OldPath: "old.go", Status: "renamed"},
		{Path: "conflict.go", Status: "modified"},
	}
	wantUnstaged := []FileChange{
		{Path: "deleted.go", Status: "deleted"},
		{Path: "conflict.go", Status: "modified"},
	}
	wantUntracked := []FileChange{{Path: "root file.txt", Status: "untracked"}}
	if !reflect.DeepEqual(snapshot.staged, wantStaged) {
		t.Errorf("staged = %#v, want %#v", snapshot.staged, wantStaged)
	}
	if !reflect.DeepEqual(snapshot.unstaged, wantUnstaged) {
		t.Errorf("unstaged = %#v, want %#v", snapshot.unstaged, wantUnstaged)
	}
	if !reflect.DeepEqual(snapshot.untracked, wantUntracked) {
		t.Errorf("untracked = %#v, want %#v", snapshot.untracked, wantUntracked)
	}
	if !snapshot.needsUntrackedScan {
		t.Error("needsUntrackedScan = false, want true")
	}
}

func TestInitialGitChangesAndScopes(t *testing.T) {
	dir := initTestRepo(t)
	baseRef := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-b", "feature/snapshot")

	writeFile(t, filepath.Join(dir, "branch.go"), "package branch\n")
	gitT(t, dir, "add", "branch.go")
	gitT(t, dir, "commit", "-m", "branch change")
	writeFile(t, filepath.Join(dir, "staged.go"), "package staged\n")
	gitT(t, dir, "add", "staged.go")
	writeFile(t, filepath.Join(dir, "README.md"), "unstaged\n")
	writeFile(t, filepath.Join(dir, "untracked.go"), "package untracked\n")

	changes, scopes, ok, err := initialGitChangesAndScopes(baseRef, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ok = false, want true")
	}
	got := make(map[string]string)
	for _, change := range changes {
		got[change.Path] = change.Status
	}
	want := map[string]string{
		"README.md":    "modified",
		"branch.go":    "added",
		"staged.go":    "added",
		"untracked.go": "untracked",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("changes = %v, want %v", got, want)
	}
	if wantScopes := []string{"all", "branch", "staged", "unstaged"}; !reflect.DeepEqual(scopes, wantScopes) {
		t.Errorf("scopes = %v, want %v", scopes, wantScopes)
	}
}

func TestInitialGitChangesAndScopesFallsBackForOverlappingLayers(t *testing.T) {
	dir := initTestRepo(t)
	baseRef := gitT(t, dir, "rev-parse", "HEAD")
	original, err := os.ReadFile(filepath.Join(dir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "checkout", "-b", "feature/overlap")
	writeFile(t, filepath.Join(dir, "README.md"), "committed\n")
	gitT(t, dir, "add", "README.md")
	gitT(t, dir, "commit", "-m", "change readme")
	writeFile(t, filepath.Join(dir, "kept.go"), "package kept\n")
	gitT(t, dir, "add", "kept.go")
	gitT(t, dir, "commit", "-m", "keep change")
	writeFile(t, filepath.Join(dir, "README.md"), string(original))

	changes, scopes, ok, err := initialGitChangesAndScopes(baseRef, dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ok = false, want true")
	}
	want := []FileChange{{Path: "kept.go", Status: "added"}}
	if !reflect.DeepEqual(changes, want) {
		t.Errorf("changes = %#v, want %#v", changes, want)
	}
	if wantScopes := []string{"all", "branch", "unstaged"}; !reflect.DeepEqual(scopes, wantScopes) {
		t.Errorf("scopes = %v, want %v", scopes, wantScopes)
	}
}

func TestInitialGitChangesAndScopesPreservesStagedRename(t *testing.T) {
	dir := initTestRepo(t)
	gitT(t, dir, "mv", "README.md", "renamed readme.md")

	changes, scopes, ok, err := initialGitChangesAndScopes("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Fatal("ok = false, want true")
	}
	want := []FileChange{{Path: "renamed readme.md", OldPath: "README.md", Status: "renamed"}}
	if !reflect.DeepEqual(changes, want) {
		t.Errorf("changes = %#v, want %#v", changes, want)
	}
	if wantScopes := []string{"all", "staged"}; !reflect.DeepEqual(scopes, wantScopes) {
		t.Errorf("scopes = %v, want %v", scopes, wantScopes)
	}
}

func TestUntrackedFilesInDir(t *testing.T) {
	t.Run("returns standalone files and excludes ignored files", func(t *testing.T) {
		dir := initTestRepo(t)
		writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
		gitT(t, dir, "add", ".gitignore")
		gitT(t, dir, "commit", "-m", "add ignores")
		writeFile(t, filepath.Join(dir, "root file.txt"), "review me")
		writeFile(t, filepath.Join(dir, "ignored.log"), "ignore me")

		changes, err := untrackedFilesInDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		want := []FileChange{{Path: "root file.txt", Status: "untracked"}}
		if !reflect.DeepEqual(changes, want) {
			t.Fatalf("changes = %#v, want %#v", changes, want)
		}
	})

	t.Run("expands files inside an untracked directory", func(t *testing.T) {
		dir := initTestRepo(t)
		writeFile(t, filepath.Join(dir, ".gitignore"), "*.log\n")
		gitT(t, dir, "add", ".gitignore")
		gitT(t, dir, "commit", "-m", "add ignores")
		writeFile(t, filepath.Join(dir, "new-dir", "a.txt"), "a")
		writeFile(t, filepath.Join(dir, "new-dir", "sub", "b.txt"), "b")
		writeFile(t, filepath.Join(dir, "new-dir", "sub", "ignored.log"), "ignored")

		changes, err := untrackedFilesInDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		want := []FileChange{
			{Path: "new-dir/a.txt", Status: "untracked"},
			{Path: "new-dir/sub/b.txt", Status: "untracked"},
		}
		if !reflect.DeepEqual(changes, want) {
			t.Fatalf("changes = %#v, want %#v", changes, want)
		}
	})
}

func TestParseUnifiedDiff_Simple(t *testing.T) {
	diff := `diff --git a/file.go b/file.go
index abc..def 100644
--- a/file.go
+++ b/file.go
@@ -1,4 +1,5 @@
 package main

+import "fmt"
+
 func main() {
-	println("hello")
+	fmt.Println("hello")
 }
`
	hunks := ParseUnifiedDiff(diff)
	if len(hunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(hunks))
	}
	h := hunks[0]
	if h.OldStart != 1 || h.OldCount != 4 || h.NewStart != 1 || h.NewCount != 5 {
		t.Errorf("hunk header: old=%d,%d new=%d,%d", h.OldStart, h.OldCount, h.NewStart, h.NewCount)
	}

	// Count line types
	adds, dels, ctx := 0, 0, 0
	for _, l := range h.Lines {
		switch l.Type {
		case "add":
			adds++
		case "del":
			dels++
		case "context":
			ctx++
		}
	}
	if adds != 3 {
		t.Errorf("expected 3 adds, got %d", adds)
	}
	if dels != 1 {
		t.Errorf("expected 1 del, got %d", dels)
	}
	if ctx != 4 {
		// 4 context lines: "package main", (blank line), "func main() {", "}"
		t.Errorf("expected 4 context lines, got %d", ctx)
	}
}

func TestParseUnifiedDiff_MultipleHunks(t *testing.T) {
	diff := `--- a/file.go
+++ b/file.go
@@ -1,3 +1,3 @@
 line1
-line2
+line2_modified
 line3
@@ -10,3 +10,4 @@
 line10
 line11
+line11.5
 line12
`
	hunks := ParseUnifiedDiff(diff)
	if len(hunks) != 2 {
		t.Fatalf("expected 2 hunks, got %d", len(hunks))
	}
	if hunks[1].NewCount != 4 {
		t.Errorf("second hunk NewCount = %d, want 4", hunks[1].NewCount)
	}
}

func TestParseUnifiedDiff_Empty(t *testing.T) {
	hunks := ParseUnifiedDiff("")
	if len(hunks) != 0 {
		t.Errorf("expected 0 hunks, got %d", len(hunks))
	}
}

func TestParseUnifiedDiff_LineNumbers(t *testing.T) {
	diff := `--- a/file.go
+++ b/file.go
@@ -5,4 +5,5 @@
 context
-old line
+new line
+added line
 context2
`
	hunks := ParseUnifiedDiff(diff)
	if len(hunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(hunks))
	}
	lines := hunks[0].Lines
	// context: old=5, new=5
	if lines[0].OldNum != 5 || lines[0].NewNum != 5 {
		t.Errorf("context line: old=%d new=%d, want 5,5", lines[0].OldNum, lines[0].NewNum)
	}
	// del: old=6
	if lines[1].OldNum != 6 || lines[1].NewNum != 0 {
		t.Errorf("del line: old=%d new=%d, want 6,0", lines[1].OldNum, lines[1].NewNum)
	}
	// add: new=6
	if lines[2].OldNum != 0 || lines[2].NewNum != 6 {
		t.Errorf("add line: old=%d new=%d, want 0,6", lines[2].OldNum, lines[2].NewNum)
	}
	// add: new=7
	if lines[3].NewNum != 7 {
		t.Errorf("second add: new=%d, want 7", lines[3].NewNum)
	}
	// context2: old=7, new=8
	if lines[4].OldNum != 7 || lines[4].NewNum != 8 {
		t.Errorf("context2: old=%d new=%d, want 7,8", lines[4].OldNum, lines[4].NewNum)
	}
}

func TestFileDiffUnifiedNewFile(t *testing.T) {
	content := "line1\nline2\nline3\n"
	hunks := FileDiffUnifiedNewFile(content)
	if len(hunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(hunks))
	}
	h := hunks[0]
	if h.OldStart != 0 || h.OldCount != 0 {
		t.Errorf("old: %d,%d, want 0,0", h.OldStart, h.OldCount)
	}
	if h.NewStart != 1 || h.NewCount != 3 {
		t.Errorf("new: %d,%d, want 1,3", h.NewStart, h.NewCount)
	}
	if len(h.Lines) != 3 {
		t.Fatalf("expected 3 lines, got %d", len(h.Lines))
	}
	for i, l := range h.Lines {
		if l.Type != "add" {
			t.Errorf("line %d type = %q, want add", i, l.Type)
		}
		if l.NewNum != i+1 {
			t.Errorf("line %d NewNum = %d, want %d", i, l.NewNum, i+1)
		}
	}
}

func TestFileDiffUnifiedNewFile_Empty(t *testing.T) {
	hunks := FileDiffUnifiedNewFile("")
	if len(hunks) != 0 {
		t.Errorf("expected 0 hunks for empty content, got %d", len(hunks))
	}
}

func TestChangedFiles_RealRepo(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Modify a file
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Modified")
	// Add a new file
	testutil.WriteFile(t, filepath.Join(dir, "new.go"), "package main")

	changes, err := ChangedFiles()
	if err != nil {
		t.Fatal(err)
	}

	if len(changes) < 2 {
		t.Fatalf("expected at least 2 changes, got %d: %+v", len(changes), changes)
	}

	paths := map[string]string{}
	for _, c := range changes {
		paths[c.Path] = c.Status
	}
	if paths["README.md"] != "modified" {
		t.Errorf("README.md status = %q, want modified", paths["README.md"])
	}
	if paths["new.go"] != "untracked" {
		t.Errorf("new.go status = %q, want untracked", paths["new.go"])
	}
}

func TestChangedFiles_FeatureBranch(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Create a feature branch and add a file
	testutil.Git(t, dir, "checkout", "-b", "feature/test")
	testutil.WriteFile(t, filepath.Join(dir, "feature.go"), "package main")
	testutil.Git(t, dir, "add", "feature.go")
	testutil.Git(t, dir, "commit", "-m", "add feature")

	// Also modify a file without committing
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Updated")

	changes, err := ChangedFiles()
	if err != nil {
		t.Fatal(err)
	}

	paths := map[string]string{}
	for _, c := range changes {
		paths[c.Path] = c.Status
	}
	if _, ok := paths["feature.go"]; !ok {
		t.Error("expected feature.go in changes")
	}
	if _, ok := paths["README.md"]; !ok {
		t.Error("expected README.md in changes")
	}
}

func TestFileDiffUnified_RealRepo(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Modify README.md
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Modified\n\nNew content\n")
	testutil.Git(t, dir, "add", "README.md")

	hunks, err := fileDiffUnified("README.md", "HEAD", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hunks) == 0 {
		t.Error("expected at least one hunk")
	}
}

func TestWorkingTreeFingerprint_RealRepo(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	fp1 := WorkingTreeFingerprint()

	testutil.WriteFile(t, filepath.Join(dir, "new.txt"), "hello")
	fp2 := WorkingTreeFingerprint()

	if fp1 == fp2 {
		t.Error("fingerprint should change after adding a file")
	}
}

func TestCurrentBranch_RealRepo(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	branch := CurrentBranch()
	if branch != "main" {
		t.Errorf("CurrentBranch = %q, want main", branch)
	}

	testutil.Git(t, dir, "checkout", "-b", "feature/test")
	branch = CurrentBranch()
	if branch != "feature/test" {
		t.Errorf("CurrentBranch = %q, want feature/test", branch)
	}
}

func TestRepoRoot_RealRepo(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	root, err := RepoRoot()
	if err != nil {
		t.Fatal(err)
	}
	// Resolve symlinks for comparison (macOS /var -> /private/var)
	expectedDir, _ := filepath.EvalSymlinks(dir)
	actualRoot, _ := filepath.EvalSymlinks(root)
	if actualRoot != expectedDir {
		t.Errorf("RepoRoot = %q, want %q", actualRoot, expectedDir)
	}
}

func TestDefaultBranchOverride(t *testing.T) {
	// Save and restore global state
	origOverride := defaultBranchOverride
	origResult := defaultBranchResult
	t.Cleanup(func() {
		defaultBranchOverride = origOverride
		ResetDefaultBranchOnceForTest()
		defaultBranchResult = origResult
	})

	// Without override, auto-detection runs (result may vary by environment).
	// We only test that the override takes precedence.
	defaultBranchOverride = "uat"
	if got := DefaultBranch(); got != "uat" {
		t.Errorf("DefaultBranch() = %q, want %q", got, "uat")
	}

	// Changing the override is reflected immediately (no cache involved).
	defaultBranchOverride = "develop"
	if got := DefaultBranch(); got != "develop" {
		t.Errorf("DefaultBranch() = %q, want %q", got, "develop")
	}

	// Clearing the override falls back to auto-detection via sync.Once.
	defaultBranchOverride = ""
	ResetDefaultBranchOnceForTest()
	defaultBranchResult = ""
	// Just verify it doesn't panic and returns something non-empty.
	if got := DefaultBranch(); got == "" {
		t.Error("DefaultBranch() returned empty string without override")
	}
}

func TestRemoteBranches(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Create a bare remote and push branches
	bare := t.TempDir()
	testutil.Git(t, bare, "init", "--bare")
	testutil.Git(t, dir, "remote", "add", "origin", bare)
	testutil.Git(t, dir, "push", "origin", "main")

	testutil.Git(t, dir, "checkout", "-b", "production")
	testutil.WriteFile(t, filepath.Join(dir, "prod.go"), "package main\n")
	testutil.Git(t, dir, "add", "prod.go")
	testutil.Git(t, dir, "commit", "-m", "prod")
	testutil.Git(t, dir, "push", "origin", "production")

	testutil.Git(t, dir, "checkout", "main")

	// A clone has a symbolic origin/HEAD ref, which git shortens to "origin".
	testutil.Git(t, dir, "remote", "set-head", "origin", "main")

	branches, err := RemoteBranches(dir)
	if err != nil {
		t.Fatalf("RemoteBranches: %v", err)
	}

	if want := []string{"main", "production"}; !slices.Equal(branches, want) {
		t.Errorf("RemoteBranches() = %v, want %v", branches, want)
	}
}

func TestChangedFilesBranch(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Record the main branch commit as base ref
	baseRef := testutil.Git(t, dir, "rev-parse", "HEAD")

	// Create a feature branch and commit a change
	testutil.Git(t, dir, "checkout", "-b", "feature/scoped")
	testutil.WriteFile(t, filepath.Join(dir, "feature.go"), "package main\n\nfunc Feature() {}\n")
	testutil.Git(t, dir, "add", "feature.go")
	testutil.Git(t, dir, "commit", "-m", "add feature")

	changes, err := changedFilesBranch(baseRef)
	if err != nil {
		t.Fatal(err)
	}

	if len(changes) != 1 {
		t.Fatalf("expected 1 change, got %d: %+v", len(changes), changes)
	}
	if changes[0].Path != "feature.go" || changes[0].Status != "added" {
		t.Errorf("change = %+v, want {Path:feature.go Status:added}", changes[0])
	}
}

// TestMergeBase_OriginMain verifies that MergeBase("origin/main") works correctly
// when a feature branch is based on origin/main and local main is behind.
// This is the scenario from https://github.com/tomasz-tomczyk/crit/issues/313.
func TestMergeBase_OriginMain(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Set up a bare remote and push main
	bare := t.TempDir()
	testutil.Git(t, bare, "init", "--bare")
	testutil.Git(t, dir, "remote", "add", "origin", bare)
	testutil.Git(t, dir, "push", "origin", "main")

	// Record local main's commit
	localMainSHA := testutil.Git(t, dir, "rev-parse", "main")

	// Advance origin/main by committing on main and pushing, then resetting local main back
	testutil.WriteFile(t, filepath.Join(dir, "upstream.go"), "package main\n")
	testutil.Git(t, dir, "add", "upstream.go")
	testutil.Git(t, dir, "commit", "-m", "upstream commit")
	testutil.Git(t, dir, "push", "origin", "main")
	// Reset local main back to simulate not fast-forwarding
	testutil.Git(t, dir, "reset", "--hard", localMainSHA)

	// Fetch in the original repo so origin/main is ahead of local main
	testutil.Git(t, dir, "fetch", "origin")
	originMainSHA := testutil.Git(t, dir, "rev-parse", "origin/main")

	// Sanity: origin/main should be ahead of local main
	if localMainSHA == originMainSHA {
		t.Fatal("origin/main should be ahead of local main")
	}

	// Create a feature branch based on origin/main (the reporter's workflow)
	testutil.Git(t, dir, "checkout", "-b", "feature/test", "origin/main")
	testutil.WriteFile(t, filepath.Join(dir, "feature.go"), "package main\n")
	testutil.Git(t, dir, "add", "feature.go")
	testutil.Git(t, dir, "commit", "-m", "feature commit")

	// MergeBase against "origin/main" should give origin/main's SHA (tight diff)
	mb, err := MergeBase("origin/main")
	if err != nil {
		t.Fatalf("MergeBase(origin/main) failed: %v", err)
	}
	if mb != originMainSHA {
		t.Errorf("MergeBase(origin/main) = %s, want %s", mb[:12], originMainSHA[:12])
	}

	// MergeBase against local "main" gives the older SHA (bloated diff)
	mbLocal, err := MergeBase("main")
	if err != nil {
		t.Fatalf("MergeBase(main) failed: %v", err)
	}
	if mbLocal != localMainSHA {
		t.Errorf("MergeBase(main) = %s, want %s", mbLocal[:12], localMainSHA[:12])
	}

	// changedFilesBranch with origin/main merge-base should only show feature.go
	changes, err := changedFilesBranch(mb)
	if err != nil {
		t.Fatal(err)
	}
	paths := map[string]string{}
	for _, c := range changes {
		paths[c.Path] = c.Status
	}
	if _, ok := paths["feature.go"]; !ok {
		t.Errorf("feature.go missing from changes: %v", paths)
	}
	if _, ok := paths["upstream.go"]; ok {
		t.Errorf("upstream.go should NOT appear when diffing against origin/main")
	}

	// changedFilesBranch with local main merge-base incorrectly shows upstream.go too
	changesLocal, err := changedFilesBranch(mbLocal)
	if err != nil {
		t.Fatal(err)
	}
	localPaths := map[string]string{}
	for _, c := range changesLocal {
		localPaths[c.Path] = c.Status
	}
	if _, ok := localPaths["upstream.go"]; !ok {
		t.Errorf("upstream.go should appear when diffing against stale local main")
	}
}

// TestDefaultBaseRef_PrefersOrigin verifies that when origin/<defaultBranch>
// exists, defaultBaseRef returns it instead of the bare local name. This is
// the fix for https://github.com/tomasz-tomczyk/crit/issues/377 — auto-detect
// should diff against the remote-tracking ref so a stale local main doesn't
// produce a bloated diff.
func TestDefaultBaseRef_PrefersOrigin(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// No remote yet — should fall back to the bare local name.
	ResetDefaultBranchOnceForTest()
	defaultBranchResult = ""
	if got := DefaultBaseRef(); got != "main" {
		t.Errorf("without remote: DefaultBaseRef() = %q, want %q", got, "main")
	}

	// Add a remote and push so refs/remotes/origin/main exists.
	bare := t.TempDir()
	testutil.Git(t, bare, "init", "--bare")
	testutil.Git(t, dir, "remote", "add", "origin", bare)
	testutil.Git(t, dir, "push", "origin", "main")

	ResetDefaultBranchOnceForTest()
	defaultBranchResult = ""
	if got := DefaultBaseRef(); got != "origin/main" {
		t.Errorf("with remote: DefaultBaseRef() = %q, want %q", got, "origin/main")
	}

	// Override should suppress remote preference — user picked the ref.
	SetDefaultBranchOverride("custom")
	defer SetDefaultBranchOverride("")
	if got := DefaultBaseRef(); got != "custom" {
		t.Errorf("with override: DefaultBaseRef() = %q, want %q", got, "custom")
	}
}

func TestDefaultBaseRef_OriginBranchWithSlash(t *testing.T) {
	ClearGitEnvForTest(t)
	dir := testutil.InitTestRepo(t)
	t.Chdir(dir)
	ResetDefaultBranchOnceForTest()
	t.Cleanup(ResetDefaultBranchOnceForTest)

	testutil.Git(t, dir, "update-ref", "refs/remotes/origin/release/stable", "HEAD")
	testutil.Git(t, dir, "symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/release/stable")

	if got, want := DefaultBaseRef(), "origin/release/stable"; got != want {
		t.Fatalf("DefaultBaseRef() = %q, want %q", got, want)
	}
}

// TestMergeBase_FallsBackToOriginWhenLocalMissing covers the worktree-off-bare
// scenario where the local default branch ref doesn't exist (only the remote-
// tracking ref does). MergeBase("main") must transparently fall back to
// origin/main so callers don't have to special-case it.
func TestMergeBase_FallsBackToOriginWhenLocalMissing(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	bare := t.TempDir()
	testutil.Git(t, bare, "init", "--bare")
	testutil.Git(t, dir, "remote", "add", "origin", bare)
	testutil.Git(t, dir, "push", "origin", "main")
	originMainSHA := testutil.Git(t, dir, "rev-parse", "origin/main")

	testutil.Git(t, dir, "checkout", "-b", "feature/no-local-main", "origin/main")
	testutil.WriteFile(t, filepath.Join(dir, "feature.go"), "package main\n")
	testutil.Git(t, dir, "add", "feature.go")
	testutil.Git(t, dir, "commit", "-m", "feature commit")

	// Delete local main so only origin/main remains — the bare-repo-worktree case
	testutil.Git(t, dir, "branch", "-D", "main")

	mb, err := MergeBase("main")
	if err != nil {
		t.Fatalf("MergeBase(main) should fall back to origin/main: %v", err)
	}
	if mb != originMainSHA {
		t.Errorf("MergeBase(main) = %s, want origin/main %s", mb[:12], originMainSHA[:12])
	}
}

func TestChangedFilesBranch_EmptyBaseRef(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	changes, err := changedFilesBranch("")
	if err != nil {
		t.Fatal(err)
	}
	if changes != nil {
		t.Errorf("expected nil for empty baseRef, got %+v", changes)
	}
}

func TestChangedFilesStaged(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Stage a modification without committing
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Staged change")
	testutil.Git(t, dir, "add", "README.md")

	staged, err := changedFilesStaged()
	if err != nil {
		t.Fatal(err)
	}

	paths := map[string]string{}
	for _, c := range staged {
		paths[c.Path] = c.Status
	}
	if paths["README.md"] != "modified" {
		t.Errorf("expected README.md as modified in staged, got %+v", staged)
	}

	// Unstaged should NOT contain the staged file
	unstaged, err := changedFilesUnstaged()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range unstaged {
		if c.Path == "README.md" {
			t.Error("README.md should not appear in unstaged after being staged")
		}
	}
}

func TestChangedFilesUnstaged(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Modify a tracked file without staging
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Unstaged change")

	unstaged, err := changedFilesUnstaged()
	if err != nil {
		t.Fatal(err)
	}

	paths := map[string]string{}
	for _, c := range unstaged {
		paths[c.Path] = c.Status
	}
	if paths["README.md"] != "modified" {
		t.Errorf("expected README.md as modified in unstaged, got %+v", unstaged)
	}

	// Staged should NOT contain the unstaged file
	staged, err := changedFilesStaged()
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range staged {
		if c.Path == "README.md" {
			t.Error("README.md should not appear in staged when only unstaged")
		}
	}
}

func TestChangedFilesUnstaged_IncludesUntracked(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Create an untracked file
	testutil.WriteFile(t, filepath.Join(dir, "untracked.go"), "package main")

	unstaged, err := changedFilesUnstaged()
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, c := range unstaged {
		if c.Path == "untracked.go" && c.Status == "untracked" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected untracked.go in unstaged changes, got %+v", unstaged)
	}
}

func TestChangedFilesScoped_Dispatcher(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	baseRef := testutil.Git(t, dir, "rev-parse", "HEAD")

	// Create a feature branch with a committed change
	testutil.Git(t, dir, "checkout", "-b", "feature/dispatch")
	testutil.WriteFile(t, filepath.Join(dir, "branch.go"), "package main")
	testutil.Git(t, dir, "add", "branch.go")
	testutil.Git(t, dir, "commit", "-m", "branch change")

	// Stage a file
	testutil.WriteFile(t, filepath.Join(dir, "staged.go"), "package main")
	testutil.Git(t, dir, "add", "staged.go")

	// Leave a file unstaged
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Unstaged")

	// Test "branch" scope
	branchChanges, err := ChangedFilesScoped("branch", baseRef)
	if err != nil {
		t.Fatal(err)
	}
	branchPaths := map[string]bool{}
	for _, c := range branchChanges {
		branchPaths[c.Path] = true
	}
	if !branchPaths["branch.go"] {
		t.Error("branch scope should include branch.go")
	}

	// Test "staged" scope
	stagedChanges, err := ChangedFilesScoped("staged", "")
	if err != nil {
		t.Fatal(err)
	}
	stagedPaths := map[string]bool{}
	for _, c := range stagedChanges {
		stagedPaths[c.Path] = true
	}
	if !stagedPaths["staged.go"] {
		t.Error("staged scope should include staged.go")
	}

	// Test "unstaged" scope
	unstagedChanges, err := ChangedFilesScoped("unstaged", "")
	if err != nil {
		t.Fatal(err)
	}
	unstagedPaths := map[string]bool{}
	for _, c := range unstagedChanges {
		unstagedPaths[c.Path] = true
	}
	if !unstagedPaths["README.md"] {
		t.Error("unstaged scope should include README.md")
	}

	// Test default scope (falls back to ChangedFiles)
	defaultChanges, err := ChangedFilesScoped("", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(defaultChanges) == 0 {
		t.Error("default scope should return changes via ChangedFiles()")
	}
}

func TestFileDiffScoped_Default(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Modify and stage a change
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Default scope\n")
	testutil.Git(t, dir, "add", "README.md")

	hunks, err := FileDiffScoped("README.md", "", "HEAD", dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hunks) == 0 {
		t.Error("expected diff hunks for default scope (delegates to fileDiffUnified)")
	}
}

func TestFileDiffScoped_BranchEmptyBaseRef(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	hunks, err := FileDiffScoped("README.md", "branch", "", dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if hunks != nil {
		t.Errorf("expected nil for branch scope with empty baseRef, got %+v", hunks)
	}
}

func TestFileDiffScoped_DifferentHunksPerScope(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	baseRef := testutil.Git(t, dir, "rev-parse", "HEAD")

	// Commit a change on a branch
	testutil.Git(t, dir, "checkout", "-b", "feature/multi-scope")
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Branch change\n")
	testutil.Git(t, dir, "add", "README.md")
	testutil.Git(t, dir, "commit", "-m", "branch edit")

	// Stage a further change
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Branch change\n\nStaged line\n")
	testutil.Git(t, dir, "add", "README.md")

	// Make an unstaged change on top
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Branch change\n\nStaged line\nUnstaged line\n")

	branchHunks, err := FileDiffScoped("README.md", "branch", baseRef, dir, false)
	if err != nil {
		t.Fatal(err)
	}

	stagedHunks, err := FileDiffScoped("README.md", "staged", "", dir, false)
	if err != nil {
		t.Fatal(err)
	}

	unstagedHunks, err := FileDiffScoped("README.md", "unstaged", "", dir, false)
	if err != nil {
		t.Fatal(err)
	}

	// All three scopes should return hunks
	if len(branchHunks) == 0 {
		t.Error("expected branch hunks")
	}
	if len(stagedHunks) == 0 {
		t.Error("expected staged hunks")
	}
	if len(unstagedHunks) == 0 {
		t.Error("expected unstaged hunks")
	}

	// The hunks should differ because each scope sees a different diff.
	// Branch scope: "# Test" -> "# Branch change\n\nStaged line\n" (committed content vs base)
	// Wait — branch is baseRef..HEAD so it only sees committed changes, not staged/unstaged.
	// Staged scope: committed content -> staged content (adding "Staged line")
	// Unstaged scope: staged content -> working tree (adding "Unstaged line")

	// Count total add lines per scope to verify they differ
	countAdds := func(hunks []DiffHunk) int {
		n := 0
		for _, h := range hunks {
			for _, l := range h.Lines {
				if l.Type == "add" {
					n++
				}
			}
		}
		return n
	}

	branchAdds := countAdds(branchHunks)
	stagedAdds := countAdds(stagedHunks)
	unstagedAdds := countAdds(unstagedHunks)

	// Branch sees: "# Test" -> "# Branch change" (the committed state)
	// Staged sees: "# Branch change" -> "# Branch change\n\nStaged line"
	// Unstaged sees: "# Branch change\n\nStaged line" -> "# Branch change\n\nStaged line\nUnstaged line"
	// So each scope should have different add counts.
	if branchAdds == stagedAdds && stagedAdds == unstagedAdds {
		t.Errorf("expected different add counts per scope, all were %d", branchAdds)
	}
}

// TestParseUnifiedDiff_BlankContextLines verifies that blank context lines
// (empty lines in the source that appear as bare empty lines in diff output
// without a leading space, e.g. when diff.suppressBlankEmpty is set) are
// correctly treated as context lines and don't desync line numbers.
func TestParseUnifiedDiff_BlankContextLines(t *testing.T) {
	// Simulate a diff where blank context lines have no leading space.
	// This happens when git's diff.suppressBlankEmpty config is true,
	// or with some git versions that strip trailing whitespace from blank lines.
	diff := "--- a/file.ex\n+++ b/file.ex\n@@ -1,5 +1,5 @@\n line1\n\n line3\n-old\n+new\n line5\n"
	// The empty line between "line1" and "line3" has NO leading space.
	// It should be treated as a context line.

	hunks := ParseUnifiedDiff(diff)
	if len(hunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(hunks))
	}

	h := hunks[0]

	// Count line types
	adds, dels, ctx := 0, 0, 0
	for _, l := range h.Lines {
		switch l.Type {
		case "add":
			adds++
		case "del":
			dels++
		case "context":
			ctx++
		}
	}

	// With the blank line properly handled as context:
	// line1 (ctx), blank (ctx), line3 (ctx), old (del), new (add), line5 (ctx) = 4 ctx, 1 del, 1 add
	if adds != 1 {
		t.Errorf("expected 1 add, got %d", adds)
	}
	if dels != 1 {
		t.Errorf("expected 1 del, got %d", dels)
	}
	if ctx != 4 {
		t.Errorf("expected 4 context lines (including blank), got %d", ctx)
	}

	// Verify line numbers are correct (not desynced by the blank line)
	// Expected: line1 (old=1,new=1), blank (old=2,new=2), line3 (old=3,new=3),
	//           old (old=4), new (new=4), line5 (old=5,new=5)
	if len(h.Lines) != 6 {
		t.Fatalf("expected 6 lines, got %d", len(h.Lines))
	}

	// Check the del line has correct old line number
	delLine := h.Lines[3]
	if delLine.Type != "del" || delLine.OldNum != 4 {
		t.Errorf("del line: type=%q oldNum=%d, want type=del oldNum=4", delLine.Type, delLine.OldNum)
	}

	// Check the add line has correct new line number
	addLine := h.Lines[4]
	if addLine.Type != "add" || addLine.NewNum != 4 {
		t.Errorf("add line: type=%q newNum=%d, want type=add newNum=4", addLine.Type, addLine.NewNum)
	}

	// Check last context line has correct numbers
	lastLine := h.Lines[5]
	if lastLine.OldNum != 5 || lastLine.NewNum != 5 {
		t.Errorf("last context: old=%d new=%d, want 5,5", lastLine.OldNum, lastLine.NewNum)
	}
}

// TestFileDiff_SuppressBlankEmpty verifies correct parsing when
// git's diff.suppressBlankEmpty config strips leading spaces from blank context lines.
func TestFileDiff_SuppressBlankEmpty(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	origDir, _ := os.Getwd()
	os.Chdir(dir)
	defer os.Chdir(origDir)

	// Enable suppressBlankEmpty
	testutil.Git(t, dir, "config", "diff.suppressBlankEmpty", "true")

	// File with blank lines between code blocks
	original := "func A() {\n}\n\nfunc B() {\n\treturn old\n}\n\nfunc C() {\n}\n"
	modified := "func A() {\n}\n\nfunc B() {\n\treturn new\n}\n\nfunc C() {\n}\n"

	testutil.WriteFile(t, filepath.Join(dir, "code.go"), original)
	testutil.Git(t, dir, "add", "code.go")
	testutil.Git(t, dir, "commit", "-m", "add code")

	testutil.WriteFile(t, filepath.Join(dir, "code.go"), modified)

	hunks, err := fileDiffUnified("code.go", "HEAD", dir, false)
	if err != nil {
		t.Fatal(err)
	}

	if len(hunks) == 0 {
		t.Fatal("expected at least one hunk")
	}

	// Verify the del/add lines are correctly identified
	var foundDel, foundAdd bool
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Type == "del" && strings.Contains(l.Content, "return old") {
				foundDel = true
			}
			if l.Type == "add" && strings.Contains(l.Content, "return new") {
				foundAdd = true
			}
		}
	}
	if !foundDel {
		t.Error("missing del line with 'return old'")
	}
	if !foundAdd {
		t.Error("missing add line with 'return new'")
	}

	// Verify blank lines are preserved as context (not dropped)
	blankContextCount := 0
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Type == "context" && l.Content == "" {
				blankContextCount++
			}
		}
	}
	if blankContextCount == 0 {
		t.Error("blank context lines were dropped — suppressBlankEmpty handling broken")
	}
	t.Logf("blank context lines found: %d", blankContextCount)
}

// TestParseUnifiedDiff_BlankContextAtEndOfHunk verifies that a bare blank
// context line at the very end of a hunk is correctly consumed.
func TestParseUnifiedDiff_BlankContextAtEndOfHunk(t *testing.T) {
	// Hunk: line1 (ctx), old (del), new (add), blank-at-end (ctx),
	// followed by a second hunk.
	diff := "--- a/f.txt\n+++ b/f.txt\n@@ -1,3 +1,3 @@\n line1\n-old\n+new\n\n@@ -10,2 +10,2 @@\n-x\n+y\n"

	hunks := ParseUnifiedDiff(diff)
	if len(hunks) != 2 {
		t.Fatalf("expected 2 hunks, got %d", len(hunks))
	}

	h := hunks[0]
	if len(h.Lines) != 4 {
		t.Fatalf("expected 4 lines in first hunk, got %d", len(h.Lines))
	}

	last := h.Lines[3]
	if last.Type != "context" {
		t.Errorf("last line type=%q, want context", last.Type)
	}
	if last.Content != "" {
		t.Errorf("last line content=%q, want empty string", last.Content)
	}
	if last.OldNum != 3 || last.NewNum != 3 {
		t.Errorf("last line numbers: old=%d new=%d, want 3,3", last.OldNum, last.NewNum)
	}
}

// TestParseUnifiedDiff_BlankContextAtEndOfDiff verifies that one or more bare
// blank context lines at the very end of the entire diff string (as produced by
// git when diff.suppressBlankEmpty is enabled) are preserved instead of stripped.
func TestParseUnifiedDiff_BlankContextAtEndOfDiff(t *testing.T) {
	t.Run("single trailing blank context line", func(t *testing.T) {
		diff := "--- a/f.txt\n+++ b/f.txt\n@@ -1,3 +1,3 @@\n-old\n+new\n line2\n\n"
		hunks := ParseUnifiedDiff(diff)
		if len(hunks) != 1 {
			t.Fatalf("expected 1 hunk, got %d", len(hunks))
		}
		h := hunks[0]
		if len(h.Lines) != 4 {
			t.Fatalf("expected 4 lines, got %d", len(h.Lines))
		}
		last := h.Lines[3]
		if last.Type != "context" || last.Content != "" || last.OldNum != 3 || last.NewNum != 3 {
			t.Errorf("last line = %+v, want context \"\" at old=3,new=3", last)
		}
	})

	t.Run("multiple trailing blank context lines", func(t *testing.T) {
		diff := "--- a/f.txt\n+++ b/f.txt\n@@ -1,4 +1,4 @@\n-old\n+new\n line2\n\n\n"
		hunks := ParseUnifiedDiff(diff)
		if len(hunks) != 1 {
			t.Fatalf("expected 1 hunk, got %d", len(hunks))
		}
		h := hunks[0]
		if len(h.Lines) != 5 {
			t.Fatalf("expected 5 lines, got %d", len(h.Lines))
		}
		for idx, wantLine := range map[int]int{3: 3, 4: 4} {
			l := h.Lines[idx]
			if l.Type != "context" || l.Content != "" || l.OldNum != wantLine || l.NewNum != wantLine {
				t.Errorf("line %d = %+v, want context \"\" at old=%d,new=%d", idx, l, wantLine, wantLine)
			}
		}
	})

	t.Run("extra trailing blank line after full hunk is not consumed", func(t *testing.T) {
		diff := "--- a/f.txt\n+++ b/f.txt\n@@ -1,2 +1,2 @@\n-old\n+new\n line2\n\n"
		hunks := ParseUnifiedDiff(diff)
		if len(hunks) != 1 {
			t.Fatalf("expected 1 hunk, got %d", len(hunks))
		}
		if len(hunks[0].Lines) != 3 {
			t.Fatalf("expected 3 lines, got %d: %+v", len(hunks[0].Lines), hunks[0].Lines)
		}
	})
}

// TestFileDiff_SuppressBlankEmptyTrailingContext verifies end-to-end with real
// git output that a bare blank context line at the very end of the final hunk
// preserves the hunk's declared old/new line counts.
func TestFileDiff_SuppressBlankEmptyTrailingContext(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	testutil.Git(t, dir, "config", "diff.suppressBlankEmpty", "true")

	// The 3rd context line after the edit is a blank line at the end of the file,
	// so the diff output ends with "\n\n" under diff.suppressBlankEmpty=true.
	original := "line1\nold\nline3\nline4\n\n"
	modified := "line1\nnew\nline3\nline4\n\n"

	testutil.WriteFile(t, filepath.Join(dir, "trailing.txt"), original)
	testutil.Git(t, dir, "add", "trailing.txt")
	testutil.Git(t, dir, "commit", "-m", "add trailing.txt")

	testutil.WriteFile(t, filepath.Join(dir, "trailing.txt"), modified)

	hunks, err := fileDiffUnified("trailing.txt", "HEAD", dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(hunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(hunks))
	}

	h := hunks[0]
	oldParsed, newParsed := 0, 0
	for _, l := range h.Lines {
		switch l.Type {
		case "context":
			oldParsed++
			newParsed++
		case "del":
			oldParsed++
		case "add":
			newParsed++
		}
	}
	if oldParsed != h.OldCount || newParsed != h.NewCount {
		t.Fatalf("parsed counts (old=%d, new=%d) != declared (old=%d, new=%d); lines=%+v",
			oldParsed, newParsed, h.OldCount, h.NewCount, h.Lines)
	}
	last := h.Lines[len(h.Lines)-1]
	if last.Type != "context" || last.Content != "" {
		t.Errorf("last line = %+v, want trailing blank context line", last)
	}
}

// TestParseUnifiedDiff_ConsecutiveBlankContextLines verifies that multiple
// consecutive bare blank lines are each treated as context lines.
func TestParseUnifiedDiff_ConsecutiveBlankContextLines(t *testing.T) {
	// Hunk with two consecutive blank context lines between content.
	// line1 (ctx), blank (ctx), blank (ctx), old (del), new (add), line5 (ctx)
	diff := "--- a/f.txt\n+++ b/f.txt\n@@ -1,5 +1,5 @@\n line1\n\n\n-old\n+new\n line5\n"

	hunks := ParseUnifiedDiff(diff)
	if len(hunks) != 1 {
		t.Fatalf("expected 1 hunk, got %d", len(hunks))
	}

	h := hunks[0]
	if len(h.Lines) != 6 {
		t.Fatalf("expected 6 lines, got %d", len(h.Lines))
	}

	// Lines[1] and Lines[2] should both be blank context lines
	for _, i := range []int{1, 2} {
		l := h.Lines[i]
		if l.Type != "context" || l.Content != "" {
			t.Errorf("line %d: type=%q content=%q, want context with empty content", i, l.Type, l.Content)
		}
	}

	// Verify line numbers didn't desync
	delLine := h.Lines[3]
	if delLine.Type != "del" || delLine.OldNum != 4 {
		t.Errorf("del line: type=%q oldNum=%d, want del at 4", delLine.Type, delLine.OldNum)
	}
	addLine := h.Lines[4]
	if addLine.Type != "add" || addLine.NewNum != 4 {
		t.Errorf("add line: type=%q newNum=%d, want add at 4", addLine.Type, addLine.NewNum)
	}
	lastLine := h.Lines[5]
	if lastLine.OldNum != 5 || lastLine.NewNum != 5 {
		t.Errorf("last context: old=%d new=%d, want 5,5", lastLine.OldNum, lastLine.NewNum)
	}
}

// TestParseUnifiedDiff_MultipleHunksWithBlankLines verifies that blank context
// lines in multiple hunks are each handled independently.
func TestParseUnifiedDiff_MultipleHunksWithBlankLines(t *testing.T) {
	// Two hunks, each containing a bare blank context line.
	diff := "--- a/f.txt\n+++ b/f.txt\n" +
		"@@ -1,4 +1,4 @@\n line1\n\n-old1\n+new1\n line4\n" +
		"@@ -10,4 +10,4 @@\n line10\n\n-old2\n+new2\n line13\n"

	hunks := ParseUnifiedDiff(diff)
	if len(hunks) != 2 {
		t.Fatalf("expected 2 hunks, got %d", len(hunks))
	}

	for i, h := range hunks {
		// Each hunk: content (ctx), blank (ctx), old (del), new (add), content (ctx)
		if len(h.Lines) != 5 {
			t.Errorf("hunk %d: expected 5 lines, got %d", i, len(h.Lines))
			continue
		}

		blank := h.Lines[1]
		if blank.Type != "context" || blank.Content != "" {
			t.Errorf("hunk %d blank line: type=%q content=%q, want context with empty", i, blank.Type, blank.Content)
		}

		del := h.Lines[2]
		if del.Type != "del" {
			t.Errorf("hunk %d: line 2 type=%q, want del", i, del.Type)
		}

		add := h.Lines[3]
		if add.Type != "add" {
			t.Errorf("hunk %d: line 3 type=%q, want add", i, add.Type)
		}
	}

	// Verify line numbers in second hunk
	h2 := hunks[1]
	if h2.Lines[0].OldNum != 10 || h2.Lines[0].NewNum != 10 {
		t.Errorf("hunk 2 first line: old=%d new=%d, want 10,10", h2.Lines[0].OldNum, h2.Lines[0].NewNum)
	}
	if h2.Lines[1].OldNum != 11 || h2.Lines[1].NewNum != 11 {
		t.Errorf("hunk 2 blank line: old=%d new=%d, want 11,11", h2.Lines[1].OldNum, h2.Lines[1].NewNum)
	}
}

func TestCommitLog(t *testing.T) {
	dir := testutil.InitTestRepo(t)

	// Record the main branch commit as base ref
	baseRef := testutil.Git(t, dir, "rev-parse", "HEAD")

	// Create a feature branch with two commits
	testutil.Git(t, dir, "checkout", "-b", "feature/commits")
	testutil.WriteFile(t, filepath.Join(dir, "a.go"), "package main\n\nfunc A() {}\n")
	testutil.Git(t, dir, "add", "a.go")
	testutil.Git(t, dir, "commit", "-m", "add function A")

	testutil.WriteFile(t, filepath.Join(dir, "b.go"), "package main\n\nfunc B() {}\n")
	testutil.Git(t, dir, "add", "b.go")
	testutil.Git(t, dir, "commit", "-m", "add function B")

	commits, err := CommitLog(baseRef, "", dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(commits) != 2 {
		t.Fatalf("expected 2 commits, got %d", len(commits))
	}

	// Newest commit first
	if commits[0].Message != "add function B" {
		t.Errorf("commits[0].Message = %q, want %q", commits[0].Message, "add function B")
	}
	if commits[1].Message != "add function A" {
		t.Errorf("commits[1].Message = %q, want %q", commits[1].Message, "add function A")
	}

	// Short SHAs should be 7 characters
	for i, c := range commits {
		if len(c.ShortSHA) != 7 {
			t.Errorf("commits[%d].ShortSHA = %q, want 7 chars", i, c.ShortSHA)
		}
		if c.SHA == "" {
			t.Errorf("commits[%d].SHA is empty", i)
		}
		if c.Author == "" {
			t.Errorf("commits[%d].Author is empty", i)
		}
		if c.Date == "" {
			t.Errorf("commits[%d].Date is empty", i)
		}
		// SHA should start with ShortSHA
		if !strings.HasPrefix(c.SHA, c.ShortSHA) {
			t.Errorf("commits[%d].SHA %q does not start with ShortSHA %q", i, c.SHA, c.ShortSHA)
		}
	}
}

func TestCommitLogEmpty(t *testing.T) {
	dir := testutil.InitTestRepo(t)

	// Empty baseRef should return nil
	commits, err := CommitLog("", "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if commits != nil {
		t.Errorf("expected nil for empty baseRef, got %+v", commits)
	}
}

func TestCommitLog_BetweenSHAs(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	baseRef := testutil.Git(t, dir, "rev-parse", "HEAD")

	testutil.Git(t, dir, "checkout", "-b", "feature/range-head")
	testutil.WriteFile(t, filepath.Join(dir, "a.go"), "package main\n\nfunc A() {}\n")
	testutil.Git(t, dir, "add", "a.go")
	testutil.Git(t, dir, "commit", "-m", "A")
	shaA := testutil.Git(t, dir, "rev-parse", "HEAD")

	testutil.WriteFile(t, filepath.Join(dir, "b.go"), "package main\n\nfunc B() {}\n")
	testutil.Git(t, dir, "add", "b.go")
	testutil.Git(t, dir, "commit", "-m", "B")
	shaB := testutil.Git(t, dir, "rev-parse", "HEAD")

	testutil.WriteFile(t, filepath.Join(dir, "c.go"), "package main\n\nfunc C() {}\n")
	testutil.Git(t, dir, "add", "c.go")
	testutil.Git(t, dir, "commit", "-m", "C")

	// HEAD is at C; explicit head=B should return only [B, A].
	commits, err := CommitLog(baseRef, shaB, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 2 {
		t.Fatalf("CommitLog(base, B, dir) = %d commits, want 2", len(commits))
	}
	if commits[0].Message != "B" || commits[1].Message != "A" {
		t.Errorf("messages = [%q, %q], want [B, A]", commits[0].Message, commits[1].Message)
	}

	// Explicit head=A should return only [A].
	commits, err = CommitLog(baseRef, shaA, dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 1 || commits[0].Message != "A" {
		t.Fatalf("CommitLog(base, A, dir) = %+v, want [A]", commits)
	}

	// Empty headRef should default to HEAD (working-tree behavior, returns C, B, A).
	commits, err = CommitLog(baseRef, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 3 {
		t.Fatalf("CommitLog(base, \"\", dir) = %d commits, want 3", len(commits))
	}
	if commits[0].Message != "C" {
		t.Errorf("commits[0].Message = %q, want C", commits[0].Message)
	}
}

func TestChangedFilesForCommit(t *testing.T) {
	dir := testutil.InitTestRepo(t)

	// Create a feature branch with two commits
	testutil.Git(t, dir, "checkout", "-b", "feature/commit-files")
	testutil.WriteFile(t, filepath.Join(dir, "a.txt"), "hello\n")
	testutil.Git(t, dir, "add", "a.txt")
	testutil.Git(t, dir, "commit", "-m", "add a.txt")

	// Second commit: add b.txt and modify a.txt
	testutil.WriteFile(t, filepath.Join(dir, "b.txt"), "world\n")
	testutil.WriteFile(t, filepath.Join(dir, "a.txt"), "hello modified\n")
	testutil.Git(t, dir, "add", "a.txt", "b.txt")
	testutil.Git(t, dir, "commit", "-m", "add b.txt and modify a.txt")

	// Get HEAD SHA
	sha := testutil.Git(t, dir, "rev-parse", "HEAD")

	changes, err := ChangedFilesForCommit(sha, dir)
	if err != nil {
		t.Fatal(err)
	}

	if len(changes) != 2 {
		t.Fatalf("expected 2 changes, got %d: %+v", len(changes), changes)
	}

	paths := map[string]string{}
	for _, c := range changes {
		paths[c.Path] = c.Status
	}
	if paths["a.txt"] != "modified" {
		t.Errorf("a.txt status = %q, want modified", paths["a.txt"])
	}
	if paths["b.txt"] != "added" {
		t.Errorf("b.txt status = %q, want added", paths["b.txt"])
	}
}

// Every commit CommitLog lists can be picked in the UI, merges included, so
// the file list has to match what FileDiffForCommit shows for it.
func TestChangedFilesForCommit_MergeAndRoot(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	root := testutil.Git(t, dir, "rev-parse", "HEAD")

	testutil.Git(t, dir, "checkout", "-b", "feature/merge")
	testutil.WriteFile(t, filepath.Join(dir, "feature.txt"), "feature\n")
	testutil.Git(t, dir, "add", "feature.txt")
	testutil.Git(t, dir, "commit", "-m", "feature work")

	testutil.Git(t, dir, "checkout", "main")
	testutil.WriteFile(t, filepath.Join(dir, "main.txt"), "main\n")
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Changed on main\n")
	testutil.Git(t, dir, "add", ".")
	testutil.Git(t, dir, "commit", "-m", "main moves on")

	testutil.Git(t, dir, "checkout", "feature/merge")
	testutil.Git(t, dir, "merge", "--no-edit", "main")
	merge := testutil.Git(t, dir, "rev-parse", "HEAD")

	tests := []struct {
		name string
		sha  string
		want []FileChange
	}{
		{"merge", merge, []FileChange{
			{Path: "README.md", Status: "modified"},
			{Path: "main.txt", Status: "added"},
		}},
		{"root", root, []FileChange{{Path: "README.md", Status: "added"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ChangedFilesForCommit(tt.sha, dir)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
			for _, fc := range got {
				hunks, err := FileDiffForCommit(fc.Path, tt.sha, dir, false)
				if err != nil {
					t.Fatal(err)
				}
				if len(hunks) == 0 {
					t.Errorf("FileDiffForCommit(%q) returned no hunks", fc.Path)
				}
			}
		})
	}

	if _, err := ChangedFilesForCommit("deadbeefdeadbeef", dir); err == nil {
		t.Error("expected an error for an unknown commit")
	}
}

func TestFileDiffForCommit(t *testing.T) {
	dir := testutil.InitTestRepo(t)

	// Create a feature branch and commit a file
	testutil.Git(t, dir, "checkout", "-b", "feature/commit-diff")
	testutil.WriteFile(t, filepath.Join(dir, "code.go"), "package main\n\nfunc Hello() {}\n")
	testutil.Git(t, dir, "add", "code.go")
	testutil.Git(t, dir, "commit", "-m", "add code.go")

	// Get HEAD SHA
	sha := testutil.Git(t, dir, "rev-parse", "HEAD")

	hunks, err := FileDiffForCommit("code.go", sha, dir, false)
	if err != nil {
		t.Fatal(err)
	}

	if len(hunks) == 0 {
		t.Fatal("expected at least one hunk")
	}

	// Verify the hunk contains add lines for the new file
	addCount := 0
	for _, h := range hunks {
		for _, l := range h.Lines {
			if l.Type == "add" {
				addCount++
			}
		}
	}
	if addCount != 3 {
		t.Errorf("expected 3 add lines, got %d", addCount)
	}
}

func TestAllTrackedFiles_RealRepo(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	testutil.WriteFile(t, filepath.Join(dir, "src/main.go"), "package main")
	testutil.WriteFile(t, filepath.Join(dir, "src/util.go"), "package main")
	testutil.WriteFile(t, filepath.Join(dir, "docs/readme.md"), "# docs")
	testutil.Git(t, dir, "add", ".")
	testutil.Git(t, dir, "commit", "-m", "add files")

	files, err := AllTrackedFiles(dir)
	if err != nil {
		t.Fatal(err)
	}

	expected := map[string]bool{
		"README.md":      true,
		"src/main.go":    true,
		"src/util.go":    true,
		"docs/readme.md": true,
	}
	if len(files) != len(expected) {
		t.Fatalf("expected %d files, got %d: %v", len(expected), len(files), files)
	}
	for _, f := range files {
		if !expected[f] {
			t.Errorf("unexpected file: %s", f)
		}
	}
}

func TestAllTrackedFiles_IncludesUntracked(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	testutil.WriteFile(t, filepath.Join(dir, "new.txt"), "hello")

	files, err := AllTrackedFiles(dir)
	if err != nil {
		t.Fatal(err)
	}

	found := false
	for _, f := range files {
		if f == "new.txt" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected untracked file new.txt in results, got: %v", files)
	}
}

func TestAllTrackedFiles_ExcludesGitignored(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	testutil.WriteFile(t, filepath.Join(dir, ".gitignore"), "*.log\nbuild/\n")
	testutil.WriteFile(t, filepath.Join(dir, "app.log"), "log data")
	testutil.WriteFile(t, filepath.Join(dir, "build/out.bin"), "binary")
	testutil.WriteFile(t, filepath.Join(dir, "keep.txt"), "keep")
	testutil.Git(t, dir, "add", ".gitignore", "keep.txt")
	testutil.Git(t, dir, "commit", "-m", "add files")

	files, err := AllTrackedFiles(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range files {
		if f == "app.log" || strings.HasPrefix(f, "build/") {
			t.Errorf("gitignored file should not appear: %s", f)
		}
	}
}

func TestWalkFiles_BasicDirectory(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "file1.txt"), "hello")
	testutil.WriteFile(t, filepath.Join(dir, "sub/file2.go"), "package sub")
	testutil.WriteFile(t, filepath.Join(dir, "sub/deep/file3.md"), "# deep")

	files, err := WalkFiles(dir)
	if err != nil {
		t.Fatal(err)
	}

	expected := map[string]bool{
		"file1.txt":         true,
		"sub/file2.go":      true,
		"sub/deep/file3.md": true,
	}
	if len(files) != len(expected) {
		t.Fatalf("expected %d files, got %d: %v", len(expected), len(files), files)
	}
	for _, f := range files {
		if !expected[f] {
			t.Errorf("unexpected file: %s", f)
		}
	}
}

func TestWalkFiles_SkipsHiddenDirs(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, ".git/config"), "git config")
	testutil.WriteFile(t, filepath.Join(dir, ".hidden/secret"), "shh")
	testutil.WriteFile(t, filepath.Join(dir, "visible.txt"), "hello")

	files, err := WalkFiles(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range files {
		if strings.HasPrefix(f, ".git/") || strings.HasPrefix(f, ".hidden/") {
			t.Errorf("hidden dir file should not appear: %s", f)
		}
	}
	if len(files) != 1 || files[0] != "visible.txt" {
		t.Errorf("expected [visible.txt], got %v", files)
	}
}

func TestWalkFiles_DotPrefixedRoot(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, ".dotfiles")
	testutil.WriteFile(t, filepath.Join(dir, "bashrc"), "alias ls='ls -la'")
	testutil.WriteFile(t, filepath.Join(dir, "vimrc"), "set number")

	files, err := WalkFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 {
		t.Fatalf("expected 2 files from dot-prefixed root, got %d: %v", len(files), files)
	}
}

func TestWalkFiles_SkipsNodeModules(t *testing.T) {
	dir := t.TempDir()
	testutil.WriteFile(t, filepath.Join(dir, "index.js"), "console.log('hi')")
	testutil.WriteFile(t, filepath.Join(dir, "node_modules/pkg/index.js"), "module")

	files, err := WalkFiles(dir)
	if err != nil {
		t.Fatal(err)
	}

	for _, f := range files {
		if strings.HasPrefix(f, "node_modules/") {
			t.Errorf("node_modules file should not appear: %s", f)
		}
	}
}

func TestDiffNumstat(t *testing.T) {
	dir := testutil.InitTestRepo(t)

	testutil.WriteFile(t, filepath.Join(dir, "stats.go"), "package main\n\nfunc hello() {}\n")
	testutil.Git(t, dir, "add", "stats.go")
	testutil.Git(t, dir, "commit", "-m", "add stats.go")
	testutil.Git(t, dir, "checkout", "-b", "feature-numstat")
	testutil.WriteFile(t, filepath.Join(dir, "stats.go"), "package main\n\nfunc hello() {\n\tfmt.Println(\"hi\")\n}\n\nfunc world() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "newfile.txt"), "line1\nline2\nline3\n")
	testutil.Git(t, dir, "add", "stats.go", "newfile.txt")
	testutil.Git(t, dir, "commit", "-m", "modify stats and add newfile")

	base := strings.TrimSpace(testutil.Git(t, dir, "merge-base", "main", "HEAD"))
	stats, err := DiffNumstatDir(base, dir)
	if err != nil {
		t.Fatalf("DiffNumstat failed: %v", err)
	}

	if s, ok := stats["stats.go"]; !ok {
		t.Fatal("missing stats.go in numstat output")
	} else if s.Additions != 5 || s.Deletions != 1 {
		t.Errorf("stats.go: got +%d/-%d, want +5/-1", s.Additions, s.Deletions)
	}

	if s, ok := stats["newfile.txt"]; !ok {
		t.Fatal("missing newfile.txt in numstat output")
	} else if s.Additions != 3 || s.Deletions != 0 {
		t.Errorf("newfile.txt: got +%d/-%d, want +3/-0", s.Additions, s.Deletions)
	}
}

func TestDiffNumstatBetweenSHAs(t *testing.T) {
	dir := testutil.InitTestRepo(t)

	testutil.WriteFile(t, filepath.Join(dir, "stats.go"), "package main\n\nfunc hello() {}\n")
	testutil.Git(t, dir, "add", "stats.go")
	testutil.Git(t, dir, "commit", "-m", "add stats.go")
	base := strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD"))

	testutil.Git(t, dir, "checkout", "-b", "feature-numstat-between")
	testutil.WriteFile(t, filepath.Join(dir, "stats.go"), "package main\n\nfunc hello() {\n\tfmt.Println(\"hi\")\n}\n\nfunc world() {}\n")
	testutil.WriteFile(t, filepath.Join(dir, "newfile.txt"), "line1\nline2\nline3\n")
	testutil.Git(t, dir, "add", "stats.go", "newfile.txt")
	testutil.Git(t, dir, "commit", "-m", "modify stats and add newfile")
	head := strings.TrimSpace(testutil.Git(t, dir, "rev-parse", "HEAD"))

	// Dirty WT must not affect between-SHA numstat.
	testutil.WriteFile(t, filepath.Join(dir, "stats.go"), "package main\n\nfunc dirty() {}\n")

	stats, err := DiffNumstatBetweenSHAs(base, head, dir)
	if err != nil {
		t.Fatalf("DiffNumstatBetweenSHAs failed: %v", err)
	}
	if s, ok := stats["stats.go"]; !ok {
		t.Fatal("missing stats.go in between-SHA numstat")
	} else if s.Additions != 5 || s.Deletions != 1 {
		t.Errorf("stats.go: got +%d/-%d, want +5/-1 (HeadSHA, not dirty WT)", s.Additions, s.Deletions)
	}
	if s, ok := stats["newfile.txt"]; !ok {
		t.Fatal("missing newfile.txt")
	} else if s.Additions != 3 || s.Deletions != 0 {
		t.Errorf("newfile.txt: got +%d/-%d, want +3/-0", s.Additions, s.Deletions)
	}

	if _, err := DiffNumstatBetweenSHAs("", head, dir); err == nil {
		t.Fatal("expected error for empty base SHA")
	}
}

func TestDiffNumstatBinary(t *testing.T) {
	dir := testutil.InitTestRepo(t)

	testutil.WriteFile(t, filepath.Join(dir, "notes.txt"), "hello\n")
	testutil.Git(t, dir, "add", "notes.txt")
	testutil.Git(t, dir, "commit", "-m", "add notes")
	testutil.Git(t, dir, "checkout", "-b", "feature-binary")

	binPath := filepath.Join(dir, "image.png")
	os.WriteFile(binPath, []byte{0x89, 0x50, 0x4E, 0x47, 0x00, 0x00}, 0644)
	testutil.Git(t, dir, "add", "image.png")
	testutil.Git(t, dir, "commit", "-m", "add binary")

	base := strings.TrimSpace(testutil.Git(t, dir, "merge-base", "main", "HEAD"))
	stats, err := DiffNumstatDir(base, dir)
	if err != nil {
		t.Fatalf("DiffNumstat failed: %v", err)
	}

	if s, ok := stats["image.png"]; !ok {
		t.Fatal("missing image.png in numstat output")
	} else if s.Additions != 0 || s.Deletions != 0 {
		t.Errorf("image.png: got +%d/-%d, want +0/-0", s.Additions, s.Deletions)
	}
}

func TestFileDiffForCommit_RootCommit(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	// Get the initial (root) commit SHA.
	sha := testutil.Git(t, dir, "rev-parse", "HEAD")

	hunks, err := FileDiffForCommit("README.md", sha, dir, false)
	if err != nil {
		t.Fatalf("FileDiffForCommit on root commit: %v", err)
	}
	if len(hunks) == 0 {
		t.Error("expected hunks for root commit diff")
	}
}

func TestFileDiffForCommit_NormalCommit(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	testutil.WriteFile(t, filepath.Join(dir, "README.md"), "# Test\n\nUpdated content\n")
	testutil.Git(t, dir, "add", "README.md")
	testutil.Git(t, dir, "commit", "-m", "update readme")
	sha := testutil.Git(t, dir, "rev-parse", "HEAD")

	hunks, err := FileDiffForCommit("README.md", sha, dir, false)
	if err != nil {
		t.Fatalf("FileDiffForCommit: %v", err)
	}
	if len(hunks) == 0 {
		t.Error("expected hunks for modified file commit")
	}
}

func TestFileDiffForCommit_FileNotInCommit(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	testutil.WriteFile(t, filepath.Join(dir, "other.go"), "package main")
	testutil.Git(t, dir, "add", "other.go")
	testutil.Git(t, dir, "commit", "-m", "add other")
	sha := testutil.Git(t, dir, "rev-parse", "HEAD")

	// README.md was not changed in this commit.
	hunks, err := FileDiffForCommit("README.md", sha, dir, false)
	if err != nil {
		t.Fatalf("FileDiffForCommit: %v", err)
	}
	if len(hunks) != 0 {
		t.Errorf("expected 0 hunks for file not in commit, got %d", len(hunks))
	}
}

// Without -z, git C-quotes paths with non-ASCII bytes ("d\303\251but.md"), so
// every listing that reads paths from git must ask for them verbatim.
func TestPathListings_NonASCIIPaths(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	t.Chdir(dir)

	testutil.WriteFile(t, filepath.Join(dir, "début.md"), "a\n")
	testutil.WriteFile(t, filepath.Join(dir, "réflexion/vérification.md"), "a\nb\nc\n")
	testutil.Git(t, dir, "add", ".")
	testutil.Git(t, dir, "commit", "-m", "accented paths")
	base := testutil.Git(t, dir, "rev-parse", "HEAD")

	testutil.Git(t, dir, "checkout", "-b", "feature/accents")
	testutil.WriteFile(t, filepath.Join(dir, "début.md"), "a\nb\n")
	testutil.Git(t, dir, "mv", "réflexion/vérification.md", "réflexion/vérifié.md")
	testutil.Git(t, dir, "commit", "-am", "edit and rename")
	head := testutil.Git(t, dir, "rev-parse", "HEAD")
	testutil.WriteFile(t, filepath.Join(dir, "à-lire.md"), "new\n")

	edited := FileChange{Path: "début.md", Status: "modified"}
	renamed := FileChange{Path: "réflexion/vérifié.md", OldPath: "réflexion/vérification.md", Status: "renamed"}
	untracked := FileChange{Path: "à-lire.md", Status: "untracked"}
	tests := []struct {
		name string
		list func() ([]FileChange, error)
		want []FileChange
	}{
		{"branch", func() ([]FileChange, error) { return changedFilesBranch(base) }, []FileChange{edited, renamed}},
		{"between SHAs", func() ([]FileChange, error) { return ChangedFilesBetweenSHAs(base, head, dir) }, []FileChange{edited, renamed}},
		{"base to working tree", func() ([]FileChange, error) { return changedFilesFromBase(base) }, []FileChange{edited, renamed, untracked}},
		// diff-tree is plumbing: no rename detection unless asked.
		{"commit", func() ([]FileChange, error) { return ChangedFilesForCommit(head, dir) }, []FileChange{
			edited,
			{Path: "réflexion/vérification.md", Status: "deleted"},
			{Path: "réflexion/vérifié.md", Status: "added"},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.list()
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}

	stats, err := DiffNumstatDir(base, dir)
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := stats["début.md"]; !ok || s.Additions != 1 || s.Deletions != 0 {
		t.Errorf("numstat début.md = %+v (found %v), want +1/-0; stats = %+v", s, ok, stats)
	}
	if _, ok := stats["réflexion/vérifié.md"]; !ok {
		t.Errorf("numstat missing the renamed file; stats = %+v", stats)
	}

	files, err := AllTrackedFiles(dir)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]bool{}
	for _, f := range files {
		listed[f] = true
	}
	for _, want := range []string{"début.md", "réflexion/vérifié.md", "à-lire.md"} {
		if !listed[want] {
			t.Errorf("AllTrackedFiles missing %q: %q", want, files)
		}
	}

	if got := fileStatusInRepo("réflexion/vérifié.md", dir, base); got != "added" {
		t.Errorf("fileStatusInRepo = %q, want added", got)
	}
}

func TestCommitLogBody(t *testing.T) {
	dir := testutil.InitTestRepo(t)
	baseRef := testutil.Git(t, dir, "rev-parse", "HEAD")
	testutil.Git(t, dir, "checkout", "-b", "feature/bodies")

	cases := []struct {
		name    string
		args    []string
		subject string
		body    string
	}{
		{"subject only", []string{"-m", "subject only"}, "subject only", ""},
		{"multi-paragraph body", []string{"-m", "with body", "-m", "first para\nwrapped line\n\nsecond para"}, "with body", "first para\nwrapped line\n\nsecond para"},
		{"indented first line", []string{"-m", "indented", "-m", "    code line\nplain"}, "indented", "    code line\nplain"},
	}
	for i, tc := range cases {
		name := fmt.Sprintf("f%d.txt", i)
		testutil.WriteFile(t, filepath.Join(dir, name), tc.name+"\n")
		testutil.Git(t, dir, "add", name)
		testutil.Git(t, dir, append([]string{"commit"}, tc.args...)...)
	}

	commits, err := CommitLog(baseRef, "", dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != len(cases) {
		t.Fatalf("got %d commits, want %d", len(commits), len(cases))
	}
	for i, tc := range cases {
		c := commits[len(cases)-1-i] // newest first
		t.Run(tc.name, func(t *testing.T) {
			if c.Message != tc.subject {
				t.Errorf("Message = %q, want %q", c.Message, tc.subject)
			}
			if c.Body != tc.body {
				t.Errorf("Body = %q, want %q", c.Body, tc.body)
			}
			if c.Author == "" || c.Date == "" || len(c.SHA) != 40 {
				t.Errorf("fields shifted: %+v", c)
			}
		})
	}
}

func TestSplitGitDiffByFile(t *testing.T) {
	hunk := []string{"@@ -1 +1 @@", "-old", "+new"}
	chunk := func(header string, lines ...string) string {
		return strings.Join(append(append([]string{header}, lines...), hunk...), "\n")
	}
	tests := []struct {
		name string
		in   string
		want []string // paths expected as keys
	}{
		{"modified", chunk("diff --git a/x.go b/x.go", "index 1..2 100644", "--- a/x.go", "+++ b/x.go"), []string{"x.go"}},
		{"added", chunk("diff --git a/n.go b/n.go", "new file mode 100644", "--- /dev/null", "+++ b/n.go"), []string{"n.go"}},
		{"deleted", chunk("diff --git a/d.go b/d.go", "deleted file mode 100644", "--- a/d.go", "+++ /dev/null"), []string{"d.go"}},
		{"renamed with changes", chunk("diff --git a/old.go b/new.go", "rename from old.go", "rename to new.go", "--- a/old.go", "+++ b/new.go"), []string{"new.go"}},
		{"rename without changes is dropped", "diff --git a/old.go b/new.go\nrename from old.go\nrename to new.go\n", nil},
		{"binary", "diff --git a/img.png b/img.png\nindex 1..2 100644\nBinary files a/img.png and b/img.png differ\n", []string{"img.png"}},
		{"path containing ' b/'", chunk("diff --git a/x b/y.go b/x b/y.go", "--- a/x b/y.go", "+++ b/x b/y.go"), []string{"x b/y.go"}},
		{"mode-only with ' b/' in path", "diff --git a/x b/y.sh b/x b/y.sh\nold mode 100644\nnew mode 100755\n", []string{"x b/y.sh"}},
		{"quoted path", chunk(`diff --git "a/caf\303\251.go" "b/caf\303\251.go"`, `--- "a/caf\303\251.go"`, `+++ "b/caf\303\251.go"`), []string{"café.go"}},
		{"quoted binary header", "diff --git \"a/t\\tab.png\" \"b/t\\tab.png\"\nBinary files differ\n", []string{"t\tab.png"}},
		{"fileset operator characters", chunk("diff --git a/app/(group)/[id].tsx b/app/(group)/[id].tsx", "--- a/app/(group)/[id].tsx", "+++ b/app/(group)/[id].tsx"), []string{"app/(group)/[id].tsx"}},
		{"added line that looks like a header", "diff --git a/m.md b/m.md\n--- a/m.md\n+++ b/m.md\n@@ -1 +1 @@\n-x\n+++ b/other.md\n", []string{"m.md"}},
		{
			"several files",
			chunk("diff --git a/a.go b/a.go", "--- a/a.go", "+++ b/a.go") + "\n" +
				chunk("diff --git a/b.go b/b.go", "--- a/b.go", "+++ b/b.go") + "\n",
			[]string{"a.go", "b.go"},
		},
		{"empty", "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := splitGitDiffByFile(tt.in)
			if len(got) != len(tt.want) {
				t.Fatalf("got %d chunks %v, want %v", len(got), keysOf(got), tt.want)
			}
			for _, p := range tt.want {
				if _, ok := got[p]; !ok {
					t.Errorf("no chunk for %q; got %v", p, keysOf(got))
				}
			}
		})
	}
}

// Each file's chunk parses to the same hunks as diffing that file alone.
func TestSplitGitDiffByFile_ChunksParseLikeSingleFileDiffs(t *testing.T) {
	a := "diff --git a/a.go b/a.go\n--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,2 @@\n ctx\n-a1\n+a2\n"
	b := "diff --git a/b.go b/b.go\n--- a/b.go\n+++ b/b.go\n@@ -3 +3,2 @@\n-b1\n+b2\n+b3\n\\ No newline at end of file\n"
	got := splitGitDiffByFile(a + b)
	for path, single := range map[string]string{"a.go": a, "b.go": b} {
		if want, have := ParseUnifiedDiff(single), ParseUnifiedDiff(got[path]); !reflect.DeepEqual(have, want) {
			t.Errorf("%s: hunks from the split = %+v, want %+v", path, have, want)
		}
	}
}

func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// A branch or ref whose name also exists as a path (for example branch "docs"
// alongside a "docs/" directory, or a file named "HEAD") makes git reject
// `git diff <ref>` as ambiguous unless "--" terminates the revision list.
func TestGitDiff_RefMatchesPathName(t *testing.T) {
	t.Run("branch matches directory name", func(t *testing.T) {
		dir := testutil.InitTestRepo(t)
		testutil.WriteFile(t, filepath.Join(dir, "docs", "guide.md"), "v1\n")
		testutil.Git(t, dir, "add", ".")
		testutil.Git(t, dir, "commit", "-m", "add docs dir")
		testutil.Git(t, dir, "branch", "docs")

		// Commit a change and also edit the same file in the working tree so
		// initialGitChangesAndScopes hits mergeGitChangeLayers's fallback diff.
		testutil.WriteFile(t, filepath.Join(dir, "docs", "guide.md"), "v1\nv2\n")
		testutil.Git(t, dir, "add", ".")
		testutil.Git(t, dir, "commit", "-m", "update guide")
		testutil.WriteFile(t, filepath.Join(dir, "docs", "guide.md"), "v1\nv2\nv3\n")

		changes, err := changedFilesFromBaseInDir("docs", dir)
		if err != nil {
			t.Fatalf("changedFilesFromBaseInDir(docs): %v", err)
		}
		if len(changes) != 1 || changes[0].Path != "docs/guide.md" {
			t.Fatalf("changedFilesFromBaseInDir = %+v, want docs/guide.md", changes)
		}

		merged, _, ok, err := initialGitChangesAndScopes("docs", dir)
		if err != nil || !ok {
			t.Fatalf("initialGitChangesAndScopes(docs) = (ok=%v, err=%v)", ok, err)
		}
		if len(merged) != 1 || merged[0].Path != "docs/guide.md" {
			t.Fatalf("initialGitChangesAndScopes = %+v, want docs/guide.md", merged)
		}

		stats, err := DiffNumstatDir("docs", dir)
		if err != nil {
			t.Fatalf("DiffNumstatDir(docs): %v", err)
		}
		if stats["docs/guide.md"].Additions != 2 {
			t.Fatalf("DiffNumstatDir = %+v, want 2 additions", stats)
		}

		between, err := DiffNumstatBetweenSHAs("docs", "HEAD", dir)
		if err != nil {
			t.Fatalf("DiffNumstatBetweenSHAs(docs, HEAD): %v", err)
		}
		if between["docs/guide.md"].Additions != 1 {
			t.Fatalf("DiffNumstatBetweenSHAs = %+v, want 1 addition", between)
		}
	})

	t.Run("file named HEAD preserves staged changes", func(t *testing.T) {
		dir := testutil.InitTestRepo(t)
		testutil.WriteFile(t, filepath.Join(dir, "HEAD"), "literal file\n")
		testutil.Git(t, dir, "add", "HEAD")
		testutil.Git(t, dir, "commit", "-m", "add HEAD file")

		testutil.WriteFile(t, filepath.Join(dir, "staged.txt"), "staged\n")
		testutil.Git(t, dir, "add", "staged.txt")

		changes, err := changedFilesOnDefaultInDir(dir)
		if err != nil {
			t.Fatalf("changedFilesOnDefaultInDir: %v", err)
		}
		if len(changes) != 1 || changes[0].Path != "staged.txt" || changes[0].Status != "added" {
			t.Fatalf("changedFilesOnDefaultInDir = %+v, want added staged.txt", changes)
		}
	})
}
