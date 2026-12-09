package session

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

func TestPersistActiveDiffScope_RoundTrips(t *testing.T) {
	dir := t.TempDir()
	s := &Session{RepoRoot: dir, OutputDir: dir}

	if err := s.persistActiveDiffScope("layer"); err != nil {
		t.Fatal(err)
	}
	cj, err := readCritJSONFromDisk(filepath.Join(dir, ".crit"))
	if err != nil {
		t.Fatal(err)
	}
	if cj.ActiveDiffScope != "layer" {
		t.Errorf("after persist(layer), got %q", cj.ActiveDiffScope)
	}

	// Empty scope must clear, not be skipped.
	if err := s.persistActiveDiffScope(""); err != nil {
		t.Fatal(err)
	}
	cj, _ = readCritJSONFromDisk(filepath.Join(dir, ".crit"))
	if cj.ActiveDiffScope != "" {
		t.Errorf("after persist(\"\"), got %q (should be cleared)", cj.ActiveDiffScope)
	}
}

func TestSetFocus_Range_RebuildsFiles(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	commitAt(t, dir, "added.txt", "y\n", "add y")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
	}

	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	if len(s.Files) != 1 || s.Files[0].Path != "added.txt" {
		t.Errorf("expected [added.txt], got files=%+v", s.Files)
	}
	if s.Focus.HeadSHA != head {
		t.Errorf("Focus.HeadSHA = %q, want %q", s.Focus.HeadSHA, head)
	}

	// On-disk ActiveDiffScope was persisted.
	cj, _ := readCritJSONFromDisk(filepath.Join(dir, ".crit"))
	if cj.ActiveDiffScope != "layer" {
		t.Errorf("disk ActiveDiffScope = %q, want layer", cj.ActiveDiffScope)
	}
}

// Range focus drops binary files and ignore_patterns matches, like the
// working-tree file list does.
func TestSetFocus_Range_FiltersBinaryAndIgnored(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	commitAt(t, dir, "doc.md", "# Doc\n", "add doc")
	commitAt(t, dir, "shot.png", "\x89PNG\r\n\x1a\n", "add image")
	commitAt(t, dir, "gen/out.txt", "generated\n", "add generated")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:       dir,
		OutputDir:      dir,
		VCS:            &vcs.GitVCS{},
		IgnorePatterns: []string{"gen/"},
	}

	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, f := range s.Files {
		paths = append(paths, f.Path)
	}
	if len(paths) != 1 || paths[0] != "doc.md" {
		t.Errorf("expected [doc.md], got %v", paths)
	}
}

// TestSetFocus_PostSetSession_PreservesComments is a regression test for B1
// (review). Background: loadCritJSON checks Session.sessionStarted and bails
// out post-SetSession; SetFocus calls it at runtime to repopulate per-file
// Comments after the file list is rebuilt. With the guard active, that
// reload was silently a no-op so any focus change wiped on-disk comments
// from the in-memory session — and the next scheduleWrite would persist
// the empty slate back to disk.
//
// SetFocus must use the Locked variant of loadCritJSON, which skips the
// guard because the caller already holds s.mu. This test pins that
// behavior: after SetSession marks the session started, switching focus
// must keep comments visible on the new file list.
func TestSetFocus_PostSetSession_PreservesComments(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	commitAt(t, dir, "added.txt", "first\nsecond\n", "add file")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
		Branch:    "main",
	}

	// First focus: range mode. SetFocus runs the constructor-time path
	// (sessionStarted == 0), so this populates on-disk state cleanly.
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}

	// Seed a comment directly on disk so the next SetFocus has something to reload.
	identity := filepath.Join(dir, ".crit")
	cj, err := readCritJSONFromDisk(identity)
	if err != nil {
		t.Fatal(err)
	}
	cf := cj.Files["added.txt"]
	cf.Comments = []Comment{{ID: "c1", Body: "seeded", StartLine: 1, EndLine: 1, Scope: "line"}}
	if cj.Files == nil {
		cj.Files = map[string]CritJSONFile{}
	}
	cj.Files["added.txt"] = cf
	if err := saveCritJSONToDisk(identity, cj); err != nil {
		t.Fatal(err)
	}

	// Simulate Server.SetSession: flip the started flag. Any subsequent
	// loadCritJSON via the public entry point would no-op.
	s.sessionStarted.Store(1)

	// Toggle focus. The internal reload path must use loadCritJSONLocked
	// and pull the seeded comment back into s.Files.
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeFullStack, DefaultSHA: base}); err != nil {
		t.Fatal(err)
	}

	var got *FileEntry
	for _, f := range s.Files {
		if f.Path == "added.txt" {
			got = f
			break
		}
	}
	if got == nil {
		t.Fatalf("added.txt missing from rebuilt s.Files: %+v", s.Files)
	}
	if len(got.Comments) != 1 || got.Comments[0].ID != "c1" {
		t.Errorf("comments after focus change = %+v; want one seeded comment", got.Comments)
	}

	// Drain any debounced WriteFiles scheduled by SetFocus before
	// reading on-disk state — otherwise the debounce goroutine and the
	// test reader race on s.Files / RoundSnapshots.
	flushWrites(s)

	// And on-disk state survived (no silent overwrite).
	cj2, err := readCritJSONFromDisk(identity)
	if err != nil {
		t.Fatal(err)
	}
	if cs := cj2.Files["added.txt"].Comments; len(cs) != 1 || cs[0].ID != "c1" {
		t.Errorf("disk comments after focus change = %+v; want one seeded comment", cs)
	}
}

func TestSetFocus_FullStackRequiresDefaultSHA(t *testing.T) {
	dir := t.TempDir()
	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
	}
	err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: "b", HeadSHA: "h", DiffScope: DiffScopeFullStack})
	if err == nil {
		t.Fatal("expected error for full-stack without DefaultSHA")
	}
}

func TestSetFocus_WorkingTree_ClearsActiveDiffScope(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	commitAt(t, dir, "x.txt", "x\n", "x")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
		Branch:    "main", // working-tree rebuild needs a branch matching DefaultBranch()
	}
	// Start in range/layer.
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	cj, _ := readCritJSONFromDisk(filepath.Join(dir, ".crit"))
	if cj.ActiveDiffScope != "layer" {
		t.Fatalf("setup: ActiveDiffScope=%q want layer", cj.ActiveDiffScope)
	}

	// Toggle to working tree.
	if err := s.SetFocus(Focus{Kind: FocusWorkingTree}); err != nil {
		t.Fatal(err)
	}
	cj, _ = readCritJSONFromDisk(filepath.Join(dir, ".crit"))
	if cj.ActiveDiffScope != "" {
		t.Errorf("on-disk ActiveDiffScope=%q want empty", cj.ActiveDiffScope)
	}
}

// TestSetFocus_RangeToWorkingTree_StashesLastRangeFocus verifies that
// transitioning OUT of a range focus stashes the prior range Focus on the
// session so the UI can render a "Resume PR" affordance.
func TestSetFocus_RangeToWorkingTree_StashesLastRangeFocus(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	commitAt(t, dir, "x.txt", "x\n", "x")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
		Branch:    "main",
	}
	rangeFocus := Focus{Kind: FocusRange, Forge: "github", ChangeNumber: 42, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}
	if err := s.SetFocus(rangeFocus); err != nil {
		t.Fatal(err)
	}
	if s.LastRangeFocus != nil {
		t.Errorf("LastRangeFocus should be nil after first range focus; got %+v", s.LastRangeFocus)
	}
	if err := s.SetFocus(Focus{Kind: FocusWorkingTree}); err != nil {
		t.Fatal(err)
	}
	if s.LastRangeFocus == nil {
		t.Fatal("LastRangeFocus should be set after range -> working_tree")
	}
	if s.LastRangeFocus.Forge != "github" || s.LastRangeFocus.ChangeNumber != 42 || s.LastRangeFocus.HeadSHA != head {
		t.Errorf("LastRangeFocus = %+v; want PR=42 head=%s", s.LastRangeFocus, head)
	}
}

// Range focus with many files must apply lazyFileThreshold and populate
// sidebar +/- stats (same contract as working-tree rebuild).
func TestSetFocus_Range_AppliesLazyThreshold(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")

	total := lazyFileThreshold + 5
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("doc%03d.md", i)
		writeFile(t, filepath.Join(dir, name), fmt.Sprintf("# doc %d\n\nbody line\n", i))
	}
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-m", "add many docs")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
	}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	if len(s.Files) != total {
		t.Fatalf("files = %d, want %d", len(s.Files), total)
	}

	eager, lazy := 0, 0
	for _, f := range s.Files {
		if f.Lazy {
			lazy++
			if f.Content != "" {
				t.Errorf("lazy file %s should not have content", f.Path)
			}
			if f.LazyAdditions == 0 && f.Status != "deleted" {
				t.Errorf("lazy file %s should have LazyAdditions from between-SHA numstat", f.Path)
			}
		} else {
			eager++
		}
	}
	if eager != lazyFileThreshold {
		t.Errorf("eager = %d, want %d", eager, lazyFileThreshold)
	}
	if lazy != total-lazyFileThreshold {
		t.Errorf("lazy = %d, want %d", lazy, total-lazyFileThreshold)
	}
}

