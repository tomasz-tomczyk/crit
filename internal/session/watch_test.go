package session

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

func TestWatchFileMtimes_ClearAllCommentsPreservesNextRoundDiff(t *testing.T) {
	s := newTestSession(t)
	s.Mode = "files"
	s.pollInterval = testPollInterval
	s.lastRoundEdits = 2
	for _, f := range s.Files {
		f.FileHash = fileHash([]byte(f.Content))
	}
	events := s.Subscribe()
	defer s.Unsubscribe(events)
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.watchFileMtimes(stop)
	}()
	defer func() { close(stop); <-done }()
	waitForEvent := func(kind string) {
		t.Helper()
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		for {
			select {
			case event := <-events:
				if event.Type == kind {
					return
				}
			case <-timer.C:
				t.Fatalf("timed out waiting for %s", kind)
			}
		}
	}

	// A fixture restoration can be detected between tests, before cleanup.
	previous := "# Plan\n\nRestored baseline\n"
	writeFileNewMtime(t, s.Files[0].AbsPath, previous)
	waitForEvent("edit-detected")
	s.ClearAllComments()
	if edits := s.GetLastRoundEdits(); edits != 0 {
		t.Fatalf("last round edits after cleanup = %d; want 0", edits)
	}
	current := "# Plan\n\nNext round edit\n"
	writeFileNewMtime(t, s.Files[0].AbsPath, current)
	waitForEvent("edit-detected")
	s.SignalRoundComplete()
	waitForEvent("file-changed")

	diff, ok := s.GetFileDiffSnapshot("plan.md", false)
	if !ok {
		t.Fatal("plan.md diff missing")
	}
	if diff["previous_content"] != previous {
		t.Fatalf("previous content = %q; want restored baseline %q", diff["previous_content"], previous)
	}
	if len(diff["hunks"].([]vcs.DiffHunk)) == 0 {
		t.Fatal("next round lost its diff after cleanup")
	}
}

// TestWatchFileMtimes_ReviewerEditKeepsRoundDiffBase covers #1082: an edit
// made while the reviewer is still reviewing (not waiting for the agent) is
// part of the round. It updates the content but keeps the round's diff base
// and does not count as an agent edit. The next base is taken at the agent's
// first edit after Finish, so it includes the reviewer's edit.
func TestWatchFileMtimes_ReviewerEditKeepsRoundDiffBase(t *testing.T) {
	round1 := "# Plan\n\nRound one text\n\nTypo here\n"
	round2 := "# Plan\n\nRound TWO text\n\nTypo here\n"
	liveEdit := "# Plan\n\nRound TWO text\n\nTypo fixed\n"
	round3 := "# Plan\n\nRound THREE text\n\nTypo fixed\n"

	s := newTestSession(t)
	s.Mode = "files"
	s.pollInterval = testPollInterval
	path := s.Files[0].AbsPath
	writeFile(t, path, round1)
	s.Files[0].Content = round1
	for _, f := range s.Files {
		f.FileHash = fileHash([]byte(f.Content))
	}
	events := s.Subscribe()
	defer s.Unsubscribe(events)
	stopWatcher := startWatcher(t, s.watchFileMtimes)
	defer stopWatcher()

	// Round 1: the reviewer finishes, the agent edits, the round completes.
	s.setWaitingForAgent(true)
	writeFileNewMtime(t, path, round2)
	waitForSSE(t, events, "edit-detected")
	s.SignalRoundComplete()
	waitForSSE(t, events, "file-changed")

	diffBase := func() string {
		t.Helper()
		d, ok := s.GetFileDiffSnapshot("plan.md", false)
		if !ok {
			t.Fatal("plan.md diff missing")
		}
		return d["previous_content"].(string)
	}
	if got := diffBase(); got != round1 {
		t.Fatalf("round 2 base = %q; want %q", got, round1)
	}

	// Round 2: the reviewer edits the file while still reviewing.
	writeFileNewMtime(t, path, liveEdit)
	waitForSSE(t, events, "edit-detected")
	if got := diffBase(); got != round1 {
		t.Errorf("mid-round edit replaced the round 2 base: got %q; want %q", got, round1)
	}

	// Finish round 2: the edit count starts again, and the agent's edit takes
	// the base as the reviewer left it.
	s.setWaitingForAgent(true)
	if n := s.GetPendingEdits(); n != 0 {
		t.Errorf("pending edits after Finish = %d; want 0 (the reviewer's edit is not the agent's)", n)
	}
	writeFileNewMtime(t, path, round3)
	waitForSSE(t, events, "edit-detected")
	if n := s.GetPendingEdits(); n != 1 {
		t.Errorf("pending edits after agent edit = %d; want 1", n)
	}
	s.SignalRoundComplete()
	waitForSSE(t, events, "file-changed")
	if got := diffBase(); got != liveEdit {
		t.Errorf("round 3 base = %q; want %q", got, liveEdit)
	}
}

// TestWatchFileMtimes_ReviewerEditToFileAgentLeavesAlone: the reviewer edits
// notes.md during the round, presses Finish, and the agent edits only
// plan.md. The next round must not show the reviewer's own edit to notes.md
// as a change.
func TestWatchFileMtimes_ReviewerEditToFileAgentLeavesAlone(t *testing.T) {
	dir := t.TempDir()
	planPath := filepath.Join(dir, "plan.md")
	notesPath := filepath.Join(dir, "notes.md")
	writeFile(t, planPath, "# Plan\n\nv1\n")
	writeFile(t, notesPath, "# Notes\n\nTypo here\n")
	s := &Session{
		Mode:         "files",
		RepoRoot:     dir,
		ReviewRound:  1,
		pollInterval: testPollInterval,
		Files: []*FileEntry{
			{Path: "plan.md", AbsPath: planPath, Status: "modified", FileType: "markdown",
				Content: "# Plan\n\nv1\n", FileHash: fileHash([]byte("# Plan\n\nv1\n")), Comments: []Comment{}},
			{Path: "notes.md", AbsPath: notesPath, Status: "modified", FileType: "markdown",
				Content: "# Notes\n\nTypo here\n", FileHash: fileHash([]byte("# Notes\n\nTypo here\n")), Comments: []Comment{}},
		},
		subscribers:   make(map[chan SSEEvent]struct{}),
		roundComplete: make(chan struct{}, 1),
	}
	events := s.Subscribe()
	defer s.Unsubscribe(events)
	stopWatcher := startWatcher(t, s.watchFileMtimes)
	defer stopWatcher()

	fixed := "# Notes\n\nTypo fixed\n"
	writeFileNewMtime(t, notesPath, fixed)
	waitForSSE(t, events, "edit-detected")
	s.setWaitingForAgent(true)
	writeFileNewMtime(t, planPath, "# Plan\n\nv2\n")
	waitForSSE(t, events, "edit-detected")
	s.SignalRoundComplete()
	waitForSSE(t, events, "file-changed")

	d, ok := s.GetFileDiffSnapshot("notes.md", false)
	if !ok {
		t.Fatal("notes.md diff missing")
	}
	if base, hunks := d["previous_content"], len(d["hunks"].([]vcs.DiffHunk)); base != fixed || hunks != 0 {
		t.Errorf("notes.md: base = %q, %d hunks; want %q, 0 hunks", base, hunks, fixed)
	}
	d, _ = s.GetFileDiffSnapshot("plan.md", false)
	if base := d["previous_content"]; base != "# Plan\n\nv1\n" {
		t.Errorf("plan.md base = %q; want v1", base)
	}
}

// TestWatchFileMtimes_RoundCompleteWithoutFinish covers rounds the agent
// starts without the reviewer pressing Finish (it re-runs crit, or calls
// round-complete directly). Each round diffs from the content the round
// started with, and a file the round did not change has no diff.
func TestWatchFileMtimes_RoundCompleteWithoutFinish(t *testing.T) {
	round1 := "# Plan\n\nalpha\n"
	round2 := "# Plan\n\nbeta\n"
	round3 := "# Plan\n\ngamma\n"

	s := newTestSession(t)
	s.Mode = "files"
	s.pollInterval = testPollInterval
	path := s.Files[0].AbsPath
	writeFile(t, path, round1)
	s.Files[0].Content = round1
	for _, f := range s.Files {
		f.FileHash = fileHash([]byte(f.Content))
	}
	events := s.Subscribe()
	defer s.Unsubscribe(events)
	stopWatcher := startWatcher(t, s.watchFileMtimes)
	defer stopWatcher()

	diff := func() (string, int) {
		t.Helper()
		d, ok := s.GetFileDiffSnapshot("plan.md", false)
		if !ok {
			t.Fatal("plan.md diff missing")
		}
		return d["previous_content"].(string), len(d["hunks"].([]vcs.DiffHunk))
	}

	for _, step := range []struct{ next, wantBase string }{
		{round2, round1},
		{round3, round2},
	} {
		writeFileNewMtime(t, path, step.next)
		waitForSSE(t, events, "edit-detected")
		s.SignalRoundComplete()
		waitForSSE(t, events, "file-changed")
		if base, _ := diff(); base != step.wantBase {
			t.Errorf("base after round-complete = %q; want %q", base, step.wantBase)
		}
	}
	if n := s.GetLastRoundEdits(); n != 1 {
		t.Errorf("last round edits = %d; want 1", n)
	}

	// A round that leaves the file alone has no diff.
	s.SignalRoundComplete()
	waitForSSE(t, events, "file-changed")
	if base, hunks := diff(); base != round3 || hunks != 0 {
		t.Errorf("unchanged round: base = %q, %d hunks; want %q, 0 hunks", base, hunks, round3)
	}
}

