package session

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

// branchOnlyScopedVCS behaves like the jj and Sapling backends: FileDiffScoped
// only knows the "branch" scope.
type branchOnlyScopedVCS struct {
	*vcs.GitVCS
}

func (v branchOnlyScopedVCS) FileDiffScoped(path, scope, baseRef, dir string, ignoreWhitespace bool) ([]vcs.DiffHunk, error) {
	if scope == "branch" {
		return v.GitVCS.FileDiffScoped(path, scope, baseRef, dir, ignoreWhitespace)
	}
	return nil, nil
}

func fileInfoByPath(info SessionInfo, path string) (SessionFileInfo, bool) {
	for _, fi := range info.Files {
		if fi.Path == path {
			return fi, true
		}
	}
	return SessionFileInfo{}, false
}

// newBranchChangeRepo commits a change to app.go on a feature branch, so the
// session starts with app.go in its diff.
func newBranchChangeRepo(t *testing.T) string {
	t.Helper()
	dir := newAllScopeRepo(t)
	writeFile(t, filepath.Join(dir, "app.go"), strings.Replace(allScopeSample, "\"base\"", "\"branch\"", 1))
	gitT(t, dir, "commit", "-am", "branch change")
	chdirForTest(t, dir)
	return dir
}

// Work done after the session started must show under "all" without any
// refresh: in the file list (with stats and the generated flag) and in the
// file diff (with the current content and its hash).
func TestGetSessionInfoScoped_AllListsWorkDoneAfterStartup(t *testing.T) {
	dir := newAllScopeRepo(t)
	writeFile(t, filepath.Join(dir, ".gitattributes"), "*.pb.go linguist-generated\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-m", "attributes")
	chdirForTest(t, dir)

	sess := startAllScopeSession(t)

	newContent := "package sample\n\nfunc added() {}\n"
	writeFile(t, filepath.Join(dir, "new.go"), newContent)
	writeFile(t, filepath.Join(dir, "api.pb.go"), "package sample\n")

	info := sess.GetSessionInfoScoped("all", "")
	fi, ok := fileInfoByPath(info, "new.go")
	if !ok {
		t.Fatalf("new.go missing from scope=all after startup; files = %+v", info.Files)
	}
	if fi.Additions != 3 {
		t.Errorf("new.go additions = %d, want 3", fi.Additions)
	}
	if gen, ok := fileInfoByPath(info, "api.pb.go"); !ok || !gen.Generated {
		t.Errorf("api.pb.go must be listed as generated, got %+v (listed=%v)", gen, ok)
	}
	if info.Cwd != sess.RepoRoot || info.VCSName != "git" {
		t.Errorf("Cwd/VCSName = %q/%q, want %q/git", info.Cwd, info.VCSName, sess.RepoRoot)
	}
	if want := filepath.Base(sess.RepoRoot); info.RepoName != want {
		t.Errorf("RepoName = %q, want %q", info.RepoName, want)
	}

	snap, ok := sess.GetFileDiffSnapshotScoped("new.go", "all", "", false)
	if !ok {
		t.Fatal("scope=all diff for new.go: not found")
	}
	if snap["content"] != newContent {
		t.Errorf("content = %q, want %q", snap["content"], newContent)
	}
	if snap["file_hash"] != fileHash([]byte(newContent)) {
		t.Errorf("file_hash = %v, want hash of the current content", snap["file_hash"])
	}
	if text := renderHunksForTest(snap); !strings.Contains(text, "+func added() {}") {
		t.Errorf("hunks must add the new file, got:\n%s", text)
	}
}

// A commented file whose changes are reverted leaves the diff but must stay
// listed as an orphan, so its comments are still reachable.
func TestGetSessionInfoScoped_AllKeepsRevertedCommentedFileAsOrphan(t *testing.T) {
	dir := newBranchChangeRepo(t)
	sess := startAllScopeSession(t)

	if _, ok := sess.AddComment("app.go", 7, 7, "", "keep me", "", "reviewer", ""); !ok {
		t.Fatal("AddComment failed")
	}
	writeFile(t, filepath.Join(dir, "app.go"), allScopeSample)

	info := sess.GetSessionInfoScoped("all", "")
	fi, ok := fileInfoByPath(info, "app.go")
	if !ok || !fi.Orphaned || fi.CommentCount != 1 {
		t.Errorf("app.go = %+v (listed=%v), want an orphaned row with 1 comment", fi, ok)
	}
}

