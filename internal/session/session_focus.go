package session

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

// FocusKind tags which arm of Focus is populated.
type FocusKind string

const (
	// FocusWorkingTree is the default — diff working tree against base ref.
	FocusWorkingTree FocusKind = "working_tree"
	// FocusRange diffs a fixed (BaseSHA, HeadSHA) range, used by --pr / --range.
	FocusRange FocusKind = "range"
)

// DiffScope selects which range to diff in FocusRange mode.
//
//	layer      — BaseSHA..HeadSHA  (what GitHub shows for the PR)
//	full_stack — DefaultSHA..HeadSHA (cumulative from default branch)
//
// Empty string is the implicit "no scope" used by FocusWorkingTree comments
// authored before this feature shipped.
type DiffScope string

const (
	// DiffScopeLayer is the per-PR layer (BaseSHA..HeadSHA).
	DiffScopeLayer DiffScope = "layer"
	// DiffScopeFullStack is the cumulative diff from the default branch.
	DiffScopeFullStack DiffScope = "full_stack"
)

// Focus is what the session is currently showing. Exactly one arm is meaningful
// per Kind; the other fields are zero. No interface — keep it serializable for
// /api/session, comparable, and trivially copyable.
type Focus struct {
	Kind FocusKind `json:"kind"`

	// FocusWorkingTree fields.
	BaseRef        string `json:"base_ref,omitempty"`
	BaseBranchName string `json:"base_branch_name,omitempty"`

	// FocusRange fields. All optional except BaseSHA + HeadSHA.
	Forge             string    `json:"forge,omitempty"`
	ChangeNumber      int       `json:"change_number,omitempty"`
	PRURL             string    `json:"pr_url,omitempty"`
	MRURL             string    `json:"mr_url,omitempty"`
	Label             string    `json:"label,omitempty"`
	BaseSHA           string    `json:"base_sha,omitempty"`
	HeadSHA           string    `json:"head_sha,omitempty"`
	DefaultSHA        string    `json:"default_sha,omitempty"`
	ForkURL           string    `json:"fork_url,omitempty"`
	RemoteProject     string    `json:"remote_project,omitempty"`
	RemoteBaseProject string    `json:"remote_base_project,omitempty"`
	RemoteHost        string    `json:"remote_host,omitempty"`
	BaseRefName       string    `json:"base_ref_name,omitempty"`
	HeadRefName       string    `json:"head_ref_name,omitempty"`
	DiffScope         DiffScope `json:"diff_scope,omitempty"`
	IsStacked         bool      `json:"is_stacked,omitempty"`

	// HeadRef is the head of a --range as typed, when it names a ref that
	// moves (HEAD, a branch) rather than a commit. HeadSHA is that ref
	// resolved when the session started; FollowRangeHead re-resolves it at
	// the start of each round so the review shows the agent's new commits.
	HeadRef string `json:"head_ref,omitempty"`
}

// ReadOnly reports whether comments may be added/edited in this focus.
// v1: always false. Range mode is fully writable so users can annotate;
// pushes to GitHub are gated separately (see runPush).
func (f Focus) ReadOnly() bool { return false }

// DiffBaseSHA returns the SHA to use as the diff base for the current scope.
// In full-stack scope without a resolved DefaultSHA, falls back to BaseSHA;
// callers that explicitly require full-stack must validate DefaultSHA upstream.
func (f Focus) DiffBaseSHA() string {
	if f.Kind != FocusRange {
		return f.BaseRef
	}
	if f.DiffScope == DiffScopeFullStack && f.DefaultSHA != "" {
		return f.DefaultSHA
	}
	return f.BaseSHA
}

// FullStackAvailable reports whether the full-stack scope can be selected.
// False when DefaultSHA could not be resolved (detached HEAD, no remote, etc.).
func (f Focus) FullStackAvailable() bool {
	return f.Kind == FocusRange && f.DefaultSHA != ""
}

// PickerVisible reports whether the layer/full-stack picker should render.
// Hide when the PR is not stacked (base IS the default branch), because layer
// and full-stack would produce identical diffs.
func (f Focus) PickerVisible() bool {
	return f.Kind == FocusRange && f.IsStacked
}

// focusKeyFor returns the per-view key used to scope comment visibility.
//
//	pr:<num>                       — range focus with PR number
//	pr:<project>#<num>             — URL-qualified GitHub PR
//	mr:<num>                       — range focus with MR IID (checkout-scoped)
//	mr:<project>#<num>             — URL-qualified GitLab MR
//	range:<baseSHA>..<headSHA>     — range focus without PR number
//	""                             — working-tree (and unknown)
//
// Callers must pass Focus whose BaseSHA/HeadSHA are full OIDs (SetFocus
// canonicalizeFocusSHAs enforces this). Symbolic refs in those fields would
// stamp unstable keys and hide comments after stack navigation.
func focusKeyFor(f Focus) string {
	if f.Kind != FocusRange {
		return ""
	}
	if f.ChangeNumber > 0 {
		if f.Forge == "gitlab" {
			return MRFocusKey(f.ChangeNumber, f.RemoteBaseProject, f.RemoteHost)
		}
		// github or empty forge (legacy ChangeNumber without Forge) → pr:…
		return PRFocusKey(f.ChangeNumber, f.RemoteBaseProject, f.RemoteHost)
	}
	return fmt.Sprintf("range:%s..%s", f.BaseSHA, f.HeadSHA)
}

// PRFocusKey is the GitHub PR identity used for daemon session keys and
// comment FocusKey stamping. URL-qualified reviews include owner/repo (and
// non-github.com host) so same-number PRs do not collide (#870).
// Bare numbers (empty project) keep the legacy "pr:N" form so existing
// checkout-scoped sessions continue to match.
func PRFocusKey(number int, project, host string) string {
	if project == "" {
		return fmt.Sprintf("pr:%d", number)
	}
	if host != "" && !strings.EqualFold(host, "github.com") {
		return fmt.Sprintf("pr:%s/%s#%d", host, project, number)
	}
	return fmt.Sprintf("pr:%s#%d", project, number)
}

// MRFocusKey is the GitLab MR identity used for daemon session keys and
// comment FocusKey stamping. Mirrors PRFocusKey: bare IIDs stay "mr:N";
// URL-qualified reviews include project (and non-gitlab.com host).
func MRFocusKey(number int, project, host string) string {
	if project == "" {
		return fmt.Sprintf("mr:%d", number)
	}
	if host != "" && !strings.EqualFold(host, "gitlab.com") {
		return fmt.Sprintf("mr:%s/%s#%d", host, project, number)
	}
	return fmt.Sprintf("mr:%s#%d", project, number)
}

// visibleInFocus reports whether c should be shown in the given focus.
// Comments belong to the *view* they were authored in, identified by
// FocusKey. Within a range focus, the layer/full-stack DiffScope filter
// also applies. Pure function — no I/O, no locks.
func visibleInFocus(c Comment, f Focus) bool {
	return visibleInFocusKey(c, focusKeyFor(f), f)
}

// visibleInFocusKey is visibleInFocus with a precomputed focus key. Use it in
// per-comment loops: focusKeyFor allocates (Sprintf) on every call, so
// calling visibleInFocus per comment pays one allocation per comment.
// Hoisting the key out of the loop makes the scan allocation-free.
func visibleInFocusKey(c Comment, key string, f Focus) bool {
	if c.FocusKey != key {
		return false
	}
	if f.Kind == FocusRange {
		return c.DiffScope == string(f.DiffScope)
	}
	return c.DiffScope == ""
}

// ScopeFromFocus returns the scope for comments written against f from
// outside the daemon (crit comment, pull, push, hosted merge), stamped with
// diffScope. It copies every field focusKeyFor reads, so the comments get
// the same focus key as the daemon's view of f.
func ScopeFromFocus(f Focus, diffScope string) InheritedScope {
	return InheritedScope{
		HeadSHA:           f.HeadSHA,
		BaseSHA:           f.BaseSHA,
		Forge:             f.Forge,
		ChangeNumber:      f.ChangeNumber,
		DiffScope:         diffScope,
		RemoteBaseProject: f.RemoteBaseProject,
		RemoteHost:        f.RemoteHost,
	}
}

// AsFocus returns a synthetic Focus that produces the same stamping as this scope.
func (s InheritedScope) AsFocus() Focus {
	if s.DiffScope == "" {
		return Focus{Kind: FocusWorkingTree}
	}
	return Focus{
		Kind:              FocusRange,
		HeadSHA:           s.HeadSHA,
		BaseSHA:           s.BaseSHA,
		Forge:             s.Forge,
		ChangeNumber:      s.ChangeNumber,
		DiffScope:         DiffScope(s.DiffScope),
		RemoteBaseProject: s.RemoteBaseProject,
		RemoteHost:        s.RemoteHost,
	}
}

// stampWithFocus copies focus-derived metadata onto a freshly authored Comment.
// No-op when Focus.Kind != FocusRange, preserving working-tree behavior.
func StampWithFocus(c Comment, f Focus) Comment {
	c.FocusKey = focusKeyFor(f)
	if f.Kind == FocusRange {
		c.HeadSHA = f.HeadSHA
		c.DiffScope = string(f.DiffScope)
	}
	return c
}

