package session

import (
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

// maxBackstopDelay caps the wait between two full working-tree fingerprints.
const maxBackstopDelay = 5 * time.Minute

// backstopDelayFactor sets the wait after a fingerprint to this many times
// its duration, so a slow `git status` takes at most about 10% of one core.
const backstopDelayFactor = 10

// pathStat is the part of a file's stat that tells us it changed.
type pathStat struct {
	exists bool
	size   int64
	mtime  int64
}

// statPaths stats every path. A missing path is recorded as not existing,
// so "missing -> exists" and "exists -> missing" both count as a change.
func statPaths(paths []string) map[string]pathStat {
	out := make(map[string]pathStat, len(paths))
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			out[p] = pathStat{}
			continue
		}
		out[p] = pathStat{exists: true, size: info.Size(), mtime: info.ModTime().UnixNano()}
	}
	return out
}

// fingerprintResult is what a backstop run sends back to the watch loop.
type fingerprintResult struct {
	fp       string
	took     time.Duration
	gen      int // waiting phase the run belongs to
	startSeq int // cheap edit count when the run started
}

// gitWatcher counts the agent's edits while crit waits for the agent (between
// POST /api/finish and round-complete). The count only feeds the "N edits"
// badge in the waiting modal.
//
// It uses two signals:
//
//   - A cheap one on every tick: stat the session files, their parent dirs
//     and the repo root. This runs no git, so it is fine on any repo size and
//     runs with or without a browser. VCS metadata such as .git/index is
//     left out on purpose: a read-only `git status` (agent, IDE, prompt)
//     rewrites it, so it would count edits that never happened.
//   - A backstop: the full WorkingTreeFingerprint (`git status`), which also
//     sees new files in dirs we do not stat. On a large repo it can take many
//     seconds of CPU, so it runs in its own goroutine, one at a time, only
//     while a browser is connected, and waits 10x its last duration (between
//     the poll interval and 5 minutes) before the next run.
//
// All fields are owned by the watch loop goroutine; the backstop goroutine
// only calls fingerprint and sends on results.
type gitWatcher struct {
	s           *Session
	fingerprint func() string
	interval    time.Duration

	waiting bool
	gen     int // bumped when a waiting phase ends, to drop late results

	// Cheap signal.
	paths    []string
	baseline map[string]pathStat
	cheapSeq int // number of edits the cheap signal has counted

	// Backstop.
	fpBase    string
	fpHasBase bool
	fpBaseSeq int // cheapSeq when the run that gave fpBase started
	inFlight  bool
	nextRun   time.Time // earliest start of the next run
	results   chan fingerprintResult
	timer     *time.Timer
	timerC    <-chan time.Time // nil when no run is scheduled
}

// watchGit watches the working tree in git mode (no-args invocation). Edit
// detection only runs while waiting for the agent; mergeExternalCritJSON runs
// on every tick since it only uses os.Stat.
func (s *Session) watchGit(stop <-chan struct{}) {
	w := newGitWatcher(s)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	defer w.close()

	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
			// Check for external review file changes (e.g. crit comment).
			s.mergeExternalCritJSON()
			w.tick()
		case <-w.timerC:
			w.timerC = nil
			w.startFingerprint()
		case r := <-w.results:
			w.handleFingerprint(r)
		case <-s.roundComplete:
			w.roundComplete()
		}
	}
}

// roundComplete ends the waiting phase before the new round is built, so a
// run in flight is dropped and the next Finish, even within one tick, starts
// from a clean state with a fresh path list.
func (w *gitWatcher) roundComplete() {
	if w.waiting {
		w.endWaiting()
	}
	w.s.handleRoundCompleteGit()
}

func newGitWatcher(s *Session) *gitWatcher {
	// VCS does not change after session init.
	s.mu.RLock()
	vc := s.VCS
	s.mu.RUnlock()

	w := &gitWatcher{
		s:           s,
		fingerprint: vcs.WorkingTreeFingerprint,
		interval:    s.watchPollInterval(),
		// Buffered so a run never blocks on send, even after the loop stops.
		results: make(chan fingerprintResult, 1),
	}
	if vc != nil {
		w.fingerprint = vc.WorkingTreeFingerprint
	}
	return w
}

// close stops the timer and waits for a run in flight, so no goroutine
// outlives the watcher.
func (w *gitWatcher) close() {
	if w.timer != nil {
		w.timer.Stop()
	}
	if w.inFlight {
		<-w.results
		w.inFlight = false
	}
}

// tick runs the cheap check and schedules the backstop.
func (w *gitWatcher) tick() {
	if !w.s.isWaitingForAgent() {
		if w.waiting {
			w.endWaiting()
		}
		return
	}
	if !w.waiting {
		w.startWaiting()
	} else {
		w.checkStats()
	}
	w.scheduleFingerprint()
}

// startWaiting takes the cheap baseline. The fingerprint baseline comes from
// the first backstop run.
func (w *gitWatcher) startWaiting() {
	w.waiting = true
	w.paths = w.watchedPaths()
	w.baseline = statPaths(w.paths)
}