// A commented file that leaves the branch (the commit that added it is
// amended) must stay listed under "branch" as an orphan, so its comments can
// still be resolved. A commented file with only uncommitted changes is not in
// the branch diff and has not left the review, so "branch" must not list it.
func TestGetSessionInfoScoped_BranchKeepsCommentedFileThatLeftTheBranch(t *testing.T) {
	dir := newAllScopeRepo(t)
	writeFile(t, filepath.Join(dir, "added.go"), "package sample\n\nfunc added() {}\n")
	gitT(t, dir, "add", "added.go")
	gitT(t, dir, "commit", "-m", "add added.go")
	writeFile(t, filepath.Join(dir, "app.go"), strings.Replace(allScopeSample, "\"base\"", "\"edited\"", 1))
	chdirForTest(t, dir)
	sess := startAllScopeSession(t)

	if _, ok := sess.AddComment("added.go", 3, 3, "", "drop this file", "", "reviewer", ""); !ok {
		t.Fatal("AddComment on added.go failed")
	}
	if _, ok := sess.AddComment("app.go", 7, 7, "", "uncommitted edit", "", "reviewer", ""); !ok {
		t.Fatal("AddComment on app.go failed")
	}

	gitT(t, dir, "rm", "-q", "added.go")
	sess.WriteFiles()
	gitT(t, dir, "commit", "--amend", "--allow-empty", "-m", "nothing added")
	sess.handleRoundCompleteGit()

	info := sess.GetSessionInfoScoped("branch", "")
	fi, ok := fileInfoByPath(info, "added.go")
	if !ok || !fi.Orphaned || fi.CommentCount != 1 {
		t.Errorf("added.go = %+v (listed=%v), want an orphaned row with 1 comment", fi, ok)
	}
	if info.HiddenUnresolved != 1 {
		t.Errorf("HiddenUnresolved = %d, want 1 (only the app.go comment is off the branch list)", info.HiddenUnresolved)
	}
	if fi, ok := fileInfoByPath(info, "app.go"); ok {
		t.Errorf("app.go has only uncommitted changes and must not be listed under branch, got %+v", fi)
	}
}

// A commented untracked file that is deleted before the next round has left
// every diff, so the working-tree scopes must still list it as an orphan.
// The agent's other work (a replacement file, a staged edit) keeps staged and
// unstaged in the scope picker, as in #1180; without it the UI falls back to
// "all" and never asks for these scopes.
func TestGetSessionInfoScoped_WorkingTreeScopesKeepCommentedFileThatLeftTheReview(t *testing.T) {
	dir := newAllScopeRepo(t)
	writeFile(t, filepath.Join(dir, "draft.go"), "package sample\n\nfunc draft() {}\n")
	chdirForTest(t, dir)
	sess := startAllScopeSession(t)

	if _, ok := sess.AddComment("draft.go", 3, 3, "", "fold this into app.go", "", "reviewer", ""); !ok {
		t.Fatal("AddComment on draft.go failed")
	}

	sess.WriteFiles()
	if err := os.Remove(filepath.Join(dir, "draft.go")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "final.go"), "package sample\n\nfunc final() {}\n")
	writeFile(t, filepath.Join(dir, "app.go"), strings.Replace(allScopeSample, "\"base\"", "\"staged\"", 1))
	gitT(t, dir, "add", "app.go")
	sess.handleRoundCompleteGit()

	for _, scope := range []string{"unstaged", "staged"} {
		info := sess.GetSessionInfoScoped(scope, "")
		if !slices.Contains(info.AvailableScopes, scope) {
			t.Fatalf("%s missing from AvailableScopes %v", scope, info.AvailableScopes)
		}
		fi, ok := fileInfoByPath(info, "draft.go")
		if !ok || !fi.Orphaned || fi.CommentCount != 1 {
			t.Errorf("%s: draft.go = %+v (listed=%v), want an orphaned row with 1 comment", scope, fi, ok)
		}
		if info.HiddenUnresolved != 0 {
			t.Errorf("%s: HiddenUnresolved = %d, want 0", scope, info.HiddenUnresolved)
		}
	}
}