// Lazy range files must load HeadSHA content, not a dirty working tree.
func TestGetFileSnapshot_RangeLazy_UsesHeadSHANotWorkingTree(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")

	total := lazyFileThreshold + 1
	var lazyPath string
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("doc%03d.md", i)
		writeFile(t, filepath.Join(dir, name), fmt.Sprintf("# committed %d\n", i))
		if i == lazyFileThreshold {
			lazyPath = name
		}
	}
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-m", "add docs")
	head := gitT(t, dir, "rev-parse", "HEAD")

	// Dirty the lazy file in the working tree — SHA-aware load must ignore this.
	dirty := "# dirty working tree\nshould-not-appear\n"
	if err := os.WriteFile(filepath.Join(dir, lazyPath), []byte(dirty), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
	}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}

	var lazyFile *FileEntry
	for _, f := range s.Files {
		if f.Path == lazyPath {
			lazyFile = f
			break
		}
	}
	if lazyFile == nil || !lazyFile.Lazy {
		t.Fatalf("expected %s to be lazy, got %+v", lazyPath, lazyFile)
	}

	snap, ok := s.GetFileSnapshot(lazyPath)
	if !ok {
		t.Fatal("GetFileSnapshot failed")
	}
	content, _ := snap["content"].(string)
	want := fmt.Sprintf("# committed %d\n", lazyFileThreshold)
	if content != want {
		t.Fatalf("content = %q, want HeadSHA content %q (not dirty WT)", content, want)
	}
	if lazyFile.Lazy {
		t.Fatal("file should no longer be lazy after GetFileSnapshot")
	}
}

// Lazy range files that are submodule gitlinks (mode 160000) must load as
// empty content, not fail with "not found". Matches the eager-load behavior
// fixed for PRs with fewer changed files.
func TestGetFileSnapshot_RangeLazy_SubmoduleGitlink(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")

	// Create threshold eager files, then a submodule gitlink as the first lazy file.
	for i := 0; i < lazyFileThreshold; i++ {
		name := fmt.Sprintf("doc%02d.md", i)
		writeFile(t, filepath.Join(dir, name), fmt.Sprintf("# committed %d\n", i))
	}
	const lazyPath = "submodule"
	const fakeSubmoduleCommit = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
	writeFile(t, filepath.Join(dir, lazyPath), "") // working tree placeholder
	gitT(t, dir, "add", ".")
	gitT(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+fakeSubmoduleCommit+","+lazyPath)
	gitT(t, dir, "commit", "-m", "add docs and gitlink")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
	}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}

	var lazyFile *FileEntry
	for _, f := range s.Files {
		if f.Path == lazyPath {
			lazyFile = f
			break
		}
	}
	if lazyFile == nil || !lazyFile.Lazy {
		t.Fatalf("expected %s to be lazy, got %+v", lazyPath, lazyFile)
	}

	snap, ok := s.GetFileSnapshot(lazyPath)
	if !ok {
		t.Fatalf("GetFileSnapshot failed; loadErr=%v", lazyFile.loadErr)
	}
	content, _ := snap["content"].(string)
	if content != "" {
		t.Errorf("expected empty content for gitlink, got %q", content)
	}
	if lazyFile.Lazy {
		t.Fatal("file should no longer be lazy after GetFileSnapshot")
	}
}

// Lazy range modified files must load between-SHA diffs, not working-tree diffs.
func TestGetFileDiffSnapshot_RangeLazy_UsesBetweenSHADiff(t *testing.T) {
	dir := initTestRepo(t)

	total := lazyFileThreshold + 1
	var lazyPath string
	for i := 0; i < total; i++ {
		name := fmt.Sprintf("doc%03d.md", i)
		writeFile(t, filepath.Join(dir, name), fmt.Sprintf("# base %d\nline two\n", i))
		if i == lazyFileThreshold {
			lazyPath = name
		}
	}
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-m", "base docs")
	base := gitT(t, dir, "rev-parse", "HEAD")

	for i := 0; i < total; i++ {
		name := fmt.Sprintf("doc%03d.md", i)
		writeFile(t, filepath.Join(dir, name), fmt.Sprintf("# head %d\nline two\n", i))
	}
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-m", "head docs")
	head := gitT(t, dir, "rev-parse", "HEAD")

	// Dirty WT content that would produce a different diff if read from disk.
	if err := os.WriteFile(filepath.Join(dir, lazyPath), []byte("# dirty\nentirely different\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := &Session{
		Mode:      "git",
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
	}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}

	var lazyFile *FileEntry
	for _, f := range s.Files {
		if f.Path == lazyPath {
			lazyFile = f
			break
		}
	}
	if lazyFile == nil || !lazyFile.Lazy {
		t.Fatalf("expected %s lazy, got %+v", lazyPath, lazyFile)
	}
	if lazyFile.LazyAdditions == 0 {
		t.Fatalf("expected LazyAdditions from between-SHA numstat for %s", lazyPath)
	}

	result, ok := s.GetFileDiffSnapshot(lazyPath, false)
	if !ok {
		t.Fatal("GetFileDiffSnapshot failed")
	}
	hunks, _ := result["hunks"].([]vcs.DiffHunk)
	if len(hunks) == 0 {
		t.Fatal("expected between-SHA hunks for modified lazy file")
	}
	var sb strings.Builder
	for _, h := range hunks {
		for _, l := range h.Lines {
			sb.WriteString(l.Content)
			sb.WriteByte('\n')
		}
	}
	joined := sb.String()
	if !strings.Contains(joined, "head "+strconv.Itoa(lazyFileThreshold)) {
		t.Fatalf("hunks missing HeadSHA content; got %q", joined)
	}
	if strings.Contains(joined, "dirty") || strings.Contains(joined, "entirely different") {
		t.Fatalf("hunks used dirty working tree; got %q", joined)
	}
	if lazyFile.Lazy {
		t.Fatal("file should no longer be lazy after GetFileDiffSnapshot")
	}
}

// Deleted lazy range files load without reading HeadSHA content.
func TestGetFileSnapshot_RangeLazy_Deleted(t *testing.T) {
	dir := initTestRepo(t)

	// The range must change more than lazyFileThreshold files, with the
	// deleted one past the eager prefix: it sorts after every added doc.
	lazyPath := "zzz-deleted.md"
	writeFile(t, filepath.Join(dir, lazyPath), "# going away\n")
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-m", "add doomed doc")
	base := gitT(t, dir, "rev-parse", "HEAD")

	for i := 0; i < lazyFileThreshold+1; i++ {
		writeFile(t, filepath.Join(dir, fmt.Sprintf("doc%03d.md", i)), fmt.Sprintf("# doc %d\n", i))
	}
	if err := os.Remove(filepath.Join(dir, lazyPath)); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-m", "add docs, delete doomed doc")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
	}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}

	var lazyFile *FileEntry
	for _, f := range s.Files {
		if f.Path == lazyPath {
			lazyFile = f
			break
		}
	}
	if lazyFile == nil {
		t.Fatalf("%s missing from file list", lazyPath)
	}
	if lazyFile.Status != "deleted" {
		t.Fatalf("status = %q, want deleted", lazyFile.Status)
	}
	if !lazyFile.Lazy {
		t.Fatalf("%s was loaded eagerly; the fixture must place it past the lazy threshold", lazyPath)
	}

	snap, ok := s.GetFileSnapshot(lazyPath)
	if !ok {
		t.Fatal("GetFileSnapshot failed for deleted lazy file")
	}
	if content, _ := snap["content"].(string); content != "" {
		t.Fatalf("deleted file content = %q, want empty", content)
	}
	if lazyFile.Lazy {
		t.Fatal("deleted lazy file should be loaded after GetFileSnapshot")
	}
}

func TestEnsureFileLoaded_NilAndNonLazy(t *testing.T) {
	s := &Session{Focus: Focus{Kind: FocusWorkingTree}}
	if err := s.ensureFileLoaded(nil); err != nil {
		t.Fatalf("nil file: %v", err)
	}
	fe := &FileEntry{Path: "x.md", Lazy: false, Content: "already"}
	if err := s.ensureFileLoaded(fe); err != nil {
		t.Fatalf("non-lazy: %v", err)
	}
	if fe.Content != "already" {
		t.Fatalf("non-lazy content mutated: %q", fe.Content)
	}
}