// countVisibleComments returns the count of comments visible in the given focus.
func countVisibleComments(comments []Comment, f Focus) int {
	key := focusKeyFor(f)
	n := 0
	for _, c := range comments {
		if visibleInFocusKey(c, key, f) {
			n++
		}
	}
	return n
}

// SetFocus atomically swaps the session's Focus and rebuilds the file list.
// On any failure during rebuild or persistence, the previous Focus + Files
// are restored in memory; disk state remains consistent because the only
// disk write between snapshot and rollback is persistActiveDiffScope, and
// rollback runs only when that write fails (saveCritJSONToDisk uses atomic rename,
// so it's all-or-nothing — no torn ActiveDiffScope on disk).
//
// Caller is responsible for validating the request shape upstream;
// SetFocus owns SHA validation (via ensureSHAFetched), OID canonicalization
// of BaseSHA/HeadSHA/DefaultSHA, and persistence.
func (s *Session) SetFocus(f Focus) error {
	return s.setFocus(f, false)
}

// SetFocusCarryForward updates the session's focus like SetFocus and, when
// moving from one plain range focus to another, carries the previous range's
// comments onto the new range and re-anchors them against the new head.
func (s *Session) SetFocusCarryForward(f Focus) error {
	return s.setFocus(f, true)
}

func (s *Session) setFocus(f Focus, carryForward bool) error {
	if f.Kind == FocusRange &&
		f.DiffScope == DiffScopeFullStack &&
		f.DefaultSHA == "" {
		return fmt.Errorf("full-stack scope requires a resolvable default branch tip")
	}

	s.mu.RLock()
	repoRoot := s.RepoRoot
	vc := s.VCS
	remoteFiles := s.RemoteFiles
	s.mu.RUnlock()

	if err := validateFocusSHAs(f, vc, repoRoot, remoteFiles); err != nil {
		return err
	}
	if err := canonicalizeFocusSHAs(&f, vc, repoRoot, remoteFiles); err != nil {
		return err
	}

	// Hold writeMu across the rest of SetFocus to serialize with the
	// debounce-timer callback in scheduleWrite. Without this, a timer that
	// fires after our flush below — but before
	// persistActiveDiffScope — would race the swap: it would snapshot the
	// new Focus's (empty) Files alongside the OLD ActiveDiffScope on disk,
	// producing a torn intermediate state where comments authored under
	// the new view appear with the old scope label. The timer callback
	// also takes writeMu, so blocking it here is sufficient.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	// Cancel any pending debounce timer outright. The flush below writes
	// in-memory state synchronously, so a deferred fire would write nothing
	// new — but stopping it removes the chance that it sneaks in between
	// our two locked critical sections (the swap and persistActiveDiffScope).
	s.mu.Lock()
	if s.writeTimer != nil {
		s.writeTimer.Stop()
	}
	s.mu.Unlock()

	// Flush any pending debounced write BEFORE we replace s.Files.
	// Without this, recent in-memory comments (authored within the last
	// 200ms) live only in s.Files and would be lost when buildFilesForFocus
	// returns a fresh slice with empty Comments. writeFilesErr is idempotent
	// when there's nothing pending. When the flush fails, stop here: the
	// swap would drop the comments that did not reach disk.
	if err := s.writeFilesErr(); err != nil {
		// Retry later, so the unsaved comments do not wait for the next edit.
		s.mu.Lock()
		s.scheduleWrite()
		s.mu.Unlock()
		return fmt.Errorf("saving comments before changing focus: %w", err)
	}

	// Snapshot for rollback.
	s.mu.Lock()
	oldFocus := s.Focus
	oldFiles := s.Files
	oldBaseRef := s.BaseRef
	s.mu.Unlock()

	newFiles, newBaseRef, err := s.buildFilesForFocus(f, vc, repoRoot)
	if err != nil {
		return fmt.Errorf("rebuilding file list for focus: %w", err)
	}

	s.mu.Lock()
	s.Focus = f
	s.Files = newFiles
	s.BaseRef = newBaseRef
	// Stash the previous range focus when transitioning OUT of range mode so
	// the working-tree view can offer a "Resume PR #N" affordance.
	if oldFocus.Kind == FocusRange && f.Kind != FocusRange {
		stash := oldFocus
		s.LastRangeFocus = &stash
	}
	s.mu.Unlock()

	// Switching to a *different* PR drops the old PR's cached metadata.
	dropStaleCacheOnPRSwitch(oldFocus, f)

	// Re-load on-disk comments into the freshly built in-memory file list.
	// buildFilesForFocus / buildFilesForWorkingTree both produce empty
	// Comments slices, so without this step the next scheduleWrite would
	// silently overwrite the disk state (including any re-anchor work
	// done above). loadCritJSONLocked walks s.Files and restores matching
	// paths' comments. We use the *Locked variant because we hold s.mu —
	// the public loadCritJSON enforces a pre-SetSession-only guard that
	// would silently no-op this runtime reload.
	s.mu.Lock()
	s.loadCritJSONLocked()
	s.mu.Unlock()

	if err := s.persistActiveDiffScope(string(f.DiffScope)); err != nil {
		// Roll back in-memory state. The flush at the top of
		// SetFocus persisted the pre-swap state to disk; loadCritJSON only
		// reads, and persistActiveDiffScope failed before mutating the file —
		// so disk still reflects the old focus and rollback is complete.
		// (If persistActiveDiffScope ever grows a partial-write failure mode,
		// disk could lag in-memory by exactly one ActiveDiffScope field. That
		// remains acceptable: the next successful focus change rewrites it,
		// and ActiveDiffScope is metadata, not user content.)
		s.mu.Lock()
		s.Focus = oldFocus
		s.Files = oldFiles
		s.BaseRef = oldBaseRef
		s.mu.Unlock()
		return fmt.Errorf("persisting active diff scope: %w", err)
	}

	if carryForward && !remoteFiles && s.carryForwardRangeFrom(oldFocus, f, vc, repoRoot) {
		if err := s.syncWriteFilesLocked(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: persisting carried-forward comments: %v\n", err)
		}
	} else {
		s.mu.Lock()
		s.scheduleWrite()
		s.mu.Unlock()
	}

	// Snapshot under the lock so the SSE payload reflects the same state the
	// frontend would see on a fresh /api/session fetch — without this, the
	// Resume PR pill never appears after a range -> working_tree switch
	// because session.last_range_focus on the client stays at its initial
	// (typically undefined) value.
	s.mu.RLock()
	lastRange := s.LastRangeFocus
	s.mu.RUnlock()
	payload, _ := json.Marshal(map[string]any{
		"focus":            f,
		"last_range_focus": lastRange,
	})
	s.notify(SSEEvent{Type: "focus-changed", Content: string(payload)})
	return nil
}

// FollowRangeHead moves a range focus whose head was given as a ref (HEAD,
// a branch) to the commit that ref points at now. The daemon calls it when
// the agent starts a new round: without it, a review started with
// `--range base..HEAD` keeps showing the commit HEAD was at when the daemon
// started, round after round. The comments made at the old head are
// carried forward. The result is saved before returning, because the round
// that follows clears the in-memory comments and reloads them from disk.
// It reports the old and new head when the focus moved.
func (s *Session) FollowRangeHead() (oldHead, newHead string, err error) {
	s.mu.RLock()
	f := s.Focus
	vc := s.VCS
	repoRoot := s.RepoRoot
	remoteFiles := s.RemoteFiles
	s.mu.RUnlock()
	if f.Kind != FocusRange || f.ChangeNumber > 0 || f.HeadRef == "" || remoteFiles || vc == nil {
		return "", "", nil
	}
	head, err := vcs.ResolveCommitOID(vc, f.HeadRef, repoRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolving range head %q: %w", f.HeadRef, err)
	}
	if head == f.HeadSHA {
		return "", "", nil
	}
	oldHead = f.HeadSHA
	f.HeadSHA = head
	// Keep a label the picker set (a branch name); refresh a "base..head" one.
	if f.Label == "" || f.Label == shortRangeLabel(f.BaseSHA, oldHead) {
		f.Label = shortRangeLabel(f.BaseSHA, head)
	}
	if err := s.SetFocus(f); err != nil {
		return "", "", err
	}
	s.mu.RLock()
	f = s.Focus
	s.mu.RUnlock()
	s.carryForwardRangeComments(f, vc, repoRoot)
	if err := s.SyncWriteFiles(); err != nil {
		return "", "", fmt.Errorf("saving comments after moving range head: %w", err)
	}
	return oldHead, head, nil
}

// WithHeadRefAtTip marks a range picked in the UI as following HEAD when it
// ends at the commit HEAD is on: the stack picker's current layer, or the
// "Resume" pill back to it. The picker sends commits only, so without this
// a review switched to the branch tip stays on that commit once the agent
// commits on top, and its comments stay behind (#1148). A range ending
// anywhere else stays pinned, as do PR/MR ranges and ranges that already
// name a ref. Returns f unchanged when HEAD can't be resolved.
func (s *Session) WithHeadRefAtTip(f Focus) Focus {
	if f.Kind != FocusRange || f.ChangeNumber > 0 || f.HeadRef != "" || f.HeadSHA == "" {
		return f
	}
	s.mu.RLock()
	vc := s.VCS
	repoRoot := s.RepoRoot
	remoteFiles := s.RemoteFiles
	s.mu.RUnlock()
	if vc == nil || remoteFiles {
		return f
	}
	head, err := vcs.ResolveCommitOID(vc, "HEAD", repoRoot)
	if err != nil {
		return f
	}
	picked, err := vcs.ResolveCommitOID(vc, f.HeadSHA, repoRoot)
	if err != nil || picked != head {
		return f
	}
	f.HeadRef = "HEAD"
	return f
}