// A commented file that leaves the branch (its commit is amended away) must
// also stay listed under staged and unstaged while they have other changes.
func TestGetSessionInfoScoped_WorkingTreeScopesKeepCommentedFileThatLeftTheBranch(t *testing.T) {
	dir := newAllScopeRepo(t)
	writeFile(t, filepath.Join(dir, "added.go"), "package sample\n\nfunc added() {}\n")
	gitT(t, dir, "add", "added.go")
	gitT(t, dir, "commit", "-m", "add added.go")
	chdirForTest(t, dir)
	sess := startAllScopeSession(t)

	if _, ok := sess.AddComment("added.go", 3, 3, "", "drop this", "", "reviewer", ""); !ok {
		t.Fatal("AddComment on added.go failed")
	}

	sess.WriteFiles()
	gitT(t, dir, "rm", "-q", "added.go")
	gitT(t, dir, "commit", "--amend", "--allow-empty", "-m", "branch without added.go")
	writeFile(t, filepath.Join(dir, "staged.go"), "package sample\n\nfunc staged() {}\n")
	gitT(t, dir, "add", "staged.go")
	writeFile(t, filepath.Join(dir, "loose.go"), "package sample\n\nfunc loose() {}\n")
	sess.handleRoundCompleteGit()

	for _, scope := range []string{"staged", "unstaged"} {
		info := sess.GetSessionInfoScoped(scope, "")
		fi, ok := fileInfoByPath(info, "added.go")
		if !ok || !fi.Orphaned || fi.CommentCount != 1 {
			t.Errorf("%s: added.go = %+v (listed=%v), want an orphaned row with 1 comment", scope, fi, ok)
		}
		if info.HiddenUnresolved != 0 {
			t.Errorf("%s: HiddenUnresolved = %d, want 0", scope, info.HiddenUnresolved)
		}
	}
}

// An orphaned phantom that comes back as an uncommitted file must clear
// Orphaned on refresh, so Branch does not keep listing it as a removed row.
func TestGetSessionInfoScoped_BranchDropsOrphanThatReturnedUncommitted(t *testing.T) {
	dir := newAllScopeRepo(t)
	writeFile(t, filepath.Join(dir, "added.go"), "package sample\n\nfunc added() {}\n")
	gitT(t, dir, "add", "added.go")
	gitT(t, dir, "commit", "-m", "add added.go")
	chdirForTest(t, dir)
	sess := startAllScopeSession(t)

	if _, ok := sess.AddComment("added.go", 3, 3, "", "drop this file", "", "reviewer", ""); !ok {
		t.Fatal("AddComment on added.go failed")
	}

	gitT(t, dir, "rm", "-q", "added.go")
	sess.WriteFiles()
	gitT(t, dir, "commit", "--amend", "--allow-empty", "-m", "nothing added")
	sess.handleRoundCompleteGit()

	info := sess.GetSessionInfoScoped("branch", "")
	if fi, ok := fileInfoByPath(info, "added.go"); !ok || !fi.Orphaned {
		t.Fatalf("precondition: added.go should be an orphaned Branch row, got %+v (listed=%v)", fi, ok)
	}

	// File returns, but only as an uncommitted (untracked) edit — not on the branch.
	writeFile(t, filepath.Join(dir, "added.go"), "package sample\n\nfunc added() {}\n")
	sess.RefreshFileList()

	sess.mu.RLock()
	var returned *FileEntry
	for _, f := range sess.Files {
		if f.Path == "added.go" {
			returned = f
			break
		}
	}
	sess.mu.RUnlock()
	if returned == nil {
		t.Fatal("added.go missing from session after RefreshFileList")
	}
	if returned.Orphaned {
		t.Error("added.go still Orphaned after reappearing in the live change list")
	}
	if returned.AbsPath == "" {
		t.Error("added.go AbsPath still empty after reuse; content loads would fail")
	}

	info = sess.GetSessionInfoScoped("branch", "")
	if fi, ok := fileInfoByPath(info, "added.go"); ok {
		t.Errorf("added.go is uncommitted-only again and must not be listed under branch, got %+v", fi)
	}
}