func TestEnsureFileLoaded_WorkingTreeLazy(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	path := filepath.Join(dir, "lazy.md")
	writeFile(t, path, "# from disk\n")
	gitT(t, dir, "add", "lazy.md")
	gitT(t, dir, "commit", "-m", "add lazy")

	s := &Session{
		Focus:    Focus{Kind: FocusWorkingTree, BaseRef: base},
		RepoRoot: dir,
		BaseRef:  base,
		VCS:      &vcs.GitVCS{},
	}
	fe := &FileEntry{
		Path:    "lazy.md",
		AbsPath: path,
		Status:  "added",
		Lazy:    true,
	}
	if err := s.ensureFileLoaded(fe); err != nil {
		t.Fatal(err)
	}
	if fe.Lazy {
		t.Fatal("expected Lazy=false after working-tree load")
	}
	if fe.Content != "# from disk\n" {
		t.Fatalf("content = %q", fe.Content)
	}
	if len(fe.DiffHunks) == 0 {
		t.Fatal("expected unified new-file hunks for added lazy file")
	}
}

// A lazy load and the debounced WriteFiles path both touch a FileEntry's
// Content/FileHash/DiffHunks/Lazy fields, which is the live daemon state where
// an /api/file request loads a file while a write timer is armed. Under -race
// this fails unless both sides go through s.mu.
func TestEnsureFileLoaded_ConcurrentWithWriteFiles(t *testing.T) {
	dir := initTestRepo(t)

	var entries []*FileEntry
	for i := 0; i < 8; i++ {
		name := fmt.Sprintf("lazy%03d.md", i)
		writeFile(t, filepath.Join(dir, name), fmt.Sprintf("# lazy %d\n", i))
		entries = append(entries, &FileEntry{
			Path:     name,
			AbsPath:  filepath.Join(dir, name),
			Status:   "added",
			FileType: "markdown",
			Lazy:     true,
		})
	}
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-m", "add lazy docs")
	base := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		Mode:      "git",
		RepoRoot:  dir,
		OutputDir: dir,
		BaseRef:   base,
		Focus:     Focus{Kind: FocusWorkingTree, BaseRef: base},
		VCS:       &vcs.GitVCS{},
		Files:     entries,
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 50; i++ {
			s.WriteFiles()
		}
	}()
	for _, fe := range entries {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.ensureFileLoaded(fe); err != nil {
				t.Errorf("ensureFileLoaded(%s): %v", fe.Path, err)
			}
		}()
	}
	wg.Wait()

	for _, fe := range entries {
		if fe.Lazy {
			t.Fatalf("%s still lazy after load", fe.Path)
		}
		if fe.Content == "" {
			t.Fatalf("%s content empty after load", fe.Path)
		}
	}
}

func TestEnsureLoadedAtRange_RemoteErrorAndNilContent(t *testing.T) {
	wantErr := errors.New("remote boom")
	var calls int32
	stubFetchFn(t, nil, wantErr, &calls)

	s := &Session{
		RemoteFiles: true,
		Focus: Focus{
			Kind:    FocusRange,
			BaseSHA: "base",
			HeadSHA: "head",
			PRURL:   "https://github.com/foo/bar/pull/1",
		},
		VCS: &vcs.GitVCS{},
	}
	fe := &FileEntry{Path: "x.md", Status: "added", Lazy: true}
	err := s.ensureFileLoaded(fe)
	if err == nil || !strings.Contains(err.Error(), "remote boom") {
		t.Fatalf("got %v, want remote boom", err)
	}
	if !fe.Lazy {
		t.Fatal("failed load must leave Lazy=true")
	}

	// nil body, no error → "not found"
	var calls2 int32
	stubFetchFn(t, nil, nil, &calls2)
	fe2 := &FileEntry{Path: "y.md", Status: "added", Lazy: true}
	err = s.ensureFileLoaded(fe2)
	if err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("got %v, want not found", err)
	}
}

func TestEnsureLoadedAtRange_ModifiedRequiresVCS(t *testing.T) {
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "m.md"), "# base\n")
	gitT(t, dir, "add", "m.md")
	gitT(t, dir, "commit", "-m", "base")
	base := gitT(t, dir, "rev-parse", "HEAD")
	writeFile(t, filepath.Join(dir, "m.md"), "# head\n")
	gitT(t, dir, "add", "m.md")
	gitT(t, dir, "commit", "-m", "head")
	head := gitT(t, dir, "rev-parse", "HEAD")

	// Session has VCS for content reads; pass nil v to hit the require-VCS branch.
	s := &Session{
		RepoRoot: dir,
		VCS:      &vcs.GitVCS{},
		Focus:    Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head},
	}
	fe := &FileEntry{Path: "m.md", Status: "modified", Lazy: true, AbsPath: filepath.Join(dir, "m.md")}
	err := fe.ensureLoadedAtRange(s, s.Focus, dir, nil)
	if err == nil || !strings.Contains(err.Error(), "requires VCS") {
		t.Fatalf("got %v, want requires VCS", err)
	}
}

func TestEnsureLoadedAtRange_AlreadyLoadedNoop(t *testing.T) {
	s := &Session{Focus: Focus{Kind: FocusRange, BaseSHA: "a", HeadSHA: "b"}}
	fe := &FileEntry{Path: "x.md", Status: "added", Lazy: false, Content: "kept"}
	if err := fe.ensureLoadedAtRange(s, s.Focus, "", nil); err != nil {
		t.Fatal(err)
	}
	if fe.Content != "kept" {
		t.Fatalf("content changed: %q", fe.Content)
	}
}

func TestPopulateLazyFile_DiskFallbackFlag(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.md")
	writeFile(t, path, "one\ntwo\nthree\n")
	fe := &FileEntry{Path: "a.md", AbsPath: path, Status: "added"}
	fc := vcs.FileChange{Path: "a.md", Status: "added"}

	populateLazyFile(fe, fc, nil, false)
	if !fe.Lazy || fe.LazyAdditions != 0 {
		t.Fatalf("diskFallback=false: lazy=%v adds=%d", fe.Lazy, fe.LazyAdditions)
	}

	fe2 := &FileEntry{Path: "a.md", AbsPath: path, Status: "added"}
	populateLazyFile(fe2, fc, nil, true)
	if fe2.LazyAdditions != 3 {
		t.Fatalf("diskFallback=true: adds=%d, want 3", fe2.LazyAdditions)
	}

	fe3 := &FileEntry{Path: "a.md", AbsPath: path, Status: "added"}
	populateLazyFile(fe3, fc, map[string]vcs.NumstatEntry{"a.md": {Additions: 9, Deletions: 1}}, false)
	if fe3.LazyAdditions != 9 || fe3.LazyDeletions != 1 {
		t.Fatalf("numstat map: +%d/-%d", fe3.LazyAdditions, fe3.LazyDeletions)
	}
}

// Lazy files expose their working-tree hash in the session info; range focus
// and deleted files must not read disk.
func TestPopulateLazyFile_ListedHash(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.md")
	writeFile(t, path, "one\ntwo\n")
	want := fileHash([]byte("one\ntwo\n"))

	tests := []struct {
		name         string
		status       string
		diskFallback bool
		want         string
	}{
		{"working tree modified", "modified", true, want},
		{"working tree untracked", "untracked", true, want},
		{"range focus", "modified", false, ""},
		{"deleted", "deleted", true, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fe := &FileEntry{Path: "a.md", AbsPath: path, Status: tt.status}
			populateLazyFile(fe, vcs.FileChange{Path: "a.md", Status: tt.status}, nil, tt.diskFallback)
			if fe.ListedHash != tt.want {
				t.Errorf("ListedHash = %q, want %q", fe.ListedHash, tt.want)
			}
			s := &Session{Files: []*FileEntry{fe}}
			info := s.GetSessionInfo()
			if len(info.Files) != 1 || info.Files[0].FileHash != tt.want {
				t.Errorf("SessionFileInfo.FileHash = %+v, want %q", info.Files, tt.want)
			}
		})
	}
}

func TestGetFileSnapshot_RangeLazy_RemoteErrorReturnsFalse(t *testing.T) {
	wantErr := errors.New("fetch failed")
	var calls int32
	stubFetchFn(t, nil, wantErr, &calls)

	fe := &FileEntry{Path: "x.md", Status: "added", Lazy: true}
	s := &Session{
		RemoteFiles: true,
		Focus: Focus{
			Kind:    FocusRange,
			BaseSHA: "base",
			HeadSHA: "head",
			PRURL:   "https://github.com/foo/bar/pull/2",
		},
		VCS:   &vcs.GitVCS{},
		Files: []*FileEntry{fe},
	}
	if _, ok := s.GetFileSnapshot("x.md"); ok {
		t.Fatal("expected GetFileSnapshot false when remote lazy load fails")
	}
	_ = atomic.LoadInt32(&calls) // ensure stub was wired
}

// fakeNumstatFailVCS returns many changed files and fails DiffNumstatBetweenSHAs
// so buildFilesForFocus exercises the numstat warning path.
type fakeNumstatFailVCS struct {
	vcs.VCS
	changes []vcs.FileChange
	failWT  bool
}

func (f *fakeNumstatFailVCS) ChangedFilesBetweenSHAs(_, _, _ string) ([]vcs.FileChange, error) {
	out := make([]vcs.FileChange, len(f.changes))
	copy(out, f.changes)
	return out, nil
}