// endWaiting drops all baselines. A run still in flight finishes, but its
// result carries the old gen and is dropped.
func (w *gitWatcher) endWaiting() {
	w.waiting = false
	w.gen++
	w.paths = nil
	w.baseline = nil
	w.fpBase = ""
	w.fpHasBase = false
	w.cheapSeq = 0
	w.fpBaseSeq = 0
	w.nextRun = time.Time{}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.timerC = nil
}

// watchedPaths lists what the cheap signal stats: each session file (deleted
// ones too), its parent dir and the repo root. A dir's mtime moves when a
// file in it is created, deleted or renamed. The list is fixed for the
// waiting phase: the file list only changes at round-complete, which ends it.
func (w *gitWatcher) watchedPaths() []string {
	w.s.mu.RLock()
	defer w.s.mu.RUnlock()
	seen := make(map[string]bool)
	var paths []string
	add := func(p string) {
		if p != "" && !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	add(w.s.RepoRoot)
	for _, f := range w.s.Files {
		add(f.AbsPath)
		add(filepath.Dir(f.AbsPath))
	}
	return paths
}

// checkStats counts one edit when any watched path changed since the last
// tick, however many paths changed. An mtime-only change (touch, or a
// formatter that writes the same bytes) counts too; telling those apart
// would mean reading every file.
func (w *gitWatcher) checkStats() {
	now := statPaths(w.paths)
	changed := false
	for p, st := range now {
		if w.baseline[p] != st {
			changed = true
			break
		}
	}
	w.baseline = now
	if changed {
		w.cheapSeq++
		w.countEdit()
	}
}

// scheduleFingerprint arms the timer for the next backstop run at nextRun,
// unless one is running or already scheduled, or no browser is connected.
// With no browser nobody sees the count, so no git runs at all. nextRun
// holds across browser reconnects, so a flapping browser cannot make runs
// come faster.
func (w *gitWatcher) scheduleFingerprint() {
	if w.inFlight || w.timerC != nil || !w.waiting || !w.s.HasBrowserClients() {
		return
	}
	delay := time.Until(w.nextRun)
	if delay <= 0 {
		w.startFingerprint()
		return
	}
	if w.timer == nil {
		w.timer = time.NewTimer(delay)
	} else {
		w.timer.Reset(delay)
	}
	w.timerC = w.timer.C
}

// startFingerprint runs one backstop in its own goroutine, so a slow
// `git status` never blocks the loop (round-complete, review file merges).
func (w *gitWatcher) startFingerprint() {
	// isWaitingForAgent is the live state: w.waiting only follows it on the
	// next tick, and round-complete may already have started.
	if w.inFlight || !w.waiting || !w.s.isWaitingForAgent() || !w.s.HasBrowserClients() {
		return
	}
	w.inFlight = true
	gen, seq := w.gen, w.cheapSeq
	fingerprint := w.fingerprint
	results := w.results
	go func() {
		start := time.Now()
		fp := fingerprint()
		results <- fingerprintResult{fp: fp, took: time.Since(start), gen: gen, startSeq: seq}
	}()
}

// handleFingerprint compares a backstop result with the last one.
//
// The baseline stays for the whole waiting phase, also while no browser is
// connected. So when a browser comes back, changes made while it was away
// count once, unless the cheap signal already counted an edit.
//
// To avoid counting one edit twice, a changed fingerprint counts only when
// the cheap signal counted nothing since the run that gave the baseline
// started. This can miss an edit the cheap signal cannot see when another
// edit was counted in the same window; the count is a rough guide, so a
// miss is better than a double count.
func (w *gitWatcher) handleFingerprint(r fingerprintResult) {
	w.inFlight = false
	if r.gen != w.gen || !w.waiting || !w.s.isWaitingForAgent() {
		return
	}
	// Let the cheap signal see the edit first. Otherwise a fast run that
	// lands between two ticks counts an edit the next tick counts again.
	w.checkStats()
	switch {
	case !w.fpHasBase:
		// First run in this waiting phase: baseline only.
	case r.fp != w.fpBase && w.cheapSeq == w.fpBaseSeq:
		w.countEdit()
	}
	w.fpBase = r.fp
	w.fpHasBase = true
	// Record the cheap-signal sequence after reconciling this result. A
	// cheap edit may be observed before the backstop starts; using the
	// run's start sequence here would make that same edit look new to the
	// backstop and count it twice on the next result.
	w.fpBaseSeq = w.cheapSeq
	w.nextRun = time.Now().Add(w.backstopDelay(r.took))
	w.scheduleFingerprint()
}

// backstopDelay is 10x the last run's duration, kept between the poll
// interval and maxBackstopDelay.
func (w *gitWatcher) backstopDelay(took time.Duration) time.Duration {
	return min(max(backstopDelayFactor*took, w.interval), maxBackstopDelay)
}

func (w *gitWatcher) countEdit() {
	w.s.IncrementEdits()
	w.s.notify(SSEEvent{
		Type:    "edit-detected",
		Content: strconv.Itoa(w.s.GetPendingEdits()),
	})
}