// TestWatchFileMtimes_CommentNotLostOnFileChange verifies that a comment added
// concurrently with the file watcher detecting a content change is not silently
// discarded. This exercises the fix for the race where:
//  1. Watcher reads FileHash under RLock, sees hash differs
//  2. AddComment runs (acquires Lock, appends comment, releases Lock)
//  3. Watcher acquires Lock and blindly clears Comments
//
// The fix checks the hash under the write lock so step 3 sees the current state.
func TestWatchFileMtimes_CommentNotLostOnFileChange(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")
	content := "# Plan\n\nStep 1\n"
	writeFile(t, mdPath, content)
	otherPath := filepath.Join(dir, "other.md")
	writeFile(t, otherPath, "# Other\n")

	s := &Session{
		Mode:         "files",
		RepoRoot:     dir,
		ReviewRound:  1,
		pollInterval: testPollInterval,

		Files: []*FileEntry{
			{
				Path:     "plan.md",
				AbsPath:  mdPath,
				Status:   "modified",
				FileType: "markdown",
				Content:  content,
				FileHash: fileHash([]byte(content)),
				Comments: []Comment{},
			},
			{
				Path:     "other.md",
				AbsPath:  otherPath,
				Status:   "modified",
				FileType: "markdown",
				Content:  "# Other\n",
				FileHash: fileHash([]byte("# Other\n")),
				Comments: []Comment{},
			},
		},
		subscribers:   make(map[chan SSEEvent]struct{}),
		roundComplete: make(chan struct{}, 1),
	}
	events := s.Subscribe()
	defer s.Unsubscribe(events)

	stopWatcher := startWatcher(t, s.watchFileMtimes)
	defer stopWatcher()

	// Add a comment while the file hasn't changed — this should persist.
	_, ok := s.AddComment("plan.md", 1, 1, "", "important feedback", "", "tester", "")
	if !ok {
		t.Fatal("AddComment failed")
	}

	// Change a different file and wait for the watcher to report it: that
	// pass also visited plan.md, after the comment was added.
	writeFileNewMtime(t, otherPath, "# Other\n\nEdited\n")
	waitForSSE(t, events, "edit-detected")

	comments := s.GetComments("plan.md")
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment on the unchanged file, got %d", len(comments))
	}
	if comments[0].Body != "important feedback" {
		t.Errorf("comment body = %q", comments[0].Body)
	}
}

// TestWatchFileMtimes_ConcurrentAddDuringChange uses the race detector to verify
// there is no data race between the watcher clearing comments on file change and
// concurrent AddComment calls. Run with: go test -race -run TestWatchFileMtimes_ConcurrentAddDuringChange
func TestWatchFileMtimes_ConcurrentAddDuringChange(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")
	content := "# Plan\n\nStep 1\n"
	writeFile(t, mdPath, content)

	s := &Session{
		Mode:         "files",
		RepoRoot:     dir,
		ReviewRound:  1,
		pollInterval: testPollInterval,

		Files: []*FileEntry{
			{
				Path:     "plan.md",
				AbsPath:  mdPath,
				Status:   "modified",
				FileType: "markdown",
				Content:  content,
				FileHash: fileHash([]byte(content)),
				Comments: []Comment{},
			},
		},
		subscribers:   make(map[chan SSEEvent]struct{}),
		roundComplete: make(chan struct{}, 1),
	}

	stopWatcher := startWatcher(t, s.watchFileMtimes)
	defer stopWatcher()

	// Concurrently: add comments in a tight loop while modifying the file on disk.
	var wg sync.WaitGroup

	// Writer goroutine: keep modifying the file to trigger the watcher's change path.
	start := time.Now()
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 10; i++ {
			newContent := []byte("# Plan\n\n## Revision " + string(rune('A'+i)) + "\n\nUpdated\n")
			// Distinct mtimes keep coarse-timestamp filesystems detecting each
			// write. No t.Fatal here: this is not the test goroutine.
			os.WriteFile(mdPath, newContent, 0644)
			mtime := start.Add(time.Duration(i+1) * time.Second)
			os.Chtimes(mdPath, mtime, mtime)
			time.Sleep(2 * testPollInterval)
		}
	}()

	// Comment goroutines: keep adding comments concurrently with file changes.
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				s.AddComment("plan.md", 1, 1, "", "concurrent comment", "", "tester", "")
				time.Sleep(testPollInterval / 2)
			}
		}()
	}

	wg.Wait()

	// The primary assertion is that the race detector does not fire. The
	// watcher must also have seen the edits, or the change path never ran.
	waitUntil(t, "watcher to detect the file edits", func() bool { return s.GetPendingEdits() > 0 })
	stopWatcher()

	// As a secondary check, verify the session is in a consistent state.
	s.mu.RLock()
	f := s.fileByPathLocked("plan.md")
	_ = f.Comments // access under lock — no race
	_ = f.FileHash
	s.mu.RUnlock()
}