// shortRangeLabel is the "base..head" label of a range focus, with 7-character
// SHAs, as --range sets it.
func shortRangeLabel(base, head string) string {
	return fmt.Sprintf("%.7s..%.7s", base, head)
}

// carryForwardRangeComments re-keys comments made at an older head of the
// same range so they stay visible in focus f, the focus the session just
// moved to. A range focus without a PR/MR number keys comments by
// "range:<base>..<head>", so when the branch gains commits and the review
// moves to the new head, the comments of earlier rounds no longer match it
// and disappear (#1148). A comment is carried forward when its key has f's
// base and its head is an ancestor of f's head. Line comments are re-anchored
// from the old head's content to the new head's, as the round carry-forward
// does, and marked Drifted when their anchor is gone. Comments of other
// ranges (another base, or a head that is not an ancestor) keep their key.
//
// SetFocus does not call it: switching views in the stack picker keeps each
// view's comments to itself, since a branch stacked on top also descends
// from the older head. Only a caller that moves the review along the same
// branch between rounds carries comments forward. Call it after SetFocus(f).
func (s *Session) carryForwardRangeComments(f Focus, v vcs.VCS, repoRoot string) {
	if f.Kind != FocusRange || f.ChangeNumber > 0 || v == nil || f.BaseSHA == "" || f.HeadSHA == "" {
		return
	}
	cf := rangeCarryForward{prefix: "range:" + f.BaseSHA + "..", newKey: focusKeyFor(f)}
	need := s.collectOlderRangeHeads(&cf)
	if len(cf.heads) == 0 {
		return
	}
	// Only heads the new head descends from: the same branch, moved forward.
	for h := range cf.heads {
		mb, err := v.MergeBaseOf(h, f.HeadSHA, repoRoot)
		cf.heads[h] = err == nil && strings.TrimSpace(mb) == h
	}
	// Read the contents outside the lock: git I/O.
	contents := s.readRangeContents(f, cf, need)
	s.applyRangeCarryForward(cf, f.HeadSHA, contents)
}

// carryForwardRangeFrom re-keys and re-anchors comments from plain range focus
// from onto plain range focus to when explicitly requested (e.g. moving a
// range review onto a rebased branch where BaseSHA changed and the old head is
// no longer an ancestor of the new head). It also follows files renamed across
// the rebase so threads move onto the new path. Returns true if comments were
// evaluated for carry-forward.
func (s *Session) carryForwardRangeFrom(from, to Focus, v vcs.VCS, repoRoot string) bool {
	if from.Kind != FocusRange || from.ChangeNumber > 0 ||
		to.Kind != FocusRange || to.ChangeNumber > 0 ||
		v == nil || from.BaseSHA == "" || from.HeadSHA == "" || to.BaseSHA == "" || to.HeadSHA == "" {
		return false
	}
	if focusKeyFor(from) == focusKeyFor(to) {
		return false
	}
	cf := rangeCarryForward{prefix: "range:" + from.BaseSHA + "..", newKey: focusKeyFor(to)}
	need := s.collectOlderRangeHeads(&cf)
	if len(cf.heads) == 0 {
		return false
	}
	anyCarried := false
	for h := range cf.heads {
		if h == from.HeadSHA {
			cf.heads[h] = true
			anyCarried = true
			continue
		}
		mb, err := v.MergeBaseOf(h, from.HeadSHA, repoRoot)
		match := err == nil && strings.TrimSpace(mb) == h
		cf.heads[h] = match
		if match {
			anyCarried = true
		}
	}
	if !anyCarried {
		return false
	}
	if from.HeadSHA != to.HeadSHA {
		s.relocateRebasedRangeRenames(from.HeadSHA, to.HeadSHA, v, repoRoot, &cf, need)
	}
	contents := s.readRangeContents(to, cf, need)
	s.applyRangeCarryForward(cf, to.HeadSHA, contents)
	return true
}

// relocateRebasedRangeRenames detects renames between oldHead and newHead and
// moves carried comments from orphaned old-path FileEntries onto the live
// new-path FileEntry so re-anchoring resolves oldHead:oldPath -> newHead:newPath.
func (s *Session) relocateRebasedRangeRenames(oldHead, newHead string, v vcs.VCS, repoRoot string, cf *rangeCarryForward, need map[string]rangeFileNeed) {
	changes, err := v.ChangedFilesBetweenSHAs(oldHead, newHead, repoRoot)
	if err != nil {
		return
	}
	renamedTo := make(map[string]string)
	renamedFrom := make(map[string]string)
	for _, fc := range changes {
		if fc.OldPath != "" && fc.Path != "" && fc.OldPath != fc.Path {
			renamedTo[fc.OldPath] = fc.Path
			renamedFrom[fc.Path] = fc.OldPath
		}
	}
	if len(renamedTo) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	liveByPath := make(map[string]*FileEntry, len(s.Files))
	for _, fe := range s.Files {
		if !fe.Orphaned {
			liveByPath[fe.Path] = fe
		}
	}
	// Record oldPath for already-matched live entries too (e.g. if OldPath was empty).
	for path, oldP := range renamedFrom {
		if n, ok := need[path]; ok && n.oldPath == "" {
			n.oldPath = oldP
			need[path] = n
		}
	}
	drop := make(map[*FileEntry]bool)
	for _, fe := range s.Files {
		if !fe.Orphaned {
			continue
		}
		newPath, ok := renamedTo[fe.Path]
		if !ok {
			continue
		}
		target := liveByPath[newPath]
		if target == nil {
			continue
		}
		var kept []Comment
		movedAny := false
		for _, c := range fe.Comments {
			if h := cf.olderHead(c.FocusKey); h != "" && cf.heads[h] {
				target.Comments = append(target.Comments, c)
				s.trackDeletedComment(fe.Path, c.ID)
				n, exists := need[target.Path]
				if !exists {
					n = rangeFileNeed{oldPath: fe.Path, heads: map[string]bool{}}
				} else if n.oldPath == "" {
					n.oldPath = fe.Path
				}
				n.heads[h] = true
				need[target.Path] = n
				movedAny = true
			} else {
				kept = append(kept, c)
			}
		}
		if movedAny {
			if len(kept) == 0 {
				drop[fe] = true
			} else {
				fe.Comments = kept
			}
			delete(need, fe.Path)
		}
	}
	if len(drop) > 0 {
		filtered := make([]*FileEntry, 0, len(s.Files)-len(drop))
		for _, fe := range s.Files {
			if !drop[fe] {
				filtered = append(filtered, fe)
			}
		}
		s.Files = filtered
	}
}

// readRangeContents reads each file with carried comments at its older heads
// and at f's head.
func (s *Session) readRangeContents(f Focus, cf rangeCarryForward, need map[string]rangeFileNeed) map[string]map[string]rangeContents {
	contents := make(map[string]map[string]rangeContents, len(need))
	for path, n := range need {
		newData, newOK := s.readRangeFile(f, f.HeadSHA, path)
		for h := range n.heads {
			if !cf.heads[h] {
				continue
			}
			oldData, oldOK := s.readRangeFile(f, h, path)
			if !oldOK && n.oldPath != "" {
				oldData, oldOK = s.readRangeFile(f, h, n.oldPath)
			}
			if contents[path] == nil {
				contents[path] = map[string]rangeContents{}
			}
			contents[path][h] = rangeContents{string(oldData), string(newData), oldOK && newOK}
		}
	}
	return contents
}

// readRangeFile reads path at sha and reports whether it exists there.
// ReadFileAtSHA returns (nil, nil) for a path missing at sha, so a nil read
// counts as missing. An empty file reads as nil too, which is harmless here:
// it has no lines for a comment to be anchored to.
func (s *Session) readRangeFile(f Focus, sha, path string) ([]byte, bool) {
	data, err := s.readFileAtSHAForFocus(f, sha, path)
	return data, err == nil && data != nil
}

// rangeCarryForward is the state carryForwardRangeComments shares between steps.
type rangeCarryForward struct {
	prefix, newKey string
	heads          map[string]bool // older head -> the new head descends from it
}

// olderHead returns the head of key when key is the same range at another
// head, else "".
func (cf rangeCarryForward) olderHead(key string) string {
	if key == cf.newKey || !strings.HasPrefix(key, cf.prefix) {
		return ""
	}
	return strings.TrimPrefix(key, cf.prefix)
}

// rangeContents is one file at an older head and at the new head.
type rangeContents struct {
	oldContent, newContent string
	ok                     bool // both reads worked
}

type rangeFileNeed struct {
	oldPath string
	heads   map[string]bool
}