func (f *fakeNumstatFailVCS) DiffNumstatBetweenSHAs(_, _, _ string) (map[string]vcs.NumstatEntry, error) {
	return nil, errors.New("numstat boom")
}

func (f *fakeNumstatFailVCS) DiffNumstat(_, _ string) (map[string]vcs.NumstatEntry, error) {
	if f.failWT {
		return nil, errors.New("wt numstat boom")
	}
	return nil, nil
}

func (f *fakeNumstatFailVCS) ChangedFilesOnDefaultInDir(_ string) ([]vcs.FileChange, error) {
	out := make([]vcs.FileChange, len(f.changes))
	copy(out, f.changes)
	return out, nil
}

func (f *fakeNumstatFailVCS) ChangedFilesFromBaseInDir(_, _ string) ([]vcs.FileChange, error) {
	out := make([]vcs.FileChange, len(f.changes))
	copy(out, f.changes)
	return out, nil
}

func (f *fakeNumstatFailVCS) ReadFileAtSHA(_, _, _ string) ([]byte, error) {
	return []byte("content\n"), nil
}

func (f *fakeNumstatFailVCS) FileDiffBetweenSHAs(_, _, _, _, _ string, _ bool) ([]vcs.DiffHunk, error) {
	return nil, nil
}

func (f *fakeNumstatFailVCS) FileDiffUnified(_, _, _ string, _ bool) ([]vcs.DiffHunk, error) {
	return nil, nil
}

func (f *fakeNumstatFailVCS) FileDiffUnifiedNewFile(_ string) ([]vcs.DiffHunk, error) {
	return nil, nil
}

func (f *fakeNumstatFailVCS) DefaultBranch() string  { return "main" }
func (f *fakeNumstatFailVCS) DefaultBaseRef() string { return "main" }
func (f *fakeNumstatFailVCS) CurrentBranch() string  { return "feature" }
func (f *fakeNumstatFailVCS) MergeBase(_ string) (string, error) {
	return "base", nil
}

func TestBuildFilesForFocus_NumstatWarn(t *testing.T) {
	total := lazyFileThreshold + 3
	changes := make([]vcs.FileChange, total)
	for i := range changes {
		changes[i] = vcs.FileChange{Path: fmt.Sprintf("f%03d.md", i), Status: "deleted"}
	}
	v := &fakeNumstatFailVCS{changes: changes}
	s := &Session{RepoRoot: t.TempDir(), VCS: v}

	stderr := captureStderr(t, func() {
		files, _, err := s.buildFilesForFocus(Focus{
			Kind: FocusRange, BaseSHA: "base", HeadSHA: "head", DiffScope: DiffScopeLayer,
		}, v, s.RepoRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != total {
			t.Fatalf("files = %d, want %d", len(files), total)
		}
	})
	if !strings.Contains(stderr, "Warning: numstat failed") {
		t.Fatalf("stderr = %q, want numstat warning", stderr)
	}
}

func TestBuildFilesForWorkingTree_NumstatWarn(t *testing.T) {
	total := lazyFileThreshold + 2
	changes := make([]vcs.FileChange, total)
	for i := range changes {
		changes[i] = vcs.FileChange{Path: fmt.Sprintf("w%03d.md", i), Status: "deleted"}
	}
	v := &fakeNumstatFailVCS{changes: changes, failWT: true}
	s := &Session{RepoRoot: t.TempDir(), VCS: v, BaseRef: "main", Branch: "feature"}

	stderr := captureStderr(t, func() {
		files, _, err := s.buildFilesForWorkingTree(v, s.RepoRoot)
		if err != nil {
			t.Fatal(err)
		}
		if len(files) != total {
			t.Fatalf("files = %d, want %d", len(files), total)
		}
	})
	if !strings.Contains(stderr, "Warning: numstat failed") {
		t.Fatalf("stderr = %q, want numstat warning", stderr)
	}
}

// TestSetFocus_CanonicalizesBranchRefsToFullSHAs locks the going-forward fix for
// stacked-PR comment visibility: range focus used to keep branch names in
// BaseSHA/HeadSHA (from --range parent..feature or early stack payloads), so
// focusKeyFor stamped comments as range:branch..branch. A later SetFocus with
// resolved OIDs produced a different focus_key and hid those comments with no
// hidden_unresolved signal. SetFocus must rewrite refs to full commit OIDs
// before storing Focus so stamps stay stable across stack navigation.
func TestSetFocus_CanonicalizesBranchRefsToFullSHAs(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "branch", "parent")
	gitT(t, dir, "checkout", "-b", "feature")
	commitAt(t, dir, "added.txt", "hello\n", "add file")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{
		RepoRoot:  dir,
		OutputDir: dir,
		VCS:       &vcs.GitVCS{},
		Branch:    "feature",
	}
	t.Cleanup(func() { quiesceSession(t, s) })

	if err := s.SetFocus(Focus{
		Kind:      FocusRange,
		BaseSHA:   "parent",
		HeadSHA:   "feature",
		DiffScope: DiffScopeLayer,
	}); err != nil {
		t.Fatal(err)
	}
	if s.Focus.BaseSHA != base {
		t.Fatalf("BaseSHA = %q, want full OID %q", s.Focus.BaseSHA, base)
	}
	if s.Focus.HeadSHA != head {
		t.Fatalf("HeadSHA = %q, want full OID %q", s.Focus.HeadSHA, head)
	}

	c, ok := s.AddComment("added.txt", 1, 1, "RIGHT", "keep me visible", "", "reviewer", "u1")
	if !ok {
		t.Fatal("AddComment failed")
	}
	wantKey := fmt.Sprintf("range:%s..%s", base, head)
	if c.FocusKey != wantKey {
		t.Fatalf("FocusKey = %q, want %q", c.FocusKey, wantKey)
	}

	// Simulate stack-popover re-entry with OID form of the same tips.
	if err := s.SetFocus(Focus{
		Kind:      FocusRange,
		BaseSHA:   base,
		HeadSHA:   head,
		DiffScope: DiffScopeLayer,
	}); err != nil {
		t.Fatal(err)
	}
	var got *FileEntry
	for _, f := range s.Files {
		if f.Path == "added.txt" {
			got = f
			break
		}
	}
	if got == nil {
		t.Fatal("added.txt missing after OID SetFocus")
	}
	visible := 0
	for _, comment := range got.Comments {
		if visibleInFocus(comment, s.Focus) {
			visible++
		}
	}
	if visible != 1 {
		t.Fatalf("visible comments after OID re-focus = %d (comments=%+v); want 1", visible, got.Comments)
	}
}

// TestSetFocus_ExpandsShortSHAsToFullOIDs ensures abbreviated SHAs also
// canonicalize so focus keys never mix short and full forms.
func TestSetFocus_ExpandsShortSHAsToFullOIDs(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	commitAt(t, dir, "added.txt", "y\n", "add y")
	head := gitT(t, dir, "rev-parse", "HEAD")

	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}}
	t.Cleanup(func() { quiesceSession(t, s) })

	if err := s.SetFocus(Focus{
		Kind:      FocusRange,
		BaseSHA:   base[:7],
		HeadSHA:   head[:7],
		DiffScope: DiffScopeLayer,
	}); err != nil {
		t.Fatal(err)
	}
	if s.Focus.BaseSHA != base || s.Focus.HeadSHA != head {
		t.Fatalf("Focus SHAs = %s..%s, want %s..%s", s.Focus.BaseSHA, s.Focus.HeadSHA, base, head)
	}
}

func TestCanonicalizeFocusSHAs_RemoteAndNilNoops(t *testing.T) {
	f := Focus{Kind: FocusRange, BaseSHA: "parent", HeadSHA: "feature", DiffScope: DiffScopeLayer}
	if err := canonicalizeFocusSHAs(&f, &vcs.GitVCS{}, t.TempDir(), true); err != nil {
		t.Fatal(err)
	}
	if f.BaseSHA != "parent" || f.HeadSHA != "feature" {
		t.Fatalf("remoteFiles should leave symbolic refs alone: %+v", f)
	}
	if err := canonicalizeFocusSHAs(nil, &vcs.GitVCS{}, t.TempDir(), false); err != nil {
		t.Fatal(err)
	}
	wt := Focus{Kind: FocusWorkingTree}
	if err := canonicalizeFocusSHAs(&wt, &vcs.GitVCS{}, t.TempDir(), false); err != nil {
		t.Fatal(err)
	}
}

