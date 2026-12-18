package session

import (
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

// scriptedVCS is a GitVCS (so MetadataPaths is real) whose working-tree
// fingerprint is replaced by fn.
type scriptedVCS struct {
	vcs.GitVCS
	calls atomic.Int32
	fn    func(call int32) string
}

func (v *scriptedVCS) WorkingTreeFingerprint() string {
	return v.fn(v.calls.Add(1))
}

// constantFingerprint never changes, so only the cheap signal can count.
// Its calls still show that the watcher has taken its baselines.
func constantFingerprint(int32) string { return "same" }

// setupFeatRepo makes a repo on branch feat with a committed file.go and
// other/a.txt. Only file.go is a session file in these tests.
func setupFeatRepo(t *testing.T) string {
	t.Helper()
	dir := initTestRepo(t)
	gitT(t, dir, "checkout", "-b", "feat")
	writeFile(t, filepath.Join(dir, "file.go"), "package main\n")
	writeFile(t, filepath.Join(dir, "other", "a.txt"), "a\n")
	gitT(t, dir, "add", ".")
	gitT(t, dir, "commit", "-m", "add files")
	return dir
}

func newGitWatchSession(dir string, vc vcs.VCS, files ...string) *Session {
	entries := make([]*FileEntry, 0, len(files))
	for _, p := range files {
		entries = append(entries, &FileEntry{
			Path:     p,
			AbsPath:  filepath.Join(dir, p),
			Status:   "modified",
			FileType: "code",
			Comments: []Comment{},
		})
	}
	return &Session{
		VCS:           vc,
		Mode:          "git",
		RepoRoot:      dir,
		Branch:        "feat",
		BaseRef:       "main",
		ReviewRound:   1,
		pollInterval:  testPollInterval,
		Files:         entries,
		subscribers:   make(map[chan SSEEvent]struct{}),
		roundComplete: make(chan struct{}, 1),
	}
}

// settle gives the watcher many ticks. Used only to check that something
// does NOT happen, which can only be observed over time.
func settle() { time.Sleep(20 * testPollInterval) }

// Re-editing a file that is already modified does not change
// `git status --porcelain` (" M file.go" either way), so a status-only
// watcher missed it.
func TestWatchGit_ReEditOfModifiedFileCounts(t *testing.T) {
	dir := setupFeatRepo(t)
	path := filepath.Join(dir, "file.go")
	writeFile(t, path, "package main\n\n// first edit\n")

	t.Chdir(dir)
	vc := &countingVCS{VCS: &vcs.GitVCS{}}
	s := newGitWatchSession(dir, vc, "file.go")
	s.BrowserConnect()
	startWatcher(t, s.watchGit)

	s.setWaitingForAgent(true)
	waitUntil(t, "baseline", func() bool { return vc.calls.Load() >= 1 })

	writeFile(t, path, "package main\n\n// first edit\n// second edit\n")
	waitUntil(t, "re-edit counted", func() bool { return s.GetPendingEdits() > 0 })
}

// A new file in a new dir under a dir we do not stat is only visible to the
// full fingerprint.
func TestWatchGit_BackstopCountsNewFileInUnwatchedDir(t *testing.T) {
	dir := setupFeatRepo(t)
	t.Chdir(dir)
	vc := &countingVCS{VCS: &vcs.GitVCS{}}
	s := newGitWatchSession(dir, vc, "file.go")
	s.BrowserConnect()
	startWatcher(t, s.watchGit)

	s.setWaitingForAgent(true)
	waitUntil(t, "baseline", func() bool { return vc.calls.Load() >= 1 })

	writeFile(t, filepath.Join(dir, "other", "new", "x.txt"), "x\n")
	waitUntil(t, "backstop edit", func() bool { return s.GetPendingEdits() > 0 })

	after := vc.calls.Load()
	waitUntil(t, "more backstop runs", func() bool { return vc.calls.Load() >= after+2 })
	if got := s.GetPendingEdits(); got != 1 {
		t.Errorf("edits = %d, want 1", got)
	}
}

// With no browser nobody sees the count: no git status at all, but edits to
// session files are still counted from file stats.
func TestWatchGit_NoBrowserRunsNoGit(t *testing.T) {
	dir := setupFeatRepo(t)
	vc := &scriptedVCS{fn: constantFingerprint}
	s := newGitWatchSession(dir, vc, "file.go")
	startWatcher(t, s.watchGit)

	s.setWaitingForAgent(true)
	settle()

	// Keep editing until one edit is counted: the first write may land
	// before the watcher took its baseline.
	content := "package main\n"
	waitUntil(t, "stat edit", func() bool {
		content += "// edit\n"
		writeFile(t, filepath.Join(dir, "file.go"), content)
		return s.GetPendingEdits() > 0
	})
	settle()
	if n := vc.calls.Load(); n != 0 {
		t.Errorf("fingerprint ran %d times with no browser connected", n)
	}
}

// Staging and branch switches change no session file, only the git index or
// HEAD, which are found through the real git dir (in a linked worktree that
// is .git/worktrees/<name>).
func TestWatchGit_DetectsGitMetadataChanges(t *testing.T) {
	tests := []struct {
		name     string
		worktree bool
		action   func(t *testing.T, dir string)
	}{
		{"git add", false, func(t *testing.T, dir string) { gitT(t, dir, "add", "file.go") }},
		{"branch switch", false, func(t *testing.T, dir string) { gitT(t, dir, "checkout", "-b", "other-branch") }},
		{"git add in worktree", true, func(t *testing.T, dir string) { gitT(t, dir, "add", "file.go") }},
		{"branch switch in worktree", true, func(t *testing.T, dir string) { gitT(t, dir, "checkout", "-b", "other-branch") }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := setupFeatRepo(t)
			if tt.worktree {
				wt := filepath.Join(t.TempDir(), "wt")
				gitT(t, dir, "worktree", "add", "-b", "wt-branch", wt)
				dir = wt
			}
			writeFile(t, filepath.Join(dir, "file.go"), "package main\n\n// changed\n")

			// A browser is connected only so the constant fingerprint's
			// first call tells us the baselines are taken.
			vc := &scriptedVCS{fn: constantFingerprint}
			s := newGitWatchSession(dir, vc, "file.go")
			s.BrowserConnect()
			startWatcher(t, s.watchGit)
			s.setWaitingForAgent(true)
			waitUntil(t, "baseline", func() bool { return vc.calls.Load() >= 1 })
			settle()
			if got := s.GetPendingEdits(); got != 0 {
				t.Fatalf("edits before the action = %d, want 0", got)
			}

			tt.action(t, dir)
			waitUntil(t, "metadata edit", func() bool { return s.GetPendingEdits() > 0 })
		})
	}
}