// collectOlderRangeHeads fills cf.heads with the older heads of the range that
// comments were made at, and returns, per file, the heads its comments have.
func (s *Session) collectOlderRangeHeads(cf *rangeCarryForward) map[string]rangeFileNeed {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cf.heads = map[string]bool{}
	need := map[string]rangeFileNeed{}
	for _, fe := range s.Files {
		for _, c := range fe.Comments {
			h := cf.olderHead(c.FocusKey)
			if h == "" {
				continue
			}
			n, ok := need[fe.Path]
			if !ok {
				n = rangeFileNeed{oldPath: fe.OldPath, heads: map[string]bool{}}
				need[fe.Path] = n
			}
			n.heads[h] = true
			cf.heads[h] = true
		}
	}
	for _, c := range s.reviewComments {
		if h := cf.olderHead(c.FocusKey); h != "" {
			cf.heads[h] = true
		}
	}
	return need
}

// applyRangeCarryForward moves the comments of the older heads the new head
// descends from onto newHead.
func (s *Session) applyRangeCarryForward(cf rangeCarryForward, newHead string, contents map[string]map[string]rangeContents) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, fe := range s.Files {
		for h, r := range contents[fe.Path] {
			key := cf.prefix + h
			var idx []int
			var group []Comment
			for i, c := range fe.Comments {
				if c.FocusKey == key {
					idx = append(idx, i)
					group = append(group, c)
				}
			}
			if r.ok {
				group, _ = remapCommentsToContent(group, r.oldContent, r.newContent)
			}
			for j, i := range idx {
				c := group[j]
				if !r.ok && c.Scope != "file" && c.Side != "old" && c.StartLine > 0 {
					// The file is missing at one of the heads: its lines can't be followed.
					c.Drifted = true
				}
				c.FocusKey, c.HeadSHA = cf.newKey, newHead
				fe.Comments[i] = c
			}
		}
	}
	for i, c := range s.reviewComments {
		if h := cf.olderHead(c.FocusKey); h != "" && cf.heads[h] {
			s.reviewComments[i].FocusKey, s.reviewComments[i].HeadSHA = cf.newKey, newHead
		}
	}
	// Schedule the save before releasing the lock: once pendingWrite is set,
	// the external-change merge won't load the old keys back from disk.
	s.scheduleWrite()
}

// validateFocusSHAs runs ensureSHAFetched for each SHA needed by the focus.
// No-op for working-tree focus, and also when remoteFiles is set: in --remote
// mode file content reads go through the GitHub API, so the local-fetch step
// is unnecessary side effects (reflog churn, fork creds).
func validateFocusSHAs(f Focus, v vcs.VCS, repoRoot string, remoteFiles bool) error {
	if f.Kind != FocusRange || remoteFiles {
		return nil
	}
	if err := vcs.EnsureSHAFetched(v, f.BaseSHA, repoRoot, ""); err != nil {
		return err
	}
	if err := vcs.EnsureSHAFetched(v, f.HeadSHA, repoRoot, f.ForkURL); err != nil {
		return err
	}
	if f.DiffScope == DiffScopeFullStack && f.DefaultSHA != "" {
		if err := vcs.EnsureSHAFetched(v, f.DefaultSHA, repoRoot, ""); err != nil {
			return err
		}
	}
	return nil
}

// canonicalizeFocusSHAs rewrites BaseSHA/HeadSHA/DefaultSHA to full commit
// OIDs. Branch names and abbreviated SHAs pass validateFocusSHAs
// (EnsureSHAFetched checks presence via HasObject); this function then
// resolves them to full OIDs so focusKeyFor stays stable across stack
// navigation that re-enters with resolved OIDs.
// No-op for working-tree focus, remote mode, or missing VCS/repo.
func canonicalizeFocusSHAs(f *Focus, v vcs.VCS, repoRoot string, remoteFiles bool) error {
	if f == nil || f.Kind != FocusRange || remoteFiles || v == nil || repoRoot == "" {
		return nil
	}
	base, err := vcs.ResolveCommitOID(v, f.BaseSHA, repoRoot)
	if err != nil {
		return fmt.Errorf("canonicalizing base %q: %w", f.BaseSHA, err)
	}
	head, err := vcs.ResolveCommitOID(v, f.HeadSHA, repoRoot)
	if err != nil {
		return fmt.Errorf("canonicalizing head %q: %w", f.HeadSHA, err)
	}
	f.BaseSHA = base
	f.HeadSHA = head
	if f.DefaultSHA != "" {
		def, err := vcs.ResolveCommitOID(v, f.DefaultSHA, repoRoot)
		if err != nil {
			return fmt.Errorf("canonicalizing default %q: %w", f.DefaultSHA, err)
		}
		f.DefaultSHA = def
	}
	return nil
}

// dropStaleCacheOnPRSwitch invalidates the previous PR's cached metadata
// whenever SetFocus moves between two distinct, non-zero PR numbers. The next
// time the user comes back to the old GitHub change we want fresh state in case
// the PR was retitled, force-pushed, or the description changed.
func dropStaleCacheOnPRSwitch(oldFocus, newFocus Focus) {
	if oldFocus.Forge != "github" || newFocus.Forge != "github" || oldFocus.ChangeNumber == 0 || newFocus.ChangeNumber == 0 {
		return
	}
	if oldFocus.ChangeNumber == newFocus.ChangeNumber &&
		oldFocus.RemoteBaseProject == newFocus.RemoteBaseProject &&
		oldFocus.RemoteHost == newFocus.RemoteHost {
		return
	}
	if InvalidatePRCache != nil {
		InvalidatePRCache(oldFocus.ChangeNumber, oldFocus.RemoteBaseProject, oldFocus.RemoteHost)
	}
}

// persistActiveDiffScope updates CritJSON.ActiveDiffScope on disk via
// saveCritJSONToDisk. Always called on focus change — including when scope is empty
// (working-tree), so a stale "layer" doesn't linger from a previous range
// session and confuse the push gate.
func (s *Session) persistActiveDiffScope(scope string) error {
	critPath := s.critJSONPath()
	if critPath == "" {
		return nil
	}
	return WithReviewWriteLock(critPath, func() error {
		cj, err := readCritJSONFromDisk(critPath)
		if err != nil {
			// File may not exist yet — fall through and create one with just the scope.
			cj = CritJSON{Files: map[string]CritJSONFile{}}
		}
		cj.ActiveDiffScope = scope
		return saveCritJSONToDisk(critPath, cj)
	})
}

// readFileAtSHA returns file content at the given SHA. When RemoteFiles is
// set and we're in a range focus with a parseable PR URL, it goes through
// the GitHub API (gh api repos/.../contents/?ref=<sha>); otherwise it falls
// through to local git. Result is memoized in s.remoteFileCache for the
// remote path; the local path is fast enough already.
func (s *Session) readFileAtSHA(sha, path string) ([]byte, error) { //nolint:unparam // production callers use readFileAtSHAForFocus; retained as the current-focus convenience and test seam
	return s.readFileAtSHAForFocus(s.Focus, sha, path)
}

func (s *Session) readFileAtSHAForFocus(focus Focus, sha, path string) ([]byte, error) {
	if s.RemoteFiles && focus.Kind == FocusRange && (focus.PRURL != "" || focus.MRURL != "") {
		return s.readFileAtSHARemote(focus, sha, path)
	}
	return s.VCS.ReadFileAtSHA(sha, path, s.RepoRoot)
}

// readFileAtSHARemote fetches file content via `gh api`. Falls back to the
// local VCS read when the PR URL is unparseable — the caller still gets a
// best-effort result rather than a hard failure.
func (s *Session) readFileAtSHARemote(focus Focus, sha, path string) ([]byte, error) {
	cacheKey := sha + "\x00" + path
	cache := s.ensureRemoteFileCache()
	if v, ok := cache.Get(cacheKey); ok {
		return v, nil
	}
	if focus.MRURL != "" && FetchMRFileContent != nil {
		data, err := FetchMRFileContent(focus, sha, path)
		if err != nil {
			return nil, err
		}
		cache.Put(cacheKey, data)
		return data, nil
	}
	owner, name, ok := parseRepoFromPRURL(focus.PRURL)
	if !ok {
		// Unparseable PRURL is rare (we built the Focus from a gh API call)
		// but keep going — local git is still a valid path.
		return s.VCS.ReadFileAtSHA(sha, path, s.RepoRoot)
	}
	data, err := fetchPRFileContent(owner, name, sha, path)
	if err != nil {
		return nil, err
	}
	cache.Put(cacheKey, data)
	return data, nil
}

// ensureRemoteFileCache returns s.remoteFileCache, lazy-initialising it under
// s.mu so concurrent readers (e.g. parallel buildFilesForFocus paths) don't
// race on first allocation. Subsequent calls take a single RLock.
func (s *Session) ensureRemoteFileCache() *bytesLRU {
	s.mu.RLock()
	c := s.remoteFileCache
	s.mu.RUnlock()
	if c != nil {
		return c
	}
	s.mu.Lock()
	if s.remoteFileCache == nil {
		s.remoteFileCache = newBytesLRU(remoteFileCacheCap)
	}
	c = s.remoteFileCache
	s.mu.Unlock()
	return c
}