// TestCarryForwardAllComments_NoDuplicateOnDisk verifies that carried-forward
// comments don't produce duplicates when WriteFiles merges with disk state.
// The carried comment keeps its ID, so mergeFileSnapshotIntoCritJSON updates
// that identity in place instead of appending the persisted copy.
func TestCarryForwardAllComments_NoDuplicateOnDisk(t *testing.T) {
	dir := t.TempDir()
	// v4 folder layout: identity is a folder, review.json lives inside.
	// Using a flat-file identity worked by accident on POSIX (write failed
	// silently, leaving the pre-seeded flat file intact) but fails on Windows
	// where MkdirAll on a path-component-that-is-a-file errors differently.
	identity := filepath.Join(dir, ".crit")
	reviewPath := filepath.Join(identity, "review.json")

	s := &Session{
		Mode:           "git",
		RepoRoot:       dir,
		ReviewFilePath: identity,
		Files: []*FileEntry{
			{
				Path:     "main.go",
				AbsPath:  filepath.Join(dir, "main.go"),
				Status:   "modified",
				FileType: "code",
				Comments: []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old1",
						StartLine: 10,
						EndLine:   10,
						Body:      "Fix this",
						Author:    "Tomasz",
						Scope:     "line",
						CreatedAt: "2026-04-13T10:00:00Z",
						UpdatedAt: "2026-04-13T10:00:00Z",
						Resolved:  true,
						Replies: []Reply{
							{ID: "rp_1", Body: "Fixed", Author: "Agent", CreatedAt: "2026-04-13T10:01:00Z"},
						},
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	// Write the "old" version to disk (simulates the state before round-complete).
	oldCJ := CritJSON{
		Branch:      "main",
		ReviewRound: 1,
		Files: map[string]CritJSONFile{
			"main.go": {
				Status: "modified",
				Comments: []Comment{
					{
						ID:        "c_old1",
						StartLine: 10,
						EndLine:   10,
						Body:      "Fix this",
						Author:    "Tomasz",
						Scope:     "line",
						CreatedAt: "2026-04-13T10:00:00Z",
						UpdatedAt: "2026-04-13T10:00:00Z",
						Resolved:  true,
						Replies: []Reply{
							{ID: "rp_1", Body: "Fixed", Author: "Agent", CreatedAt: "2026-04-13T10:01:00Z"},
						},
					},
				},
			},
		},
	}
	data, err := json.MarshalIndent(oldCJ, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(identity, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(reviewPath, data, 0644); err != nil {
		t.Fatal(err)
	}

	// Run carry-forward (simulates what handleRoundCompleteGit does).
	s.mu.Lock()
	s.carryForwardAllComments()
	s.mu.Unlock()

	// Verify in-memory state: exactly 1 comment with its original ID.
	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 carried-forward comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.ID != "c_old1" {
		t.Errorf("carried-forward comment ID = %q, want c_old1", carried.ID)
	}
	if !carried.CarriedForward {
		t.Error("expected CarriedForward=true")
	}

	// Now write to disk (this is where the duplicate appears without the fix).
	s.WriteFiles()

	diskData, err := os.ReadFile(reviewPath)
	if err != nil {
		t.Fatal(err)
	}
	var diskCJ CritJSON
	if err := json.Unmarshal(diskData, &diskCJ); err != nil {
		t.Fatal(err)
	}

	diskComments := diskCJ.Files["main.go"].Comments
	if len(diskComments) != 1 {
		t.Errorf("expected 1 comment on disk after WriteFiles, got %d", len(diskComments))
		for _, c := range diskComments {
			t.Logf("  id=%s carried_forward=%v resolved=%v", c.ID, c.CarriedForward, c.Resolved)
		}
	}
}

func TestCarryForwardComments_NoDuplicateOnDisk(t *testing.T) {
	dir := t.TempDir()
	// v4 folder layout: identity is a folder, review.json lives inside.
	identity := filepath.Join(dir, ".crit")
	reviewPath := filepath.Join(identity, "review.json")
	mdPath := filepath.Join(dir, "plan.md")
	os.WriteFile(mdPath, []byte("# Plan\n\nStep 1\n\nStep 2\n"), 0644)

	s := &Session{
		Mode:           "files",
		RepoRoot:       dir,
		ReviewFilePath: identity,
		Files: []*FileEntry{
			{
				Path:            "plan.md",
				AbsPath:         mdPath,
				Status:          "modified",
				FileType:        "markdown",
				Content:         "# Plan\n\nStep 1\n\nStep 2\n",
				PreviousContent: "# Plan\n\nStep 1\n",
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old_md",
						StartLine: 3,
						EndLine:   3,
						Body:      "Expand this",
						Author:    "Tomasz",
						Scope:     "line",
						CreatedAt: "2026-04-13T10:00:00Z",
						UpdatedAt: "2026-04-13T10:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	// Write old version to disk.
	oldCJ := CritJSON{
		Branch:      "main",
		ReviewRound: 1,
		Files: map[string]CritJSONFile{
			"plan.md": {
				Status: "modified",
				Comments: []Comment{
					{
						ID:        "c_old_md",
						StartLine: 3,
						EndLine:   3,
						Body:      "Expand this",
						Author:    "Tomasz",
						Scope:     "line",
						CreatedAt: "2026-04-13T10:00:00Z",
						UpdatedAt: "2026-04-13T10:00:00Z",
					},
				},
			},
		},
	}
	data, _ := json.MarshalIndent(oldCJ, "", "  ")
	if err := os.MkdirAll(identity, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(reviewPath, data, 0644)

	// Run markdown carry-forward.
	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 carried-forward comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.ID != "c_old_md" {
		t.Errorf("carried-forward comment ID = %q, want c_old_md", carried.ID)
	}
	// Line 3 in old content ("Step 1") is still line 3 in new content.
	if carried.StartLine != 3 || carried.EndLine != 3 {
		t.Errorf("expected line 3, got start=%d end=%d", carried.StartLine, carried.EndLine)
	}

	// Write to disk — should not produce duplicates.
	s.WriteFiles()

	diskData, _ := os.ReadFile(reviewPath)
	var diskCJ CritJSON
	json.Unmarshal(diskData, &diskCJ)

	diskComments := diskCJ.Files["plan.md"].Comments
	if len(diskComments) != 1 {
		t.Errorf("expected 1 comment on disk, got %d", len(diskComments))
		for _, c := range diskComments {
			t.Logf("  id=%s carried_forward=%v", c.ID, c.CarriedForward)
		}
	}
}

func TestCarryForwardComment_PreservesQuote(t *testing.T) {
	offset := 5
	old := Comment{
		ID:          "c_old",
		StartLine:   10,
		EndLine:     10,
		Body:        "Fix this",
		Quote:       "the quoted text",
		QuoteOffset: &offset,
		Author:      "Tomasz",
		Scope:       "line",
		CreatedAt:   "2026-04-13T10:00:00Z",
		UpdatedAt:   "2026-04-13T10:00:00Z",
		Resolved:    true,
		ReviewRound: 1,
		Replies: []Reply{
			{ID: "rp_1", Body: "Done", Author: "Agent"},
		},
	}

	carried := carryForwardComment(old, "2026-04-13T11:00:00Z")

	if carried.Quote != "the quoted text" {
		t.Errorf("Quote not preserved: got %q", carried.Quote)
	}
	if carried.QuoteOffset == nil || *carried.QuoteOffset != 5 {
		t.Error("QuoteOffset not preserved")
	}
}

func TestCarryForwardComment_PreservesGitHubID(t *testing.T) {
	old := Comment{
		ID:        "c_old",
		StartLine: 10,
		EndLine:   10,
		Body:      "Fix this",
		Author:    "reviewer",
		Scope:     "line",
		CreatedAt: "2026-04-13T10:00:00Z",
		UpdatedAt: "2026-04-13T10:00:00Z",
		GitHubID:  12345,
	}

	carried := carryForwardComment(old, "2026-04-13T11:00:00Z")

	if carried.GitHubID != 12345 {
		t.Errorf("GitHubID = %d, want 12345", carried.GitHubID)
	}
}

// TestCarryForwardComment_PreservesResolvedRound guards round-scoped resolve
// metadata. ResolvedRound records the round during which Resolved flipped
// false->true and drives the timeline visibility filter; if it is dropped on
// carry-forward, resolved comments appear at the wrong point in the timeline
// (the legacy round-1 fallback kicks in).
func TestCarryForwardComment_PreservesResolvedRound(t *testing.T) {
	old := Comment{
		ID:            "c_old",
		StartLine:     5,
		EndLine:       5,
		Body:          "Looks good",
		Author:        "reviewer",
		Scope:         "line",
		CreatedAt:     "2026-04-13T10:00:00Z",
		UpdatedAt:     "2026-04-13T10:00:00Z",
		Resolved:      true,
		ResolvedRound: 3,
		ReviewRound:   1,
	}

	carried := carryForwardComment(old, "2026-04-13T11:00:00Z")

	if !carried.Resolved {
		t.Error("Resolved not preserved")
	}
	if carried.ResolvedRound != 3 {
		t.Errorf("ResolvedRound = %d, want 3", carried.ResolvedRound)
	}
}

// TestCarryForwardComment_PreservesLastPushedBodyHash guards the GitHub-sync
// dedup hash. Without it, every already-pushed comment looks "never pushed"
// after a round bump and `crit push` would re-PATCH (or double-post) bodies
// that are actually unchanged.
func TestCarryForwardComment_PreservesLastPushedBodyHash(t *testing.T) {
	old := Comment{
		ID:                 "c_old",
		StartLine:          7,
		EndLine:            7,
		Body:               "Nit: rename",
		Author:             "reviewer",
		Scope:              "line",
		CreatedAt:          "2026-04-13T10:00:00Z",
		UpdatedAt:          "2026-04-13T10:00:00Z",
		GitHubID:           99,
		LastPushedBodyHash: "abc123def456",
	}

	carried := carryForwardComment(old, "2026-04-13T11:00:00Z")

	if carried.GitHubID != 99 {
		t.Errorf("GitHubID = %d, want 99", carried.GitHubID)
	}
	if carried.LastPushedBodyHash != "abc123def456" {
		t.Errorf("LastPushedBodyHash = %q, want %q", carried.LastPushedBodyHash, "abc123def456")
	}
}

// countingVCS counts completed working-tree fingerprints so a test can tell
// whether, and when, watchGit polled the VCS.
type countingVCS struct {
	vcs.VCS
	calls atomic.Int32
}

func (c *countingVCS) WorkingTreeFingerprint() string {
	fp := c.VCS.WorkingTreeFingerprint()
	c.calls.Add(1)
	return fp
}

// TestWatchGit_SkipsGitStatusWhenNotWaiting verifies that watchGit does not
// run git or detect edits when waitingForAgent is false, even with a browser
// connected, and does detect them once waitingForAgent is set to true.
func TestWatchGit_SkipsGitStatusWhenNotWaiting(t *testing.T) {
	dir := initTestRepo(t)

	// Create a feature branch so we have a known base
	gitT(t, dir, "checkout", "-b", "feat")
	writeFile(t, filepath.Join(dir, "file.go"), "package main\n")
	gitT(t, dir, "add", "file.go")
	gitT(t, dir, "commit", "-m", "add file")

	// GitVCS.WorkingTreeFingerprint runs `git status` in the cwd. t.Chdir is
	// registered before the watcher's cleanup, so the watcher stops first.
	t.Chdir(dir)
	vc := &countingVCS{VCS: &vcs.GitVCS{}}
	s := &Session{
		VCS:          vc,
		Mode:         "git",
		RepoRoot:     dir,
		Branch:       "feat",
		BaseRef:      "main",
		ReviewRound:  1,
		pollInterval: testPollInterval,
		Files: []*FileEntry{
			{
				Path:     "file.go",
				AbsPath:  filepath.Join(dir, "file.go"),
				Status:   "modified",
				FileType: "code",
				Comments: []Comment{},
			},
		},
		subscribers:   make(map[chan SSEEvent]struct{}),
		roundComplete: make(chan struct{}, 1),
	}

	// The full fingerprint only runs while a browser is connected.
	s.BrowserConnect()

	// watchGit starts with waitingForAgent = false (default).
	stopWatcher := startWatcher(t, s.watchGit)
	defer stopWatcher()

	// An untracked file changes `git status --porcelain`, but while not
	// waiting for the agent the watcher must not poll git at all. A negative
	// can only be observed over time: give it many ticks.
	writeFile(t, filepath.Join(dir, "untracked1.txt"), "hello\n")
	time.Sleep(20 * testPollInterval)
	if n := vc.calls.Load(); n != 0 {
		t.Errorf("watcher polled git %d times while not waiting for agent", n)
	}
	if edits := s.GetPendingEdits(); edits != 0 {
		t.Errorf("expected 0 edits while not waiting for agent, got %d", edits)
	}

	// Once waiting, the first poll records a baseline; wait for it so the
	// next write is guaranteed to differ from the baseline.
	s.setWaitingForAgent(true)
	waitUntil(t, "baseline fingerprint", func() bool { return vc.calls.Load() >= 1 })
	if edits := s.GetPendingEdits(); edits != 0 {
		t.Errorf("baseline poll counted %d edits, want 0", edits)
	}

	writeFile(t, filepath.Join(dir, "untracked2.txt"), "world\n")
	waitUntil(t, "edit detection", func() bool { return s.GetPendingEdits() > 0 })
}

func TestRestoreOrphanedComments(t *testing.T) {
	dir := t.TempDir()

	s := &Session{
		Mode:     "git",
		Branch:   "main",
		RepoRoot: dir,
		Files: []*FileEntry{
			{Path: "existing.md", AbsPath: filepath.Join(dir, "existing.md"), Status: "modified", FileType: "markdown"},
		},
		ReviewRound: 1,
		subscribers: make(map[chan SSEEvent]struct{}),
	}

	// Write a review file with comments on an orphaned path
	critPath := s.critJSONPath()
	cj := CritJSON{
		Branch:      "main",
		ReviewRound: 1,
		Files: map[string]CritJSONFile{
			"existing.md": {
				Status:   "modified",
				Comments: []Comment{{ID: "c1", Body: "still here", Scope: "line", StartLine: 1, EndLine: 1}},
			},
			"temp.go": {
				Status: "added",
				Comments: []Comment{
					{ID: "c_temp1", Body: "this will be orphaned", Scope: "file"},
				},
			},
		},
	}
	data, err := json.Marshal(cj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(critPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mustMkdirAll(ReviewPathsFor(critPath).Review), data, 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify temp.go is NOT in s.Files
	for _, f := range s.Files {
		if f.Path == "temp.go" {
			t.Fatal("temp.go should not be in session files before restore")
		}
	}

	// Restore orphaned comments
	s.restoreOrphanedComments()

	// temp.go should now be in s.Files as orphaned
	var orphaned *FileEntry
	for _, f := range s.Files {
		if f.Path == "temp.go" {
			orphaned = f
			break
		}
	}
	if orphaned == nil {
		t.Fatal("orphaned file not restored")
	}
	if !orphaned.Orphaned {
		t.Error("expected Orphaned=true")
	}
	if orphaned.Status != "removed" {
		t.Errorf("expected status 'removed', got %q", orphaned.Status)
	}
	if len(orphaned.Comments) != 1 {
		t.Errorf("expected 1 comment, got %d", len(orphaned.Comments))
	}

	// Calling again should NOT duplicate
	s.restoreOrphanedComments()
	count := 0
	for _, f := range s.Files {
		if f.Path == "temp.go" {
			count++
		}
	}
	if count != 1 {
		t.Errorf("expected 1 temp.go entry after double restore, got %d", count)
	}
}

func TestCarryForward_AnchorCorrectShift(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")
	os.WriteFile(mdPath, []byte("# Plan\n\nStep 1\n\nStep 2\n"), 0644)

	s := &Session{
		Mode:     "files",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:     "plan.md",
				AbsPath:  mdPath,
				Status:   "modified",
				FileType: "markdown",
				// New content: two new lines inserted before Step 1
				Content:         "# Plan\n\nNew line A\nNew line B\nStep 1\n\nStep 2\n",
				PreviousContent: "# Plan\n\nStep 1\n\nStep 2\n",
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old",
						StartLine: 3,
						EndLine:   3,
						Body:      "Expand this",
						Anchor:    "Step 1",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.StartLine != 5 || carried.EndLine != 5 {
		t.Errorf("expected line 5, got start=%d end=%d", carried.StartLine, carried.EndLine)
	}
	if carried.Drifted {
		t.Error("expected Drifted=false when anchor matches")
	}
	if carried.Anchor != "Step 1" {
		t.Errorf("Anchor = %q, want %q", carried.Anchor, "Step 1")
	}
}

func TestCarryForward_AnchorDrifted(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")
	os.WriteFile(mdPath, []byte("# Plan\n\nSomething else\n"), 0644)

	s := &Session{
		Mode:     "files",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "plan.md",
				AbsPath:         mdPath,
				Status:          "modified",
				FileType:        "markdown",
				Content:         "# Plan\n\nSomething else\n",
				PreviousContent: "# Plan\n\nStep 1\n",
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old",
						StartLine: 3,
						EndLine:   3,
						Body:      "Fix this",
						Anchor:    "Step 1",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if !carried.Drifted {
		t.Error("expected Drifted=true when anchor is not found")
	}
}

func TestCarryForward_AnchorEditedInPlaceNotDrifted(t *testing.T) {
	// Old anchor is a clean prefix of the new line — text appended in place.
	// LCS maps the line to the same position, but exact match fails.
	// Should be treated as anchored, not drifted.
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")
	oldContent := "# Plan\n\n- Don't create a group for just 1 commit — merge it into the closest group\n"
	newContent := "# Plan\n\n- Don't create a group for just 1 commit — merge it into the closest group (unless it's a single significant feature that warrants its own callout)\n"
	os.WriteFile(mdPath, []byte(newContent), 0644)

	s := &Session{
		Mode:     "files",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "plan.md",
				AbsPath:         mdPath,
				Status:          "modified",
				FileType:        "markdown",
				Content:         newContent,
				PreviousContent: oldContent,
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old",
						StartLine: 3,
						EndLine:   3,
						Body:      "unless that commit is a single significant change/feature!",
						Anchor:    "- Don't create a group for just 1 commit — merge it into the closest group",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.Drifted {
		t.Error("expected Drifted=false when anchor was edited in place but still recognizable")
	}
	if carried.StartLine != 3 || carried.EndLine != 3 {
		t.Errorf("expected line 3, got %d-%d", carried.StartLine, carried.EndLine)
	}
}

// The agent addressed a wording comment by cutting the clause out of the
// middle of the line, so the line keeps only its prefix and suffix. LCS still
// maps it to the same row, so the comment belongs there — a Drifted flag here
// would also silently drop it from `crit push` to GitLab.
func TestCarryForward_ClauseDeletedFromMiddleOfLineNotDrifted(t *testing.T) {
	dir := t.TempDir()
	tsxPath := filepath.Join(dir, "Routes.tsx")
	const anchor = `      continue. If this organization has no locations yet,{" "}`
	oldContent := "<div>\n  Please select a location above to\n" + anchor +
		"\n  <Link to=\"/admin\">create one here</Link>\n</div>\n"
	newContent := "<div>\n  Please select a location above to\n" +
		"      continue.{\" \"}\n" +
		"  <Link to=\"/admin\">Go to admin to create one</Link>\n</div>\n"
	writeFile(t, tsxPath, newContent)

	s := &Session{
		Mode:     "git",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "Routes.tsx",
				AbsPath:         tsxPath,
				Status:          "modified",
				FileType:        "code",
				Content:         newContent,
				PreviousContent: oldContent,
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old",
						StartLine: 3,
						EndLine:   3,
						Body:      `Change wording to say "Go to admin to create one"`,
						Anchor:    anchor,
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.Drifted {
		t.Error("expected Drifted=false when only a clause was cut from the line")
	}
	if carried.StartLine != 3 || carried.EndLine != 3 {
		t.Errorf("expected line 3, got %d-%d", carried.StartLine, carried.EndLine)
	}
}

func TestOneMiddleCut(t *testing.T) {
	tests := []struct {
		name  string
		short string
		long  string
		want  bool
	}{
		{"single cut from the middle", "abef", "abcdef", true},
		{"cut leaves only a prefix", "ab", "abcdef", true},
		{"cut leaves only a suffix", "ef", "abcdef", true},
		{"empty short", "", "abcdef", true},
		{"two separate cuts", "abde", "abcdexf", false},
		{"reordered", "efab", "abcdef", false},
		{"not shorter", "abcdef", "abcdef", false},
		{"longer than long", "abcdefg", "abcdef", false},
		{"multi-byte rune kept whole", "a—f", "a—cdf", true},
		{"multi-byte rune cut entirely", "af", "a—f", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := oneMiddleCut(tt.short, tt.long); got != tt.want {
				t.Errorf("oneMiddleCut(%q, %q) = %v, want %v",
					tt.short, tt.long, got, tt.want)
			}
		})
	}
}

func TestAnchorSimilar(t *testing.T) {
	tests := []struct {
		name      string
		candidate string
		anchor    string
		want      bool
	}{
		{"identical", "foo bar", "foo bar", true},
		{"trim whitespace", "  foo bar  ", "foo bar", true},
		{"appended text", "foo bar baz qux", "foo bar baz", true},
		{"trimmed text", "foo bar baz", "foo bar baz qux", true},
		{"minor edit", "the quick brown fox", "the quick brn fox", true},
		// One contiguous clause was cut from the middle of the line, leaving
		// the opening and closing text intact. Neither string contains the
		// other and the edit distance is large, but nothing was reworded.
		{"one contiguous cut from the middle", `continue.{" "}`, `continue. If this organization has no locations yet,{" "}`, true},
		{"wrapped at both ends", "if err := doSomething(arg); err != nil {", "doSomething(arg)", true},
		// Unrelated statements that merely share scattered characters. These
		// need several separate cuts, so they are not the same line edited.
		{"scattered chars in unrelated call", "return nil, err", `return fmt.Errorf("failed to open config file %q: %w", path, err)`, false},
		{"shared prefix different statement", "t.Fatal(err)", `t.Fatalf("unexpected error reading %s: %v", path, err)`, false},
		{"lock semantics changed", "s.mu.Unlock()", "defer s.mu.RUnlock()", false},
		{"short anchor not trivially contained", "} else {", "}", false},
		{"short anchor too generic", "x = foo()", "x = 1", false},
		{"empty candidate", "", "foo bar", false},
		{"empty anchor", "foo bar", "", false},
		{"unrelated", "the quick brown fox", "lorem ipsum dolor", false},
		{"heavy rewrite", "foo bar baz", "completely different text here", false},
		{"multi-line minor edit", "line one\nline two changed", "line one\nline two", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := anchorSimilar(tt.candidate, tt.anchor); got != tt.want {
				t.Errorf("anchorSimilar(%q, %q) = %v, want %v",
					tt.candidate, tt.anchor, got, tt.want)
			}
		})
	}
}

func TestCarryForward_AnchorFindsCorrectPositionWhenLCSWrong(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")

	// Old content: lines are A B C D E
	oldContent := "A\nB\nC\nD\nE\n"
	// New content: lines are X Y C Z A B D E
	// The comment was on line 1 ("A") in old content.
	// LCS might map line 1 to some position, but "A" is now at line 5.
	newContent := "X\nY\nC\nZ\nA\nB\nD\nE\n"
	os.WriteFile(mdPath, []byte(newContent), 0644)

	s := &Session{
		Mode:     "files",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "plan.md",
				AbsPath:         mdPath,
				Status:          "modified",
				FileType:        "markdown",
				Content:         newContent,
				PreviousContent: oldContent,
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old",
						StartLine: 1,
						EndLine:   1,
						Body:      "Comment on A",
						Anchor:    "A",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.StartLine != 5 || carried.EndLine != 5 {
		t.Errorf("expected line 5 (where 'A' now is), got start=%d end=%d", carried.StartLine, carried.EndLine)
	}
	if carried.Drifted {
		t.Error("expected Drifted=false since anchor was found")
	}
}

func TestCarryForward_WithoutAnchorBackwardsCompatible(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")
	os.WriteFile(mdPath, []byte("# Plan\n\nNew line\nStep 1\n\nStep 2\n"), 0644)

	s := &Session{
		Mode:     "files",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "plan.md",
				AbsPath:         mdPath,
				Status:          "modified",
				FileType:        "markdown",
				Content:         "# Plan\n\nNew line\nStep 1\n\nStep 2\n",
				PreviousContent: "# Plan\n\nStep 1\n\nStep 2\n",
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old",
						StartLine: 3,
						EndLine:   3,
						Body:      "Expand this",
						// No Anchor field — backwards compatible
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	// LCS should remap line 3 -> 4 (shifted by inserted line).
	if carried.StartLine != 4 || carried.EndLine != 4 {
		t.Errorf("expected LCS remap to line 4, got start=%d end=%d", carried.StartLine, carried.EndLine)
	}
	if carried.Drifted {
		t.Error("expected Drifted=false for comments without anchor")
	}
}

func TestCarryForwardComment_PreservesAnchor(t *testing.T) {
	old := Comment{
		ID:        "c_old",
		StartLine: 10,
		EndLine:   12,
		Body:      "Fix this",
		Anchor:    "line10\nline11\nline12",
		Scope:     "line",
		CreatedAt: "2026-01-01T00:00:00Z",
		UpdatedAt: "2026-01-01T00:00:00Z",
	}

	carried := carryForwardComment(old, "2026-01-02T00:00:00Z")

	if carried.Anchor != "line10\nline11\nline12" {
		t.Errorf("Anchor not preserved: got %q", carried.Anchor)
	}
	if carried.Drifted {
		t.Error("Drifted should be false on fresh carry-forward")
	}
}

func TestCarryForward_AnchorMultilineRange(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")

	oldContent := "Header\nLine A\nLine B\nLine C\nFooter\n"
	// New content: block moved down by 3 lines
	newContent := "Header\nX\nY\nZ\nLine A\nLine B\nLine C\nFooter\n"
	os.WriteFile(mdPath, []byte(newContent), 0644)

	s := &Session{
		Mode:     "files",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "plan.md",
				AbsPath:         mdPath,
				Status:          "modified",
				FileType:        "markdown",
				Content:         newContent,
				PreviousContent: oldContent,
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old",
						StartLine: 2,
						EndLine:   4,
						Body:      "Refactor this block",
						Anchor:    "Line A\nLine B\nLine C",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.StartLine != 5 || carried.EndLine != 7 {
		t.Errorf("expected lines 5-7, got start=%d end=%d", carried.StartLine, carried.EndLine)
	}
	if carried.Drifted {
		t.Error("expected Drifted=false")
	}
}

func TestCarryForward_AnchorLenFromAnchorNotLCS(t *testing.T) {
	// Regression: anchorLen must come from the anchor text, not the LCS span.
	// If LCS maps old lines 2-4 to new lines 5-10 (gap lines inserted between),
	// the end line should still be 5+3-1=7 (3-line anchor), not 5+6-1=10.
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")

	oldContent := "Header\nLine A\nLine B\nLine C\nFooter\n"
	// New content: anchor block exists but LCS may map start/end with a gap.
	// Insert lines between where LCS puts start vs end to create divergence.
	newContent := "Header\nExtra1\nExtra2\nExtra3\nLine A\nLine B\nLine C\nExtra4\nFooter\n"
	os.WriteFile(mdPath, []byte(newContent), 0644)

	s := &Session{
		Mode:     "files",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "plan.md",
				AbsPath:         mdPath,
				Status:          "modified",
				FileType:        "markdown",
				Content:         newContent,
				PreviousContent: oldContent,
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old",
						StartLine: 2,
						EndLine:   4,
						Body:      "Review this",
						Anchor:    "Line A\nLine B\nLine C",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	// Anchor is 3 lines, so end should be start+2 regardless of LCS span.
	if carried.StartLine != 5 || carried.EndLine != 7 {
		t.Errorf("expected lines 5-7, got start=%d end=%d", carried.StartLine, carried.EndLine)
	}
	if carried.Drifted {
		t.Error("expected Drifted=false — anchor found in file")
	}
}

func TestCarryForwardComments_CodeFileAnchorMoves(t *testing.T) {
	// Code file with anchor text that moves to a different line between rounds.
	// carryForwardComments should find the anchor in the new content and remap.
	dir := t.TempDir()
	goPath := filepath.Join(dir, "main.go")
	newContent := "package main\n\nimport \"fmt\"\n\nfunc hello() {\n\tfmt.Println(\"hello\")\n}\n"
	writeFile(t, goPath, newContent)

	s := &Session{
		Mode:     "git",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:     "main.go",
				AbsPath:  goPath,
				Status:   "modified",
				FileType: "code",
				// Content already updated to new version (simulating post-reread)
				Content: newContent,
				// PreviousContent: old version before agent edits
				PreviousContent: "package main\n\nfunc hello() {\n\tfmt.Println(\"hello\")\n}\n",
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_code1",
						StartLine: 4,
						EndLine:   4,
						Body:      "Use log instead of fmt",
						Anchor:    "\tfmt.Println(\"hello\")",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	// The anchor text "\tfmt.Println(\"hello\")" is now on line 6
	if carried.StartLine != 6 || carried.EndLine != 6 {
		t.Errorf("expected line 6 (where anchor moved to), got start=%d end=%d", carried.StartLine, carried.EndLine)
	}
	if carried.Drifted {
		t.Error("expected Drifted=false since anchor was found")
	}
	if !carried.CarriedForward {
		t.Error("expected CarriedForward=true")
	}
}

func TestCarryForwardComments_CodeFileAnchorDeleted(t *testing.T) {
	// Code file where the anchor text was deleted between rounds.
	// The comment should be marked Drifted=true.
	dir := t.TempDir()
	goPath := filepath.Join(dir, "main.go")
	newContent := "package main\n\nfunc hello() {\n\t// refactored\n}\n"
	writeFile(t, goPath, newContent)

	s := &Session{
		Mode:     "git",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "main.go",
				AbsPath:         goPath,
				Status:          "modified",
				FileType:        "code",
				Content:         newContent,
				PreviousContent: "package main\n\nfunc hello() {\n\tfmt.Println(\"hello\")\n}\n",
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_code2",
						StartLine: 4,
						EndLine:   4,
						Body:      "Use log instead",
						Anchor:    "\tfmt.Println(\"hello\")",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if !carried.Drifted {
		t.Error("expected Drifted=true when anchor text was deleted")
	}
	if !carried.CarriedForward {
		t.Error("expected CarriedForward=true")
	}
}

func TestCarryForwardComments_CodeFileNoAnchorUsesLCS(t *testing.T) {
	// Code file with a comment that has no Anchor (old comment before anchors existed).
	// With PreviousContent available, carryForwardComments uses LCS to remap
	// the line position, same as markdown files.
	dir := t.TempDir()
	goPath := filepath.Join(dir, "main.go")
	oldContent := "package main\n\nfunc hello() {}\n"
	// New content: line inserted before the function
	newContent := "package main\n\n// greeting\nfunc hello() {}\n"
	writeFile(t, goPath, newContent)

	s := &Session{
		Mode:     "git",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "main.go",
				AbsPath:         goPath,
				Status:          "modified",
				FileType:        "code",
				Content:         newContent,
				PreviousContent: oldContent,
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_code3",
						StartLine: 3,
						EndLine:   3,
						Body:      "Add docs",
						// No Anchor — old comment, but LCS still remaps correctly
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	// LCS remaps line 3 ("func hello() {}") to line 4 in the new content.
	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.StartLine != 4 || carried.EndLine != 4 {
		t.Errorf("expected LCS remap to line 4, got start=%d end=%d", carried.StartLine, carried.EndLine)
	}
	if !carried.CarriedForward {
		t.Error("expected CarriedForward=true")
	}
}

func TestCarryForwardComments_CodeFileWithPreviousContent(t *testing.T) {
	// Code file where PreviousContent is set before carryForwardComments runs.
	// This simulates the handleRoundCompleteGit flow where we snapshot Content
	// before re-reading. The carry-forward should use anchor search on the
	// new Content to find the comment's new position.
	dir := t.TempDir()
	goPath := filepath.Join(dir, "main.go")
	newContent := "package main\n\n// Added comment\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n"
	writeFile(t, goPath, newContent)

	s := &Session{
		Mode:     "git",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:     "main.go",
				AbsPath:  goPath,
				Status:   "modified",
				FileType: "code",
				Content:  newContent,
				// PreviousContent = old version (before the agent's edits)
				PreviousContent: "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Println(\"hello\")\n}\n",
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_code4",
						StartLine: 3,
						EndLine:   3,
						Body:      "Use a constant",
						Anchor:    "import \"fmt\"",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
					{
						ID:        "c_code5",
						StartLine: 6,
						EndLine:   6,
						Body:      "Add error handling",
						Anchor:    "\tfmt.Println(\"hello\")",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 2 {
		t.Fatalf("expected 2 comments, got %d", len(s.Files[0].Comments))
	}

	// Find comments by body
	var importComment, printComment Comment
	for _, c := range s.Files[0].Comments {
		switch c.Body {
		case "Use a constant":
			importComment = c
		case "Add error handling":
			printComment = c
		}
	}

	// "import \"fmt\"" moved from line 3 to line 4
	if importComment.StartLine != 4 || importComment.EndLine != 4 {
		t.Errorf("import comment: expected line 4, got start=%d end=%d", importComment.StartLine, importComment.EndLine)
	}

	// "\tfmt.Println(\"hello\")" moved from line 6 to line 7
	if printComment.StartLine != 7 || printComment.EndLine != 7 {
		t.Errorf("print comment: expected line 7, got start=%d end=%d", printComment.StartLine, printComment.EndLine)
	}
}

func TestCarryForwardComments_CodeFileFileLevelComment(t *testing.T) {
	// File-level comments (scope=file) on code files should be carried forward as-is.
	dir := t.TempDir()
	goPath := filepath.Join(dir, "main.go")
	writeFile(t, goPath, "package main\n")

	s := &Session{
		Mode:     "git",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "main.go",
				AbsPath:         goPath,
				Status:          "modified",
				FileType:        "code",
				Content:         "package main\n",
				PreviousContent: "package main\n",
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_file1",
						Body:      "This file needs refactoring",
						Scope:     "file",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	if carried.Scope != "file" {
		t.Errorf("expected scope=file, got %q", carried.Scope)
	}
	if carried.Body != "This file needs refactoring" {
		t.Errorf("body not preserved: got %q", carried.Body)
	}
	if !carried.CarriedForward {
		t.Error("expected CarriedForward=true")
	}
}

func TestCarryForwardComments_CodeFileOldSidePreservesPosition(t *testing.T) {
	// Old-side comments have line numbers referencing the base ref, not the
	// working tree. Their anchor text comes from deleted lines that don't exist
	// in the working tree. LCS remapping and anchor search against the working
	// tree would corrupt these comments. They must be carried forward at their
	// original positions unchanged.
	dir := t.TempDir()
	goPath := filepath.Join(dir, "main.go")
	// Working tree: the old function was replaced.
	oldContent := "package main\n\nfunc old() {\n\t// legacy\n}\n\nfunc helper() {}\n"
	newContent := "package main\n\nimport \"fmt\"\n\nfunc new() {\n\tfmt.Println(\"new\")\n}\n\nfunc helper() {}\n"
	writeFile(t, goPath, newContent)

	s := &Session{
		Mode:     "git",
		RepoRoot: dir,
		Files: []*FileEntry{
			{
				Path:            "main.go",
				AbsPath:         goPath,
				Status:          "modified",
				FileType:        "code",
				Content:         newContent,
				PreviousContent: oldContent,
				Comments:        []Comment{},
				PreviousComments: []Comment{
					{
						ID:        "c_old_side",
						StartLine: 3,
						EndLine:   3,
						Side:      "old",
						Body:      "Why was this removed?",
						Anchor:    "func old() {",
						Scope:     "line",
						CreatedAt: "2026-01-01T00:00:00Z",
						UpdatedAt: "2026-01-01T00:00:00Z",
					},
				},
			},
		},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	if len(s.Files[0].Comments) != 1 {
		t.Fatalf("expected 1 comment, got %d", len(s.Files[0].Comments))
	}
	carried := s.Files[0].Comments[0]
	// Old-side comment must keep its original position (line 3 in the base ref).
	if carried.StartLine != 3 || carried.EndLine != 3 {
		t.Errorf("old-side comment should stay at original position: expected line 3, got start=%d end=%d",
			carried.StartLine, carried.EndLine)
	}
	if carried.Drifted {
		t.Error("old-side comment should not be marked Drifted")
	}
	if carried.Side != "old" {
		t.Errorf("Side should be preserved as %q, got %q", "old", carried.Side)
	}
}

// Second round bump: the comment already holds round-2 line numbers, so the
// LCS baseline must be round-2 content, not round-1. The agent rewords the
// commented line here because that is when the anchor search can no longer
// rescue a stale line map.
func TestHandleRoundCompleteGit_BaselineIsPreviousRound(t *testing.T) {
	dir := t.TempDir()
	identity := filepath.Join(dir, ".crit")
	if err := os.MkdirAll(identity, 0o755); err != nil {
		t.Fatal(err)
	}
	goPath := filepath.Join(dir, "main.go")

	const anchor = "// TODO: rename this"
	body := "package main\nfunc A() {}\n" + anchor + "\nfunc B() {}\nfunc C() {}\n"
	// Round 1: the agent prepends two lines. Anchor 3 -> 5.
	r2 := "// header one\n// header two\n" + body
	// Round 2: two more lines, plus the commented line reworded. 5 -> 7.
	r3 := "// header three\n// header four\n// header one\n// header two\n" +
		"package main\nfunc A() {}\n" + anchor + " (updated)\nfunc B() {}\nfunc C() {}\n"
	writeFile(t, goPath, r2)

	first := Comment{
		ID:        "c_baseline",
		StartLine: 3,
		EndLine:   3,
		Body:      "rename this",
		Anchor:    anchor,
		Scope:     "line",
		CreatedAt: "2026-01-01T00:00:00Z",
		UpdatedAt: "2026-01-01T00:00:00Z",
	}
	seed, err := json.MarshalIndent(CritJSON{
		Branch:      "feat",
		ReviewRound: 1,
		Files:       map[string]CritJSONFile{"main.go": {Status: "modified", Comments: []Comment{first}}},
	}, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(identity, "review.json"), string(seed))

	s := &Session{
		Mode: "git",
		VCS: &fakeWatchVCS{
			currentBranch: "feat",
			defaultBranch: "main",
			branchChanges: []vcs.FileChange{{Path: "main.go", Status: "modified"}},
			diffs:         map[string][]vcs.DiffHunk{"main.go": {{OldStart: 1, NewStart: 1}}},
		},
		RepoRoot:       dir,
		BaseRef:        "main",
		Branch:         "feat",
		ReviewFilePath: identity,
		ReviewRound:    1,
		subscribers:    make(map[chan SSEEvent]struct{}),
		Files: []*FileEntry{{
			Path:     "main.go",
			AbsPath:  goPath,
			Status:   "modified",
			FileType: "code",
			Content:  body,
			Comments: []Comment{first},
		}},
	}

	s.handleRoundCompleteGit()

	if s.ReviewRound != 2 {
		t.Fatalf("round 2: ReviewRound = %d, want 2", s.ReviewRound)
	}
	got := s.GetComments("main.go")
	if len(got) != 1 {
		t.Fatalf("round 2: expected 1 comment, got %d", len(got))
	}
	if got[0].StartLine != 5 || got[0].EndLine != 5 {
		t.Fatalf("round 2: expected line 5, got start=%d end=%d", got[0].StartLine, got[0].EndLine)
	}
	if got[0].Drifted {
		t.Fatal("round 2: anchor untouched, should not be Drifted")
	}

	writeFile(t, goPath, r3)
	s.handleRoundCompleteGit()

	if s.ReviewRound != 3 {
		t.Fatalf("round 3: ReviewRound = %d, want 3", s.ReviewRound)
	}
	got = s.GetComments("main.go")
	if len(got) != 1 {
		t.Fatalf("round 3: expected 1 comment, got %d", len(got))
	}
	if got[0].StartLine != 7 || got[0].EndLine != 7 {
		lines := strings.Split(strings.TrimSuffix(r3, "\n"), "\n")
		at := ""
		if got[0].StartLine >= 1 && got[0].StartLine <= len(lines) {
			at = lines[got[0].StartLine-1]
		}
		t.Errorf("round 3: expected line 7, got start=%d end=%d (renders against %q)",
			got[0].StartLine, got[0].EndLine, at)
	}
	if got[0].Drifted {
		t.Error("round 3: reworded line is still recognisable, should not be Drifted")
	}
}

func TestFindAnchorInLines(t *testing.T) {
	tests := []struct {
		name           string
		lines          []string
		anchor         string
		preferredStart int
		want           int
	}{
		{
			name:           "no match returns 0",
			lines:          []string{"alpha", "beta", "gamma"},
			anchor:         "delta",
			preferredStart: 1,
			want:           0,
		},
		{
			name:           "single match",
			lines:          []string{"alpha", "beta", "gamma"},
			anchor:         "beta",
			preferredStart: 1,
			want:           2,
		},
		{
			name:           "multiple matches picks closest to preferred",
			lines:          []string{"x", "y", "x", "y", "x"},
			anchor:         "x",
			preferredStart: 5,
			want:           5,
		},
		{
			name:           "multiple matches picks closest lower",
			lines:          []string{"x", "y", "x", "y", "x"},
			anchor:         "x",
			preferredStart: 2,
			want:           1,
		},
		{
			name:           "empty anchor returns 0",
			lines:          []string{"alpha", "beta"},
			anchor:         "",
			preferredStart: 1,
			want:           0,
		},
		{
			name:           "multi-line anchor",
			lines:          []string{"a", "b", "c", "a", "b", "d"},
			anchor:         "a\nb",
			preferredStart: 4,
			want:           4,
		},
		{
			name:           "anchor longer than lines returns 0",
			lines:          []string{"a"},
			anchor:         "a\nb",
			preferredStart: 1,
			want:           0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := findAnchorInLines(tt.lines, tt.anchor, tt.preferredStart)
			if got != tt.want {
				t.Errorf("findAnchorInLines() = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestRemapLines(t *testing.T) {
	tests := []struct {
		name     string
		lineMap  map[int]int
		oldStart int
		oldEnd   int
		maxLine  int
		wantS    int
		wantE    int
	}{
		{
			name:     "both lines in map",
			lineMap:  map[int]int{5: 7, 10: 12},
			oldStart: 5,
			oldEnd:   10,
			maxLine:  20,
			wantS:    7,
			wantE:    12,
		},
		{
			name:     "neither in map falls back to original",
			lineMap:  map[int]int{},
			oldStart: 3,
			oldEnd:   8,
			maxLine:  20,
			wantS:    3,
			wantE:    8,
		},
		{
			name:     "start exceeds maxLine gets clamped",
			lineMap:  map[int]int{},
			oldStart: 25,
			oldEnd:   30,
			maxLine:  10,
			wantS:    10,
			wantE:    10,
		},
		{
			name:     "end less than start gets corrected",
			lineMap:  map[int]int{5: 10, 8: 4},
			oldStart: 5,
			oldEnd:   8,
			maxLine:  20,
			wantS:    10,
			wantE:    10,
		},
		{
			name:     "start below 1 gets clamped to 1",
			lineMap:  map[int]int{1: 0},
			oldStart: 1,
			oldEnd:   5,
			maxLine:  20,
			wantS:    1,
			wantE:    5,
		},
		{
			name:     "only start in map",
			lineMap:  map[int]int{3: 6},
			oldStart: 3,
			oldEnd:   7,
			maxLine:  20,
			wantS:    6,
			wantE:    7,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, e := remapLines(tt.lineMap, tt.oldStart, tt.oldEnd, tt.maxLine)
			if s != tt.wantS || e != tt.wantE {
				t.Errorf("remapLines() = (%d, %d), want (%d, %d)", s, e, tt.wantS, tt.wantE)
			}
		})
	}
}

func TestFinishRoundComplete_InvokesOnRoundReady(t *testing.T) {
	s := &Session{ReviewRound: 3}
	var got int
	var calls int
	s.SetOnRoundReady(func(round int) {
		calls++
		got = round
	})
	s.finishRoundComplete(0)
	if calls != 1 {
		t.Fatalf("onRoundReady calls = %d, want 1", calls)
	}
	if got != 3 {
		t.Fatalf("onRoundReady round = %d, want 3", got)
	}

	// Nil callback must not panic.
	s2 := &Session{ReviewRound: 1}
	s2.finishRoundComplete(0)
}

func TestOnLiveRoundStart_OnlyForLiveAndPreviewReviews(t *testing.T) {
	called := 0
	hook := func(int, int) { called++ }

	s := &Session{ReviewType: "", ReviewRound: 1}
	s.SetLiveRoundStart(hook)
	advanceRoundForTest(s)
	if called != 0 {
		t.Fatalf("hook fired for code review (called=%d)", called)
	}

	s2 := &Session{ReviewType: "live", ReviewRound: 1}
	s2.SetLiveRoundStart(hook)
	advanceRoundForTest(s2)
	if called != 1 {
		t.Fatalf("hook did not fire for live review (called=%d)", called)
	}
	if s2.ReviewRound != 2 {
		t.Fatalf("ReviewRound = %d, want 2", s2.ReviewRound)
	}

	s3 := &Session{ReviewType: "preview", ReviewRound: 1}
	s3.SetLiveRoundStart(hook)
	advanceRoundForTest(s3)
	if called != 2 {
		t.Fatalf("hook did not fire for preview review (called=%d)", called)
	}
	if s3.ReviewRound != 2 {
		t.Fatalf("ReviewRound = %d, want 2", s3.ReviewRound)
	}
}

// testPollInterval replaces the watchers' 1s production tick in tests.
const testPollInterval = 10 * time.Millisecond

// startWatcher runs a watcher loop and returns an idempotent stop function
// that waits for it to exit; it is also registered as cleanup.
func startWatcher(t *testing.T, watch func(stop <-chan struct{})) func() {
	t.Helper()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		watch(stop)
	}()
	var once sync.Once
	stopFn := func() { once.Do(func() { close(stop); <-done }) }
	t.Cleanup(stopFn)
	return stopFn
}

// waitUntil polls cond until it holds, failing the test after 10s.
func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(testPollInterval)
	}
}

// waitForSSE waits for an event of the given type, skipping others.
func waitForSSE(t *testing.T, events chan SSEEvent, kind string) {
	t.Helper()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	for {
		select {
		case event := <-events:
			if event.Type == kind {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for %s", kind)
		}
	}
}

// writeFileNewMtime writes content and makes sure the file's mtime moves
// forward, so mtime-based watchers notice the change even on filesystems with
// coarse timestamp resolution.
func writeFileNewMtime(t *testing.T, path, content string) {
	t.Helper()
	var prev time.Time
	if info, err := os.Stat(path); err == nil {
		prev = info.ModTime()
	}
	writeFile(t, path, content)
	mtime := time.Now()
	if !mtime.After(prev.Add(time.Second)) {
		mtime = prev.Add(2 * time.Second)
	}
	if err := os.Chtimes(path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func TestQuoteOnLines(t *testing.T) {
	tests := []struct {
		name  string
		lines []string
		quote string
		want  bool
	}{
		{"still there", []string{"The brown fox jumps over the lazy dog."}, "The brown fox", true},
		{"quoted words changed", []string{"The red fox jumps over the lazy dog."}, "The brown fox", false},
		{"typo fixed inside the quote", []string{"The brown fox jumps."}, "The brwn fox", false},
		{"markdown formatting and link target in the source",
			[]string{"**The brown** fox jumps over [the lazy dog](https://example.com)."},
			"The brown fox jumps over the lazy dog", true},
		{"diagram label lines joined by <br/>",
			[]string{`  P1["PreToolUse hooks<br/>deny_root_grep<br/>stdout_guard is OFF"]`},
			"PreToolUse hooksdeny_root_grepstdout_guard is OFF", true},
		{"quote across two lines", []string{"first line ends here", "and the second begins"}, "ends here and the second", true},
		{"quote with no letters or digits", []string{"A line that changed."}, "— …", true},
		{"word cut from the middle of the quote",
			[]string{"Release notes are published every afternoon by the docs team."},
			"published every Friday afternoon", false},
		{"only punctuation or spacing changed",
			[]string{"Release notes are published  every Friday afternoon, by the docs team."},
			"published every Friday afternoon by", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := quoteOnLines(tt.lines, 1, len(tt.lines), tt.quote); got != tt.want {
				t.Errorf("quoteOnLines(%q) = %v, want %v", tt.quote, got, tt.want)
			}
		})
	}
	// A range outside the file can't be checked; leave the comment as it is.
	if !quoteOnLines([]string{"one line"}, 2, 3, "anything") {
		t.Error("out-of-range lines should not mark the quote missing")
	}
}

// A comment on selected text is about its quote. A light edit leaves the line
// similar enough to keep its anchor, but if the quoted words themselves are
// gone the comment is Drifted. A whole-line comment on the same line is not.
func TestCarryForward_QuoteChangedMarksDrifted(t *testing.T) {
	dir := t.TempDir()
	mdPath := filepath.Join(dir, "plan.md")
	oldContent := "# Plan\n\nThe brown fox jumps over the lazy dog near the old river bank.\n"
	newContent := "# Plan\n\nThe red fox jumps over the lazy dog near the old river bank.\n"
	os.WriteFile(mdPath, []byte(newContent), 0644)

	comment := func(id, quote string) Comment {
		return Comment{
			ID: id, StartLine: 3, EndLine: 3, Body: "Which fox?", Quote: quote,
			Anchor: "The brown fox jumps over the lazy dog near the old river bank.",
			Scope:  "line", CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-01T00:00:00Z",
		}
	}
	s := &Session{
		Mode:     "files",
		RepoRoot: dir,
		Files: []*FileEntry{{
			Path: "plan.md", AbsPath: mdPath, Status: "modified", FileType: "markdown",
			Content: newContent, PreviousContent: oldContent, Comments: []Comment{},
			PreviousComments: []Comment{comment("c_quote", "The brown fox"), comment("c_line", "")},
		}},
		roundComplete: make(chan struct{}, 1),
	}

	s.carryForwardComments()

	got := map[string]Comment{}
	for _, c := range s.Files[0].Comments {
		got[c.ID] = c
	}
	if c := got["c_quote"]; !c.Drifted || c.StartLine != 3 {
		t.Errorf("quoted comment: Drifted=%v line=%d, want Drifted=true line 3", c.Drifted, c.StartLine)
	}
	if c := got["c_line"]; c.Drifted || c.StartLine != 3 {
		t.Errorf("whole-line comment: Drifted=%v line=%d, want Drifted=false line 3", c.Drifted, c.StartLine)
	}
}

// Git-mode mid-round remap must mark quote drift the same way round complete does.
func TestRemapCommentsToContent_QuoteChangedMarksDrifted(t *testing.T) {
	oldContent := "# Plan\n\nThe brown fox jumps over the lazy dog near the old river bank.\n"
	newContent := "# Plan\n\nThe red fox jumps over the lazy dog near the old river bank.\n"
	comments := []Comment{{
		ID: "c_quote", StartLine: 3, EndLine: 3, Body: "Which fox?", Quote: "The brown fox",
		Anchor: "The brown fox jumps over the lazy dog near the old river bank.",
		Scope:  "line",
	}}
	got, moved := remapCommentsToContent(comments, oldContent, newContent)
	if !moved {
		t.Fatal("expected moved=true when quote drift flips")
	}
	if !got[0].Drifted || got[0].StartLine != 3 {
		t.Errorf("Drifted=%v line=%d, want Drifted=true line 3", got[0].Drifted, got[0].StartLine)
	}
}

// Without an anchor, remap must still keep the quote-drift result (not the
// prior Drifted=false).
func TestRemapCommentsToContent_QuoteChangedWithoutAnchorMarksDrifted(t *testing.T) {
	oldContent := "# Plan\n\nThe brown fox jumps over the lazy dog near the old river bank.\n"
	newContent := "# Plan\n\nThe red fox jumps over the lazy dog near the old river bank.\n"
	comments := []Comment{{
		ID: "c_quote", StartLine: 3, EndLine: 3, Body: "Which fox?", Quote: "The brown fox",
		Scope: "line",
	}}
	got, moved := remapCommentsToContent(comments, oldContent, newContent)
	if !moved {
		t.Fatal("expected moved=true when quote drift flips")
	}
	if !got[0].Drifted {
		t.Errorf("anchorless quoted comment: Drifted=false, want true after quote words change")
	}
}

func TestRemapCommentsToContent_DeletedLastLineStaysAtEnd(t *testing.T) {
	oldContent := "# Plan\n\nKeep this paragraph.\nRemove this footer."
	newContent := "# Plan\n\nFirst addition.\nSecond addition.\nKeep this paragraph."
	comments := []Comment{{
		ID: "c_footer", StartLine: 4, EndLine: 4, Body: "Review the footer.",
		Anchor: "Remove this footer.", Scope: "line",
	}}

	got, moved := remapCommentsToContent(comments, oldContent, newContent)
	if !moved || got[0].StartLine != 5 || got[0].EndLine != 5 || !got[0].Drifted {
		t.Fatalf("comment = %+v, moved = %v; want a drifted comment on line 5", got[0], moved)
	}
}