func TestCanonicalizeFocusSHAs_DefaultSHAAndErrors(t *testing.T) {
	dir := initTestRepo(t)
	main := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-b", "feature")
	commitAt(t, dir, "f.txt", "x\n", "add")
	head := gitT(t, dir, "rev-parse", "HEAD")
	base := main

	f := Focus{
		Kind: FocusRange, BaseSHA: base, HeadSHA: head,
		DefaultSHA: "main", DiffScope: DiffScopeFullStack,
	}
	if err := canonicalizeFocusSHAs(&f, &vcs.GitVCS{}, dir, false); err != nil {
		t.Fatal(err)
	}
	if f.DefaultSHA != main {
		t.Fatalf("DefaultSHA = %q, want %q", f.DefaultSHA, main)
	}

	bad := Focus{Kind: FocusRange, BaseSHA: "missing-base", HeadSHA: head, DiffScope: DiffScopeLayer}
	if err := canonicalizeFocusSHAs(&bad, &vcs.GitVCS{}, dir, false); err == nil {
		t.Fatal("expected base resolve error")
	}
	badHead := Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: "missing-head", DiffScope: DiffScopeLayer}
	if err := canonicalizeFocusSHAs(&badHead, &vcs.GitVCS{}, dir, false); err == nil {
		t.Fatal("expected head resolve error")
	}
	badDef := Focus{
		Kind: FocusRange, BaseSHA: base, HeadSHA: head,
		DefaultSHA: "missing-default", DiffScope: DiffScopeFullStack,
	}
	if err := canonicalizeFocusSHAs(&badDef, &vcs.GitVCS{}, dir, false); err == nil {
		t.Fatal("expected default resolve error")
	}
}

func TestSetFocus_CanonicalizeErrorSurfaces(t *testing.T) {
	dir := initTestRepo(t)
	// HasObject says yes; ResolveCommitOID rejects Name "hg".
	v := &canonicalizeFailVCS{}
	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: v}
	t.Cleanup(func() { quiesceSession(t, s) })
	err := s.SetFocus(Focus{
		Kind: FocusRange, BaseSHA: "a", HeadSHA: "b", DiffScope: DiffScopeLayer,
	})
	if err == nil || !strings.Contains(err.Error(), "canonicalizing") {
		t.Fatalf("got %v, want canonicalizing error", err)
	}
}

// canonicalizeFailVCS pretends objects exist so validateFocusSHAs passes, but
// ResolveCommitOID rejects its Name ("hg").
type canonicalizeFailVCS struct{ vcs.GitVCS }

func (c *canonicalizeFailVCS) Name() string               { return "hg" }
func (c *canonicalizeFailVCS) HasObject(_, _ string) bool { return true }

// moveRangeHead moves s to focus f the way the daemon does between rounds:
// SetFocus, then carry the comments of the older head forward.
func moveRangeHead(s *Session, f Focus) error {
	if err := s.SetFocus(f); err != nil {
		return err
	}
	s.mu.RLock()
	f = s.Focus
	s.mu.RUnlock()
	s.carryForwardRangeComments(f, s.VCS, s.RepoRoot, "", false)
	return nil
}

// TestSetFocus_PickerSwitchKeepsRangeCommentsApart: switching the view to a
// newer head with SetFocus alone (the stack picker) does not move the older
// view's comments, and they are still there when switching back.
func TestSetFocus_PickerSwitchKeepsRangeCommentsApart(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	head1 := commitAt(t, dir, "a.go", "one\n", "one")
	head2 := commitAt(t, dir, "a.go", "one\ntwo\n", "two")
	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "main"}
	at := func(head string) Focus {
		return Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, DiffScope: DiffScopeLayer}
	}
	if err := s.SetFocus(at(head1)); err != nil {
		t.Fatal(err)
	}
	c, ok := s.AddComment("a.go", 1, 1, "", "on one", "", "r", "")
	if !ok {
		t.Fatal("AddComment failed")
	}
	s.sessionStarted.Store(1)
	if err := s.SetFocus(at(head2)); err != nil {
		t.Fatal(err)
	}
	if cs := s.GetComments("a.go"); len(cs) != 0 {
		t.Errorf("visible at base..head2 = %+v; want none", cs)
	}
	if err := s.SetFocus(at(head1)); err != nil {
		t.Fatal(err)
	}
	if cs := s.GetComments("a.go"); len(cs) != 1 || cs[0].ID != c.ID {
		t.Errorf("visible at base..head1 = %+v; want %s", cs, c.ID)
	}
}

// TestSetFocus_RangeHeadMoved_CarriesCommentsForward covers #1148: comments
// made on base..head1 stay visible once the view moves to base..head2 (the
// branch gained a commit between rounds), re-anchored to head2's lines.
func TestSetFocus_RangeHeadMoved_CarriesCommentsForward(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	head1 := commitAt(t, dir, "a.go", "func A() {}\nfunc B() int {\n\treturn 3\n}\nfunc C() {}\n", "layer 1")

	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "main"}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head1, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	keep, ok := s.AddComment("a.go", 5, 5, "", "C is fine", "", "r", "")
	if !ok {
		t.Fatal("AddComment C failed")
	}
	fix, ok := s.AddComment("a.go", 3, 3, "", "B should return 4", "", "r", "")
	if !ok {
		t.Fatal("AddComment B failed")
	}
	review := s.AddReviewComment("overall", "r", "")
	flushWrites(s)

	// The agent adds two lines on top and rewrites the line the B comment is on.
	head2 := commitAt(t, dir, "a.go", "// x\n// y\nfunc A() {}\nfunc B() int {\n\tpanic(\"not implemented yet\")\n}\nfunc C() {}\n", "rewrite B")
	s.sessionStarted.Store(1)
	if err := moveRangeHead(s, Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head2, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}

	got := map[string]Comment{}
	for _, c := range s.GetComments("a.go") {
		got[c.ID] = c
	}
	wantKey := fmt.Sprintf("range:%s..%s", base, head2)
	if c, ok := got[keep.ID]; !ok {
		t.Errorf("comment on C not visible after head moved; visible = %+v", got)
	} else {
		if c.StartLine != 7 || c.EndLine != 7 || c.Drifted {
			t.Errorf("comment on C = lines %d-%d drifted=%v; want 7-7, not drifted", c.StartLine, c.EndLine, c.Drifted)
		}
		if c.FocusKey != wantKey || c.HeadSHA != head2 {
			t.Errorf("comment on C key=%q head=%q; want %q, %q", c.FocusKey, c.HeadSHA, wantKey, head2)
		}
	}
	if c, ok := got[fix.ID]; !ok {
		t.Errorf("comment on B not visible after head moved; visible = %+v", got)
	} else if !c.Drifted || c.StartLine != 5 {
		t.Errorf("comment on B: its line was rewritten, want line 5 and Drifted; got lines %d-%d drifted=%v", c.StartLine, c.EndLine, c.Drifted)
	}
	if rc := s.GetReviewComments(); len(rc) != 1 || rc[0].ID != review.ID {
		t.Errorf("review comments after head moved = %+v; want %s", rc, review.ID)
	}

	// The carried-forward keys reach disk.
	flushWrites(s)
	s.WriteFiles()
	cj, err := readCritJSONFromDisk(filepath.Join(dir, ".crit"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cj.Files["a.go"].Comments {
		if c.FocusKey != wantKey {
			t.Errorf("disk comment %s key = %q; want %q", c.ID, c.FocusKey, wantKey)
		}
	}
}

// TestSetFocus_RangeHeadMoved_LeavesOtherRangesAlone: only comments whose head
// is an ancestor of the new head, on the same base, are carried forward.
func TestSetFocus_RangeHeadMoved_LeavesOtherRangesAlone(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-q", "-b", "side")
	sideHead := commitAt(t, dir, "a.go", "side\n", "side")
	gitT(t, dir, "checkout", "-q", "main")
	head1 := commitAt(t, dir, "a.go", "one\n", "one")
	head2 := commitAt(t, dir, "a.go", "one\ntwo\n", "two")

	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "main"}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head2, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(dir, ".crit")
	cj, err := readCritJSONFromDisk(identity)
	if err != nil {
		t.Fatal(err)
	}
	cf := cj.Files["a.go"]
	cf.Comments = []Comment{
		{ID: "sibling", Body: "x", StartLine: 1, EndLine: 1, Scope: "line", DiffScope: "layer", FocusKey: fmt.Sprintf("range:%s..%s", base, sideHead)},
		{ID: "otherbase", Body: "x", StartLine: 1, EndLine: 1, Scope: "line", DiffScope: "layer", FocusKey: fmt.Sprintf("range:%s..%s", head1, head1)},
		{ID: "newer", Body: "x", StartLine: 1, EndLine: 1, Scope: "line", DiffScope: "layer", FocusKey: fmt.Sprintf("range:%s..%s", base, head2)},
	}
	if cj.Files == nil {
		cj.Files = map[string]CritJSONFile{}
	}
	cj.Files["a.go"] = cf
	if err := saveCritJSONToDisk(identity, cj); err != nil {
		t.Fatal(err)
	}
	s.sessionStarted.Store(1)
	// Go back to the older head: comments made at a later head are not moved back.
	if err := moveRangeHead(s, Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head1, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	if cs := s.GetComments("a.go"); len(cs) != 0 {
		t.Errorf("visible at base..head1 = %+v; want none", cs)
	}
	for _, fe := range s.Files {
		for _, c := range fe.Comments {
			if strings.HasSuffix(c.FocusKey, head1) && c.ID != "otherbase" {
				t.Errorf("comment %s was re-keyed to %q", c.ID, c.FocusKey)
			}
		}
	}
}

// TestSetFocus_RangeHeadMoved_FileGoneAtOneHead: a line comment carried to
// the new head follows a renamed file through its old path, and is marked
// Drifted when its file no longer exists at the new head. Comments without
// an anchor quote (crit comment, imports) have only the file contents to go
// by, so these cases rely on the reads at both heads.
func TestSetFocus_RangeHeadMoved_FileGoneAtOneHead(t *testing.T) {
	tests := []struct {
		name string
		// setup commits head1 and head2 on top of the returned base.
		setup       func(t *testing.T, dir string) (base, head1, head2 string)
		seedPath    string
		comment     Comment
		viewPath    string
		wantLine    int
		wantDrifted bool
	}{
		{
			name: "file deleted at new head",
			setup: func(t *testing.T, dir string) (string, string, string) {
				base := gitT(t, dir, "rev-parse", "HEAD")
				commitAt(t, dir, "keep.go", "k\n", "keep")
				head1 := commitAt(t, dir, "gone.go", "a\nb\nc\n", "add gone.go")
				gitT(t, dir, "rm", "-q", "gone.go")
				gitT(t, dir, "commit", "-q", "-m", "remove gone.go")
				return base, head1, gitT(t, dir, "rev-parse", "HEAD")
			},
			seedPath:    "gone.go",
			comment:     Comment{ID: "c", Body: "x", StartLine: 3, EndLine: 3, Scope: "line"},
			viewPath:    "gone.go",
			wantLine:    3,
			wantDrifted: true,
		},
		{
			name: "file renamed after the old head",
			setup: func(t *testing.T, dir string) (string, string, string) {
				base := commitAt(t, dir, "a.go", "l1\nl2\nl3\nl4\nl5\nl6\nl7\n", "base has a.go")
				head1 := commitAt(t, dir, "a.go", "l1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\n", "edit a.go")
				gitT(t, dir, "mv", "a.go", "b.go")
				head2 := commitAt(t, dir, "b.go", "new\nl1\nl2\nl3\nl4\nl5\nl6\nl7\nl8\n", "rename to b.go")
				return base, head1, head2
			},
			seedPath: "a.go",
			comment:  Comment{ID: "c", Body: "x", StartLine: 4, EndLine: 4, Scope: "line"},
			viewPath: "b.go",
			wantLine: 5,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := initTestRepo(t)
			base, head1, head2 := tt.setup(t, dir)
			s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "main"}
			if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head1, DiffScope: DiffScopeLayer}); err != nil {
				t.Fatal(err)
			}
			flushWrites(s)

			// Seed the comment on disk, with no anchor quote.
			identity := filepath.Join(dir, ".crit")
			cj, err := readCritJSONFromDisk(identity)
			if err != nil {
				t.Fatal(err)
			}
			if cj.Files == nil {
				cj.Files = map[string]CritJSONFile{}
			}
			c := tt.comment
			c.DiffScope, c.FocusKey = string(DiffScopeLayer), fmt.Sprintf("range:%s..%s", base, head1)
			cf := cj.Files[tt.seedPath]
			cf.Comments = []Comment{c}
			cj.Files[tt.seedPath] = cf
			if err := saveCritJSONToDisk(identity, cj); err != nil {
				t.Fatal(err)
			}

			s.sessionStarted.Store(1)
			if err := moveRangeHead(s, Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head2, DiffScope: DiffScopeLayer}); err != nil {
				t.Fatal(err)
			}
			for _, got := range s.GetComments(tt.viewPath) {
				if got.ID != c.ID {
					continue
				}
				if got.StartLine != tt.wantLine || got.Drifted != tt.wantDrifted {
					t.Errorf("comment = line %d drifted=%v; want line %d drifted=%v", got.StartLine, got.Drifted, tt.wantLine, tt.wantDrifted)
				}
				return
			}
			t.Errorf("comment not visible on %s at the new head", tt.viewPath)
		})
	}
}