// buildFilesForFocus returns a fresh []*FileEntry and BaseRef value for the
// given focus. Working-tree focus rebuilds from the VCS so toggling between
// modes shows the right file list. Range focus reads files via
// s.readFileAtSHAForFocus. GitLab layer reviews can also load file lists and
// hunks from the MR Diffs API, allowing cross-project reviews without fetching
// either side into the local checkout.
func (s *Session) buildFilesForFocus(f Focus, v vcs.VCS, repoRoot string) ([]*FileEntry, string, error) { //nolint:gocyclo // remote/local change sources converge in one file-entry construction loop
	if f.Kind != FocusRange {
		return s.buildFilesForWorkingTree(v, repoRoot)
	}
	if v == nil {
		return nil, "", fmt.Errorf("range focus requires a VCS")
	}
	var changes []vcs.FileChange
	remoteHunks := make(map[string][]vcs.DiffHunk)
	if s.RemoteFiles && f.MRURL != "" && f.DiffScope == DiffScopeLayer && FetchMRDiffs != nil {
		remoteChanges, err := FetchMRDiffs(f)
		if err != nil {
			return nil, "", err
		}
		changes = make([]vcs.FileChange, 0, len(remoteChanges))
		for _, change := range remoteChanges {
			changes = append(changes, change.FileChange)
			remoteHunks[change.Path] = change.Hunks
		}
	} else {
		var err error
		changes, err = v.ChangedFilesBetweenSHAs(f.DiffBaseSHA(), f.HeadSHA, repoRoot)
		if err != nil {
			return nil, "", err
		}
	}
	s.mu.RLock()
	ignorePatterns := s.IgnorePatterns
	s.mu.RUnlock()
	changes = filterBinary(config.FilterIgnored(changes, ignorePatterns))
	var numstats map[string]vcs.NumstatEntry
	if len(changes) > lazyFileThreshold {
		// Between-SHA only — never fall back to working-tree numstat, which
		// contaminates sidebar +/- when the tree is dirty or --remote.
		var nsErr error
		numstats, nsErr = v.DiffNumstatBetweenSHAs(f.DiffBaseSHA(), f.HeadSHA, repoRoot)
		if nsErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: numstat failed: %v\n", nsErr)
		}
	}
	out := make([]*FileEntry, 0, len(changes))
	for i, fc := range changes {
		fe := &FileEntry{
			Path:     fc.Path,
			OldPath:  fc.OldPath,
			AbsPath:  filepath.Join(repoRoot, fc.Path),
			Status:   fc.Status,
			FileType: detectFileType(s.languages, fc.Path),
			Comments: []Comment{},
		}
		// Same eager/lazy split as NewGitSession: range focus is how --pr
		// rebuilds the file list, so large doc PRs must not load every file.
		if len(changes) > lazyFileThreshold && i >= lazyFileThreshold {
			populateLazyFile(fe, fc, numstats, false)
			out = append(out, fe)
			continue
		}
		if fc.Status != "deleted" {
			data, readErr := s.readFileAtSHAForFocus(f, f.HeadSHA, fc.Path)
			if readErr != nil {
				return nil, "", fmt.Errorf("read %s at %s: %w", fc.Path, f.HeadSHA, readErr)
			}
			fe.Content = string(data)
			fe.FileHash = fileHash(data)
		}
		if hunks, ok := remoteHunks[fc.Path]; ok {
			fe.DiffHunks = hunks
		} else if fc.Status != "added" && fc.Status != "untracked" {
			hunks, _ := v.FileDiffBetweenSHAs(fc.Path, fc.OldPath, f.DiffBaseSHA(), f.HeadSHA, repoRoot, false)
			fe.DiffHunks = hunks
		} else {
			fe.DiffHunks = vcs.FileDiffUnifiedNewFile(fe.Content)
		}
		out = append(out, fe)
	}
	return out, f.DiffBaseSHA(), nil
}

// buildFilesForWorkingTree rebuilds the file list from the VCS for the
// working-tree focus. Mirrors the eager-load loop in NewGitSession but
// does not mutate session state directly.
func (s *Session) buildFilesForWorkingTree(v vcs.VCS, repoRoot string) ([]*FileEntry, string, error) {
	if v == nil {
		// No VCS — keep current file list (file mode).
		s.mu.RLock()
		files := s.Files
		baseRef := s.BaseRef
		s.mu.RUnlock()
		return files, baseRef, nil
	}
	s.mu.RLock()
	ignorePatterns := s.IgnorePatterns
	s.mu.RUnlock()
	baseRef, err := s.baseRefForWorkingTreeDiscovery(v)
	if err != nil {
		return nil, "", err
	}
	changes, err := changedFilesForSession(v, baseRef, repoRoot)
	if err != nil {
		return nil, "", err
	}
	changes = config.FilterIgnored(changes, ignorePatterns)
	changes = filterBinary(changes)
	var numstats map[string]vcs.NumstatEntry
	if len(changes) > lazyFileThreshold && baseRef != "" {
		var nsErr error
		numstats, nsErr = v.DiffNumstat(baseRef, repoRoot)
		if nsErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: numstat failed: %v\n", nsErr)
		}
	}
	out := make([]*FileEntry, 0, len(changes))
	for i, fc := range changes {
		fe := &FileEntry{
			Path:     fc.Path,
			OldPath:  fc.OldPath,
			AbsPath:  filepath.Join(repoRoot, fc.Path),
			Status:   fc.Status,
			FileType: detectFileType(s.languages, fc.Path),
			Comments: []Comment{},
		}
		if len(changes) > lazyFileThreshold && i >= lazyFileThreshold {
			populateLazyFile(fe, fc, numstats, true)
			out = append(out, fe)
			continue
		}
		if !populateEagerFile(fe, fc, baseRef, repoRoot, v) {
			continue
		}
		out = append(out, fe)
	}
	return out, baseRef, nil
}

// scopeCache caches the result of availableScopes to avoid running multiple
// git commands on every /api/session request. The cache has a short TTL (2s)
// so scope changes are picked up quickly.
var (
	scopeCacheMu      sync.Mutex
	scopeCacheBaseRef string
	scopeCacheResult  []string
	scopeCacheExpiry  time.Time
)

const scopeCacheTTL = 2 * time.Second

func seedAvailableScopes(baseRef string, scopes []string) {
	scopeCacheMu.Lock()
	defer scopeCacheMu.Unlock()

	scopeCacheBaseRef = baseRef
	scopeCacheResult = append([]string(nil), scopes...)
	scopeCacheExpiry = time.Now().Add(scopeCacheTTL)
}

// cachedAvailableScopes returns availableScopes results, using a 2-second cache
// to avoid running VCS commands on every /api/session poll.
func cachedAvailableScopes(baseRef string, v vcs.VCS) []string {
	scopeCacheMu.Lock()
	defer scopeCacheMu.Unlock()

	now := time.Now()
	if now.Before(scopeCacheExpiry) && scopeCacheBaseRef == baseRef {
		result := make([]string, len(scopeCacheResult))
		copy(result, scopeCacheResult)
		return result
	}

	scopes := availableScopes(baseRef, v)
	scopeCacheBaseRef = baseRef
	scopeCacheResult = scopes
	scopeCacheExpiry = now.Add(scopeCacheTTL)

	result := make([]string, len(scopes))
	copy(result, scopes)
	return result
}

// availableScopes returns the list of scopes that have files.
// Only includes a scope if the VCS reports changes for it.
func availableScopes(baseRef string, v vcs.VCS) []string {
	scopes := []string{"all"}
	if v == nil {
		return scopes
	}
	if baseRef != "" {
		if files, err := v.ChangedFilesScoped("branch", baseRef); err == nil && len(files) > 0 {
			scopes = append(scopes, "branch")
		}
	}
	if v.HasStagingArea() {
		if files, err := v.ChangedFilesScoped("staged", baseRef); err == nil && len(files) > 0 {
			scopes = append(scopes, "staged")
		}
		if files, err := v.ChangedFilesScoped("unstaged", baseRef); err == nil && len(files) > 0 {
			scopes = append(scopes, "unstaged")
		}
	}
	return scopes
}

const virtualWorkingTreeCommitSHA = "__crit_virtual_working_tree__"

// hasWorkingTreeChanges reports whether there are uncommitted local changes.
// Uses the repo-root-aware in-dir helper so tests and multi-repo daemon usage
// do not accidentally inspect the process CWD.
func hasWorkingTreeChanges(v vcs.VCS, repoRoot string) bool {
	if v == nil {
		return false
	}
	files, err := v.ChangedFilesOnDefaultInDir(repoRoot)
	return err == nil && len(files) > 0
}

// GetCommits returns the list of commits between the base ref and the focus's
// upper bound. In working-tree mode the upper bound is the VCS's HEAD; in range
// mode it's Focus.HeadSHA so the dropdown doesn't list commits past the focus.
// Returns nil for non-VCS sessions or when no base ref is set.
func (s *Session) GetCommits() []CommitInfo {
	s.mu.RLock()
	if s.Mode != "git" || s.BaseRef == "" || s.VCS == nil {
		s.mu.RUnlock()
		return nil
	}
	baseRef, repoRoot, vc := s.BaseRef, s.RepoRoot, s.VCS
	focus := s.Focus
	headRef := ""
	if focus.Kind == FocusRange && focus.HeadSHA != "" {
		headRef = focus.HeadSHA
	}
	s.mu.RUnlock()
	commits, err := vc.CommitLog(baseRef, headRef, repoRoot)
	if err != nil {
		return nil
	}
	if focus.Kind == FocusWorkingTree && hasWorkingTreeChanges(vc, repoRoot) {
		commits = append([]CommitInfo{{
			SHA:      virtualWorkingTreeCommitSHA,
			ShortSHA: "WT",
			Message:  "Working changes",
			Virtual:  true,
		}}, commits...)
	}
	return commits
}