// A slow fingerprint is spaced out by 10x its duration instead of running
// back to back.
func TestWatchGit_SlowFingerprintIsSpacedOut(t *testing.T) {
	const took = 50 * time.Millisecond
	var mu sync.Mutex
	var starts, ends []time.Time
	vc := &scriptedVCS{fn: func(int32) string {
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		time.Sleep(took)
		mu.Lock()
		ends = append(ends, time.Now())
		mu.Unlock()
		return "same"
	}}
	dir := setupFeatRepo(t)
	s := newGitWatchSession(dir, vc, "file.go")
	s.BrowserConnect()
	stop := startWatcher(t, s.watchGit)
	s.setWaitingForAgent(true)

	waitUntil(t, "three runs", func() bool { return vc.calls.Load() >= 3 })
	stop()

	mu.Lock()
	defer mu.Unlock()
	// The nominal gap is 10x = 500ms; allow half for timer jitter.
	for i := 1; i < len(starts); i++ {
		if gap := starts[i].Sub(ends[i-1]); gap < 5*took {
			t.Errorf("run %d started %v after run %d ended, want >= %v", i+1, gap, i, 5*took)
		}
	}
}

// A run that is still going must not hold up round-complete, and its result,
// arriving after the waiting phase ended, must not count.
func TestWatchGit_RoundCompleteWhileBackstopRuns(t *testing.T) {
	dir := setupFeatRepo(t)
	t.Chdir(dir)
	started := make(chan struct{})
	release := make(chan struct{})
	vc := &scriptedVCS{fn: func(call int32) string {
		if call == 1 {
			return "baseline"
		}
		if call == 2 {
			close(started)
			<-release
		}
		return "changed"
	}}
	s := newGitWatchSession(dir, vc, "file.go")
	s.ReviewFilePath = filepath.Join(t.TempDir(), "review")
	s.BrowserConnect()
	startWatcher(t, s.watchGit)
	// Registered after startWatcher, so it runs first and the watcher's
	// stop does not wait forever on the blocked run.
	var releaseOnce sync.Once
	releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseRun)

	s.setWaitingForAgent(true)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("second fingerprint never started")
	}

	s.SignalRoundComplete()
	waitUntil(t, "round 2", func() bool { return s.GetReviewRound() == 2 })

	releaseRun()
	settle()
	if got := s.GetPendingEdits(); got != 0 {
		t.Errorf("late fingerprint counted: edits = %d, want 0", got)
	}
	if n := vc.calls.Load(); n != 2 {
		t.Errorf("fingerprint ran %d times, want 2 (none after waiting ended)", n)
	}
}