// TestFollowRangeHead_RefGone: when the followed ref no longer resolves (the
// branch was deleted), FollowRangeHead reports it and leaves the focus alone.
func TestFollowRangeHead_RefGone(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-q", "-b", "feat")
	head := commitAt(t, dir, "a.go", "one\n", "one")
	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "feat"}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head, HeadRef: "feat", DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	gitT(t, dir, "checkout", "-q", "main")
	gitT(t, dir, "branch", "-q", "-D", "feat")

	if mv, err := s.FollowRangeHead(); err == nil || mv.NewHead != "" {
		t.Fatalf("FollowRangeHead = %q, %v; want an error and no move", mv.NewHead, err)
	}
	s.mu.RLock()
	got := s.Focus.HeadSHA
	s.mu.RUnlock()
	if got != head {
		t.Errorf("focus head = %s; want it unchanged at %s", got, head)
	}
}

// TestFollowRangeHead: a range started as base..HEAD moves to the commit HEAD
// points at now, carrying its comments forward and saving them, so the next
// round (which reloads comments from disk) shows them. A range pinned to a
// commit, or one whose ref hasn't moved, stays put.
func TestFollowRangeHead(t *testing.T) {
	tests := []struct {
		name     string
		headRef  string
		commit   bool
		wantMove bool
	}{
		{name: "HEAD moved", headRef: "HEAD", commit: true, wantMove: true},
		{name: "HEAD unchanged", headRef: "HEAD"},
		{name: "pinned to a commit", commit: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := initTestRepo(t)
			base := gitT(t, dir, "rev-parse", "HEAD")
			head1 := commitAt(t, dir, "a.go", "one\ntwo\nthree\n", "layer 1")
			s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "main"}
			if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: head1, HeadRef: tt.headRef, DiffScope: DiffScopeLayer}); err != nil {
				t.Fatal(err)
			}
			c, ok := s.AddComment("a.go", 3, 3, "", "on three", "", "r", "")
			if !ok {
				t.Fatal("AddComment failed")
			}
			flushWrites(s)
			s.sessionStarted.Store(1)
			wantHead := head1
			if tt.commit {
				h := commitAt(t, dir, "a.go", "zero\none\ntwo\nthree\n", "layer 2")
				if tt.wantMove {
					wantHead = h
				}
			}

			mv, err := s.FollowRangeHead()
			if err != nil {
				t.Fatal(err)
			}
			if moved := mv.NewHead != ""; moved != tt.wantMove {
				t.Fatalf("moved = %v (%s -> %s); want %v", moved, mv.OldHead, mv.NewHead, tt.wantMove)
			}
			if mv.Rewritten {
				t.Errorf("Rewritten = true for a commit on top; want false")
			}
			s.mu.RLock()
			f := s.Focus
			s.mu.RUnlock()
			if f.HeadSHA != wantHead || f.HeadRef != tt.headRef {
				t.Errorf("focus head = %s ref %q; want %s ref %q", f.HeadSHA, f.HeadRef, wantHead, tt.headRef)
			}
			if wantLabel := base[:7] + ".." + wantHead[:7]; tt.wantMove && f.Label != wantLabel {
				t.Errorf("label = %q; want %q", f.Label, wantLabel)
			}
			wantLine := 3
			if tt.wantMove {
				wantLine = 4
			}
			got, ok := findComment(s.GetComments("a.go"), c.ID)
			if !ok || got.StartLine != wantLine {
				t.Errorf("comment visible=%v line=%d; want visible at line %d", ok, got.StartLine, wantLine)
			}
			// Saved without waiting for the debounce: the round that follows
			// reloads comments from disk.
			cj, err := readCritJSONFromDisk(filepath.Join(dir, ".crit"))
			if err != nil {
				t.Fatal(err)
			}
			wantKey := fmt.Sprintf("range:%s..%s", base, wantHead)
			for _, dc := range cj.Files["a.go"].Comments {
				if dc.FocusKey != wantKey {
					t.Errorf("disk comment %s key = %q; want %q", dc.ID, dc.FocusKey, wantKey)
				}
			}
		})
	}
}

func findComment(cs []Comment, id string) (Comment, bool) {
	for _, c := range cs {
		if c.ID == id {
			return c, true
		}
	}
	return Comment{}, false
}

// TestWithHeadRefAtTip: a range picked at HEAD's commit follows HEAD; one
// picked anywhere else, a PR range, and one that already names a ref don't
// change.
func TestWithHeadRefAtTip(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	lower := commitAt(t, dir, "a.go", "one\n", "lower")
	tip := commitAt(t, dir, "a.go", "one\ntwo\n", "tip")
	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "main"}

	tests := []struct {
		name string
		in   Focus
		want string
	}{
		{"tip", Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: tip}, "HEAD"},
		{"tip, short SHA", Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: tip[:7]}, "HEAD"},
		{"lower commit", Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: lower}, ""},
		{"pull request", Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: tip, ChangeNumber: 7}, ""},
		{"already a ref", Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: tip, HeadRef: "main"}, "main"},
		{"working tree", Focus{Kind: FocusWorkingTree}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := s.WithHeadRefAtTip(tt.in).HeadRef; got != tt.want {
				t.Errorf("HeadRef = %q; want %q", got, tt.want)
			}
		})
	}
}