// Branch keeps every review orphan (left the review entirely), not only files
// that were once on the branch — so a deleted untracked file with comments
// stays resolvable there too.
func TestGetSessionInfoScoped_BranchKeepsOrphanedUntrackedFile(t *testing.T) {
	dir := newAllScopeRepo(t)
	writeFile(t, filepath.Join(dir, "scratch.go"), "package sample\n\nfunc scratch() {}\n")
	chdirForTest(t, dir)
	sess := startAllScopeSession(t)

	if _, ok := sess.AddComment("scratch.go", 3, 3, "", "untracked note", "", "reviewer", ""); !ok {
		t.Fatal("AddComment on scratch.go failed")
	}
	if err := os.Remove(filepath.Join(dir, "scratch.go")); err != nil {
		t.Fatal(err)
	}
	sess.WriteFiles()
	sess.handleRoundCompleteGit()

	info := sess.GetSessionInfoScoped("branch", "")
	fi, ok := fileInfoByPath(info, "scratch.go")
	if !ok || !fi.Orphaned || fi.CommentCount != 1 {
		t.Errorf("scratch.go = %+v (listed=%v), want an orphaned Branch row with 1 comment", fi, ok)
	}
}

// jj and Sapling only implement "branch" in FileDiffScoped; scope "all" must
// still produce stats and hunks.
func TestGetSessionInfoScoped_AllWorksWithoutScopedDiffSupport(t *testing.T) {
	newBranchChangeRepo(t)
	sess, err := NewGitSession(branchOnlyScopedVCS{&vcs.GitVCS{}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	quiesceSession(t, sess)

	info := sess.GetSessionInfoScoped("all", "")
	fi, ok := fileInfoByPath(info, "app.go")
	if !ok || fi.Additions == 0 || fi.Deletions == 0 {
		t.Errorf("app.go = %+v (listed=%v), want non-zero stats", fi, ok)
	}
	snap, _ := sess.GetFileDiffSnapshotScoped("app.go", "all", "", false)
	if text := renderHunksForTest(snap); !strings.Contains(text, "+\tprintln(\"branch\")") {
		t.Errorf("scope=all hunks missing the branch change, got:\n%s", text)
	}
}

func TestGetFileDiffSnapshotScoped_AllMarkdownHasBaseContent(t *testing.T) {
	dir := initTestRepo(t)
	setHome(t, t.TempDir())
	writeFile(t, filepath.Join(dir, "doc.md"), "# Title\n\nbase text\n")
	gitT(t, dir, "add", "doc.md")
	gitT(t, dir, "commit", "-m", "doc")
	gitT(t, dir, "checkout", "-b", "feature")
	writeFile(t, filepath.Join(dir, "doc.md"), "# Title\n\nbranch text\n")
	gitT(t, dir, "commit", "-am", "edit doc")
	chdirForTest(t, dir)
	sess := startAllScopeSession(t)

	snap, ok := sess.GetFileDiffSnapshotScoped("doc.md", "all", "", false)
	if !ok {
		t.Fatal("scope=all diff for doc.md: not found")
	}
	if snap["previous_content"] != "# Title\n\nbase text\n" {
		t.Errorf("previous_content = %q, want the base version", snap["previous_content"])
	}
}

// Comments must follow the working tree the reviewer sees: existing comments
// move with mid-round edits, a new comment takes its anchor from the live
// text, and round complete carries both forward to the right lines.
func TestSyncWorkingTree_CommentsFollowLiveContentThroughRound(t *testing.T) {
	dir := newBranchChangeRepo(t)
	appPath := filepath.Join(dir, "app.go")
	committed, err := os.ReadFile(appPath)
	if err != nil {
		t.Fatal(err)
	}
	// Lines after the commented one, so a stale position lands on other code
	// instead of being clamped to the last line.
	committed = append(committed, []byte("\nfunc tail1() {}\nfunc tail2() {}\nfunc tail3() {}\nfunc tail4() {}\nfunc tail5() {}\n")...)
	writeFile(t, appPath, string(committed))
	gitT(t, dir, "commit", "-qam", "tail")
	sess := startAllScopeSession(t)

	// Line 7 is "func stable() {}".
	first, ok := sess.AddComment("app.go", 7, 7, "", "first", "", "reviewer", "")
	if !ok {
		t.Fatal("AddComment failed")
	}

	// The agent inserts three lines above it mid-round.
	shifted := strings.Replace(string(committed), "package sample\n", "package sample\n\n// one\n// two\n// three\n", 1)
	writeFile(t, appPath, shifted)
	sess.GetSessionInfoScoped("all", "")

	byID := func() map[string]Comment {
		m := map[string]Comment{}
		for _, c := range sess.GetComments("app.go") {
			m[c.ID] = c
		}
		return m
	}
	if c := byID()[first.ID]; c.StartLine != 11 || c.Drifted {
		t.Fatalf("after the mid-round edit the comment is at %d (drifted=%v), want 11", c.StartLine, c.Drifted)
	}

	// The reviewer comments on live line 11, the same function.
	second, ok := sess.AddComment("app.go", 11, 11, "", "second", "", "reviewer", "")
	if !ok {
		t.Fatal("AddComment failed")
	}
	if second.Anchor != first.Anchor {
		t.Errorf("new comment anchor = %q, want the live line %q", second.Anchor, first.Anchor)
	}

	// Another edit lands on disk, but the browser still shows the text it
	// loaded: a comment on line 11 there must anchor to that text, and the
	// next fetch moves it with the content.
	writeFile(t, appPath, strings.Replace(shifted, "package sample\n", "package sample\n// four\n", 1))
	third, ok := sess.AddComment("app.go", 11, 11, "", "third", "", "reviewer", "")
	if !ok {
		t.Fatal("AddComment failed")
	}
	if third.Anchor != first.Anchor {
		t.Errorf("comment on the loaded text has anchor %q, want %q", third.Anchor, first.Anchor)
	}
	sess.GetSessionInfoScoped("all", "")
	for _, id := range []string{first.ID, second.ID, third.ID} {
		if c := byID()[id]; c.StartLine != 12 {
			t.Errorf("comment %s after the second edit at %d, want 12", id, c.StartLine)
		}
	}

	// Finish review writes the comments. The agent then removes the four
	// lines and replies (the agent-reply path syncs), and signals round
	// complete at once: the moved positions must already be on disk.
	if err := sess.SyncWriteFiles(); err != nil {
		t.Fatal(err)
	}
	writeFile(t, appPath, string(committed))
	sess.SyncWorkingTree()
	sess.SignalRoundComplete()
	<-sess.roundComplete
	sess.handleRoundCompleteGit()

	got := byID()
	for _, id := range []string{first.ID, second.ID, third.ID} {
		if c := got[id]; c.StartLine != 7 || c.Drifted {
			t.Errorf("comment %s after round complete at %d (drifted=%v), want 7", id, c.StartLine, c.Drifted)
		}
	}
}

// Between SignalRoundComplete and the watcher's carry-forward, the comments
// are reloaded from the review file with positions for the old content, so a
// sync must not swap the content underneath them.
func TestSyncWorkingTree_SkipsWhileRoundCompletePending(t *testing.T) {
	dir := newBranchChangeRepo(t)
	sess := startAllScopeSession(t)
	before := sess.FileByPath("app.go").Content

	sess.SignalRoundComplete()
	<-sess.roundComplete
	writeFile(t, filepath.Join(dir, "app.go"), "package sample\n")
	sess.SyncWorkingTree()

	if content := sess.FileByPath("app.go").Content; content != before {
		t.Errorf("content changed while round complete was pending:\n%s", content)
	}

	sess.handleRoundCompleteGit()
	sess.mu.RLock()
	pending := sess.roundCompletePending
	sess.mu.RUnlock()
	if pending {
		t.Error("roundCompletePending still set after the watcher finished")
	}
}

// With no change since startup, live "all" must match the round snapshot it
// replaces: same rows (status, stats, flags) and the same hunks per file.
func TestGetSessionInfoScoped_AllMatchesSnapshotWhenUnchanged(t *testing.T) {
	dir := initTestRepo(t)
	setHome(t, t.TempDir())
	writeFile(t, filepath.Join(dir, "app.go"), allScopeSample)
	writeFile(t, filepath.Join(dir, "gone.txt"), "to be deleted\n")
	writeFile(t, filepath.Join(dir, "old_name.go"), "package sample\n\nfunc moved() {\n\tprintln(1)\n\tprintln(2)\n\tprintln(3)\n}\n")
	writeFile(t, filepath.Join(dir, "doc.md"), "# Doc\n\nbase\n")
	writeFile(t, filepath.Join(dir, ".gitattributes"), "*.pb.go linguist-generated\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "base files")
	gitT(t, dir, "checkout", "-q", "-b", "feature")

	writeFile(t, filepath.Join(dir, "app.go"), strings.Replace(allScopeSample, "\"base\"", "\"branch\"", 1))
	gitT(t, dir, "rm", "-q", "gone.txt")
	gitT(t, dir, "mv", "old_name.go", "new_name.go")
	writeFile(t, filepath.Join(dir, "doc.md"), "# Doc\n\nbranch\n")
	writeFile(t, filepath.Join(dir, "added.go"), "package sample\n")
	writeFile(t, filepath.Join(dir, "api.pb.go"), "package sample\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-qm", "branch work")
	writeFile(t, filepath.Join(dir, "untracked.go"), "package sample\n\nvar x = 1\n")
	chdirForTest(t, dir)

	sess := startAllScopeSession(t)
	cached := sess.GetSessionInfo()
	live := sess.GetSessionInfoScoped("all", "")

	if len(cached.Files) < 7 {
		t.Fatalf("fixture produced %d cached files, want at least 7: %+v", len(cached.Files), cached.Files)
	}
	if len(live.Files) != len(cached.Files) {
		t.Fatalf("live has %d files, cached %d\nlive:   %+v\ncached: %+v", len(live.Files), len(cached.Files), live.Files, cached.Files)
	}
	for _, want := range cached.Files {
		got, ok := fileInfoByPath(live, want.Path)
		if !ok {
			t.Errorf("%s missing from live", want.Path)
			continue
		}
		if got != want {
			t.Errorf("%s row differs\nlive:   %+v\ncached: %+v", want.Path, got, want)
		}
		cachedDiff, _ := sess.GetFileDiffSnapshot(want.Path, false)
		liveDiff, _ := sess.GetFileDiffSnapshotScoped(want.Path, "all", "", false)
		if a, b := renderHunksForTest(liveDiff), renderHunksForTest(cachedDiff); a != b {
			t.Errorf("%s hunks differ\nlive:\n%s\ncached:\n%s", want.Path, a, b)
		}
		if a, b := liveDiff["previous_content"], cachedDiff["previous_content"]; a != b {
			t.Errorf("%s previous_content differs: live %q, cached %q", want.Path, a, b)
		}
	}
	if live.Cwd != cached.Cwd || live.SessionKey != cached.SessionKey || live.VCSName != cached.VCSName {
		t.Errorf("session fields differ: live %q/%q/%q, cached %q/%q/%q",
			live.Cwd, live.SessionKey, live.VCSName, cached.Cwd, cached.SessionKey, cached.VCSName)
	}
}

// A second round-complete signal while the watcher handles the first must
// keep syncing off until the second is handled too.
func TestSyncWorkingTree_PendingSurvivesSecondSignal(t *testing.T) {
	newBranchChangeRepo(t)
	sess := startAllScopeSession(t)

	sess.SignalRoundComplete()
	<-sess.roundComplete
	sess.mu.RLock()
	first := sess.roundSignalSeq
	sess.mu.RUnlock()
	sess.SignalRoundComplete() // arrives while the first is being handled
	sess.finishRoundPending(first)

	sess.mu.RLock()
	pending := sess.roundCompletePending
	sess.mu.RUnlock()
	if !pending {
		t.Error("roundCompletePending cleared although a newer signal is unhandled")
	}
	sess.handleRoundCompleteGit()
	sess.mu.RLock()
	pending = sess.roundCompletePending
	sess.mu.RUnlock()
	if pending {
		t.Error("roundCompletePending still set after the second signal was handled")
	}
}

// A file that left the session (orphaned row) and then changes again must be
// served from disk, not from the orphan's empty content.
func TestGetFileDiffSnapshotScoped_AllReturnedFileReadsDisk(t *testing.T) {
	dir := newBranchChangeRepo(t)
	sess := startAllScopeSession(t)
	back := "package sample\n\nfunc back() {}\n"
	writeFile(t, filepath.Join(dir, "returned.go"), back)
	sess.mu.Lock()
	sess.Files = append(sess.Files, &FileEntry{Path: "returned.go", Status: "removed", Orphaned: true, FileType: "code"})
	sess.mu.Unlock()

	snap, ok := sess.GetFileDiffSnapshotScoped("returned.go", "all", "", false)
	if !ok {
		t.Fatal("scope=all diff for returned.go: not found")
	}
	if snap["content"] != back {
		t.Errorf("content = %q, want the file on disk", snap["content"])
	}
}

// renameSample is long enough that git still sees a rename after one edit.
const renameSample = "package sample\n\nfunc one() {}\n\nfunc two() {}\n\nfunc three() {}\n\nfunc four() {}\n"

// diffCountingVCS counts per-file diff calls. hideFromNumstat drops a path
// from DiffNumstat, as a rename git did not detect or a backend's stat
// output would.
type diffCountingVCS struct {
	*vcs.GitVCS
	diffs           atomic.Int32
	hideFromNumstat string
}

func (v *diffCountingVCS) DiffNumstat(baseRef, dir string) (map[string]vcs.NumstatEntry, error) {
	ns, err := v.GitVCS.DiffNumstat(baseRef, dir)
	delete(ns, v.hideFromNumstat)
	return ns, err
}

func (v *diffCountingVCS) FileDiffUnifiedCtx(ctx context.Context, path, baseRef, dir string, ignoreWhitespace bool) ([]vcs.DiffHunk, error) {
	v.diffs.Add(1)
	return v.GitVCS.FileDiffUnifiedCtx(ctx, path, baseRef, dir, ignoreWhitespace)
}

// Scope "all" counts lines with one numstat run, not a diff per file, and
// the counts match the session's own file list.
func TestGetSessionInfoScoped_AllCountsLinesWithoutPerFileDiffs(t *testing.T) {
	sess, v := newLineCountSession(t, "")
	cached := sess.GetSessionInfo()
	v.diffs.Store(0)

	info := sess.GetSessionInfoScoped("all", "")

	if n := v.diffs.Load(); n != 0 {
		t.Errorf("scope=all ran %d per-file diffs, want 0", n)
	}
	assertSameLineCounts(t, info, cached, "app.go", "gone.go", "staged.go", "untracked.go", "new_name.go")
	if fi, _ := fileInfoByPath(info, "new_name.go"); fi.Status != "renamed" || fi.Additions == 0 {
		t.Errorf("new_name.go = %+v, want a renamed row with counts", fi)
	}
}

// A file numstat does not list falls back to its hunks instead of +0 -0.
func TestGetSessionInfoScoped_AllCountsFileMissingFromNumstat(t *testing.T) {
	sess, _ := newLineCountSession(t, "app.go")
	cached := sess.GetSessionInfo()

	info := sess.GetSessionInfoScoped("all", "")

	assertSameLineCounts(t, info, cached, "app.go")
	if fi, _ := fileInfoByPath(info, "app.go"); fi.Additions == 0 || fi.Deletions == 0 {
		t.Errorf("app.go = %+v, want non-zero counts from its hunks", fi)
	}
}

func assertSameLineCounts(t *testing.T, info, cached SessionInfo, paths ...string) {
	t.Helper()
	for _, path := range paths {
		got, ok := fileInfoByPath(info, path)
		want, wantOK := fileInfoByPath(cached, path)
		if !ok || !wantOK {
			t.Errorf("%s listed: scoped=%v cached=%v", path, ok, wantOK)
			continue
		}
		if got.Additions != want.Additions || got.Deletions != want.Deletions {
			t.Errorf("%s = +%d -%d, want +%d -%d", path, got.Additions, got.Deletions, want.Additions, want.Deletions)
		}
	}
}

// newLineCountSession starts a session on a repo with a modified, a
// deleted, a staged new, an untracked and a renamed file.
func newLineCountSession(t *testing.T, hideFromNumstat string) (*Session, *diffCountingVCS) {
	t.Helper()
	dir := initTestRepo(t)
	setHome(t, t.TempDir())
	writeFile(t, filepath.Join(dir, "app.go"), allScopeSample)
	writeFile(t, filepath.Join(dir, "gone.go"), "package sample\n\nfunc gone() {}\n")
	writeFile(t, filepath.Join(dir, "old_name.go"), renameSample)
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-m", "base files")
	gitT(t, dir, "checkout", "-b", "feature")
	writeFile(t, filepath.Join(dir, "app.go"), strings.Replace(allScopeSample, "\"base\"", "\"branch\"", 1))
	gitT(t, dir, "commit", "-am", "branch change")
	chdirForTest(t, dir)
	writeFile(t, filepath.Join(dir, "app.go"), strings.Replace(allScopeSample, "\"base\"", "\"again\"", 1)+"\nfunc more() {}\n")
	if err := os.Remove(filepath.Join(dir, "gone.go")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "staged.go"), "package sample\n\nfunc staged() {}\n")
	gitT(t, dir, "add", "staged.go")
	writeFile(t, filepath.Join(dir, "untracked.go"), "package sample\n")
	gitT(t, dir, "mv", "old_name.go", "new_name.go")
	writeFile(t, filepath.Join(dir, "new_name.go"), strings.Replace(renameSample, "one()", "uno()", 1))
	gitT(t, dir, "add", "new_name.go")

	v := &diffCountingVCS{GitVCS: &vcs.GitVCS{}, hideFromNumstat: hideFromNumstat}
	sess, err := NewGitSession(v, nil)
	if err != nil {
		t.Fatal(err)
	}
	quiesceSession(t, sess)
	return sess, v
}

// A lazy file edited mid-round (no round complete) must get a fresh listed
// hash on the next live sync, so a stale "viewed" mark is dropped; range focus
// pins content and is left alone.
func TestSyncWorkingTree_RefreshesLazyListedHash(t *testing.T) {
	tests := []struct {
		name  string
		focus FocusKind
		want  string
	}{
		{"working tree", "", fileHash([]byte("v2\n"))},
		{"range focus", FocusRange, fileHash([]byte("v1\n"))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "a.go")
			writeFile(t, path, "v1\n")
			fe := &FileEntry{Path: "a.go", AbsPath: path, Status: "modified"}
			populateLazyFile(fe, vcs.FileChange{Path: "a.go", Status: "modified"}, nil, true)
			s := &Session{Mode: "git", Files: []*FileEntry{fe}}
			s.Focus.Kind = tt.focus

			writeFile(t, path, "v2\n")
			s.SyncWorkingTree()

			if fe.ListedHash != tt.want {
				t.Errorf("ListedHash = %q, want %q", fe.ListedHash, tt.want)
			}
		})
	}
}