// scopedSessionSnapshot holds session state read under lock for scoped queries.
type scopedSessionSnapshot struct {
	vc               vcs.VCS
	baseRef          string
	baseBranchName   string
	repoRoot         string
	mode             string
	branch           string
	reviewRound      int
	ignorePatterns   []string
	languages        config.LanguageRules
	commentCounts    map[string]int
	unresolvedCounts map[string]int
	totalUnresolved  int
	lazyFiles        map[string]lazyStub
	reviewComments   []Comment
	focus            Focus
	lastRangeFocus   *Focus
	vcsName          string
	sessionKey       string
	story            *Story
	generatedRules   []vcs.GeneratedRule
	// commentedFiles lists files with comments visible in the current focus,
	// so scope "all" can keep them as orphaned rows when they drop out of
	// the diff (the same rows GetSessionInfo shows).
	commentedFiles []SessionFileInfo
	// removedFiles is the part of commentedFiles that has left the review
	// (the file is in no diff), so the working-tree scopes keep them as rows too.
	removedFiles []SessionFileInfo
}

func (s *Session) snapshotForScoped() scopedSessionSnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()

	commentCounts := make(map[string]int, len(s.Files))
	unresolvedCounts := make(map[string]int, len(s.Files))
	lazyFiles := make(map[string]lazyStub, len(s.Files))
	totalUnresolved := 0
	var commentedFiles, removedFiles []SessionFileInfo
	for _, f := range s.Files {
		commentCounts[f.Path] = countVisibleComments(f.Comments, s.Focus)
		for _, c := range f.Comments {
			if !c.Resolved {
				unresolvedCounts[f.Path]++
				totalUnresolved++
			}
		}
		if f.Lazy {
			lazyFiles[f.Path] = lazyStub{additions: f.LazyAdditions, deletions: f.LazyDeletions, hash: f.ListedHash}
		}
		if n := commentCounts[f.Path]; n > 0 {
			row := SessionFileInfo{
				Path:         f.Path,
				OldPath:      f.OldPath,
				Status:       f.Status,
				FileType:     f.FileType,
				Lang:         s.languages.Lang(f.Path),
				CommentCount: n,
				Orphaned:     true,
				Generated:    f.Generated,
			}
			commentedFiles = append(commentedFiles, row)
			if f.Orphaned {
				removedFiles = append(removedFiles, row)
			}
		}
	}
	rc := make([]Comment, 0, len(s.reviewComments))
	focusKey := focusKeyFor(s.Focus)
	for _, c := range s.reviewComments {
		if !c.Resolved {
			totalUnresolved++
		}
		if !visibleInFocusKey(c, focusKey, s.Focus) {
			continue
		}
		rc = append(rc, c)
	}
	var vcsName string
	if s.VCS != nil {
		vcsName = s.VCS.Name()
	}

	return scopedSessionSnapshot{
		vc:               s.VCS,
		baseRef:          s.BaseRef,
		baseBranchName:   s.BaseBranchName,
		repoRoot:         s.RepoRoot,
		mode:             s.Mode,
		branch:           s.Branch,
		reviewRound:      s.ReviewRound,
		ignorePatterns:   s.IgnorePatterns,
		languages:        s.languages,
		commentCounts:    commentCounts,
		unresolvedCounts: unresolvedCounts,
		totalUnresolved:  totalUnresolved,
		lazyFiles:        lazyFiles,
		reviewComments:   rc,
		focus:            s.Focus,
		lastRangeFocus:   s.LastRangeFocus,
		vcsName:          vcsName,
		sessionKey:       s.SessionKey,
		story:            s.story,
		generatedRules:   s.generatedRules,
		commentedFiles:   commentedFiles,
		removedFiles:     removedFiles,
	}
}

// addedFileRendersWhole reports whether a file that is "added" relative to the
// merge-base (committed on the branch, new vs base) should render as an entire
// new file for the given scope. A branch-added file already exists in HEAD, so
// the "staged"/"unstaged" scopes must show the real index/working-tree delta —
// not the whole file. Every other scope (branch/all/"") renders it whole.
func addedFileRendersWhole(scope string) bool {
	return scope != "staged" && scope != "unstaged"
}

// scopedHunksForCommit returns hunks when a commit (or commit range) pin is set.
// ok is false when commit is empty and the caller should use scope-based diffs.
func scopedHunksForCommit(fc vcs.FileChange, commit, repoRoot string, v vcs.VCS, ignoreWhitespace bool) (hunks []vcs.DiffHunk, ok bool) {
	if commit == "" {
		return nil, false
	}
	if commit == virtualWorkingTreeCommitSHA {
		h, err := v.FileDiffUnified(fc.Path, "HEAD", repoRoot, ignoreWhitespace)
		if err == nil {
			return h, true
		}
		return nil, true
	}
	if base, head, rangeOK := vcs.SplitCommitRange(commit); rangeOK {
		h, err := v.FileDiffBetweenSHAs(fc.Path, fc.OldPath, base, head, repoRoot, ignoreWhitespace)
		if err == nil {
			return h, true
		}
		return nil, true
	}
	h, err := v.FileDiffForCommit(fc.Path, commit, repoRoot, ignoreWhitespace)
	if err == nil {
		return h, true
	}
	return nil, true
}

func scopedHunks(fc vcs.FileChange, scope, commit, baseRef, repoRoot string, v vcs.VCS, ignoreWhitespace bool) []vcs.DiffHunk {
	if v == nil {
		return nil
	}
	if hunks, ok := scopedHunksForCommit(fc, commit, repoRoot, v, ignoreWhitespace); ok {
		return hunks
	}
	showWholeFile := fc.Status == "untracked"
	if fc.Status == "added" {
		showWholeFile = addedFileRendersWhole(scope)
	}
	if showWholeFile {
		absPath := filepath.Join(repoRoot, fc.Path)
		if data, err := os.ReadFile(absPath); err == nil {
			return vcs.FileDiffUnifiedNewFile(string(data))
		}
		return nil
	}
	// "all" is base vs working tree, the diff the cached session holds, so it
	// uses the same helper. VCS backends without staging (jj, Sapling) only
	// know "branch" in FileDiffScoped.
	if scope == "all" && fc.Status == "deleted" {
		return nil // as the cached session: no hunks, the UI shows a placeholder
	}
	if scope == "all" || (fc.Status == "renamed" && fc.OldPath != "" && (scope == "" || scope == "branch")) {
		h, err := diffHunksForFile(fc.Path, fc.OldPath, fc.Status, baseRef, repoRoot, ignoreWhitespace, v)
		if err == nil {
			return h
		}
		return nil
	}
	h, err := v.FileDiffScoped(fc.Path, scope, baseRef, repoRoot, ignoreWhitespace)
	if err == nil {
		return h
	}
	return nil
}

func changesForScopeSelection(v vcs.VCS, repoRoot, baseRef, scope, commit string) ([]vcs.FileChange, error) {
	if commit == virtualWorkingTreeCommitSHA {
		return v.ChangedFilesOnDefaultInDir(repoRoot)
	}
	if base, head, ok := vcs.SplitCommitRange(commit); ok {
		return v.ChangedFilesBetweenSHAs(base, head, repoRoot)
	}
	if commit != "" {
		return v.ChangedFilesForCommit(commit, repoRoot)
	}
	if scope == "all" {
		return changedFilesForSession(v, baseRef, repoRoot)
	}
	return v.ChangedFilesScoped(scope, baseRef)
}

func countHunkStats(hunks []vcs.DiffHunk) (additions, deletions int) {
	for _, h := range hunks {
		for _, l := range h.Lines {
			switch l.Type {
			case "add":
				additions++
			case "del":
				deletions++
			}
		}
	}
	return additions, deletions
}