// The scoped listing (/api/session?scope=...) is what the page loads, so a
// lazy file must carry its working-tree hash there too.
func TestScopedLineCounter_LazyFileHash(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "a.md"), "one\n")
	want := fileHash([]byte("one\n"))
	fc := vcs.FileChange{Path: "a.md", Status: "modified"}
	numstats := map[string]vcs.NumstatEntry{"a.md": {Additions: 1}}

	t.Run("live all scope, lazy", func(t *testing.T) {
		snap := &scopedSessionSnapshot{repoRoot: dir}
		c := scopedLineCounter{snap: snap, liveAll: true, lazyAll: true, numstats: numstats, haveNumstats: true}
		lazy, _, _, hash := c.count(lazyFileThreshold, fc)
		if !lazy || hash != want {
			t.Errorf("lazy=%v hash=%q, want true %q", lazy, hash, want)
		}
	})
	t.Run("live all scope, eager has no hash", func(t *testing.T) {
		snap := &scopedSessionSnapshot{repoRoot: dir}
		c := scopedLineCounter{snap: snap, liveAll: true, lazyAll: true, numstats: numstats, haveNumstats: true}
		lazy, _, _, hash := c.count(0, fc)
		if lazy || hash != "" {
			t.Errorf("lazy=%v hash=%q, want false and empty", lazy, hash)
		}
	})
	t.Run("live all scope, lazy reuses the session stub hash", func(t *testing.T) {
		// SyncWorkingTree re-hashes lazy files just before the listing, so
		// the stub's hash is current and the file is not read again.
		stub := fileHash([]byte("synced\n"))
		snap := &scopedSessionSnapshot{repoRoot: dir, lazyFiles: map[string]lazyStub{"a.md": {hash: stub}}}
		c := scopedLineCounter{snap: snap, liveAll: true, lazyAll: true, numstats: numstats, haveNumstats: true}
		lazy, adds, _, hash := c.count(lazyFileThreshold, fc)
		if !lazy || adds != 1 || hash != stub {
			t.Errorf("lazy=%v adds=%d hash=%q, want true 1 %q", lazy, adds, hash, stub)
		}
	})
	t.Run("live all scope, eager listed file takes numstat counts", func(t *testing.T) {
		// Counts come from numstat alone; the file need not exist on disk.
		snap := &scopedSessionSnapshot{repoRoot: t.TempDir()}
		ns := map[string]vcs.NumstatEntry{"a.md": {Additions: 4, Deletions: 2}}
		c := scopedLineCounter{snap: snap, liveAll: true, numstats: ns, haveNumstats: true}
		lazy, adds, dels, hash := c.count(0, fc)
		if lazy || adds != 4 || dels != 2 || hash != "" {
			t.Errorf("lazy=%v adds=%d dels=%d hash=%q, want false 4 2 empty", lazy, adds, dels, hash)
		}
	})
	t.Run("branch scope reuses session lazy stub", func(t *testing.T) {
		snap := &scopedSessionSnapshot{lazyFiles: map[string]lazyStub{"a.md": {additions: 3, hash: want}}}
		c := scopedLineCounter{snap: snap, scope: "branch"}
		lazy, adds, _, hash := c.count(0, fc)
		if !lazy || adds != 3 || hash != want {
			t.Errorf("lazy=%v adds=%d hash=%q", lazy, adds, hash)
		}
	})
}

// TestFollowRangeHead_Rebased covers #1253: a range that follows HEAD, whose
// branch is rebased between rounds. The new head no longer descends from the
// old one, so the move counts as a rewrite and every comment on the base is
// carried: lines re-anchored, replies kept, a thread on a line that changed
// marked Drifted, a file the branch renamed followed, review comments
// carried, and the result saved. A comment of another range stays put.
func TestFollowRangeHead_Rebased(t *testing.T) {
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "a.go"), "func Keep() {}\nfunc Edit() int {\n\treturn 1\n}\n")
	writeFile(t, filepath.Join(dir, "old.go"), "package sample\nfunc Old() {}\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "initial")
	base := gitT(t, dir, "rev-parse", "HEAD")

	gitT(t, dir, "checkout", "-q", "-b", "feat")
	commitAt(t, dir, "a.go", "func Keep() {}\nfunc Edit() int {\n\treturn 2\n}\nfunc Stay() {}\n", "feat a")
	oldHead := commitAt(t, dir, "old.go", "package sample\nfunc Old() {}\nfunc Added() {}\n", "feat old")

	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "feat"}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: oldHead, HeadRef: "HEAD", DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	stayC, ok := s.AddComment("a.go", 5, 5, "", "stay comment", "", "r", "")
	if !ok {
		t.Fatal("AddComment stay failed")
	}
	s.AddReply("a.go", stayC.ID, "agent reply", "agent", "")
	driftC, ok := s.AddComment("a.go", 3, 3, "", "edit comment", "", "r", "")
	if !ok {
		t.Fatal("AddComment drift failed")
	}
	renamedC, ok := s.AddComment("old.go", 3, 3, "", "renamed file comment", "", "r", "")
	if !ok {
		t.Fatal("AddComment old.go failed")
	}
	reviewC := s.AddReviewComment("overall thread", "r", "")
	if err := s.SyncWriteFiles(); err != nil {
		t.Fatal(err)
	}

	// A comment of another range, seeded on disk, must keep its key.
	identity := filepath.Join(dir, ".crit")
	cj, err := readCritJSONFromDisk(identity)
	if err != nil {
		t.Fatal(err)
	}
	otherKey := fmt.Sprintf("range:%s..%s", oldHead, oldHead)
	aFile := cj.Files["a.go"]
	aFile.Comments = append(aFile.Comments, Comment{
		ID: "other", Body: "unrelated", StartLine: 1, EndLine: 1, Scope: "line", DiffScope: "layer", FocusKey: otherKey,
	})
	cj.Files["a.go"] = aFile
	if err := saveCritJSONToDisk(identity, cj); err != nil {
		t.Fatal(err)
	}

	// main moves on, feat is rebased onto it, then renames old.go and edits.
	gitT(t, dir, "checkout", "-q", "main")
	commitAt(t, dir, "upstream.go", "upstream\n", "main moves")
	gitT(t, dir, "checkout", "-q", "feat")
	gitT(t, dir, "rebase", "-q", "main")
	gitT(t, dir, "mv", "old.go", "new.go")
	writeFile(t, filepath.Join(dir, "a.go"), "// top 1\n// top 2\nfunc Keep() {}\nfunc Edit() int {\n\tpanic(\"changed\")\n}\nfunc Stay() {}\n")
	writeFile(t, filepath.Join(dir, "new.go"), "// moved\npackage sample\nfunc Old() {}\nfunc Added() {}\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "rename and edit")
	newHead := gitT(t, dir, "rev-parse", "HEAD")

	s.sessionStarted.Store(1)
	mv, err := s.FollowRangeHead()
	if err != nil {
		t.Fatal(err)
	}
	if mv.NewHead != newHead || !mv.Rewritten || mv.Carried != 4 {
		t.Fatalf("FollowRangeHead = %+v; want new head %s, rewritten, 4 carried", mv, newHead)
	}

	wantKey := fmt.Sprintf("range:%s..%s", base, newHead)
	got := map[string]Comment{}
	for _, c := range s.GetComments("a.go") {
		got[c.ID] = c
	}
	if c, ok := got[stayC.ID]; !ok || c.StartLine != 7 || c.Drifted || c.FocusKey != wantKey || len(c.Replies) != 1 {
		t.Errorf("stay comment = %+v (found %v); want line 7, not drifted, key %q, reply kept", c, ok, wantKey)
	}
	if c, ok := got[driftC.ID]; !ok || !c.Drifted {
		t.Errorf("edit comment = %+v (found %v); want drifted", c, ok)
	}
	if _, leaked := got["other"]; leaked {
		t.Error("comment of another range carried")
	}
	if c, ok := findComment(s.GetComments("new.go"), renamedC.ID); !ok || c.StartLine != 4 || c.Drifted {
		t.Errorf("renamed-file comment = %+v (found %v); want new.go line 4, not drifted", c, ok)
	}
	if rc := s.GetReviewComments(); len(rc) != 1 || rc[0].ID != reviewC.ID || rc[0].FocusKey != wantKey {
		t.Errorf("review comments = %+v; want %s with key %q", rc, reviewC.ID, wantKey)
	}

	cj, err = readCritJSONFromDisk(identity)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]string{}
	for path, f := range cj.Files {
		for _, c := range f.Comments {
			if _, dup := keys[c.ID]; dup {
				t.Errorf("comment %s saved twice (again at %s)", c.ID, path)
			}
			keys[c.ID] = c.FocusKey
		}
	}
	for _, id := range []string{stayC.ID, driftC.ID, renamedC.ID} {
		if keys[id] != wantKey {
			t.Errorf("saved key of %s = %q; want %q", id, keys[id], wantKey)
		}
	}
	if keys["other"] != otherKey {
		t.Errorf("saved key of the other range's comment = %q; want %q", keys["other"], otherKey)
	}
}