// One edit seen by both signals counts once.
func TestWatchGit_NoDoubleCount(t *testing.T) {
	dir := setupFeatRepo(t)
	t.Chdir(dir)
	vc := &countingVCS{VCS: &vcs.GitVCS{}}
	s := newGitWatchSession(dir, vc, "file.go")
	s.BrowserConnect()
	startWatcher(t, s.watchGit)

	s.setWaitingForAgent(true)
	waitUntil(t, "baseline", func() bool { return vc.calls.Load() >= 1 })

	// Changes both the file's stat and `git status` (clean -> " M").
	writeFile(t, filepath.Join(dir, "file.go"), "package main\n\n// edited\n")
	waitUntil(t, "edit", func() bool { return s.GetPendingEdits() > 0 })
	after := vc.calls.Load()
	waitUntil(t, "more backstop runs", func() bool { return vc.calls.Load() >= after+2 })
	if got := s.GetPendingEdits(); got != 1 {
		t.Errorf("edits = %d, want 1", got)
	}
}

// Changes made while no browser was connected count once when it comes
// back, even when only the fingerprint can see them.
func TestWatchGit_ChangesWhileBrowserAwayCountOnce(t *testing.T) {
	vc := &scriptedVCS{}
	var fp atomic.Value
	fp.Store("before")
	vc.fn = func(int32) string { return fp.Load().(string) }
	dir := setupFeatRepo(t)
	s := newGitWatchSession(dir, vc, "file.go")
	s.BrowserConnect()
	startWatcher(t, s.watchGit)
	s.setWaitingForAgent(true)
	waitUntil(t, "baseline", func() bool { return vc.calls.Load() >= 1 })

	s.BrowserDisconnect()
	settle()
	calls := vc.calls.Load()
	fp.Store("after")
	settle()
	if n := vc.calls.Load(); n != calls {
		t.Fatalf("fingerprint ran %d times with no browser", n-calls)
	}

	s.BrowserConnect()
	waitUntil(t, "edit after reconnect", func() bool { return s.GetPendingEdits() > 0 })
	after := vc.calls.Load()
	waitUntil(t, "more backstop runs", func() bool { return vc.calls.Load() >= after+2 })
	if got := s.GetPendingEdits(); got != 1 {
		t.Errorf("edits = %d, want 1", got)
	}
}

func TestBackstopDelay(t *testing.T) {
	w := &gitWatcher{interval: time.Second}
	tests := []struct {
		took, want time.Duration
	}{
		{10 * time.Millisecond, time.Second},
		{500 * time.Millisecond, 5 * time.Second},
		{9 * time.Second, 90 * time.Second},
		{31 * time.Second, maxBackstopDelay},
	}
	for _, tt := range tests {
		if got := w.backstopDelay(tt.took); got != tt.want {
			t.Errorf("backstopDelay(%v) = %v, want %v", tt.took, got, tt.want)
		}
	}
}

func TestGitWatcher_WatchedPaths(t *testing.T) {
	dir := t.TempDir()
	s := newGitWatchSession(dir, nil, "a.go", "sub/b.go", "sub/c.go")
	w := &gitWatcher{s: s, metaPaths: []string{"/meta/index", "/meta/HEAD"}}
	got := strings.Join(w.watchedPaths(), "\n")
	want := strings.Join([]string{
		dir,
		filepath.Join(dir, "a.go"),
		filepath.Join(dir, "sub", "b.go"),
		filepath.Join(dir, "sub"),
		filepath.Join(dir, "sub", "c.go"),
		"/meta/index",
		"/meta/HEAD",
	}, "\n")
	if got != want {
		t.Errorf("watchedPaths:\n%s\nwant:\n%s", got, want)
	}
}