// GetSessionInfoScoped returns session metadata filtered to a specific diff scope.
// When scope is "", in file/plan mode (scopes only apply to git), or under
// range focus, delegates to GetSessionInfo (the round snapshot).
// All other scopes (including "all") run fresh git queries to pick up work
// done after the round started. "all" also keeps commented files that left the
// diff as orphaned rows, as GetSessionInfo does. The other working-tree scopes
// (branch, staged, unstaged) keep only those that left the review entirely:
// such a file is in no diff, so no scope would otherwise show its comments.
// When commit is non-empty, files and diffs are scoped to that single commit.
func (s *Session) GetSessionInfoScoped(scope, commit string) SessionInfo {
	if commit == "" && (scope == "" || s.Mode == "files" || s.Mode == "plan") {
		return s.GetSessionInfo()
	}

	// Range focus already pins the file list to BaseSHA..HeadSHA via
	// buildFilesForFocus. Working-tree scopes (branch, staged, unstaged) are
	// meaningless in this mode — they would run git diff against HEAD instead
	// of the range's head SHA, leaking files outside the range. Delegate to
	// GetSessionInfo which returns the pre-built range-scoped file list.
	s.mu.RLock()
	inRange := s.Focus.Kind == FocusRange
	s.mu.RUnlock()
	if inRange && commit == "" {
		return s.GetSessionInfo()
	}

	liveAll := scope == "all" && commit == ""
	if commit == "" {
		// Working-tree scopes show live content; make the session's content
		// (what comments anchor to) match it before reading comment counts.
		s.SyncWorkingTree()
	}
	snap := s.snapshotForScoped()

	info := snap.sessionInfo()
	if snap.vc == nil {
		return info
	}

	var changes []vcs.FileChange
	var err error
	if liveAll {
		// Already filtered for ignore patterns and binary files.
		changes, err = s.liveAllChanges(snap.vc, snap.baseRef, snap.repoRoot, snap.ignorePatterns)
	} else {
		changes, err = changesForScopeSelection(snap.vc, snap.repoRoot, snap.baseRef, scope, commit)
		changes = filterBinary(config.FilterIgnored(changes, snap.ignorePatterns))
	}
	if err != nil {
		return info
	}

	info.Files = snap.scopedFileInfos(changes, scope, commit)
	if liveAll {
		info.Files = appendOrphanedCommentedFiles(info.Files, snap.commentedFiles)
	} else if commit == "" {
		// A file that left the review is in no diff, so without its row
		// its comments could not be seen or resolved here.
		info.Files = appendOrphanedCommentedFiles(info.Files, snap.removedFiles)
	}

	info.HiddenUnresolved = snap.hiddenUnresolved(info.Files)
	return info
}

// sessionInfo returns the session metadata of a scoped response, without files.
func (snap *scopedSessionSnapshot) sessionInfo() SessionInfo {
	return SessionInfo{
		Mode:            snap.mode,
		VCSName:         snap.vcsName,
		Branch:          snap.branch,
		BaseRef:         snap.baseRef,
		BaseBranchName:  snap.baseBranchName,
		ReviewRound:     snap.reviewRound,
		AvailableScopes: availableScopes(snap.baseRef, snap.vc),
		ReviewComments:  snap.reviewComments,
		Cwd:             snap.repoRoot,
		RepoName:        repoName(snap.mode, snap.repoRoot),
		SessionKey:      snap.sessionKey,
		Focus:           snap.focus,
		LastRangeFocus:  snap.lastRangeFocus,
		Story:           snap.story,
	}
}

// lazyStub is the listing data of a lazy file, copied under the session lock
// so scoped listings never read a FileEntry that a refresh may rewrite.
type lazyStub struct {
	additions, deletions int
	hash                 string
}

// scopedFileInfos builds the file rows for changes.
func (snap *scopedSessionSnapshot) scopedFileInfos(changes []vcs.FileChange, scope, commit string) []SessionFileInfo {
	counter := snap.newScopedLineCounter(changes, scope, commit)
	files := make([]SessionFileInfo, 0, len(changes))
	for i, fc := range changes {
		fi := SessionFileInfo{
			Path:         fc.Path,
			OldPath:      fc.OldPath,
			Status:       fc.Status,
			FileType:     detectFileType(snap.languages, fc.Path),
			Lang:         snap.languages.Lang(fc.Path),
			CommentCount: snap.commentCounts[fc.Path],
			Generated:    vcs.IsGenerated(fc.Path, snap.generatedRules),
		}
		fi.Lazy, fi.Additions, fi.Deletions, fi.FileHash = counter.count(i, fc)
		files = append(files, fi)
	}
	return files
}

// scopedLineCounter gives the +/- counts of a scoped file list. Scope "all"
// takes every file's counts from one numstat run instead of a diff per
// file, and applies the startup lazy threshold. Other scopes reuse the
// session's lazy entries and count the hunks of the rest.
type scopedLineCounter struct {
	snap          *scopedSessionSnapshot
	scope, commit string
	liveAll       bool
	lazyAll       bool
	numstats      map[string]vcs.NumstatEntry
	haveNumstats  bool
}

func (snap *scopedSessionSnapshot) newScopedLineCounter(changes []vcs.FileChange, scope, commit string) scopedLineCounter {
	c := scopedLineCounter{snap: snap, scope: scope, commit: commit}
	c.liveAll = scope == "all" && commit == ""
	c.lazyAll = c.liveAll && len(changes) > lazyFileThreshold
	if c.liveAll && snap.baseRef != "" {
		ns, err := snap.vc.DiffNumstat(snap.baseRef, snap.repoRoot)
		c.numstats, c.haveNumstats = ns, err == nil
	}
	return c
}

// count returns whether the file at index i is lazy, its +/- counts, and for a
// lazy file its working-tree hash.
func (c scopedLineCounter) count(i int, fc vcs.FileChange) (lazy bool, additions, deletions int, hash string) {
	lazy = c.lazyAll && i >= lazyFileThreshold
	if c.liveAll && (c.haveNumstats || lazy) {
		if additions, deletions, hash, ok := c.numstatCounts(fc, lazy); ok {
			return lazy, additions, deletions, hash
		}
	}
	lf, sessionLazy := c.snap.lazyFiles[fc.Path]
	if sessionLazy && !c.liveAll && c.commit == "" {
		return true, lf.additions, lf.deletions, lf.hash
	}
	hunks := scopedHunks(fc, c.scope, c.commit, c.snap.baseRef, c.snap.repoRoot, c.snap.vc, false)
	additions, deletions = countHunkStats(hunks)
	// A session-lazy file stays lazy under a commit pin so the page still
	// loads it on demand, but its counts are the commit's, not the branch's
	// (#1202). It has no hash: the stub's is the working tree's.
	return sessionLazy && c.commit != "", additions, deletions, ""
}

// numstatCounts returns fc's +/- counts from the numstat run, counting lines
// on disk for a new file numstat does not list. A deleted file that is not
// lazy shows no counts, as scope "all" shows no hunks for it. ok is false
// for a file that is not lazy and that numstat does not list, such as a
// rename git did not detect or a backend whose stat output names it
// differently; the caller then counts its hunks.
//
// Only a lazy file needs a hash, and the session's lazy stub already carries
// one: SyncWorkingTree re-hashed it just before the listing. The file is read
// from disk only when numstat does not list it or the stub has no hash.
func (c scopedLineCounter) numstatCounts(fc vcs.FileChange, lazy bool) (additions, deletions int, hash string, ok bool) {
	if !lazy && fc.Status == "deleted" {
		return 0, 0, "", true
	}
	ns, listed := c.numstats[fc.Path]
	if listed && !lazy {
		return ns.Additions, ns.Deletions, "", true
	}
	if listed {
		if h := c.snap.lazyFiles[fc.Path].hash; h != "" {
			return ns.Additions, ns.Deletions, h, true
		}
	}
	isNew := fc.Status == "untracked" || fc.Status == "added"
	if !lazy && !isNew {
		return 0, 0, "", false
	}
	fe := &FileEntry{AbsPath: filepath.Join(c.snap.repoRoot, fc.Path)}
	populateLazyFile(fe, fc, c.numstats, true)
	if lazy {
		hash = fe.ListedHash
	}
	return fe.LazyAdditions, fe.LazyDeletions, hash, true
}

// appendOrphanedCommentedFiles adds an orphaned row for each commented file
// that is no longer in files, so its comments stay reachable after the work
// is reverted (the same rows GetSessionInfo shows).
func appendOrphanedCommentedFiles(files, commented []SessionFileInfo) []SessionFileInfo {
	listed := make(map[string]bool, len(files))
	for _, fi := range files {
		listed[fi.Path] = true
	}
	for _, cf := range commented {
		if !listed[cf.Path] {
			files = append(files, cf)
		}
	}
	return files
}

// hiddenUnresolved returns the count of unresolved comments that exist outside
// the given file list (and outside the snapshot's review comments), so the
// client can correctly label the finish button when out-of-scope comments are
// not loaded. Computed from data captured under the same lock as the snapshot.
func (snap *scopedSessionSnapshot) hiddenUnresolved(scopeFiles []SessionFileInfo) int {
	scopeUnresolved := 0
	for _, c := range snap.reviewComments {
		if !c.Resolved {
			scopeUnresolved++
		}
	}
	for _, fi := range scopeFiles {
		scopeUnresolved += snap.unresolvedCounts[fi.Path]
	}
	if hidden := snap.totalUnresolved - scopeUnresolved; hidden > 0 {
		return hidden
	}
	return 0
}