// TestFollowRangeHead_RewriteDetection: a rebase or an amend on the review's
// branch is a rewrite and carries the comments. Checking out another branch
// from the same base is not, and leaves them where they are.
func TestFollowRangeHead_RewriteDetection(t *testing.T) {
	tests := []struct {
		name          string
		move          func(t *testing.T, dir string)
		wantRewritten bool
		wantCarried   int
	}{
		{
			name: "rebased in place",
			move: func(t *testing.T, dir string) {
				gitT(t, dir, "checkout", "-q", "main")
				commitAt(t, dir, "upstream.go", "upstream\n", "main moves")
				gitT(t, dir, "checkout", "-q", "feat")
				gitT(t, dir, "rebase", "-q", "main")
			},
			wantRewritten: true, wantCarried: 1,
		},
		{
			name: "amended",
			move: func(t *testing.T, dir string) {
				gitT(t, dir, "commit", "-q", "--amend", "-m", "feat, reworded")
			},
			wantRewritten: true, wantCarried: 1,
		},
		{
			name: "switched to another branch from the same base",
			move: func(t *testing.T, dir string) {
				gitT(t, dir, "checkout", "-q", "-b", "other", "main")
				commitAt(t, dir, "a.go", "one\ntwo\nthree\nother\n", "other work")
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := initTestRepo(t)
			base := gitT(t, dir, "rev-parse", "HEAD")
			gitT(t, dir, "checkout", "-q", "-b", "feat")
			oldHead := commitAt(t, dir, "a.go", "one\ntwo\nthree\n", "feat")

			s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "feat"}
			if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: oldHead, HeadRef: "HEAD", DiffScope: DiffScopeLayer}); err != nil {
				t.Fatal(err)
			}
			c, ok := s.AddComment("a.go", 2, 2, "", "on two", "", "r", "")
			if !ok {
				t.Fatal("AddComment failed")
			}
			flushWrites(s)
			s.sessionStarted.Store(1)

			tt.move(t, dir)
			mv, err := s.FollowRangeHead()
			if err != nil {
				t.Fatal(err)
			}
			if mv.NewHead == "" || mv.Rewritten != tt.wantRewritten || mv.Carried != tt.wantCarried {
				t.Fatalf("FollowRangeHead = %+v; want a move, rewritten %v, %d carried", mv, tt.wantRewritten, tt.wantCarried)
			}
			_, got, ok := commentByID(s, c.ID)
			wantKey := fmt.Sprintf("range:%s..%s", base, oldHead)
			if tt.wantCarried > 0 {
				wantKey = fmt.Sprintf("range:%s..%s", base, mv.NewHead)
			}
			if !ok || got.FocusKey != wantKey {
				t.Errorf("comment key = %q (found %v); want %q", got.FocusKey, ok, wantKey)
			}
		})
	}
}

// TestFollowRangeHead_RenameSavedOnce: when the branch renames a commented
// file between rounds, the carried comments are saved at the new path only,
// not again at the old path with their old key.
func TestFollowRangeHead_RenameSavedOnce(t *testing.T) {
	dir := initTestRepo(t)
	writeFile(t, filepath.Join(dir, "old.go"), "package p\nfunc A() {}\n")
	gitT(t, dir, "add", "-A")
	gitT(t, dir, "commit", "-q", "-m", "initial")
	base := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-q", "-b", "feat")
	oldHead := commitAt(t, dir, "old.go", "package p\nfunc A() {}\nfunc B() {}\n", "add B")

	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "feat"}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: oldHead, HeadRef: "HEAD", DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	c, ok := s.AddComment("old.go", 3, 3, "", "about B", "", "r", "")
	if !ok {
		t.Fatal("AddComment failed")
	}
	if err := s.SyncWriteFiles(); err != nil {
		t.Fatal(err)
	}

	gitT(t, dir, "mv", "old.go", "new.go")
	gitT(t, dir, "commit", "-q", "-m", "rename")
	s.sessionStarted.Store(1)
	mv, err := s.FollowRangeHead()
	if err != nil {
		t.Fatal(err)
	}
	if mv.Rewritten || mv.Carried != 1 {
		t.Fatalf("FollowRangeHead = %+v; want not rewritten, 1 carried", mv)
	}

	cj, err := readCritJSONFromDisk(filepath.Join(dir, ".crit"))
	if err != nil {
		t.Fatal(err)
	}
	for path, f := range cj.Files {
		for _, sc := range f.Comments {
			if sc.ID == c.ID && path != "new.go" {
				t.Errorf("comment also saved at %s with key %q", path, sc.FocusKey)
			}
		}
	}
}

// commentByID finds a comment by ID in s.Files whatever view it belongs to,
// and returns the path of the file entry holding it.
func commentByID(s *Session, id string) (string, Comment, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, fe := range s.Files {
		for _, c := range fe.Comments {
			if c.ID == id {
				return fe.Path, c, true
			}
		}
	}
	return "", Comment{}, false
}

// TestFollowRangeHead_RewriteKeepsSiblingRange: after a rewrite only the old
// head's comments (and its ancestors') are carried. A same-base range at a
// sibling branch's head, opened earlier in the same session, keeps its
// comments.
func TestFollowRangeHead_RewriteKeepsSiblingRange(t *testing.T) {
	dir := initTestRepo(t)
	base := gitT(t, dir, "rev-parse", "HEAD")
	gitT(t, dir, "checkout", "-q", "-b", "sib")
	sibHead := commitAt(t, dir, "a.go", "one\ntwo\nthree\nsib\n", "sib")
	gitT(t, dir, "checkout", "-q", "-b", "feat", "main")
	oldHead := commitAt(t, dir, "a.go", "one\ntwo\nthree\n", "feat")

	s := &Session{RepoRoot: dir, OutputDir: dir, VCS: &vcs.GitVCS{}, Branch: "feat"}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: sibHead, DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	sibC, ok := s.AddComment("a.go", 2, 2, "", "on sib", "", "r", "")
	if !ok {
		t.Fatal("AddComment sib failed")
	}
	if err := s.SetFocus(Focus{Kind: FocusRange, BaseSHA: base, HeadSHA: oldHead, HeadRef: "HEAD", DiffScope: DiffScopeLayer}); err != nil {
		t.Fatal(err)
	}
	featC, ok := s.AddComment("a.go", 2, 2, "", "on feat", "", "r", "")
	if !ok {
		t.Fatal("AddComment feat failed")
	}
	flushWrites(s)
	s.sessionStarted.Store(1)

	gitT(t, dir, "commit", "-q", "--amend", "-m", "feat, reworded")
	mv, err := s.FollowRangeHead()
	if err != nil {
		t.Fatal(err)
	}
	if !mv.Rewritten || mv.Carried != 1 {
		t.Fatalf("FollowRangeHead = %+v; want rewritten, 1 carried", mv)
	}
	if _, got, ok := commentByID(s, featC.ID); !ok || got.FocusKey != fmt.Sprintf("range:%s..%s", base, mv.NewHead) {
		t.Errorf("feat comment key = %q (found %v); want the new head's", got.FocusKey, ok)
	}
	wantSib := fmt.Sprintf("range:%s..%s", base, sibHead)
	if _, got, ok := commentByID(s, sibC.ID); !ok || got.FocusKey != wantSib {
		t.Errorf("sibling comment key = %q (found %v); want %q", got.FocusKey, ok, wantSib)
	}
}

// TestBranchRewritten_GitError: a git error counts as not rewritten. The
// range's base shares no history with the new head, so git merge-base fails.
func TestBranchRewritten_GitError(t *testing.T) {
	dir := initTestRepo(t)
	gitT(t, dir, "checkout", "-q", "--orphan", "lone")
	orphanBase := commitAt(t, dir, "z.go", "lone\n", "orphan")
	gitT(t, dir, "checkout", "-q", "-f", "main")
	gitT(t, dir, "checkout", "-q", "-b", "feat")
	oldHead := commitAt(t, dir, "a.go", "one\n", "feat")
	gitT(t, dir, "checkout", "-q", "-b", "other", "main")
	newHead := commitAt(t, dir, "a.go", "two\n", "other")

	f := Focus{Kind: FocusRange, BaseSHA: orphanBase, HeadSHA: oldHead, HeadRef: "other"}
	if branchRewritten(f, newHead, "other", &vcs.GitVCS{}, dir) {
		t.Error("branchRewritten = true on a git error; want false")
	}
}