// loadScopedFileState reads file state from the session or disk for scoped diff queries.
func (s *Session) loadScopedFileState(path, scope, commit string) (status, content, oldPath, baseRef, repoRoot string) {
	s.mu.RLock()
	f := s.fileByPathLocked(path)
	baseRef = s.BaseRef
	repoRoot = s.RepoRoot
	vc := s.VCS
	if f != nil {
		status = f.Status
		oldPath = f.OldPath
	}
	s.mu.RUnlock()

	if f != nil {
		if err := s.ensureFileLoaded(f); err == nil {
			s.mu.RLock()
			content = f.Content
			s.mu.RUnlock()
		}
		if commit == "" {
			return status, content, oldPath, baseRef, repoRoot
		}
	}

	if repoRoot == "" {
		return status, content, oldPath, baseRef, repoRoot
	}

	lookupScopedStatus := func() {
		if vc == nil {
			return
		}
		changes, err := changesForScopeSelection(vc, repoRoot, baseRef, scope, commit)
		if err == nil {
			for _, fc := range changes {
				if fc.Path == path {
					status = fc.Status
					oldPath = fc.OldPath
					break
				}
			}
		}
	}

	if commit != "" {
		lookupScopedStatus()
		return status, content, oldPath, baseRef, repoRoot
	}

	if f != nil {
		return status, content, oldPath, baseRef, repoRoot
	}

	absPath := filepath.Join(repoRoot, path)
	if data, err := os.ReadFile(absPath); err == nil {
		content = string(data)
		lookupScopedStatus()
	}
	return status, content, oldPath, baseRef, repoRoot
}

func computeScopedDiffHunks(path, scope, commit, status, oldPath, content, baseRef, repoRoot string, v vcs.VCS, ignoreWhitespace bool) []vcs.DiffHunk {
	// Pure content-based diffs don't need VCS. They render the working-tree
	// content, so they never apply to a commit pin: a file added in a pinned
	// commit must show that commit's version, not HEAD's.
	if commit == "" {
		if status == "untracked" && (scope == "unstaged" || scope == "all" || scope == "") {
			return vcs.FileDiffUnifiedNewFile(content)
		}
		if status == "added" && addedFileRendersWhole(scope) {
			return vcs.FileDiffUnifiedNewFile(content)
		}
	}
	return scopedHunks(vcs.FileChange{Path: path, OldPath: oldPath, Status: status}, scope, commit, baseRef, repoRoot, v, ignoreWhitespace)
}

// scopedDiffContents returns the old- and new-side content paired with a Git
// index diff. Other VCS backends do not expose staged/unstaged scopes.
func scopedDiffContents(path, scope, repoRoot, worktreeContent string, v vcs.VCS) (previousContent, content string, ok bool) {
	content = worktreeContent
	if v == nil || v.Name() != "git" {
		return "", content, false
	}

	switch scope {
	case "staged":
		previousContent, _ = v.FileContentAtRef(path, "HEAD", repoRoot)
		content, _ = v.FileContentAtRef(path, ":0", repoRoot)
	case "unstaged":
		previousContent, _ = v.FileContentAtRef(path, ":0", repoRoot)
		if data, err := os.ReadFile(filepath.Join(repoRoot, path)); err == nil {
			content = string(data)
		} else if os.IsNotExist(err) {
			content = ""
		}
	default:
		return "", content, false
	}
	return previousContent, content, true
}

// liveAllFileDiff returns the scope "all" diff (base vs working tree) for path,
// read fresh from git and disk instead of the round snapshot. The response has
// the same shape as GetFileDiffSnapshot's, plus the current content and its
// hash, so the diff and the text it is drawn on come from the same moment.
// A path that is in the session but no longer differs from base gets no hunks.
func (s *Session) liveAllFileDiff(path string, ignoreWhitespace bool) (map[string]any, bool) {
	s.SyncWorkingTree(path)

	s.mu.RLock()
	f := s.fileByPathLocked(path)
	repoRoot := s.RepoRoot
	baseRef := s.BaseRef
	vc := s.VCS
	focus := s.Focus
	ignorePatterns := s.IgnorePatterns
	s.mu.RUnlock()
	if vc == nil || repoRoot == "" {
		return s.GetFileDiffSnapshot(path, ignoreWhitespace)
	}

	changes, err := s.liveAllChanges(vc, baseRef, repoRoot, ignorePatterns)
	if err != nil {
		return s.GetFileDiffSnapshot(path, ignoreWhitespace)
	}
	fc, found := findChange(changes, path)
	// Only read paths the file list or the session knows about.
	if !found && f == nil {
		return nil, false
	}

	content, hash := s.liveFileContent(path, f, fc, repoRoot)
	result := map[string]any{"content": content, "file_hash": hash, "hunks": []vcs.DiffHunk{}}
	if !found {
		return result, true
	}
	if hunks := liveAllHunks(fc, content, baseRef, repoRoot, ignoreWhitespace, vc); hunks != nil {
		result["hunks"] = hunks
	}
	if detectFileType(s.languages, path) != "code" {
		result["previous_content"] = gitBaseContentForMarkdown(s, focus, fc.Path, fc.OldPath, fc.Status, baseRef, repoRoot, vc)
	}
	return result, true
}

func findChange(changes []vcs.FileChange, path string) (vcs.FileChange, bool) {
	for _, c := range changes {
		if c.Path == path {
			return c, true
		}
	}
	return vcs.FileChange{}, false
}

// liveFileContent returns the working-tree content for a scope "all" diff.
// Session files serve the synced session content, so the text matches the
// lines comments anchor to; other files are read from disk. Deleted files
// have no content.
func (s *Session) liveFileContent(path string, f *FileEntry, fc vcs.FileChange, repoRoot string) (content, hash string) {
	if fc.Status == "deleted" {
		return "", ""
	}
	if f != nil {
		// Orphaned and deleted entries have no content; a file that came back
		// is read from disk below.
		s.mu.RLock()
		live := !f.Orphaned && f.AbsPath != "" && f.Status != "deleted"
		s.mu.RUnlock()
		if live && s.ensureFileLoaded(f) == nil {
			s.mu.RLock()
			defer s.mu.RUnlock()
			return f.Content, f.FileHash
		}
	}
	data, err := os.ReadFile(filepath.Join(repoRoot, path))
	if err != nil {
		return "", ""
	}
	return string(data), fileHash(data)
}

// liveAllHunks diffs one file base vs working tree, the way the session's
// cached hunks are built (populateEagerFile): a deleted file has none, so the
// UI shows its placeholder. Returns nil when the diff fails.
func liveAllHunks(fc vcs.FileChange, content, baseRef, repoRoot string, ignoreWhitespace bool, vc vcs.VCS) []vcs.DiffHunk {
	if fc.Status == "deleted" {
		return nil
	}
	if fc.Status == "untracked" || fc.Status == "added" {
		return vcs.FileDiffUnifiedNewFile(content)
	}
	hunks, err := diffHunksForFile(fc.Path, fc.OldPath, fc.Status, baseRef, repoRoot, ignoreWhitespace, vc)
	if err != nil {
		return nil
	}
	return hunks
}

// GetFileDiffSnapshotScoped returns diff data for a file filtered by scope.
// When scope is "" or in file mode (scopes only apply to git), delegates to GetFileDiffSnapshot.
// When commit is non-empty, returns the diff for that single commit.
// When ignoreWhitespace is true, whitespace-only changes collapse to context (code diffs only).
func (s *Session) GetFileDiffSnapshotScoped(path, scope, commit string, ignoreWhitespace bool) (map[string]any, bool) {
	s.mu.RLock()
	inRange := s.Focus.Kind == FocusRange
	s.mu.RUnlock()
	if commit == "" && (scope == "" || s.Mode == "files" || s.Mode == "plan" || inRange) {
		return s.GetFileDiffSnapshot(path, ignoreWhitespace)
	}
	if commit == "" && scope == "all" {
		return s.liveAllFileDiff(path, ignoreWhitespace)
	}

	status, content, oldPath, baseRef, repoRoot := s.loadScopedFileState(path, scope, commit)

	s.mu.RLock()
	vc := s.VCS
	s.mu.RUnlock()

	hunks := computeScopedDiffHunks(path, scope, commit, status, oldPath, content, baseRef, repoRoot, vc, ignoreWhitespace)
	if hunks == nil {
		hunks = []vcs.DiffHunk{}
	}
	result := map[string]any{"hunks": hunks}
	if commit == "" {
		if previousContent, scopedContent, ok := scopedDiffContents(path, scope, repoRoot, content, vc); ok {
			result["previous_content"] = previousContent
			result["content"] = scopedContent
		}
	} else if previousContent, commitContent, ok := commitDiffContents(path, oldPath, commit, repoRoot, vc); ok {
		result["previous_content"] = previousContent
		result["content"] = commitContent
	}
	return result, true
}

// commitDiffContents returns the old- and new-side content for a commit pin,
// so the page draws the hunks on the file as it was in that commit rather
// than on the working tree. ok is false for the virtual working-tree commit,
// whose new side is the working tree. The old side of a single commit is its
// first parent, which only Git addresses as sha^; other backends leave it
// empty (it only feeds the rendered markdown diff).
func commitDiffContents(path, oldPath, commit, repoRoot string, v vcs.VCS) (previousContent, content string, ok bool) {
	if v == nil || commit == virtualWorkingTreeCommitSHA {
		return "", "", false
	}
	if oldPath == "" {
		oldPath = path
	}
	if base, head, rangeOK := vcs.SplitCommitRange(commit); rangeOK {
		previousContent, _ = v.FileContentAtRef(oldPath, base, repoRoot)
		content, _ = v.FileContentAtRef(path, head, repoRoot)
		return previousContent, content, true
	}
	if v.Name() == "git" {
		previousContent, _ = v.FileContentAtRef(oldPath, commit+"^", repoRoot)
	}
	content, _ = v.FileContentAtRef(path, commit, repoRoot)
	return previousContent, content, true
}
