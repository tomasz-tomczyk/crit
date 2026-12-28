package session

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/diff"
	"github.com/tomasz-tomczyk/crit/internal/forge"
	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

// ErrNoChangedFiles is returned by DetectVCSChanges when the working tree and
// branch contain no changes against the base ref (or all changes are filtered
// out by ignore patterns). Callers can detect this via errors.Is to surface a
// user-friendly message instead of a generic init failure.
var ErrNoChangedFiles = errors.New("no changed files detected (after applying ignore patterns)")

// ErrCommentFileChanged indicates that a line comment targets an older file snapshot.
var ErrCommentFileChanged = errors.New("file changed since the comment was opened")

// lazyFileThreshold is the maximum number of files to eagerly load
// content and diffs for. Files beyond this threshold are loaded on demand
// when the user expands them in the UI. Kept modest so large doc PRs don't
// pay full parse/network cost up front; the frontend also defers collapsed
// file bodies in the DOM.
const lazyFileThreshold = 25

// isLazyIndex reports whether the file at index i of a list of n files is
// loaded on demand: lists over lazyFileThreshold load only their first
// lazyFileThreshold files up front.
func isLazyIndex(n, i int) bool {
	return n > lazyFileThreshold && i >= lazyFileThreshold
}

// computeFileHash returns the hex-encoded SHA256 hash of data.
func computeFileHash(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// fileHash returns a stable, prefixed hash string for file content tracking.
// It delegates to computeFileHash and adds a "sha256:" prefix to distinguish
// the hash algorithm used.
func fileHash(data []byte) string {
	return "sha256:" + computeFileHash(data)
}

// randomID generates a random ID with the given prefix using crypto/rand.
// Format: prefix + 6 hex characters (3 random bytes).
func randomID(prefix string) string {
	var b [3]byte
	_, _ = rand.Read(b[:])
	return prefix + hex.EncodeToString(b[:])
}

// RandomCommentID returns a random file/line comment ID (e.g. "c_a3f8b2").
func RandomCommentID() string { return randomID("c_") }

// randomReviewCommentID returns a random review-level comment ID (e.g. "r_b4c9e1").
func randomReviewCommentID() string { return randomID("r_") }

// RandomReplyID returns a random reply ID (e.g. "rp_d7e2a0").
func RandomReplyID() string { return randomID("rp_") }

func randomCommentID() string                   { return RandomCommentID() }
func randomReplyID() string                     { return RandomReplyID() }
func stampWithFocus(c Comment, f Focus) Comment { return StampWithFocus(c, f) }

// Reply represents a single reply in a comment thread.
type Reply struct {
	ID     string `json:"id"`
	Body   string `json:"body"`
	Author string `json:"author,omitempty"`
	UserID string `json:"user_id,omitempty"`
	// AuthorType is crit-web's author kind for a pulled reply ("user",
	// "identity" or "service_account"). Empty for local replies.
	AuthorType string `json:"author_type,omitempty"`
	// WebID is crit-web's id for a reply pulled from it; a share sends it
	// back so crit-web finds the stored reply.
	WebID     string `json:"web_id,omitempty"`
	CreatedAt string `json:"created_at"`
	// ReviewRound is the review round during which this reply was authored.
	// Used by the per-round timeline to scope reply visibility independently
	// of the parent comment. Legacy replies (no field set) are treated as
	// belonging to the parent's ReviewRound — see commentsAtOrBeforeRound.
	ReviewRound int `json:"review_round,omitempty"`
	// ResolvedRound is the review round during which this reply was resolved
	// (mirrors Comment.ResolvedRound). Currently set only via the parent
	// comment's resolve transitions; reserved for future per-reply resolution.
	ResolvedRound int   `json:"resolved_round,omitempty"`
	GitHubID      int64 `json:"github_id,omitempty"`
	GitLabNoteID  int64 `json:"gitlab_note_id,omitempty"`
	// GitLabDiscussionID is required together with GitLabNoteID for reply,
	// edit, and delete mutations through GitLab's Discussions API. Resolution
	// belongs to the parent comment because GitLab resolves whole discussions.
	GitLabDiscussionID string `json:"gitlab_discussion_id,omitempty"`

	// LastPushedBodyHash is a short stable digest of Body at the time of
	// the most recent successful push (POST or PATCH) to GitHub. Used by
	// `crit push` to detect locally-edited replies that need a PATCH.
	// Empty means "not yet pushed" — divergence detection treats hash("")
	// as the prior value, so a record with GitHubID != 0 and empty hash
	// will PATCH on next push (the local body is canonical).
	LastPushedBodyHash string `json:"last_pushed_body_hash,omitempty"`
}

// DOMAnchor identifies a DOM element for a live-mode pin.
// Nil on all code-review comments. The existing Comment.Anchor field
// (a textual line-anchor string for drift correction) is unrelated and
// is left unchanged.
type DOMAnchor struct {
	Pathname    string   `json:"pathname"`
	CSSSelector string   `json:"css_selector"`
	TagChain    []string `json:"tag_chain"`

	// Cheap fallback fields for drifted-recoverable resolution.
	AccessibleName string `json:"accessible_name,omitempty"`
	Role           string `json:"role,omitempty"`
	Landmark       string `json:"landmark,omitempty"`

	OuterHTML string `json:"outer_html"`
	// Screenshot was a base64-encoded JPEG previously captured at pin
	// authoring time. Removed: capture has been visually broken for
	// multiple iterations and the data inflated review.json without
	// adding any value the rendered review actually used. Legacy review
	// files containing a "screenshot" key still load: encoding/json
	// silently ignores unknown fields by default.
	ViewportWidth  int `json:"viewport_width"`
	ViewportHeight int `json:"viewport_height"`
}

// Comment represents a single inline review comment.
type Comment struct {
	ID          string `json:"id"`
	StartLine   int    `json:"start_line"`
	EndLine     int    `json:"end_line"`
	Side        string `json:"side,omitempty"`
	Body        string `json:"body"`
	Quote       string `json:"quote,omitempty"`
	QuoteOffset *int   `json:"quote_offset,omitempty"`
	Anchor      string `json:"anchor,omitempty"`
	Drifted     bool   `json:"drifted,omitempty"`
	// DriftedOnRound is set to the review round that newly classified this pin
	// as Drifted. Used to surface "Drifted on round N" in the live-mode side
	// panel. Zero (omitempty) means "not stamped". Distinct from `Drifted bool`
	// so we can show "drifted earlier" vs "drifted just now" without ambiguity.
	DriftedOnRound int    `json:"drifted_on_round,omitempty"`
	Author         string `json:"author,omitempty"`
	UserID         string `json:"user_id,omitempty"`
	// AuthorType is crit-web's author kind for a pulled comment ("user",
	// "identity" or "service_account"). The UI shows a bot badge for
	// service accounts. Empty for local comments.
	AuthorType string `json:"author_type,omitempty"`
	Scope      string `json:"scope,omitempty"`
	// WebID is crit-web's id for a comment pulled from it. A web response
	// lists its comments by these ids, and a share sends it back so crit-web
	// finds the stored comment.
	WebID     string `json:"web_id,omitempty"`
	CreatedAt string `json:"created_at"`
	UpdatedAt string `json:"updated_at"`
	Resolved  bool   `json:"resolved,omitempty"`
	// ResolvedRound is the review round during which Resolved transitioned
	// false -> true. Cleared to 0 when Resolved transitions back to false.
	// Legacy comments lacking this field are treated as zero on read; the
	// timeline visibility filter falls back to round 1 for legacy resolved
	// comments (see commentsAtOrBeforeRound docs).
	ResolvedRound      int     `json:"resolved_round,omitempty"`
	Live               bool    `json:"live,omitempty"`
	CarriedForward     bool    `json:"carried_forward,omitempty"`
	ReviewRound        int     `json:"review_round,omitempty"`
	Replies            []Reply `json:"replies,omitempty"`
	GitHubID           int64   `json:"github_id,omitempty"`
	GitLabNoteID       int64   `json:"gitlab_note_id,omitempty"`
	GitLabDiscussionID string  `json:"gitlab_discussion_id,omitempty"`
	GitLabResolved     *bool   `json:"gitlab_resolved,omitempty"`

	// LastPushedBodyHash is a short stable digest of Body at the time of
	// the most recent successful push (POST or PATCH) to GitHub. Used by
	// `crit push` to detect locally-edited comments that need a PATCH.
	// Empty means "not yet pushed" — a record with GitHubID != 0 and empty
	// hash will PATCH on next push (the local body is canonical).
	LastPushedBodyHash string `json:"last_pushed_body_hash,omitempty"`

	// HeadSHA is the head SHA of the focus when this comment was authored.
	// Empty for working-tree comments and for pre-feature comments.
	HeadSHA string `json:"head_sha,omitempty"`

	// DiffScope tags which range scope this comment belongs to:
	// "layer", "full_stack", or "" (working tree / pre-feature).
	// Distinct from Comment.Scope ("line" | "file" | "review").
	DiffScope string `json:"diff_scope,omitempty"`

	// DOMAnchor is non-nil iff this comment is a live-mode pin.
	// For code-review comments DOMAnchor is always nil.
	DOMAnchor *DOMAnchor `json:"dom_anchor,omitempty"`

	// PinNumber is a monotonic, review-scoped integer assigned at live-pin
	// creation, so reviewers can refer to "pin #7" regardless of route. Set
	// only on comments where DOMAnchor != nil. Zero (omitempty) for code
	// comments and for any legacy live pin lacking a number.
	PinNumber int `json:"pin_number,omitempty"`

	// FocusKey identifies the *view* this comment was authored in.
	// Comments are visible only when the current focus's key matches.
	//   ""                            — working-tree / pre-feature
	//   "pr:<num>"                    — range focus with a known PR number
	//   "range:<base_sha>..<head_sha>"     — range focus without PR number (full 40-char SHAs)
	FocusKey string `json:"focus_key,omitempty"`
}

// SSEEvent is sent to the browser via server-sent events.
type SSEEvent struct {
	Type     string `json:"type"`
	Filename string `json:"filename"`
	Content  string `json:"content"`
	// Round is non-zero for live-mode round-start events; carries the
	// round number that just started.
	Round int `json:"round,omitempty"`
}

// FileEntry holds the state for a single file in a review session.
type FileEntry struct {
	Path     string    `json:"path"`               // relative (e.g., "auth/middleware.go")
	AbsPath  string    `json:"-"`                  // absolute on disk
	Status   string    `json:"status"`             // "added", "modified", "deleted", "renamed", "untracked"
	OldPath  string    `json:"old_path,omitempty"` // previous path when renamed
	FileType string    `json:"file_type"`          // "markdown" or "code"
	Content  string    `json:"-"`                  // current file content
	FileHash string    `json:"-"`                  // sha256 hash of content
	Comments []Comment `json:"-"`                  // this file's comments

	// Diff hunks for code files (from git diff)
	DiffHunks []vcs.DiffHunk `json:"-"`

	// Multi-round (markdown files only)
	PreviousContent  string    `json:"-"`
	PreviousComments []Comment `json:"-"`

	// Files and plan mode: the diff base for the next round, taken at Finish
	// (or at the round's first edit when the agent starts a round without
	// one) and moved into PreviousContent at round-complete. Keeping it
	// separate means an edit during the round does not change this round's
	// diff base (#1082). See setNextBase and takeNextRoundBases.
	nextBase string
	// nextBaseComments becomes PreviousComments at round-complete.
	// loadResolvedComments then overwrites it from review.json, so it only
	// survives when review.json does not parse: then it is the only fallback.
	// Do not remove it.
	nextBaseComments []Comment
	hasNextBase      bool

	// Lazy loading: when true, Content and DiffHunks are not yet populated.
	// Call ensureLoaded() before accessing them. Only used when >lazyFileThreshold files.
	// Content, FileHash, DiffHunks and Lazy are published together under
	// Session.mu (see finishLoad), so readers must hold that lock.
	Lazy     bool      `json:"-"`
	loadOnce sync.Once // guards one-time loading of content + diffs
	loadErr  error     // error from loading, if any

	// Stats for lazy files (populated from git diff --numstat)
	LazyAdditions int `json:"-"`
	LazyDeletions int `json:"-"`

	// ListedHash is the working-tree content hash of a lazy file, computed
	// when the file is listed so the page can invalidate stale "viewed" marks
	// without loading the file. Unlike FileHash it is not published with
	// Content; it is empty for range/--pr focus and deleted files.
	ListedHash string `json:"-"`

	// Orphaned: file has comments in the review file but is no longer in the session's
	// file list (e.g., added on branch then deleted). No content or diff available.
	Orphaned bool `json:"-"`

	// Generated: file is marked linguist-generated in the repo's top-level
	// .gitattributes. The frontend renders these collapsed by default.
	Generated bool `json:"-"`
}

// ShareFile represents a file payload for sharing.
type ShareFile struct {
	Path      string `json:"path"`
	Content   string `json:"content"`
	Status    string `json:"status,omitempty"`
	Generated bool   `json:"generated,omitempty"`
	Encoding  string `json:"encoding,omitempty"`
	// Lang and FileType carry a `languages` config override, the same
	// values /api/session sends as lang and file_type. Empty when unknown
	// (crawled preview assets), so crit-web falls back to its own detection.
	Lang     string `json:"lang,omitempty"`
	FileType string `json:"file_type,omitempty"`
}

// ShareLanguage returns the lang and file_type a share sends for path under
// the `languages` rules: lang is "" unless a rule sets one, and file_type is
// "markdown" or "code".
func ShareLanguage(languages config.LanguageRules, path string) (lang, fileType string) {
	return languages.Lang(path), detectFileType(languages, path)
}

// shareFileType returns fileType when it is one a share carries, else "".
func shareFileType(fileType string) string {
	if fileType == "markdown" || fileType == "code" {
		return fileType
	}
	return ""
}

// ensureFileLoaded loads a lazy file using the session's current focus.
// Range/--pr focus reads content and diffs at HeadSHA/BaseSHA (including
// --remote via readFileAtSHAForFocus). Working-tree focus reads the disk path.
//
// Callers must not hold s.mu: the loaders take it exclusively to publish.
func (s *Session) ensureFileLoaded(f *FileEntry) error {
	if f == nil {
		return nil
	}
	s.mu.RLock()
	lazy := f.Lazy
	focus := s.Focus
	repoRoot := s.RepoRoot
	baseRef := s.BaseRef
	vc := s.VCS
	s.mu.RUnlock()

	if !lazy {
		return nil
	}
	if focus.Kind == FocusRange {
		return f.ensureLoadedAtRange(s, focus, repoRoot, vc)
	}
	return f.ensureLoaded(s, repoRoot, baseRef, vc)
}

// isLazy reads fe.Lazy under s.mu so the check is ordered against the publish
// in finishLoad.
func (s *Session) isLazy(fe *FileEntry) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return fe.Lazy
}

// finishLoad publishes the result of a lazy load onto fe under s.mu — the same
// lock every FileEntry reader holds (snapshotForWrite, GetFileSnapshot,
// GetFileDiffSnapshot). The loaders do their I/O unlocked and call this once,
// so a concurrent reader — most notably the debounced WriteFiles timer — sees
// either the unloaded entry or the fully loaded one, never a torn mix.
func (s *Session) finishLoad(fe *FileEntry, content, hash string, hunks []vcs.DiffHunk) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fe.Content = content
	fe.FileHash = hash
	fe.DiffHunks = hunks
	fe.Lazy = false
}

// ensureLoaded loads content and diff hunks for a lazy file on first access
// from the working tree. For non-lazy files, this is an immediate no-op.
// The vcs parameter is used for computing diffs; pass nil to fall back to
// the git package-level functions (backward compat for tests).
func (fe *FileEntry) ensureLoaded(s *Session, repoRoot, baseRef string, v vcs.VCS) error {
	if !s.isLazy(fe) {
		return nil
	}
	fe.loadOnce.Do(func() {
		var content, hash string
		var hunks []vcs.DiffHunk

		if fe.Status != "deleted" {
			data, err := os.ReadFile(fe.AbsPath)
			if err != nil {
				fe.loadErr = fmt.Errorf("reading %s: %w", fe.Path, err)
				return
			}
			content = string(data)
			hash = fileHash(data)

			if fe.Status == "added" || fe.Status == "untracked" {
				hunks = vcs.FileDiffUnifiedNewFile(content)
			} else if fe.Status != "unchanged" {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				hunks = fe.diffHunks(ctx, repoRoot, baseRef, v)
			}
		}

		s.finishLoad(fe, content, hash, hunks)
	})
	return fe.loadErr
}

// ensureLoadedAtRange loads a lazy file from a fixed (BaseSHA, HeadSHA) range.
func (fe *FileEntry) ensureLoadedAtRange(s *Session, focus Focus, repoRoot string, v vcs.VCS) error {
	if !s.isLazy(fe) {
		return nil
	}
	fe.loadOnce.Do(func() {
		var content, hash string

		if fe.Status != "deleted" {
			data, err := s.readFileAtSHAForFocus(focus, focus.HeadSHA, fe.Path)
			if err != nil {
				fe.loadErr = fmt.Errorf("reading %s at %s: %w", fe.Path, focus.HeadSHA, err)
				return
			}
			if data == nil && s.RemoteFiles {
				// Remote fetch returning nil means the file really isn't present
				// at this SHA; treat it as a load error. (The eager path treats
				// remote nil as empty content too; aligning that is left for a
				// follow-up because this PR is about local submodule gitlinks.)
				fe.loadErr = fmt.Errorf("reading %s at %s: not found", fe.Path, focus.HeadSHA)
				return
			}
			// nil data from local git means the path is not a blob at this SHA
			// (e.g. a submodule gitlink). Treat it as empty content, matching the
			// eager-load path in buildFilesForFocus for local reads.
			content = string(data)
			hash = fileHash(data)
		}

		var hunks []vcs.DiffHunk
		switch {
		case fe.Status == "unchanged":
			// Unchanged repo files have no diff hunks.
		case fe.Status == "added" || fe.Status == "untracked":
			hunks = vcs.FileDiffUnifiedNewFile(content)
		case v == nil:
			fe.loadErr = fmt.Errorf("range lazy load requires VCS for %s", fe.Path)
			return
		default:
			h, err := v.FileDiffBetweenSHAs(fe.Path, fe.OldPath, focus.DiffBaseSHA(), focus.HeadSHA, repoRoot, false)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Warning: range diff failed for %s: %v\n", fe.Path, err)
			} else {
				hunks = h
			}
		}

		s.finishLoad(fe, content, hash, hunks)
	})
	return fe.loadErr
}

// diffHunks computes diff hunks via the vcs.VCS interface or git package-level fallback.
func (fe *FileEntry) diffHunks(ctx context.Context, repoRoot, baseRef string, vc vcs.VCS) []vcs.DiffHunk {
	hunks, err := diffHunksForFileCtx(ctx, fe.Path, fe.OldPath, fe.Status, baseRef, repoRoot, false, vc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: diff failed for %s: %v\n", fe.Path, err)
		return nil
	}
	return hunks
}

// diffHunksForFile returns diff hunks for a file, pairing old+new paths for renames.
func diffHunksForFile(path, oldPath, status, baseRef, repoRoot string, ignoreWhitespace bool, vc vcs.VCS) ([]vcs.DiffHunk, error) {
	return diffHunksForFileCtx(context.Background(), path, oldPath, status, baseRef, repoRoot, ignoreWhitespace, vc)
}

func diffHunksForFileCtx(ctx context.Context, path, oldPath, status, baseRef, repoRoot string, ignoreWhitespace bool, v vcs.VCS) ([]vcs.DiffHunk, error) {
	if status == "renamed" && oldPath != "" {
		return vcs.FileDiffUnifiedCtx(ctx, path, oldPath, baseRef, repoRoot, ignoreWhitespace)
	}
	if v != nil {
		return v.FileDiffUnifiedCtx(ctx, path, baseRef, repoRoot, ignoreWhitespace)
	}
	return vcs.FileDiffUnifiedCtx(ctx, path, "", baseRef, repoRoot, ignoreWhitespace)
}

// Session is the top-level state manager for a multi-file review.
type Session struct {
	VCS            vcs.VCS // nil for non-VCS sessions (e.g. files mode without a repo)
	Files          []*FileEntry
	Mode           string   // "files" (explicit markdown files) or "git" (auto-detected from git)
	CLIArgs        []string // original file arguments passed on the command line (empty for git mode)
	SessionKey     string   // stable ID for reconnect via crit --session (set by daemon)
	CWD            string   // daemon working directory, recorded in review.json for crit resume (set by daemon)
	Branch         string
	BaseRef        string
	BaseBranchName string // display name of the base branch (e.g. "production", "master")
	RepoRoot       string
	OutputDir      string // custom output directory for the review file (empty = RepoRoot)
	ReviewFilePath string // centralized review file path (<state folder>/reviews/<key>)
	// Ephemeral sessions never read or write review state: critJSONPath
	// returns "". Used for throwaway snapshots such as `crit story`'s scope.
	Ephemeral bool
	// languages is the compiled `languages` config. SetLanguages sets it once,
	// before the session is served; it is read without the lock afterwards.
	languages      config.LanguageRules
	PlanDir        string // managed storage dir for plan mode (empty for git/files)
	ReviewRound    int
	IgnorePatterns []string

	// generatedRules is the parsed top-level .gitattributes, loaded once per
	// session. Used to flag files as linguist-generated so the frontend can
	// render them collapsed by default. Read-only after construction.
	generatedRules []vcs.GeneratedRule

	// Live-mode runtime fields. Zero values are safe for code reviews.
	ReviewType string // "", "live", or "preview"
	Origin     string // upstream URL, e.g. "http://localhost:3000"
	ProxyPort  int    // proxy server port; 0 for code reviews

	// liveRoundStart, when non-nil and ReviewType is "live" or
	// "preview", is invoked after ReviewRound is bumped. Production wiring
	// sets this in runServe before SetSession; tests assign it before
	// driving the session. Must be installed before the watcher goroutine
	// starts — read-only after.
	liveRoundStart func(prevRound, newRound int)

	// onRoundReady, when non-nil, is invoked from finishRoundComplete after a
	// review round becomes ready for the human. Production wires desktop
	// notifications here. Must be installed before the watcher starts —
	// read-only after.
	onRoundReady func(round int)

	reviewComments []Comment

	// responses holds the finished-review records from review.json, oldest
	// first (local Finish and, after a pull, crit-web). Read/write under s.mu.
	responses []Response

	// story is the loaded narrative from review.json (nil unless `crit story`
	// ingested one). Read/write under s.mu; surfaced via GetSessionInfo.
	story *Story

	// roundCompletePending is true from SignalRoundComplete until the git
	// watcher has carried comments forward. SyncWorkingTree must not touch
	// content in that window. Read/write under s.mu.
	roundCompletePending bool
	// roundSignalSeq counts SignalRoundComplete calls, so a watcher run only
	// clears roundCompletePending when no newer signal arrived meanwhile.
	roundSignalSeq uint64

	// Short-lived cache of the scope "all" file list (see liveAllChanges).
	liveChangesMu     sync.Mutex
	liveChanges       []vcs.FileChange
	liveChangesKey    string
	liveChangesExpiry time.Time

	// RoundSnapshots is in-memory state populated from <folder>/snapshots.json
	// at boot. Persisted via SaveSnapshotsFile; never written into review.json.
	//
	// Lock contract: read/write under s.mu, EXCEPT during construction
	// (NewSessionFromFiles, before SetSession) where the caller is the only
	// goroutine that could observe it.
	RoundSnapshots map[string]map[int]RoundSnapshot

	// sessionStarted is set (atomically) by Server.SetSession to mark the
	// transition from constructor-time (single-goroutine) to runtime
	// (multi-goroutine). loadCritJSON checks this flag to enforce its
	// pre-SetSession-only contract. 0 = pre-SetSession, 1 = post-SetSession.
	sessionStarted atomic.Uint32

	// deletedCommentIDs tracks IDs of file comments deleted in-memory but not
	// yet written to disk. Keyed by file path -> set of comment IDs. buildCritJSON's
	// applyDeletedCommentIDs drops them after merging with disk.
	deletedCommentIDs map[string]map[string]struct{}
	// deletedReplyIDs lists replies the reviewer deleted, so a daemon write
	// does not take them back from a review file that still has them.
	deletedReplyIDs map[string]struct{}
	// resolvedDirtyIDs lists comments whose resolved state the reviewer
	// changed since the last write, each with the value of resolvedDirtySeq
	// at the change. A write that takes in a CLI reply keeps the reviewer's
	// resolved state for these instead of the one on disk.
	resolvedDirtyIDs map[string]uint64
	resolvedDirtySeq uint64

	// pendingRemoteDeletes is the provider-neutral delete queue. A concurrent
	// push may drain it on disk, so lastLoadedPendingDeletes prevents daemon
	// writes from resurrecting already-completed operations.
	pendingRemoteDeletes     []RemoteRef
	lastLoadedPendingDeletes map[RemoteRef]struct{}

	mu          sync.RWMutex
	subscribers map[chan SSEEvent]struct{}
	subMu       sync.Mutex
	writeTimer  *time.Timer
	writeGen    int
	// writeMu serializes debounced WriteFiles() calls with ClearAllComments
	// so a stale in-flight write cannot recreate the review file after it has
	// been deleted. time.Timer.Stop() does not wait for callbacks already
	// executing, so the writeGen check alone is not sufficient to prevent a
	// snapshot-taken-before-clear from resurrecting the file.
	writeMu           sync.Mutex
	pendingWrite      bool
	sharedURL         string
	shareBaseURL      string
	deleteToken       string
	shareScope        string
	shareOrg          string
	shareOrgName      string
	shareVisibility   string
	status            *Status
	roundComplete     chan struct{}
	pollInterval      time.Duration // watcher tick; 0 means 1s (tests shorten it)
	pendingEdits      int
	lastRoundEdits    int
	lastCritJSONMtime time.Time // mtime after our last WriteFiles(); used to detect external changes
	// diskHasUnloadedComments is set when our last write kept comments or
	// replies that only disk had, so the watcher reloads despite the mtime match.
	diskHasUnloadedComments bool
	// writeSeq counts scheduled writes; see writeFilesSnapshot.writeSeq.
	writeSeq            uint64
	awaitingFirstReview bool   // true until first review-cycle completes
	waitingForAgent     bool   // true between finish (with unresolved comments) and round-complete
	planHook            string // plan_mode | codex while a plan hook waits on review-cycle
	browserClients      int32  // number of connected SSE browser clients (atomic)

	// Focus is the discriminator that selects what the session is showing.
	// Defaults to FocusWorkingTree (today's behavior). Range-mode sessions
	// (--pr / --range) populate this with FocusRange and the SHAs.
	// Read/write under s.mu — see GetSessionInfoScoped.
	Focus Focus

	// LastRangeFocus is the most recent FocusRange the session was on, set
	// every time SetFocus transitions OUT of range mode (e.g. user clicks
	// "Working tree"). Surfaced via /api/session so the frontend can render
	// a "Resume PR #N" pill in working-tree mode.
	LastRangeFocus *Focus

	// RemoteFiles, when true, routes change-request file content reads through
	// the selected forge API instead of `git show <sha>:<path>`. GitLab layer
	// diffs also use its API; other diffs and changed-file lists use local git.
	// Set from --remote at startup; not mutated afterwards.
	RemoteFiles bool

	// remoteFileCache memoizes (sha,path) -> []byte to avoid repeat API
	// calls within a single session. Keyed by sha + "\x00" + path.
	// Bounded LRU; see remoteFileCacheCap.
	remoteFileCache *bytesLRU
}

// CritJSON is the on-disk format for review files.
type CritJSON struct {
	Branch          string                  `json:"branch"`
	BaseRef         string                  `json:"base_ref"`
	UpdatedAt       string                  `json:"updated_at"`
	ReviewRound     int                     `json:"review_round"`
	ShareURL        string                  `json:"share_url,omitempty"`
	ShareBaseURL    string                  `json:"share_base_url,omitempty"`
	DeleteToken     string                  `json:"delete_token,omitempty"`
	ShareScope      string                  `json:"share_scope,omitempty"`
	ShareOrg        string                  `json:"share_org,omitempty"`
	ShareOrgName    string                  `json:"share_org_name,omitempty"`
	ShareVisibility string                  `json:"share_visibility,omitempty"`
	LastShareHash   string                  `json:"last_share_hash,omitempty"`
	ReviewComments  []Comment               `json:"review_comments,omitempty"`
	CliArgs         []string                `json:"cli_args,omitempty"`
	Files           map[string]CritJSONFile `json:"files"`

	// SharedLines maps each comment id to the lines it was sent with in the
	// last share. A pull takes crit-web's placement for a comment only when
	// the local comment is still on those lines; if the local carry moved
	// it since, the local placement wins.
	SharedLines map[string]SharedLine `json:"shared_lines,omitempty"`

	// CWD is the directory the daemon ran in. The session key is a hash of it,
	// so it cannot be recovered from the key alone — `crit resume` reads it to
	// restart a review from a different directory. Absent in reviews written
	// before this field existed; such reviews resume in the current directory.
	CWD string `json:"cwd,omitempty"`

	// ActiveDiffScope is the most recent focus diff_scope from this session.
	// Read by `crit push` to gate full-stack pushes; "" indicates working-tree mode.
	ActiveDiffScope string `json:"active_diff_scope,omitempty"`

	PendingRemoteDeletes []RemoteRef `json:"pending_remote_deletes,omitempty"`

	// ViewedFiles holds the reviewer's viewed marks by path, for views that
	// are not a PR or MR layer. It is top-level rather than on CritJSONFile
	// because Files only keeps paths with comments.
	ViewedFiles map[string]ViewedFile `json:"viewed_files,omitempty"`
	// ChangeViewedFiles holds the marks made on a PR or MR layer, keyed by
	// the change's identity (focusKeyFor: forge, host, project and number)
	// and then by path, so the same path in another layer or another
	// repository's same-numbered PR keeps its own mark.
	ChangeViewedFiles map[string]map[string]ViewedFile `json:"change_viewed_files,omitempty"`

	// ReviewType distinguishes review modes. "" (zero value) = code review.
	// "live" = live mode. Omitted from JSON when empty for back-compat.
	ReviewType string `json:"review_type,omitempty"`

	// Origin is the upstream URL for live reviews (e.g. "http://localhost:3000").
	// Empty for code reviews.
	Origin string `json:"origin,omitempty"`

	// Story is the optional LLM-authored narrative grouping of diff hunks into
	// chapters. Nil unless `crit story` has ingested one. Preserved across the
	// daemon's read-merge-modify write cycle by being a field on CritJSON (see
	// buildCritJSON): as long as the field exists here, an externally-set story
	// survives the debounced writes.
	Story *Story `json:"story,omitempty"`

	// Responses lists every finished review, oldest first: the state the
	// reviewer chose, an optional summary and the comments of that round.
	// Absent in review files written before responses existed; those load as
	// an empty list.
	Responses []Response `json:"responses,omitempty"`
}

// RemoteDeletesFor returns one provider's pending delete operations.
func RemoteDeletesFor(cj CritJSON, provider forge.Kind) []RemoteRef {
	var refs []RemoteRef
	for _, ref := range cj.PendingRemoteDeletes {
		if ref.Forge == provider {
			refs = append(refs, ref)
		}
	}
	return refs
}

// ReplaceRemoteDeletes replaces one provider's queue and preserves all others.
func ReplaceRemoteDeletes(cj *CritJSON, provider forge.Kind, replacement []RemoteRef) {
	kept := cj.PendingRemoteDeletes[:0]
	for _, ref := range cj.PendingRemoteDeletes {
		if ref.Forge != provider {
			kept = append(kept, ref)
		}
	}
	kept = append(kept, replacement...)
	cj.PendingRemoteDeletes = kept
}

// Story is the LLM-authored narrative for a review: a prologue, an ordered set
// of chapters grouping diff hunks by theme, and a second-class Support bucket
// for mechanical/ignored/back-filled hunks. It is an explainer, not a reviewer.
type Story struct {
	Version          int                 `json:"version"`                     // 1
	GeneratedAt      string              `json:"generated_at,omitempty"`      // RFC3339 timestamp
	Agent            string              `json:"agent,omitempty"`             // e.g. "claude-sonnet-4-6"
	BaseSHA          string              `json:"base_sha,omitempty"`          // diff scope snapshot, set at prep time
	HeadSHA          string              `json:"head_sha,omitempty"`          // empty for working-tree scopes
	ScopeFingerprint string              `json:"scope_fingerprint,omitempty"` // sha256 over sorted prep hunk ids+headers; detects working-tree drift
	Prologue         *StoryPrologue      `json:"prologue,omitempty"`
	Chapters         []StoryChapter      `json:"chapters"`           // array order IS display order
	Support          []StorySupportEntry `json:"support,omitempty"`  // second-class bucket for mechanical hunks
	Coverage         *StoryCoverage      `json:"coverage,omitempty"` // post-validation report
}

// StoryPrologue is the story's opening overview. Guard rails: it is an
// explainer, so there is deliberately no verdict field.
type StoryPrologue struct {
	Title      string   `json:"title,omitempty"`       // <= 48 chars
	Overview   string   `json:"overview,omitempty"`    // 1-3 sentences
	KeyChanges []string `json:"key_changes,omitempty"` // concise bullets
	Risks      []string `json:"risks,omitempty"`       // concise bullets
	Diagram    string   `json:"diagram,omitempty"`     // Mermaid or empty
}

// StoryChapter is one thematic grouping of hunks. Chapters array position is
// the canonical display order — there is intentionally no Order field.
type StoryChapter struct {
	ID       string         `json:"id"`                // "ch1"
	Title    string         `json:"title"`             // <= 48 chars
	Summary  string         `json:"summary,omitempty"` // one-liner; must stand alone
	HunkRefs []StoryHunkRef `json:"hunk_refs"`
	Diagram  string         `json:"diagram,omitempty"` // Mermaid, mostly empty
}

// StoryHunkRef points at a diff hunk by (file_path, old_start). old_start is 0
// for new files (stage-cli convention).
type StoryHunkRef struct {
	FilePath string `json:"file_path"`
	OldStart int    `json:"old_start"` // 0 for new files
}

// StorySupportEntry is a group of hunks the story treats as second-class:
// mechanical churn, ignored files, or auto-repaired omissions. Reason explains
// why (free text, or the sentinels "auto-repaired" / "ignored" / "stub").
type StorySupportEntry struct {
	HunkRefs []StoryHunkRef `json:"hunk_refs"`
	Reason   string         `json:"reason"`
}

// StoryCoverage is the post-validation report. OK is true only when the story
// saved with zero repairs; saved-with-repairs is ok:false, auto_repaired:true.
type StoryCoverage struct {
	OK           bool     `json:"ok"`
	Indexed      int      `json:"indexed"` // total hunks in diff
	Placed       int      `json:"placed"`
	Missing      []string `json:"missing,omitempty"` // human "(file, oldStart)" ids
	Duplicated   []string `json:"duplicated,omitempty"`
	AutoRepaired bool     `json:"auto_repaired,omitempty"` // back-fill into Support triggered
}

// SharedLine is a comment's line range as sent in the last share.
type SharedLine struct {
	StartLine int `json:"start_line"`
	EndLine   int `json:"end_line"`
}

// CritJSONFile is the per-file section in review files.
type CritJSONFile struct {
	Status   string    `json:"status"`
	FileHash string    `json:"file_hash"`
	Comments []Comment `json:"comments"`
}

// populateLazyFile fills stats for a file that will be loaded on demand.
// When diskFallback is true (working-tree focus), missing numstat for
// added/untracked files is estimated from the on-disk file. Range/--pr
// focus must pass false so dirty trees / --remote don't contaminate stats.
func populateLazyFile(fe *FileEntry, fc vcs.FileChange, numstats map[string]vcs.NumstatEntry, diskFallback bool) {
	fe.Lazy = true
	fe.Comments = []Comment{}
	if ns, ok := numstats[fc.Path]; ok {
		fe.LazyAdditions = ns.Additions
		fe.LazyDeletions = ns.Deletions
	}
	if !diskFallback || fc.Status == "deleted" {
		return
	}
	data, err := os.ReadFile(fe.AbsPath)
	if err != nil {
		return
	}
	fe.ListedHash = fileHash(data)
	if _, ok := numstats[fc.Path]; !ok && (fc.Status == "untracked" || fc.Status == "added") {
		fe.LazyAdditions = strings.Count(string(data), "\n")
		if len(data) > 0 && data[len(data)-1] != '\n' {
			fe.LazyAdditions++
		}
	}
}

// populateEagerFile reads content and computes diffs for a file loaded at startup.
// The vcs parameter is used for computing diffs; pass nil to fall back to
// the git package-level functions.
// diffs holds hunks batchDiffs already computed, keyed by path; a file not in
// it is diffed on its own.
func populateEagerFile(fe *FileEntry, fc vcs.FileChange, baseRef, root string, vc vcs.VCS, diffs map[string][]vcs.DiffHunk) bool {
	if fc.Status != "deleted" {
		data, err := os.ReadFile(fe.AbsPath)
		if err != nil {
			return false
		}
		fe.Content = string(data)
		fe.FileHash = fileHash(data)
	}

	if fc.Status != "deleted" {
		if fc.Status == "added" || fc.Status == "untracked" {
			fe.DiffHunks = vcs.FileDiffUnifiedNewFile(fe.Content)
		} else {
			populateEagerFileDiff(fe, fc, baseRef, root, vc, diffs)
		}
	}

	fe.Comments = []Comment{}
	return true
}

// populateEagerFileDiff computes diff hunks for an eager-loaded file.
func populateEagerFileDiff(fe *FileEntry, fc vcs.FileChange, baseRef, root string, vc vcs.VCS, diffs map[string][]vcs.DiffHunk) {
	if hunks, ok := diffs[fc.Path]; ok {
		fe.DiffHunks = hunks
		return
	}
	hunks, err := diffHunksForFile(fc.Path, fc.OldPath, fc.Status, baseRef, root, false, vc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: diff failed for %s: %v\n", fc.Path, err)
	} else {
		fe.DiffHunks = hunks
	}
}

// eagerDiffPaths lists the files of changes that populateEagerFile diffs
// through the VCS: the eager ones that are neither new nor deleted, leaving
// out renames with an old path, which take the rename-aware git diff.
func eagerDiffPaths(changes []vcs.FileChange) []string {
	var paths []string
	for i, fc := range changes {
		if isLazyIndex(len(changes), i) {
			break
		}
		switch {
		case fc.Status == "deleted", fc.Status == "added", fc.Status == "untracked":
		case fc.Status == "renamed" && fc.OldPath != "":
		default:
			paths = append(paths, fc.Path)
		}
	}
	return paths
}

// batchDiffs diffs paths against baseRef in one call when the backend offers
// it (vcs.BatchFileDiffer), as jj does: each jj command snapshots the working
// copy, so one command per file dominates startup on a large repo. It returns
// nil when the backend has no batch diff or the call fails; any path missing
// from the result is diffed on its own.
func batchDiffs(v vcs.VCS, paths []string, baseRef, root string) map[string][]vcs.DiffHunk {
	bd, ok := v.(vcs.BatchFileDiffer)
	if !ok || len(paths) == 0 {
		return nil
	}
	// On error diffs may still hold the paths diffed before the failure; the
	// callers diff every missing path on its own.
	diffs, err := bd.FileDiffsUnifiedCtx(context.Background(), paths, baseRef, root, false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: batched diff failed, diffing the remaining files one at a time: %v\n", err)
	}
	return diffs
}

// NewSessionFromGit creates a session by auto-detecting changed files via git.
// It delegates to NewGitSession with a vcs.GitVCS backend.
// Retained for test compatibility; production code uses NewGitSession directly.
func NewSessionFromGit(ignorePatterns []string) (*Session, error) {
	return NewGitSession(&vcs.GitVCS{}, ignorePatterns)
}

// DetectVCSChanges resolves the base ref and returns the list of changed files using the vcs.VCS interface.
func DetectVCSChanges(vc vcs.VCS, root string, ignorePatterns []string) (branch, baseRef, resolvedBase string, changes []vcs.FileChange, err error) {
	branch, baseRef, resolvedBase, changes, _, err = detectVCSChangesAndScopes(vc, root, ignorePatterns)
	return branch, baseRef, resolvedBase, changes, err
}

func detectVCSChangesAndScopes(vc vcs.VCS, root string, ignorePatterns []string) (branch, baseRef, resolvedBase string, changes []vcs.FileChange, scopes []string, err error) {
	branch = vc.CurrentBranch()
	resolvedBase = vc.DefaultBranch()
	if branch != resolvedBase {
		baseRef, _ = vc.MergeBase(vc.DefaultBaseRef())
	}

	usedSnapshot := false
	if snapshotter, ok := vc.(vcs.InitialChangeSnapshotter); ok {
		changes, scopes, usedSnapshot, err = snapshotter.InitialChangesAndScopes(baseRef, root)
		if !usedSnapshot {
			changes = nil
			scopes = nil
		}
	}
	if !usedSnapshot && err == nil {
		if baseRef != "" {
			changes, err = vc.ChangedFilesFromBaseInDir(baseRef, root)
		} else {
			changes, err = vc.ChangedFilesOnDefaultInDir(root)
		}
	}
	if err != nil {
		return "", "", "", nil, nil, fmt.Errorf("detecting changes: %w", err)
	}
	changes = config.FilterIgnored(changes, ignorePatterns)
	changes = filterBinary(changes)

	if len(changes) == 0 {
		return "", "", "", nil, nil, ErrNoChangedFiles
	}
	return branch, baseRef, resolvedBase, changes, scopes, nil
}

// resolveSessionStartBaseRef pins BaseRef to HEAD when reviewing on the default
// branch. Without this, committing during a multi-round review clears the file
// list on round-complete because ChangedFilesOnDefaultInDir only diffs the
// working tree against the current HEAD.
func resolveSessionStartBaseRef(v vcs.VCS, branch, resolvedBase, baseRef, repoRoot string) (string, error) {
	if baseRef != "" || branch != resolvedBase {
		return baseRef, nil
	}
	if v == nil || v.Name() != "git" {
		return baseRef, nil
	}
	sha, err := vcs.HeadSHAInDir(repoRoot)
	if err != nil {
		return "", fmt.Errorf("resolving session start HEAD: %w", err)
	}
	return sha, nil
}

// changedFilesForSession returns changed files for git-mode refresh. When
// BaseRef is set (feature-branch merge-base or default-branch session start),
// diffs from that ref to the working tree; otherwise falls back to working-tree-only.
func changedFilesForSession(v vcs.VCS, baseRef, repoRoot string) ([]vcs.FileChange, error) {
	if baseRef != "" {
		return v.ChangedFilesFromBaseInDir(baseRef, repoRoot)
	}
	return v.ChangedFilesOnDefaultInDir(repoRoot)
}

// baseRefForWorkingTreeDiscovery returns the diff base for rebuilding the
// working-tree file list. On a feature branch this is always the merge-base
// with the default branch (not the session's current BaseRef, which may still
// hold a range-focus SHA). On the default branch it uses the session-pinned
// start HEAD when set.
func (s *Session) baseRefForWorkingTreeDiscovery(v vcs.VCS) (string, error) {
	s.mu.RLock()
	sessionBase := s.BaseRef
	branch := s.Branch
	s.mu.RUnlock()

	if branch != v.DefaultBranch() {
		return v.MergeBase(v.DefaultBaseRef())
	}
	if sessionBase != "" {
		return sessionBase, nil
	}
	return "", nil
}

// NewGitSession creates a session by auto-detecting changed files using the given VCS backend.
// This is the VCS-agnostic equivalent of NewSessionFromGit.
func NewGitSession(v vcs.VCS, ignorePatterns []string) (*Session, error) {
	return newGitSession(v, ignorePatterns, true)
}

// NewGitSessionLenient is like NewGitSession but tolerates an empty working tree.
// Used when --pr/--range focus will rebuild the file list via SetFocus.
func NewGitSessionLenient(v vcs.VCS, ignorePatterns []string) (*Session, error) {
	return newGitSession(v, ignorePatterns, false)
}

// newGitSession is the implementation behind NewGitSession. When
// requireChanges is false, an empty working-tree diff produces a session with
// no files instead of returning ErrNoChangedFiles — callers that apply a
// --pr/--range focus rebuild the file list via SetFocus, so the working-tree
// diff is irrelevant. See issue #471.
func newGitSession(v vcs.VCS, ignorePatterns []string, requireChanges bool) (*Session, error) {
	root, err := v.RepoRoot()
	if err != nil {
		return nil, fmt.Errorf("not a %s repository: %w", v.Name(), err)
	}

	branch, baseRef, resolvedBase, changes, initialScopes, err := detectVCSChangesAndScopes(v, root, ignorePatterns)
	if errors.Is(err, ErrNoChangedFiles) && !requireChanges {
		// DetectVCSChanges zeroes its return values on the empty path; recover
		// the metadata so the session reports the correct branch/base.
		branch = v.CurrentBranch()
		resolvedBase = v.DefaultBranch()
		if branch != resolvedBase {
			baseRef, _ = v.MergeBase(v.DefaultBaseRef())
		}
		err = nil
	}
	if err != nil {
		return nil, err
	}

	baseRef, err = resolveSessionStartBaseRef(v, branch, resolvedBase, baseRef, root)
	if err != nil {
		return nil, err
	}

	genRules, _ := vcs.ParseGeneratedRules(root)

	s := &Session{
		VCS:                 v,
		Mode:                "git",
		Branch:              branch,
		BaseRef:             baseRef,
		BaseBranchName:      resolvedBase,
		RepoRoot:            root,
		ReviewRound:         1,
		IgnorePatterns:      ignorePatterns,
		generatedRules:      genRules,
		subscribers:         make(map[chan SSEEvent]struct{}),
		roundComplete:       make(chan struct{}, 1),
		awaitingFirstReview: true,
		Focus:               Focus{Kind: FocusWorkingTree, BaseRef: baseRef, BaseBranchName: resolvedBase},
	}

	var numstats map[string]vcs.NumstatEntry
	if len(changes) > lazyFileThreshold && baseRef != "" {
		var nsErr error
		numstats, nsErr = v.DiffNumstat(baseRef, root)
		if nsErr != nil {
			fmt.Fprintf(os.Stderr, "Warning: numstat failed: %v\n", nsErr)
		}
	}

	diffs := batchDiffs(v, eagerDiffPaths(changes), baseRef, root)
	for i, fc := range changes {
		absPath := filepath.Join(root, fc.Path)
		fe := &FileEntry{
			Path:      fc.Path,
			OldPath:   fc.OldPath,
			AbsPath:   absPath,
			Status:    fc.Status,
			FileType:  detectFileType(config.LanguageRules{}, fc.Path),
			Generated: vcs.IsGenerated(fc.Path, s.generatedRules),
		}

		if isLazyIndex(len(changes), i) {
			populateLazyFile(fe, fc, numstats, true)
		} else if !populateEagerFile(fe, fc, baseRef, root, v, diffs) {
			continue
		}
		s.Files = append(s.Files, fe)
	}
	if len(initialScopes) > 0 {
		seedAvailableScopes(baseRef, initialScopes)
	}

	return s, nil
}

// canonicalAbsPath resolves p to an absolute path and evaluates symlinks.
// On macOS, /var/folders/... and /private/var/folders/... refer to the same
// location; normalizing here keeps filepath.Rel against git's repo root stable.
func canonicalAbsPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return abs, nil //nolint:nilerr // best-effort: path may not exist yet
	}
	return resolved, nil
}

// canonicalRepoRoot evaluates symlinks on a VCS repo root so it matches
// canonicalAbsPath output from expandAndDedupPaths.
func canonicalRepoRoot(root string) string {
	if root == "" {
		return ""
	}
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return root
	}
	return resolved
}

// expandAndDedupPaths expands directory paths into files and deduplicates the result.
func expandAndDedupPaths(paths []string, ignorePatterns []string) ([]string, error) {
	var expandedPaths []string
	for _, p := range paths {
		absPath, err := canonicalAbsPath(p)
		if err != nil {
			return nil, fmt.Errorf("resolving path %s: %w", p, err)
		}
		info, err := os.Stat(absPath)
		if err != nil {
			return nil, fmt.Errorf("file not found: %s", p)
		}
		if info.IsDir() {
			expandedPaths = append(expandedPaths, walkDirectory(absPath, ignorePatterns)...)
		} else {
			expandedPaths = append(expandedPaths, absPath)
		}
	}

	seen := make(map[string]bool, len(expandedPaths))
	unique := expandedPaths[:0]
	for _, p := range expandedPaths {
		if !seen[p] {
			seen[p] = true
			unique = append(unique, p)
		}
	}
	return unique, nil
}

// resolveGitContext returns vcs.VCS repo state for file-mode sessions.
func resolveGitContext() (root, branch, baseRef, baseBranchName string, vc vcs.VCS) {
	vc = vcs.DetectVCS("")
	if vc == nil {
		return "", "", "", "", nil
	}
	root, _ = vc.RepoRoot()
	branch = vc.CurrentBranch()
	resolvedBase := vc.DefaultBranch()
	baseBranchName = resolvedBase
	if branch != resolvedBase {
		baseRef, _ = vc.MergeBase(vc.DefaultBaseRef())
	}
	return root, branch, baseRef, baseBranchName, vc
}

// NewSessionFromFiles creates a session from explicitly provided file or directory paths.
// When a directory is passed, all files within it are included recursively.
// The base branch is read from DefaultBranch(), which respects defaultBranchOverride
// set by resolveServerConfig(). See NewSessionFromGit for rationale.
func NewSessionFromFiles(paths []string, ignorePatterns []string) (*Session, error) {
	if len(paths) == 0 {
		return nil, fmt.Errorf("no files provided")
	}

	expandedPaths, err := expandAndDedupPaths(paths, ignorePatterns)
	if err != nil {
		return nil, err
	}
	if len(expandedPaths) == 0 {
		return nil, fmt.Errorf("no files found")
	}

	root, branch, baseRef, baseBranchName, vc := resolveGitContext()
	if root == "" {
		root = filepath.Dir(expandedPaths[0])
	}
	root = canonicalRepoRoot(root)

	genRules, _ := vcs.ParseGeneratedRules(root)

	s := &Session{
		VCS:                 vc,
		Mode:                "files",
		Branch:              branch,
		BaseRef:             baseRef,
		BaseBranchName:      baseBranchName,
		RepoRoot:            root,
		ReviewRound:         1,
		IgnorePatterns:      ignorePatterns,
		generatedRules:      genRules,
		subscribers:         make(map[chan SSEEvent]struct{}),
		roundComplete:       make(chan struct{}, 1),
		awaitingFirstReview: true,
		Focus:               Focus{Kind: FocusWorkingTree, BaseRef: baseRef, BaseBranchName: baseBranchName},
	}

	for _, absPath := range expandedPaths {
		relPath := absPath
		if root != "" {
			if rel, err := filepath.Rel(root, absPath); err == nil {
				slash := filepath.ToSlash(rel)
				// On Windows filepath.Rel can succeed across drives /
				// short-name boundaries with a useless ../../../... result;
				// fall back to the absolute path in that case so downstream
				// (git diff, picker labels) at least sees a stable string.
				if strings.HasPrefix(slash, "../") || slash == ".." {
					relPath = filepath.ToSlash(absPath)
				} else {
					// Stored in review JSON (cross-platform artefact) and used as
					// the file key — keep separators POSIX on every host OS.
					relPath = slash
				}
			}
		}

		data, err := os.ReadFile(absPath)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", absPath, err)
		}

		fe := &FileEntry{
			Path:      relPath,
			AbsPath:   absPath,
			Status:    "modified",
			FileType:  detectFileType(config.LanguageRules{}, relPath),
			Content:   string(data),
			FileHash:  fileHash(data),
			Comments:  []Comment{},
			Generated: vcs.IsGenerated(relPath, s.generatedRules),
		}

		if vc != nil {
			hunks, diffErr := vc.FileDiffUnified(relPath, baseRef, root, false)
			if diffErr != nil {
				fmt.Fprintf(os.Stderr, "Warning: diff failed for %s: %v\n", relPath, diffErr)
			} else {
				fe.DiffHunks = hunks
			}
		}

		s.Files = append(s.Files, fe)
	}

	s.captureBaselineAndPersist()

	return s, nil
}

// captureBaselineAndPersist captures the R1 baseline (idempotent so resumed
// sessions are unaffected) and best-effort writes the sidecar to disk.
//
// Skips the sidecar write when the identity would fall back to RepoRoot —
// this path runs before applySessionOverrides has a chance to assign
// ReviewFilePath / OutputDir. The first WriteFiles or round-complete will
// re-emit the sidecar at the canonical centralized path.
//
// Pre-SetSession only — caller is the constructor and no concurrent readers
// exist. See plan v4 §Lock discipline.
func (s *Session) captureBaselineAndPersist() {
	s.captureRoundSnapshot(s.ReviewRound)
	if s.Ephemeral || (s.ReviewFilePath == "" && s.OutputDir == "") {
		return
	}
	if len(s.RoundSnapshots) == 0 {
		return
	}
	identity := s.critJSONPath()
	// MIGRATION-REMOVAL: ensure folder layout up front so a stale flat
	// review file doesn't fail the sidecar write below.
	sidecar := ReviewPathsFor(identity).Snapshots
	if err := SaveSnapshotsFile(sidecar, SnapshotsFile{
		RoundSnapshots: CloneRoundSnapshots(s.RoundSnapshots),
	}); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: write snapshots sidecar at construction: %v\n", err)
	}
}

// walkDirectory recursively walks a directory and returns all file paths,
// skipping hidden directories and common non-text directories.
//
// Ordering: at each depth, recurse into subdirectories (alphabetical) before
// listing files (alphabetical). This matches the "directories before files at
// each depth" grouping users expect when passing a directory like `crit .` —
// and the frontend now preserves backend order in files mode, so this is the
// single source of truth for display order.
func walkDirectory(dir string, ignorePatterns []string) []string {
	var files []string
	walkDirSubsFirst(dir, dir, ignorePatterns, &files)
	return files
}

// walkDirSubsFirst is the recursive helper for walkDirectory. It reads dir
// (os.ReadDir returns entries sorted by name), recurses into subdirectories
// first, then appends files. ignorePatterns are matched relative to root
// (the original argument), not the current dir. Best-effort: inaccessible
// directories are silently skipped.
func walkDirSubsFirst(dir, root string, ignorePatterns []string, out *[]string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return // best-effort: skip inaccessible dirs
	}
	var subdirs, fileEntries []os.DirEntry
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if e.IsDir() {
			if vcs.SkipDirs[name] {
				continue
			}
			if dirIgnored(filepath.Join(dir, name), root, ignorePatterns) {
				continue
			}
			subdirs = append(subdirs, e)
			continue
		}
		lowerName := strings.ToLower(name)
		if strings.HasSuffix(lowerName, ".min.js") || strings.HasSuffix(lowerName, ".min.css") {
			continue
		}
		ext := strings.ToLower(filepath.Ext(name))
		if isBinaryExtension(ext) {
			continue
		}
		if fileIgnored(filepath.Join(dir, name), root, ignorePatterns) {
			continue
		}
		fileEntries = append(fileEntries, e)
	}
	for _, d := range subdirs {
		walkDirSubsFirst(filepath.Join(dir, d.Name()), root, ignorePatterns, out)
	}
	for _, f := range fileEntries {
		*out = append(*out, filepath.Join(dir, f.Name()))
	}
}

// fileIgnored reports whether the file at full (relative to root) matches any
// ignore pattern. Best-effort: if the relative path can't be computed, the
// file is not skipped.
func fileIgnored(full, root string, ignorePatterns []string) bool {
	relPath, err := filepath.Rel(root, full)
	if err != nil {
		return false
	}
	for _, pat := range ignorePatterns {
		if config.MatchPattern(pat, relPath) {
			return true
		}
	}
	return false
}

// dirIgnored reports whether the directory at full (relative to root) matches
// any "dir/" ignore pattern. Non-slash-suffixed patterns (e.g. bare "node_modules")
// are intentionally skipped — they apply per-file via fileIgnored. Pruning only
// fires for explicit trailing-slash patterns. Best-effort: if the relative path
// can't be computed, the directory is not pruned.
func dirIgnored(full, root string, ignorePatterns []string) bool {
	relPath, err := filepath.Rel(root, full)
	if err != nil {
		return false
	}
	dirPath := filepath.ToSlash(relPath) + "/"
	for _, pat := range ignorePatterns {
		if !strings.HasSuffix(pat, "/") {
			continue
		}
		if config.MatchPattern(pat, dirPath) {
			return true
		}
	}
	return false
}

// filterBinary removes files with binary extensions from a change list.
func filterBinary(changes []vcs.FileChange) []vcs.FileChange {
	filtered := changes[:0:0]
	for _, fc := range changes {
		if !isBinaryExtension(strings.ToLower(filepath.Ext(fc.Path))) {
			filtered = append(filtered, fc)
		}
	}
	return filtered
}

// isBinaryExtension returns true for file extensions that are typically binary.
func isBinaryExtension(ext string) bool {
	switch ext {
	case ".png", ".jpg", ".jpeg", ".gif", ".bmp", ".ico", ".webp", ".svg",
		".mp3", ".mp4", ".wav", ".avi", ".mov", ".mkv",
		".zip", ".tar", ".gz", ".bz2", ".xz", ".7z", ".rar",
		".exe", ".dll", ".so", ".dylib", ".bin",
		".pdf", ".doc", ".docx", ".xls", ".xlsx", ".ppt", ".pptx",
		".woff", ".woff2", ".ttf", ".otf", ".eot",
		".pyc", ".class", ".o", ".a":
		return true
	}
	return false
}

// detectFileType returns the file type a `languages` rule sets for path, or
// else "markdown" for .md files and "code" for everything else.
func detectFileType(languages config.LanguageRules, path string) string {
	if fileType, ok := languages.FileType(path); ok {
		return fileType
	}
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".md" || ext == ".markdown" || ext == ".mdown" {
		return "markdown"
	}
	return "code"
}

// SetLanguages applies the `languages` config: files a rule matches are
// reclassified now, and files added later go through the same rules. Call it
// once, before the session is served.
func (s *Session) SetLanguages(languages config.LanguageRules) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.languages = languages
	for _, f := range s.Files {
		if f.FileType == "markdown" || f.FileType == "code" {
			f.FileType = detectFileType(languages, f.Path)
		}
	}
}

// FileByPath returns the FileEntry for a given relative path, or nil.
func (s *Session) FileByPath(path string) *FileEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, f := range s.Files {
		if f.Path == path {
			return f
		}
	}
	return nil
}

// extractAnchor returns the joined text of lines[startLine..endLine] (1-indexed)
// from the given content. Returns empty string if lines are out of range.
func extractAnchor(content string, startLine, endLine int) string {
	if startLine <= 0 || endLine < startLine || content == "" {
		return ""
	}
	lines := diff.SplitLines(content)
	if startLine > len(lines) {
		return ""
	}
	end := endLine
	if end > len(lines) {
		end = len(lines)
	}
	return strings.Join(lines[startLine-1:end], "\n")
}

// AddComment adds a comment to a specific file.
func (s *Session) AddComment(filePath string, startLine, endLine int, side, body, quote, author, userID string) (Comment, bool) {
	c, err := s.AddCommentWithFileHash(filePath, startLine, endLine, side, body, quote, author, userID, "")
	return c, err == nil
}

// AddCommentWithFileHash adds a line comment if its optional file hash still
// matches. Old-side comments point at the base version, which a working-tree
// edit does not change, so they skip the check.
func (s *Session) AddCommentWithFileHash(filePath string, startLine, endLine int, side, body, quote, author, userID, expectedHash string) (Comment, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fileByPathLocked(filePath)
	if f == nil {
		return Comment{}, os.ErrNotExist
	}
	if expectedHash != "" && side != "old" && f.FileHash != expectedHash {
		return Comment{}, ErrCommentFileChanged
	}

	// For old-side comments, line numbers reference the base version of the file,
	// not the working tree. Extract anchor from the base ref content.
	var anchor string
	if side == "old" && s.BaseRef != "" {
		var baseContent string
		if s.VCS != nil {
			baseContent, _ = s.VCS.FileContentAtRef(filePath, s.BaseRef, s.RepoRoot)
		} else {
			baseContent = vcs.FileContentAtRef(filePath, s.BaseRef, s.RepoRoot)
		}
		anchor = extractAnchor(baseContent, startLine, endLine)
	} else {
		anchor = extractAnchor(f.Content, startLine, endLine)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	c := StampWithFocus(Comment{
		ID:          RandomCommentID(),
		StartLine:   startLine,
		EndLine:     endLine,
		Side:        side,
		Body:        body,
		Quote:       quote,
		Anchor:      anchor,
		Author:      author,
		UserID:      userID,
		Scope:       "line",
		CreatedAt:   now,
		UpdatedAt:   now,
		ReviewRound: s.ReviewRound,
	}, s.Focus)
	f.Comments = append(f.Comments, c)
	s.scheduleWrite()
	return c, nil
}

// AddFileComment adds a file-level comment (not tied to specific lines).
func (s *Session) AddFileComment(filePath, body, author, userID string) (Comment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.fileByPathLocked(filePath)
	if f == nil {
		return Comment{}, false
	}
	now := time.Now().UTC().Format(time.RFC3339)
	c := StampWithFocus(Comment{
		ID:          RandomCommentID(),
		Body:        body,
		Author:      author,
		UserID:      userID,
		Scope:       "file",
		CreatedAt:   now,
		UpdatedAt:   now,
		ReviewRound: s.ReviewRound,
	}, s.Focus)
	f.Comments = append(f.Comments, c)
	s.scheduleWrite()
	return c, true
}

// AddLivePin appends a live-mode pin (zero lines, DOMAnchor set) to a
// file. If no FileEntry exists for filePath yet, one is auto-created — live
// sessions start with an empty Files slice and routes register lazily on
// first pin.
func (s *Session) AddLivePin(filePath, body, author, userID string, anchor *DOMAnchor) (Comment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fe := s.fileByPathLocked(filePath)
	if fe == nil {
		fe = &FileEntry{
			Path:     filePath,
			FileType: "live-route",
			Status:   "added",
		}
		s.Files = append(s.Files, fe)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	// Compute next PinNumber as max(existing PinNumbers across the session) + 1.
	// Pin numbers are GLOBAL within a review (REVISION). Gap semantics: deleting
	// a non-top pin leaves the gap empty — the next add gets max+1, NOT the
	// gap. Example: pins 1,2,3 → delete 2 → next add is 4. This preserves
	// stable identifiers for users referring to "pin #N" after a delete.
	//
	// Caveat: deleting the top pin and immediately adding another DOES reuse
	// that number (4 → delete 4 → add gets 4 again). That's acceptable for the
	// live-mode workflow today; tightening it would require a persisted
	// session-scoped counter (CritJSON.NextPinNumber).
	//
	// O(N×M) scan is fine at this scale: live sessions are bounded to a
	// handful of routes with <50 pins total. Profile before caching.
	nextNum := 1
	for _, file := range s.Files {
		for _, existing := range file.Comments {
			if existing.PinNumber >= nextNum {
				nextNum = existing.PinNumber + 1
			}
		}
	}
	c := Comment{
		ID:          RandomCommentID(),
		StartLine:   0,
		EndLine:     0,
		Body:        body,
		Author:      author,
		UserID:      userID,
		DOMAnchor:   anchor,
		PinNumber:   nextNum,
		CreatedAt:   now,
		UpdatedAt:   now,
		ReviewRound: s.ReviewRound,
	}
	fe.Comments = append(fe.Comments, c)
	s.scheduleWrite()
	return c, true
}

// AddReviewComment adds a review-level comment (not tied to any file).
func (s *Session) AddReviewComment(body, author, userID string) Comment {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC().Format(time.RFC3339)
	c := StampWithFocus(Comment{
		ID:          randomReviewCommentID(),
		Body:        body,
		Author:      author,
		UserID:      userID,
		Scope:       "review",
		CreatedAt:   now,
		UpdatedAt:   now,
		ReviewRound: s.ReviewRound,
	}, s.Focus)
	s.reviewComments = append(s.reviewComments, c)
	s.scheduleWrite()
	return c
}

// GetReviewComments returns a copy of all review-level comments visible
// in the current focus, with staleness annotated.
func (s *Session) GetReviewComments() []Comment {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Comment, 0, len(s.reviewComments))
	seen := make(map[string]struct{}, len(s.reviewComments))
	focusKey := focusKeyFor(s.Focus)
	for _, c := range s.reviewComments {
		if !visibleInFocusKey(c, focusKey, s.Focus) {
			continue
		}
		if c.ID != "" {
			if _, ok := seen[c.ID]; ok {
				continue
			}
			seen[c.ID] = struct{}{}
		}
		out = append(out, c)
	}
	return out
}

// UpdateReviewComment updates a review-level comment by ID.
func (s *Session) UpdateReviewComment(id, body string) (Comment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.reviewComments {
		if c.ID == id {
			s.reviewComments[i].Body = body
			s.reviewComments[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			s.scheduleWrite()
			return s.reviewComments[i], true
		}
	}
	return Comment{}, false
}

// DeleteReviewComment deletes a review-level comment by ID. Review-level
// comments are local-only (not synced to GitHub PR review comments), so there
// is no upstream record to delete. The local tombstone stops the next write
// from re-adding the comment from disk.
func (s *Session) DeleteReviewComment(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.reviewComments {
		if c.ID == id {
			s.reviewComments = append(s.reviewComments[:i], s.reviewComments[i+1:]...)
			s.trackDeletedComment(reviewCommentTombstones, id)
			s.scheduleWrite()
			return true
		}
	}
	return false
}

// ResolveReviewComment sets or clears the resolved flag on a review-level comment.
// On a false -> true transition, ResolvedRound is stamped from s.ReviewRound.
// On a true -> false transition, ResolvedRound is cleared to 0.
func (s *Session) ResolveReviewComment(id string, resolved bool) (Comment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.reviewComments {
		if c.ID == id {
			s.reviewComments[i].Resolved = resolved
			if resolved {
				s.reviewComments[i].ResolvedRound = s.ReviewRound
			} else {
				s.reviewComments[i].ResolvedRound = 0
			}
			s.reviewComments[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			s.markResolvedDirtyLocked(id)
			s.scheduleWrite()
			return s.reviewComments[i], true
		}
	}
	return Comment{}, false
}

// FindReviewCommentByID looks up a review-level comment by ID. Unlike
// GetReviewComments it does not filter by focus.
func (s *Session) FindReviewCommentByID(id string) (Comment, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.reviewComments {
		if c.ID == id {
			return c, true
		}
	}
	return Comment{}, false
}

// SetReviewCommentLive marks a review-level comment as live (sent to an agent).
func (s *Session) SetReviewCommentLive(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.reviewComments {
		if c.ID == id {
			s.reviewComments[i].Live = true
			s.scheduleWrite()
			return true
		}
	}
	return false
}

// AddReviewCommentReply adds a reply to a review-level comment.
func (s *Session) AddReviewCommentReply(commentID, body, author, userID string) (Reply, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.reviewComments {
		if c.ID == commentID {
			now := time.Now().UTC().Format(time.RFC3339)
			r := Reply{
				ID:          RandomReplyID(),
				Body:        body,
				Author:      author,
				UserID:      userID,
				CreatedAt:   now,
				ReviewRound: s.ReviewRound,
			}
			s.reviewComments[i].Replies = append(s.reviewComments[i].Replies, r)
			s.reviewComments[i].Resolved = false
			s.reviewComments[i].ResolvedRound = 0
			s.reviewComments[i].UpdatedAt = now
			s.markResolvedDirtyLocked(commentID)
			s.scheduleWrite()
			return r, true
		}
	}
	return Reply{}, false
}

// UpdateReviewCommentReply updates a reply's body on a review-level comment.
func (s *Session) UpdateReviewCommentReply(commentID, replyID, body string) (Reply, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.reviewComments {
		if c.ID == commentID {
			for j, r := range c.Replies {
				if r.ID == replyID {
					s.reviewComments[i].Replies[j].Body = body
					s.reviewComments[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
					s.scheduleWrite()
					return s.reviewComments[i].Replies[j], true
				}
			}
			return Reply{}, false
		}
	}
	return Reply{}, false
}

// DeleteReviewCommentReply removes a reply from a review-level comment.
// Review-level threads are local-only, so a straight removal is safe.
func (s *Session) DeleteReviewCommentReply(commentID, replyID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, c := range s.reviewComments {
		if c.ID == commentID {
			for j, r := range c.Replies {
				if r.ID == replyID {
					s.reviewComments[i].Replies = append(s.reviewComments[i].Replies[:j], s.reviewComments[i].Replies[j+1:]...)
					s.reviewComments[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
					s.markReplyDeletedLocked(replyID)
					s.scheduleWrite()
					return true
				}
			}
			return false
		}
	}
	return false
}

// UpdateComment updates a comment in a specific file.
func (s *Session) UpdateComment(filePath, id, body string) (Comment, bool) {
	c, ok, _ := s.UpdateCommentWithAnchor(filePath, id, body, nil)
	return c, ok
}

// UpdateCommentWithAnchor updates a comment's body and optionally its DOMAnchor.
// - body == "" leaves the body unchanged.
// - newAnchor == nil leaves the existing anchor unchanged.
// - newAnchor != nil requires the existing comment to be a live pin.
// Returns (comment, true, "") on success.
func (s *Session) UpdateCommentWithAnchor(filePath, id, body string, newAnchor *DOMAnchor) (Comment, bool, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fe, i := s.locateFileCommentLocked(filePath, id)
	if fe == nil {
		return Comment{}, false, "not_found"
	}
	c := &fe.Comments[i]
	if newAnchor != nil && c.DOMAnchor == nil {
		return Comment{}, false, "anchor_on_code_comment"
	}
	if body != "" {
		c.Body = body
	}
	if newAnchor != nil {
		c.DOMAnchor = newAnchor
	}
	c.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	s.scheduleWrite()
	return *c, true, ""
}

// PatchCommentDrift partially updates the live-pin drift fields on a
// comment. Pointer arguments distinguish "not set" from "set to zero/false":
// only non-nil arguments are written. Returns the updated comment and true
// on success; (zero, false) when the comment is not found.
func (s *Session) PatchCommentDrift(filePath, id string, drifted *bool, driftedOnRound *int) (Comment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fe, i := s.locateFileCommentLocked(filePath, id)
	if fe == nil {
		return Comment{}, false
	}
	c := &fe.Comments[i]
	if drifted != nil {
		c.Drifted = *drifted
	}
	if driftedOnRound != nil {
		c.DriftedOnRound = *driftedOnRound
	}
	c.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	s.scheduleWrite()
	return *c, true
}

// SetCommentResolved sets or clears the resolved flag on a comment.
// On a false -> true transition, ResolvedRound is stamped from s.ReviewRound.
// On a true -> false transition, ResolvedRound is cleared to 0.
func (s *Session) SetCommentResolved(filePath, id string, resolved bool) (Comment, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, i := s.locateFileCommentLocked(filePath, id)
	if f == nil {
		return Comment{}, false
	}
	f.Comments[i].Resolved = resolved
	if resolved {
		f.Comments[i].ResolvedRound = s.ReviewRound
	} else {
		f.Comments[i].ResolvedRound = 0
	}
	f.Comments[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	s.markResolvedDirtyLocked(id)
	s.scheduleWrite()
	return f.Comments[i], true
}

// SetCommentLive marks a comment as live (sent to an agent).
func (s *Session) SetCommentLive(filePath, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, i := s.locateFileCommentLocked(filePath, id)
	if f == nil {
		return false
	}
	f.Comments[i].Live = true
	s.scheduleWrite()
	return true
}

// DeleteComment deletes a comment from a specific file. The record is always
// spliced out locally. Provider-owned comments are queued for remote deletion
// on the next push. trackDeletedComment guards against a concurrent reload
// from disk resurrecting the just-removed entry before the next save.
// deleteResult is the tri-state outcome of an authorized delete. Plain bool
// can't distinguish "not found" from "forbidden" — handlers need both to
// return the right HTTP status.
type deleteResult int

const (
	deleteResultDeleted deleteResult = iota
	deleteResultNotFound
	deleteResultForbidden
)

// DeleteFileCommentAs is the authorization-aware variant of DeleteComment.
// When the comment carries a non-empty UserID, requesterID must match;
// otherwise (legacy / unauthed) anyone may delete. Replies cascade with the
// parent struct.
func (s *Session) DeleteFileCommentAs(filePath, id, requesterID string) deleteResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, i := s.locateFileCommentLocked(filePath, id)
	if f == nil {
		return deleteResultNotFound
	}
	c := f.Comments[i]
	if c.UserID != "" && c.UserID != requesterID {
		return deleteResultForbidden
	}
	if c.GitHubID != 0 {
		s.appendPendingRemoteDelete(RemoteRef{Forge: forge.GitHub, ChangeNumber: s.Focus.ChangeNumber, CommentID: c.GitHubID})
	}
	if c.GitLabNoteID != 0 && c.GitLabDiscussionID != "" {
		s.appendPendingRemoteDelete(RemoteRef{Forge: forge.GitLab, ChangeNumber: s.Focus.ChangeNumber, CommentID: c.GitLabNoteID, ThreadID: c.GitLabDiscussionID})
	}
	f.Comments = append(f.Comments[:i], f.Comments[i+1:]...)
	s.trackDeletedComment(f.Path, id)
	s.scheduleWrite()
	return deleteResultDeleted
}

func (s *Session) DeleteComment(filePath, id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, i := s.locateFileCommentLocked(filePath, id)
	if f == nil {
		return false
	}
	c := f.Comments[i]
	if c.GitHubID != 0 {
		s.appendPendingRemoteDelete(RemoteRef{Forge: forge.GitHub, ChangeNumber: s.Focus.ChangeNumber, CommentID: c.GitHubID})
	}
	if c.GitLabNoteID != 0 && c.GitLabDiscussionID != "" {
		s.appendPendingRemoteDelete(RemoteRef{Forge: forge.GitLab, ChangeNumber: s.Focus.ChangeNumber, CommentID: c.GitLabNoteID, ThreadID: c.GitLabDiscussionID})
	}
	f.Comments = append(f.Comments[:i], f.Comments[i+1:]...)
	s.trackDeletedComment(f.Path, id)
	s.scheduleWrite()
	return true
}

// appendPendingRemoteDelete queues a provider comment without duplicates.
// Caller must hold s.mu.
func (s *Session) appendPendingRemoteDelete(ref RemoteRef) {
	if ref.CommentID == 0 || ref.Forge == "" {
		return
	}
	for _, existing := range s.pendingRemoteDeletes {
		if existing == ref {
			return
		}
	}
	s.pendingRemoteDeletes = append(s.pendingRemoteDeletes, ref)
}

// reviewCommentTombstones is the deletedCommentIDs key for review-level
// comments. It contains NUL, so it never collides with a file path.
const reviewCommentTombstones = "\x00review"

// trackDeletedComment records a comment ID as deleted so the merge logic does
// not re-add it from disk. filePath is the comment's file, or
// reviewCommentTombstones for a review-level comment. Caller must hold s.mu.
func (s *Session) trackDeletedComment(filePath, id string) {
	if s.deletedCommentIDs == nil {
		s.deletedCommentIDs = make(map[string]map[string]struct{})
	}
	if s.deletedCommentIDs[filePath] == nil {
		s.deletedCommentIDs[filePath] = make(map[string]struct{})
	}
	s.deletedCommentIDs[filePath][id] = struct{}{}
}

// RefreshFileContent re-reads all file content from disk.
// No-op under FocusRange: content is pinned to the head SHA blob, not the working tree.
func (s *Session) RefreshFileContent() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.Focus.Kind == FocusRange {
		return
	}
	for _, f := range s.Files {
		if f.AbsPath == "" || f.Lazy {
			continue
		}
		data, err := os.ReadFile(f.AbsPath)
		if err != nil {
			continue
		}
		newHash := fileHash(data)
		if newHash != f.FileHash {
			f.Content = string(data)
			f.FileHash = newHash
		}
	}
}

// AddReply adds a reply to a specific comment on a file.
func (s *Session) AddReply(filePath, commentID, body, author, userID string) (Reply, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, i := s.locateFileCommentLocked(filePath, commentID)
	if f == nil {
		return Reply{}, false
	}
	now := time.Now().UTC().Format(time.RFC3339)
	r := Reply{
		ID:          RandomReplyID(),
		Body:        body,
		Author:      author,
		UserID:      userID,
		CreatedAt:   now,
		ReviewRound: s.ReviewRound,
	}
	f.Comments[i].Replies = append(f.Comments[i].Replies, r)
	f.Comments[i].Resolved = false
	f.Comments[i].ResolvedRound = 0
	f.Comments[i].UpdatedAt = now
	s.markResolvedDirtyLocked(commentID)
	s.scheduleWrite()
	return r, true
}

// UpdateReply updates a reply's body on a specific comment.
func (s *Session) UpdateReply(filePath, commentID, replyID, body string) (Reply, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, i := s.locateFileCommentLocked(filePath, commentID)
	if f == nil {
		return Reply{}, false
	}
	for j, r := range f.Comments[i].Replies {
		if r.ID == replyID {
			f.Comments[i].Replies[j].Body = body
			f.Comments[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			s.scheduleWrite()
			return f.Comments[i].Replies[j], true
		}
	}
	return Reply{}, false
}

// DeleteReply removes a reply from a specific comment. Provider-owned replies
// are queued for remote deletion on the next push.
func (s *Session) DeleteReply(filePath, commentID, replyID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, i := s.locateFileCommentLocked(filePath, commentID)
	if f == nil {
		return false
	}
	for j, r := range f.Comments[i].Replies {
		if r.ID == replyID {
			if r.GitHubID != 0 {
				s.appendPendingRemoteDelete(RemoteRef{Forge: forge.GitHub, ChangeNumber: s.Focus.ChangeNumber, CommentID: r.GitHubID})
			}
			if r.GitLabNoteID != 0 && r.GitLabDiscussionID != "" {
				s.appendPendingRemoteDelete(RemoteRef{Forge: forge.GitLab, ChangeNumber: s.Focus.ChangeNumber, CommentID: r.GitLabNoteID, ThreadID: r.GitLabDiscussionID})
			}
			f.Comments[i].Replies = append(f.Comments[i].Replies[:j], f.Comments[i].Replies[j+1:]...)
			f.Comments[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			s.markReplyDeletedLocked(replyID)
			s.scheduleWrite()
			return true
		}
	}
	return false
}

// GetComments returns comments for a specific file that are visible in the
// current focus, with staleness annotated.
func (s *Session) GetComments(filePath string) []Comment {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f := s.fileByPathLocked(filePath)
	if f == nil {
		return []Comment{}
	}
	return visibleCommentsLocked(f.Comments, focusKeyFor(s.Focus), s.Focus)
}

// GetVisibleComments returns every file's comments that are visible in the
// current focus, keyed by path. Files with no visible comments are left out.
// The page uses it to show comments on files whose diffs have not loaded.
func (s *Session) GetVisibleComments() map[string][]Comment {
	s.mu.RLock()
	defer s.mu.RUnlock()
	focusKey := focusKeyFor(s.Focus)
	result := make(map[string][]Comment)
	for _, f := range s.Files {
		if cs := visibleCommentsLocked(f.Comments, focusKey, s.Focus); len(cs) > 0 {
			result[f.Path] = cs
		}
	}
	return result
}

// visibleCommentsLocked copies the comments visible under focusKey, with
// their replies, so callers can read them after the lock is released.
func visibleCommentsLocked(comments []Comment, focusKey string, focus Focus) []Comment {
	result := make([]Comment, 0, len(comments))
	for _, c := range comments {
		if !visibleInFocusKey(c, focusKey, focus) {
			continue
		}
		if len(c.Replies) > 0 {
			rs := make([]Reply, len(c.Replies))
			copy(rs, c.Replies)
			c.Replies = rs
		}
		result = append(result, c)
	}
	return result
}

// FindCommentByID looks up a comment by ID, optionally scoped to a file path.
// Returns the comment, the file path it belongs to, and whether it was found.
func (s *Session) FindCommentByID(id string, filePath string) (Comment, string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if filePath != "" {
		for _, f := range s.Files {
			if f.Path == filePath {
				for _, c := range f.Comments {
					if c.ID == id {
						return c, f.Path, true
					}
				}
			}
		}
	}
	for _, f := range s.Files {
		for _, c := range f.Comments {
			if c.ID == id {
				return c, f.Path, true
			}
		}
	}
	return Comment{}, "", false
}

// TotalCommentCount returns the total number of comments across all files and review comments.
func (s *Session) TotalCommentCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total := len(s.reviewComments)
	for _, f := range s.Files {
		total += len(f.Comments)
	}
	return total
}

// NewCommentCount returns the number of new (non-carried-forward) comments across all files.
// Review comments are always counted as new (not carried forward).
func (s *Session) NewCommentCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total := len(s.reviewComments)
	for _, f := range s.Files {
		for _, c := range f.Comments {
			if !c.CarriedForward {
				total++
			}
		}
	}
	return total
}

// UnresolvedCommentCount returns the number of unresolved comments across all files and review comments.
func (s *Session) UnresolvedCommentCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	total := 0
	for _, c := range s.reviewComments {
		if !c.Resolved {
			total++
		}
	}
	for _, f := range s.Files {
		for _, c := range f.Comments {
			if !c.Resolved {
				total++
			}
		}
	}
	return total
}

// locateFileCommentLocked finds a file comment by ID. hintPath is the route
// pathname the client sent (?path=); when it differs from the on-disk file
// key (e.g. preview pins re-keyed to the entry path on crit-web share), the
// global search still finds the comment.
func (s *Session) locateFileCommentLocked(hintPath, id string) (*FileEntry, int) {
	if hintPath != "" {
		if f := s.fileByPathLocked(hintPath); f != nil {
			for i, c := range f.Comments {
				if c.ID == id {
					return f, i
				}
			}
		}
	}
	for _, f := range s.Files {
		for i, c := range f.Comments {
			if c.ID == id {
				return f, i
			}
		}
	}
	return nil, -1
}

func (s *Session) fileByPathLocked(path string) *FileEntry {
	for _, f := range s.Files {
		if f.Path == path {
			return f
		}
	}
	return nil
}

// EnsureFileEntry registers a file into the session if it doesn't already exist.
// This handles files that appear after startup (e.g. created by the user while
// reviewing). The file is read from disk and added with appropriate status and
// diff hunks so that comments and diff rendering work correctly.
// Returns true if the file was found (either already existed or was added).
func (s *Session) EnsureFileEntry(path string) bool {
	s.mu.RLock()
	if s.fileByPathLocked(path) != nil {
		s.mu.RUnlock()
		return true
	}
	repoRoot := s.RepoRoot
	baseRef := s.BaseRef
	v := s.VCS
	s.mu.RUnlock()

	if repoRoot == "" {
		return false
	}

	resolvedAbs, cleanPath, err := ValidateRepoPath(repoRoot, path)
	if err != nil || cleanPath != path {
		return false
	}
	data, err := os.ReadFile(resolvedAbs)
	if err != nil {
		return false
	}

	// Determine the file's VCS status via a single-file diff against baseRef
	// (avoids running full ChangedFiles which diffs ALL files).
	status := "modified"
	if v != nil {
		status = v.FileStatusInRepo(cleanPath, baseRef, repoRoot)
	}

	fe := &FileEntry{
		Path:      cleanPath,
		AbsPath:   resolvedAbs,
		Status:    status,
		FileType:  detectFileType(s.languages, cleanPath),
		Content:   string(data),
		FileHash:  fileHash(data),
		Comments:  []Comment{},
		Generated: vcs.IsGenerated(cleanPath, s.generatedRules),
	}

	// Generate diff hunks
	if status == "added" || status == "untracked" {
		fe.DiffHunks = vcs.FileDiffUnifiedNewFile(fe.Content)
	} else if status != "deleted" && status != "" && v != nil {
		if hunks, err := v.FileDiffUnified(cleanPath, baseRef, repoRoot, false); err == nil {
			fe.DiffHunks = hunks
		}
	}
	// A tracked file with no diff against baseRef is unchanged (outside the diff).
	if v != nil && (status == "" || (status == "modified" && len(fe.DiffHunks) == 0)) {
		fe.Status = "unchanged"
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	// Double-check under write lock (another goroutine may have added it)
	if s.fileByPathLocked(cleanPath) != nil {
		return true
	}
	s.Files = append(s.Files, fe)
	return true
}

// GetSharedURL returns the stored share URL.
func (s *Session) GetSharedURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sharedURL
}

// GetToken returns the review token derived from the stored shared URL.
// Returns empty string if no review is shared. Single source of truth — uses
// tokenFromHostedURL so callers don't reimplement /r/<token> parsing.
func (s *Session) GetToken() string {
	return tokenFromHostedURL(s.GetSharedURL())
}

// SetSharedURLAndToken atomically updates both the shared URL and delete token.
// Prefer SetSharedTarget when the deployment base URL is known.
func (s *Session) SetSharedURLAndToken(url, token string) {
	s.SetSharedTarget(url, "", token)
}

// SetSharedTarget binds the remote URL and delete token to the deployment that
// issued them.
func (s *Session) SetSharedTarget(url, baseURL, token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sharedURL = url
	s.shareBaseURL = baseURL
	s.deleteToken = token
	s.scheduleWrite()
}

func (s *Session) GetShareBaseURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.shareBaseURL
}

// SetShareScope stores the scope hash for the current share.
func (s *Session) SetShareScope(scope string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shareScope = scope
}

// GetShareScope returns the stored share scope hash.
func (s *Session) GetShareScope() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.shareScope
}

// FilePathsSnapshot returns the session's file paths under read lock. The share
// scope is computed from these (the session's stable review identity) rather
// than from the uploaded payload — for preview that's the single previewed
// HTML's session path, not the crawled asset set, so the scope still matches on
// restart when restoreShareStateLocked recomputes it from s.Files.
func (s *Session) FilePathsSnapshot() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	paths := make([]string, 0, len(s.Files))
	for _, f := range s.Files {
		paths = append(paths, f.Path)
	}
	return paths
}

// GetShareState returns the shared URL and delete token atomically.
func (s *Session) GetShareState() (string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sharedURL, s.deleteToken
}

func (s *Session) SetShareOrgInfo(org, orgName, visibility string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shareOrg = org
	s.shareOrgName = orgName
	s.shareVisibility = visibility
	s.scheduleWrite()
}

func (s *Session) GetShareOrgInfo() (string, string, string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.shareOrg, s.shareOrgName, s.shareVisibility
}

// LoadShareFilesFromDisk reads file content from disk for all session files,
// returning share-ready file entries. Orphaned files (removed between rounds)
// are included with empty content and the orphaned flag set so crit-web can
// render them with the appropriate status badge.
func (s *Session) LoadShareFilesFromDisk() []ShareFile {
	s.mu.RLock()
	type fileInfo struct {
		path                  string
		absPath               string
		status                string
		orphaned              bool
		generated             bool
		hasUnresolvedComments bool
		lang                  string
		fileType              string
	}
	infos := make([]fileInfo, 0, len(s.Files))
	for _, f := range s.Files {
		hasUnresolved := false
		for _, c := range f.Comments {
			if !c.Resolved {
				hasUnresolved = true
				break
			}
		}
		infos = append(infos, fileInfo{
			path:                  f.Path,
			absPath:               f.AbsPath,
			status:                f.Status,
			orphaned:              f.Orphaned,
			generated:             f.Generated,
			hasUnresolvedComments: hasUnresolved,
			lang:                  s.languages.Lang(f.Path),
			fileType:              shareFileType(f.FileType),
		})
	}
	s.mu.RUnlock()

	var files []ShareFile
	for _, fi := range infos {
		if fi.orphaned {
			if !fi.hasUnresolvedComments {
				continue // skip orphaned files with no unresolved comments
			}
			files = append(files, ShareFile{
				Path:   fi.path,
				Status: "removed",
			})
			continue
		}
		if fi.status == "deleted" {
			continue
		}
		data, err := os.ReadFile(fi.absPath)
		if err != nil {
			continue // file may have been removed since session started
		}
		files = append(files, ShareFile{
			Path:      fi.path,
			Content:   string(data),
			Status:    fi.status,
			Generated: fi.generated,
			Lang:      fi.lang,
			FileType:  fi.fileType,
		})
	}
	return files
}

// GetDeleteToken returns the stored delete token.
func (s *Session) GetDeleteToken() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.deleteToken
}

// GetReviewRound returns the current review round.
func (s *Session) GetReviewRound() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ReviewRound
}

// IncrementEdits increments the pending edit counter.
func (s *Session) IncrementEdits() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pendingEdits++
}

// GetPendingEdits returns the pending edit count.
func (s *Session) GetPendingEdits() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.pendingEdits
}

// GetLastRoundEdits returns the edit count from the last round.
func (s *Session) GetLastRoundEdits() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastRoundEdits
}

// IsAwaitingFirstReview returns true if no review cycle has completed yet.
func (s *Session) IsAwaitingFirstReview() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.awaitingFirstReview
}

// SetAwaitingFirstReview sets the awaitingFirstReview flag.
func (s *Session) SetAwaitingFirstReview(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.awaitingFirstReview = v
}

// SetPlanHook records the kind of plan hook waiting on the review ("" when none).
func (s *Session) SetPlanHook(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.planHook = v
}

// PlanHook returns the kind of plan hook waiting on the review, or "".
func (s *Session) PlanHook() string {
	if s == nil {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.planHook
}

// setWaitingForAgent marks whether the session is in the "waiting for agent edits" phase.
// Entering it (Finish) resets the edit count, so the waiting screen counts only
// the agent's edits, not edits made while the reviewer was still reviewing.
// In files and plan mode it also takes each markdown file's next diff base:
// the content as the reviewer finished it.
func (s *Session) setWaitingForAgent(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v && !s.waitingForAgent {
		s.pendingEdits = 0
		if s.Mode != "git" {
			for _, f := range s.Files {
				if f.FileType == "markdown" && f.Status != "deleted" && !f.Lazy {
					f.setNextBase()
				}
			}
		}
	}
	s.waitingForAgent = v
}

// isWaitingForAgent returns true if the session is waiting for agent edits.
func (s *Session) isWaitingForAgent() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.waitingForAgent
}

// SignalRoundComplete prepares the session for a new round by clearing current
// comments and sending a signal to the watcher goroutine. The ReviewRound counter
// is NOT incremented here — it is deferred to the watcher's handleRoundComplete*
// handler, which increments it only after comments have been carried forward from
// the review file. This prevents a TOCTOU race where GetSessionInfo could observe the
// new round number before carry-forward is complete, returning empty comments.
func (s *Session) SignalRoundComplete() {
	// Wait for an in-flight write (SyncWorkingTree saves moved comment
	// positions synchronously) so the watcher reloads what matches Content.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	if s.writeTimer != nil {
		s.writeTimer.Stop()
	}
	s.writeGen++
	s.pendingWrite = false
	s.lastRoundEdits = s.pendingEdits
	s.pendingEdits = 0
	s.waitingForAgent = false
	s.roundCompletePending = s.Mode == "git"
	s.roundSignalSeq++
	// Clear comments on all files.
	// ReviewRound is incremented later by the watcher after carry-forward.
	for _, f := range s.Files {
		f.Comments = []Comment{}
	}
	s.mu.Unlock()
	select {
	case s.roundComplete <- struct{}{}:
	default:
	}
}

// ClearAllComments removes all comments from all files and resets comment IDs and review round.
// Used by the E2E test cleanup endpoint to return the server to a clean initial state.
// It also removes the review file entry from s.Files and deletes the review file from disk
// (centralized storage under the state folder's reviews/).
func (s *Session) ClearAllComments() {
	// Hold writeMu for the duration so any in-flight debounced write must
	// finish (and observe the new writeGen) before we proceed. Without this,
	// a WriteFiles() call that passed the gen check a moment ago could
	// AtomicWriteFile the old snapshot back onto disk after os.Remove below.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	s.mu.Lock()
	// Cancel any pending debounced write so it cannot recreate the review file after we delete it.
	if s.writeTimer != nil {
		s.writeTimer.Stop()
	}
	s.writeGen++
	// Reset all file state, drop the review file entry and orphaned phantom entries.
	filtered := make([]*FileEntry, 0, len(s.Files))
	for _, f := range s.Files {
		// Drop the v4 review folder (`.crit`) and the legacy v3 flat file
		// (`.crit.json`) so they never appear in the file list.
		if base := filepath.Base(f.Path); base == ".crit" || base == ".crit.json" || f.Orphaned || f.Status == "unchanged" {
			continue
		}
		f.Comments = []Comment{}
		f.PreviousComments = nil
		f.PreviousContent = ""
		f.clearNextBase()
		filtered = append(filtered, f)
	}
	s.Files = filtered
	s.reviewComments = nil
	s.ReviewRound = 1
	s.RoundSnapshots = nil // v4 lock-discipline: reset in-lock alongside ReviewRound
	s.lastCritJSONMtime = time.Time{}
	s.pendingWrite = false
	s.waitingForAgent = false
	// Cleanup also resets the watcher's round state (with each file's next
	// base, cleared above), so a detected fixture edit does not carry over.
	s.pendingEdits = 0
	s.lastRoundEdits = 0
	critPath := s.critJSONPath()
	s.mu.Unlock()
	// Full-folder cleanup; idempotent on missing folder.
	if err := ClearReviewFolder(critPath); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: removing review folder: %v\n", err)
	}
}

// ChangeBaseBranch changes the diff base to the given branch, recomputes merge-base,
// rebuilds the file list with new diffs, and notifies connected browsers via SSE.
// Comments are preserved even when their files no longer appear in the new diff.
func (s *Session) ChangeBaseBranch(branch string) error { //nolint:gocyclo // inherent complexity: rollback, recompute diffs, preserve comments
	s.mu.RLock()
	mode := s.Mode
	v := s.VCS
	s.mu.RUnlock()
	if mode != "git" {
		return fmt.Errorf("base branch can only be changed in git mode")
	}
	if v == nil {
		return fmt.Errorf("no VCS available")
	}

	// Compute merge-base with the new branch (try both local and remote ref)
	mb, err := v.MergeBase(branch)
	if err != nil {
		mb, err = v.MergeBase("origin/" + branch)
		if err != nil {
			return fmt.Errorf("cannot compute merge-base with %s: %w", branch, err)
		}
	}

	// Save old state for rollback
	oldOverride := v.GetDefaultBranchOverride()

	// Update the override so ChangedFiles() uses the new base
	v.SetDefaultBranchOverride(branch)

	s.mu.Lock()
	oldBaseRef := s.BaseRef
	oldBaseBranchName := s.BaseBranchName
	s.BaseRef = mb
	s.BaseBranchName = branch
	repoRoot := s.RepoRoot
	currentBranch := s.Branch
	ignorePatterns := s.IgnorePatterns
	generatedRules := s.generatedRules

	s.mu.Unlock()

	// Re-detect changed files with new base
	var changes []vcs.FileChange
	if currentBranch != branch {
		changes, err = v.ChangedFilesFromBaseInDir(mb, repoRoot)
	} else {
		changes, err = v.ChangedFilesOnDefaultInDir(repoRoot)
	}
	if err != nil {
		// Rollback all state
		v.SetDefaultBranchOverride(oldOverride)
		s.mu.Lock()
		s.BaseRef = oldBaseRef
		s.BaseBranchName = oldBaseBranchName
		s.mu.Unlock()
		return fmt.Errorf("detecting changes: %w", err)
	}
	changes = config.FilterIgnored(changes, ignorePatterns)
	changes = filterBinary(changes)
	renamedPaths := make([]pathRename, 0)
	for _, fc := range changes {
		if fc.OldPath != "" && fc.OldPath != fc.Path {
			renamedPaths = append(renamedPaths, pathRename{from: fc.OldPath, to: fc.Path})
		}
	}

	// Build new file entries, preserving comments
	var newFiles []*FileEntry
	for _, fc := range changes {
		absPath := filepath.Join(repoRoot, fc.Path)
		fe := &FileEntry{
			Path:      fc.Path,
			OldPath:   fc.OldPath,
			AbsPath:   absPath,
			Status:    fc.Status,
			FileType:  detectFileType(s.languages, fc.Path),
			Comments:  []Comment{},
			Generated: vcs.IsGenerated(fc.Path, generatedRules),
		}
		if fc.Status != "deleted" {
			if data, readErr := os.ReadFile(absPath); readErr == nil {
				fe.Content = string(data)
				fe.FileHash = fileHash(data)
			}
		}
		if fc.Status != "added" && fc.Status != "untracked" {
			if hunks, diffErr := v.FileDiffUnified(fc.Path, mb, repoRoot, false); diffErr == nil {
				fe.DiffHunks = hunks
			}
		} else {
			fe.DiffHunks = vcs.FileDiffUnifiedNewFile(fe.Content)
		}
		newFiles = append(newFiles, fe)
	}

	s.mu.Lock()
	// Capture comments only when the replacement list is ready, so comment
	// mutations made while the VCS work ran are included in the new entries.
	commentFiles := make(map[string]CritJSONFile, len(s.Files))
	for _, f := range s.Files {
		if len(f.Comments) > 0 {
			commentFiles[f.Path] = CritJSONFile{
				Status:   f.Status,
				FileHash: f.FileHash,
				Comments: f.Comments,
			}
		}
	}
	// A persisted comment may still be keyed by the old path. Keep pending
	// deletion tombstones valid after the review JSON key moves to the new path.
	for _, rename := range renamedPaths {
		ids := s.deletedCommentIDs[rename.from]
		if len(ids) == 0 {
			continue
		}
		if s.deletedCommentIDs[rename.to] == nil {
			s.deletedCommentIDs[rename.to] = make(map[string]struct{}, len(ids))
		}
		for id := range ids {
			s.deletedCommentIDs[rename.to][id] = struct{}{}
		}
	}
	s.Files = newFiles
	s.appendOrphanedFiles(commentFiles)
	s.mu.Unlock()

	if len(renamedPaths) > 0 {
		s.writeMu.Lock()
		rewriteReviewJSONRenames(s.critJSONPath(), renamedPaths)
		s.writeMu.Unlock()
	}

	// Pick up comments that only exist on disk (for example, from a base change
	// made before orphaned files were preserved). Existing paths are merged and
	// missing paths become orphaned phantom entries.
	s.restoreOrphanedComments()

	s.notify(SSEEvent{Type: "base-changed"})
	return nil
}

// reportLoadCritJSONLockViolation surfaces a post-SetSession loadCritJSON
// call. In production it logs to stderr and returns so the daemon stays up;
// in dev/CI (CRIT_DEBUG set) it panics so the regression fails loudly. See
// plan v4 §Lock discipline.
func reportLoadCritJSONLockViolation() {
	const msg = "BUG: Session.loadCritJSON called post-SetSession; ignoring (see plan v4 §Lock discipline)"
	if os.Getenv("CRIT_DEBUG") != "" {
		panic(msg)
	}
	fmt.Fprintln(os.Stderr, msg)
}

// loadCritJSON loads comments and share state from an existing review file.
//
// Lock contract: PRE-SETSESSION ONLY. Safe to call only from the constructor
// path (NewSessionFromFiles, applySessionOverrides, etc.) before any goroutine
// reads s.RoundSnapshots / s.reviewComments / etc. Runtime callers that hold
// s.mu.Lock() must use loadCritJSONLocked instead. See plan v4 §Lock discipline.
//
// Acquires s.mu.Lock() defensively: even pre-SetSession, a prior mutation
// (e.g. AddReviewComment in a test) may have armed scheduleWrite's debounced
// AfterFunc, which reads s.lastCritJSONMtime under RLock from a separate
// goroutine. Stopping the timer first short-circuits the common case; the
// lock covers the in-flight case.
func (s *Session) loadCritJSON() {
	if s.sessionStarted.Load() != 0 {
		reportLoadCritJSONLockViolation()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.writeTimer != nil {
		s.writeTimer.Stop()
	}
	s.loadCritJSONLocked()
}

// restoreShareStateLocked copies share-related fields from cj into the
// session, gated by share-scope match so we don't carry over a share
// pointer when the file set has changed since the share was created.
// Caller must hold s.mu.Lock() (or be the constructor pre-SetSession).
func (s *Session) restoreShareStateLocked(cj *CritJSON) {
	if cj.ShareScope != "" {
		paths := make([]string, 0, len(s.Files))
		for _, f := range s.Files {
			paths = append(paths, f.Path)
		}
		if shareScope(paths) == cj.ShareScope {
			s.sharedURL = cj.ShareURL
			s.shareBaseURL = cj.ShareBaseURL
			s.deleteToken = cj.DeleteToken
			s.shareScope = cj.ShareScope
			s.shareOrg = cj.ShareOrg
			s.shareOrgName = cj.ShareOrgName
			s.shareVisibility = cj.ShareVisibility
		}
		return
	}
	if cj.ShareURL != "" {
		s.sharedURL = cj.ShareURL
		s.shareBaseURL = cj.ShareBaseURL
		s.deleteToken = cj.DeleteToken
		s.shareOrg = cj.ShareOrg
		s.shareOrgName = cj.ShareOrgName
		s.shareVisibility = cj.ShareVisibility
	}
}

// restoreFileCommentsLocked copies per-file comments from cj into matching
// FileEntry slots, defaulting empty Scope to "line" for legacy comments.
// Caller must hold s.mu.Lock() (or be the constructor pre-SetSession).
func (s *Session) restoreFileCommentsLocked(cj *CritJSON) {
	for _, f := range s.Files {
		cf, ok := cj.Files[f.Path]
		if !ok && f.OldPath != "" {
			cf, ok = cj.Files[f.OldPath]
		}
		if !ok {
			continue
		}
		f.Comments = cf.Comments
		for i := range f.Comments {
			if f.Comments[i].Scope == "" {
				f.Comments[i].Scope = "line"
			}
		}
	}
}

// loadCritJSONLocked is the runtime variant of loadCritJSON. It performs the
// same disk read + in-memory restore but skips the pre-SetSession guard so
// runtime code paths can reload comments after a state change (e.g. SetFocus
// rebuilds s.Files and needs to repopulate per-file Comments from disk).
//
// Lock contract: caller MUST hold s.mu.Lock() (writer lock). The function
// mutates s.Files[*].Comments, s.reviewComments, s.ReviewRound,
// s.sharedURL/deleteToken/shareScope, and s.lastCritJSONMtime, all of which
// race with concurrent readers under s.mu.RLock(). The pre-SetSession path
// (loadCritJSON) gets away without the lock because no other goroutine has
// observed the session yet.
func (s *Session) loadCritJSONLocked() {
	identity := s.critJSONPath()
	if identity == "" {
		// No review destination: don't read review.json from the cwd.
		return
	}

	// Capture identity-on-entry. If ReviewFilePath / OutputDir were set
	// BEFORE this call (the canonical resumed-session path in cli_serve),
	// the on-disk sidecar is already authoritative and we don't need to
	// rewrite it from in-memory state. Used downstream to skip a
	// redundant O(N*M) clone+marshal+rename on every cold boot.
	identityOnEntry := s.ReviewFilePath != "" || s.OutputDir != ""

	// MIGRATION-REMOVAL: trigger v3->v4 folder migration on read.
	if err := ensureReviewFolder(identity); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: review folder migration: %v\n", err)
	}

	data, err := os.ReadFile(ReviewPathsFor(identity).Review)
	if err != nil {
		// Fall through to the sidecar load — a folder may exist with only
		// snapshots.json (orphan-snapshots) and we still want to surface that.
		sidecarHadData := s.loadSnapshotsFromSidecar(identity)
		// Persist the in-memory R1 baseline that NewSessionFromFiles captured
		// in case ReviewFilePath / OutputDir was assigned just before this
		// call (the canonical constructor-time path).
		//
		// Resumed-session optimization (review W5): when the sidecar already
		// carried snapshots and identity was set on entry, the on-disk data
		// is authoritative — skip the redundant rewrite.
		if identityOnEntry && sidecarHadData {
			s.captureRoundSnapshot(s.ReviewRound)
			return
		}
		s.captureBaselineAndPersist()
		return
	}
	var cj CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		return
	}

	s.restoreShareStateLocked(&cj)

	// Restore review round so the session continues from where it left off.
	if cj.ReviewRound > s.ReviewRound {
		s.ReviewRound = cj.ReviewRound
	}

	s.restoreFileCommentsLocked(&cj)

	// Detect orphaned paths: files in the review file with comments but not in the session.
	s.appendOrphanedFiles(cj.Files)

	// Restore review-level comments.
	s.reviewComments = cj.ReviewComments

	// Restore the story (nil if none), so GetSessionInfo can surface it.
	s.story = cj.Story

	// Restore finished-review responses.
	s.responses = append([]Response(nil), cj.Responses...)

	// Restore pending DELETE intents so they survive across daemon restarts.
	s.pendingRemoteDeletes = append([]RemoteRef(nil), cj.PendingRemoteDeletes...)
	s.lastLoadedPendingDeletes = make(map[RemoteRef]struct{}, len(cj.PendingRemoteDeletes))
	for _, ref := range cj.PendingRemoteDeletes {
		s.lastLoadedPendingDeletes[ref] = struct{}{}
	}

	// Record the mtime so the first ticker tick doesn't re-process our own file.
	if info, err := os.Stat(ReviewPathsFor(s.critJSONPath()).Review); err == nil {
		s.lastCritJSONMtime = info.ModTime()
	}

	// Restore round snapshots from the folder sidecar.
	sidecarHadData := s.loadSnapshotsFromSidecar(s.critJSONPath())

	// If ReviewFilePath / OutputDir was assigned just before this call (the
	// canonical constructor-time path in cli_serve), the in-memory R1 baseline
	// captured by NewSessionFromFiles hasn't been persisted yet. Re-run the
	// best-effort persist now that the identity is known.
	//
	// Optimization (review W5): for a resumed session — identity already
	// known on entry AND the sidecar carried a non-empty snapshot map — the
	// on-disk sidecar is authoritative and rewriting it is redundant
	// (O(N*M) clone+marshal+rename on every cold boot). The capture itself
	// remains idempotent so we still call captureRoundSnapshot to keep R1
	// well-defined in memory; we just skip the disk write.
	if identityOnEntry && sidecarHadData {
		s.captureRoundSnapshot(s.ReviewRound)
		return
	}
	s.captureBaselineAndPersist()
}

// loadSnapshotsFromSidecar restores Session.RoundSnapshots from
// <identity>/snapshots.json. Missing file = silent empty map. Malformed = log
// + fall through (next round-complete rewrites it). Returns true when the
// sidecar carried at least one snapshot (i.e. this is a resumed session).
//
// Lock contract: pre-SetSession or under s.mu.Lock(). Mutates s.RoundSnapshots.
func (s *Session) loadSnapshotsFromSidecar(identity string) bool {
	sidecarPath := ReviewPathsFor(identity).Snapshots
	sf, err := loadSnapshotsFromDisk(sidecarPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: snapshots sidecar unreadable, ignoring: %v\n", err)
		return false
	}
	if len(sf.RoundSnapshots) == 0 {
		return false
	}
	s.RoundSnapshots = CloneRoundSnapshots(sf.RoundSnapshots)
	return true
}

// restoreOrphanedComments reads the review file, merges comments onto matching
// FileEntry objects, and creates phantoms for commented paths absent from s.Files.
// Safe to call multiple times — comments are merged by ID and phantoms are not duplicated.
// Must be called with s.mu NOT held (acquires the lock internally).
func (s *Session) restoreOrphanedComments() {
	// Serialize the disk read and in-memory merge with review-file writes. If a
	// delete write wins first, we read the updated file; if restore wins first,
	// deletedCommentIDs remains available to filter the stale disk entry.
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	data, err := os.ReadFile(ReviewPathsFor(s.critJSONPath()).Review)
	if err != nil {
		return
	}
	var cj CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.appendOrphanedFiles(cj.Files)
}

// appendOrphanedFiles merges comments onto matching FileEntry objects and creates
// phantom entries for paths in critFiles that have comments but no match in s.Files.
// Must be called with s.mu held or during init (before concurrent access).
func (s *Session) appendOrphanedFiles(critFiles map[string]CritJSONFile) {
	byPath := make(map[string]*FileEntry, len(s.Files))
	byOldPath := make(map[string]*FileEntry)
	for _, f := range s.Files {
		byPath[f.Path] = f
		if f.OldPath != "" {
			byOldPath[f.OldPath] = f
		}
	}
	for path, cf := range critFiles {
		s.applyOrphanedCritFile(path, cf, byPath, byOldPath)
	}
}

// applyOrphanedCritFile merges one review-JSON file's comments onto a live or
// renamed FileEntry, or appends an orphaned phantom when no match exists.
func (s *Session) applyOrphanedCritFile(path string, cf CritJSONFile, byPath, byOldPath map[string]*FileEntry) {
	f := byPath[path]
	if f == nil {
		f = byOldPath[path]
	}
	comments := omitTombstonedComments(cf.Comments, s.deletedCommentIDs[path])
	if f != nil && f.Path != path {
		comments = omitTombstonedComments(comments, s.deletedCommentIDs[f.Path])
	}
	if len(comments) == 0 {
		return
	}
	if f != nil {
		f.Comments = mergeCommentSlices(f.Comments, comments)
		defaultEmptyCommentScopes(f.Comments)
		return
	}
	if cf.Status == "unchanged" && s.RepoRoot != "" {
		if resolved, _, err := ValidateRepoPath(s.RepoRoot, path); err == nil {
			fe := &FileEntry{
				Path:      path,
				AbsPath:   resolved,
				Status:    "unchanged",
				FileType:  detectFileType(s.languages, path),
				FileHash:  cf.FileHash,
				Comments:  comments,
				Lazy:      true,
				Generated: vcs.IsGenerated(path, s.generatedRules),
			}
			defaultEmptyCommentScopes(fe.Comments)
			s.Files = append(s.Files, fe)
			return
		}
	}
	fe := &FileEntry{
		Path:     path,
		Status:   "removed",
		FileType: detectFileType(s.languages, path),
		Comments: comments,
		Orphaned: true,
	}
	defaultEmptyCommentScopes(fe.Comments)
	s.Files = append(s.Files, fe)
}

func omitTombstonedComments(comments []Comment, deleted map[string]struct{}) []Comment {
	if len(deleted) == 0 {
		return comments
	}
	out := make([]Comment, 0, len(comments))
	for _, c := range comments {
		if _, ok := deleted[c.ID]; ok {
			continue
		}
		out = append(out, c)
	}
	return out
}

func defaultEmptyCommentScopes(comments []Comment) {
	for i := range comments {
		if comments[i].Scope == "" {
			comments[i].Scope = "line"
		}
	}
}

// SSE subscriber management

// Subscribe registers a new SSE subscriber.
func (s *Session) Subscribe() chan SSEEvent {
	ch := make(chan SSEEvent, 4)
	s.subMu.Lock()
	s.subscribers[ch] = struct{}{}
	s.subMu.Unlock()
	return ch
}

// Unsubscribe removes an SSE subscriber.
func (s *Session) Unsubscribe(ch chan SSEEvent) {
	s.subMu.Lock()
	delete(s.subscribers, ch)
	s.subMu.Unlock()
	close(ch)
}

func (s *Session) notify(event SSEEvent) {
	s.subMu.Lock()
	defer s.subMu.Unlock()
	for ch := range s.subscribers {
		select {
		case ch <- event:
		default:
		}
	}
}

// BrowserConnect increments the browser client count.
func (s *Session) BrowserConnect() {
	atomic.AddInt32(&s.browserClients, 1)
}

// BrowserDisconnect decrements the browser client count, clamping at zero.
func (s *Session) BrowserDisconnect() {
	if atomic.AddInt32(&s.browserClients, -1) < 0 {
		atomic.StoreInt32(&s.browserClients, 0)
	}
}

// HasBrowserClients returns true if any browser SSE clients are connected.
func (s *Session) HasBrowserClients() bool {
	return atomic.LoadInt32(&s.browserClients) > 0
}

// Shutdown sends a server-shutdown event to all SSE subscribers.
func (s *Session) Shutdown() {
	s.notify(SSEEvent{Type: "server-shutdown"})
}

// GetFileSnapshot returns a JSON-ready map for the /api/file endpoint.
func (s *Session) GetFileSnapshot(path string) (map[string]any, bool) {
	s.mu.RLock()
	f := s.fileByPathLocked(path)
	if f == nil {
		s.mu.RUnlock()
		return nil, false
	}
	s.mu.RUnlock()

	// Load content on demand for lazy files (SHA-aware in range/--pr focus).
	if err := s.ensureFileLoaded(f); err != nil {
		return nil, false
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return map[string]any{
		"path":      f.Path,
		"status":    f.Status,
		"file_type": f.FileType,
		"lang":      s.languages.Lang(f.Path),
		"content":   f.Content,
		"file_hash": f.FileHash,
	}, true
}

// GetFileSnapshotFromDisk reads a file directly from the repo root.
// Used as a fallback when a scoped view references a file not in the session's file list
// (e.g. a file changed after crit started).
func (s *Session) GetFileSnapshotFromDisk(path string) (map[string]any, bool) {
	s.mu.RLock()
	repoRoot := s.RepoRoot
	s.mu.RUnlock()

	if repoRoot == "" {
		return nil, false
	}
	clean := filepath.Clean(filepath.FromSlash(path))
	if clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return nil, false
	}
	absPath := filepath.Join(repoRoot, clean)
	// Reject before symlink resolution if the joined path escapes repoRoot
	// via ".." segments that Clean left relative to an absolute root join.
	if !strings.HasPrefix(absPath, repoRoot+string(filepath.Separator)) && absPath != repoRoot {
		return nil, false
	}
	resolved, err := filepath.EvalSymlinks(absPath)
	if err != nil {
		return nil, false
	}
	resolvedRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return nil, false
	}
	if !strings.HasPrefix(resolved, resolvedRoot+string(filepath.Separator)) && resolved != resolvedRoot {
		return nil, false
	}
	data, err := os.ReadFile(resolved)
	if err != nil {
		return nil, false
	}
	return map[string]any{
		"path":      path,
		"status":    "modified",
		"file_type": detectFileType(s.languages, path),
		"lang":      s.languages.Lang(path),
		"content":   string(data),
		"file_hash": fileHash(data),
	}, true
}

// whitespaceIgnoredHunks recomputes a fresh whitespace-ignored diff for a
// normal modified file when ignoreWhitespace is requested. For added/untracked/
// deleted files (where whitespace-ignore changes nothing) and the markdown
// branch, it returns the cached hunks unchanged. On any recompute error it logs
// a warning and falls back to the cached hunks — the request never fails.
// In range focus (--pr / --range) the recompute runs between the focus SHAs;
// otherwise it diffs the working tree against baseRef.
func whitespaceIgnoredHunks(cached []vcs.DiffHunk, status, oldPath string, ignoreWhitespace bool, path, baseRef, repoRoot string, vc vcs.VCS, focus Focus) []vcs.DiffHunk {
	if !ignoreWhitespace {
		return cached
	}
	if status == "added" || status == "untracked" || status == "deleted" {
		return cached
	}
	if focus.Kind == FocusRange {
		if vc == nil || focus.HeadSHA == "" || focus.DiffBaseSHA() == "" {
			return cached
		}
		hunks, err := vc.FileDiffBetweenSHAs(path, oldPath, focus.DiffBaseSHA(), focus.HeadSHA, repoRoot, true)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: whitespace-ignored range diff failed for %s: %v\n", path, err)
			return cached
		}
		return hunks
	}
	if vc == nil && (status != "renamed" || oldPath == "") {
		return cached
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	hunks, err := diffHunksForFileCtx(ctx, path, oldPath, status, baseRef, repoRoot, true, vc)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: whitespace-ignored diff failed for %s: %v\n", path, err)
		return cached
	}
	return hunks
}

// gitBaseContentForMarkdown returns the base-side content for a markdown file
// in git mode so the frontend can render a Previous-vs-Current split with the
// same renderers as files-mode round diffs. Returns "" when there is no base
// side (added/untracked) or when the base read fails (best-effort).
func gitBaseContentForMarkdown(s *Session, focus Focus, path, oldPath, status, baseRef, repoRoot string, vc vcs.VCS) string {
	if status == "added" || status == "untracked" {
		return ""
	}
	lookupPath := path
	if status == "renamed" && oldPath != "" {
		lookupPath = oldPath
	}
	if focus.Kind == FocusRange {
		baseSHA := focus.DiffBaseSHA()
		if baseSHA == "" {
			return ""
		}
		data, err := s.readFileAtSHAForFocus(focus, baseSHA, lookupPath)
		if err != nil {
			return ""
		}
		return string(data)
	}
	if vc == nil || baseRef == "" {
		return ""
	}
	content, err := vc.FileContentAtRef(lookupPath, baseRef, repoRoot)
	if err != nil {
		return ""
	}
	return content
}

// GetFileDiffSnapshot returns diff data for the /api/file/diff endpoint.
func (s *Session) GetFileDiffSnapshot(path string, ignoreWhitespace bool) (map[string]any, bool) {
	s.mu.RLock()
	f := s.fileByPathLocked(path)
	if f == nil {
		s.mu.RUnlock()
		return nil, false
	}
	repoRoot := s.RepoRoot
	baseRef := s.BaseRef
	vc := s.VCS
	s.mu.RUnlock()

	// Load content + diffs on demand for lazy files (SHA-aware in range/--pr focus).
	if err := s.ensureFileLoaded(f); err != nil {
		return nil, false
	}

	s.mu.RLock()
	// Code files, and markdown in git mode, use the VCS hunks. Markdown in
	// git mode also returns the base content so the frontend can render a
	// Previous-vs-Current split (same renderers as files-mode round diffs).
	// I/O happens outside the lock.
	if f.FileType == "code" || s.Mode == "git" {
		hunks := f.DiffHunks
		status := f.Status
		oldPath := f.OldPath
		focus := s.Focus
		withPrevious := f.FileType != "code"
		s.mu.RUnlock()
		hunks = whitespaceIgnoredHunks(hunks, status, oldPath, ignoreWhitespace, path, baseRef, repoRoot, vc, focus)
		if hunks == nil {
			hunks = []vcs.DiffHunk{}
		}
		if !withPrevious {
			return map[string]any{"hunks": hunks}, true
		}
		prev := gitBaseContentForMarkdown(s, focus, path, oldPath, status, baseRef, repoRoot, vc)
		return map[string]any{"hunks": hunks, "previous_content": prev}, true
	}

	// Markdown in files mode: snapshot content, then compute LCS diff outside the lock
	prevContent := f.PreviousContent
	currContent := f.Content
	s.mu.RUnlock()

	var hunks []vcs.DiffHunk
	if prevContent != "" {
		entries := diff.ComputeLineDiff(prevContent, currContent)
		hunks = diff.DiffEntriesToHunks(entries)
	}
	if hunks == nil {
		hunks = []vcs.DiffHunk{}
	}
	return map[string]any{"hunks": hunks, "previous_content": prevContent}, true
}

// RepoNameFor returns the name the page shows for the session's repository:
// the base name of its root. Plan sessions live in crit's state folder, so
// they get none.
func RepoNameFor(mode, root string) string {
	if mode == "plan" || root == "" {
		return ""
	}
	name := filepath.Base(root)
	if name == "." || name == string(filepath.Separator) {
		return ""
	}
	return name
}

// ShareRepoName is the repo_name sent with a shared review: RepoNameFor the
// session's mode and root when the session is in a repository, else empty.
// Outside a repository the root is a local folder, whose name is not sent.
func (s *Session) ShareRepoName() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.VCS == nil {
		return ""
	}
	return RepoNameFor(s.Mode, s.RepoRoot)
}

// SessionInfo returns metadata about the session for the API.
type SessionInfo struct {
	Mode            string            `json:"mode"` // "files" or "git"
	VCSName         string            `json:"vcs_name,omitempty"`
	Branch          string            `json:"branch"`
	BaseRef         string            `json:"base_ref"`
	BaseBranchName  string            `json:"base_branch_name,omitempty"`
	ReviewRound     int               `json:"review_round"`
	AvailableScopes []string          `json:"available_scopes"`
	Files           []SessionFileInfo `json:"files"`
	ReviewComments  []Comment         `json:"review_comments"`
	Cwd             string            `json:"cwd,omitempty"`
	// RepoName is the base name of the repository root. Outside a repository
	// it is the folder of the first file (files mode) or the working
	// directory (live and preview). The page shows it in the header and the
	// tab title. Empty for plan sessions, whose root is crit's own folder.
	RepoName         string `json:"repo_name,omitempty"`
	SessionKey       string `json:"session_key,omitempty"`
	Focus            Focus  `json:"focus"`
	LastRangeFocus   *Focus `json:"last_range_focus,omitempty"`
	HiddenUnresolved int    `json:"hidden_unresolved"`
	Story            *Story `json:"story,omitempty"`
}

// SessionFileInfo is a summary of a file for the session API response.
type SessionFileInfo struct {
	Path     string `json:"path"`
	OldPath  string `json:"old_path,omitempty"`
	Status   string `json:"status"`
	FileType string `json:"file_type"`
	// Lang is the highlighting language a `languages` rule sets; empty
	// leaves detection to the frontend.
	Lang         string `json:"lang,omitempty"`
	CommentCount int    `json:"comment_count"`
	Additions    int    `json:"additions"`
	Deletions    int    `json:"deletions"`
	Lazy         bool   `json:"lazy,omitempty"`
	Orphaned     bool   `json:"orphaned,omitempty"`
	Generated    bool   `json:"generated,omitempty"`
	// FileHash is the working-tree hash of a lazy (not yet loaded) file.
	FileHash string `json:"file_hash,omitempty"`
}

// GetSessionInfo returns a snapshot of session metadata.
func (s *Session) GetSessionInfo() SessionInfo {
	s.mu.RLock()
	defer s.mu.RUnlock()

	reviewComments := make([]Comment, 0, len(s.reviewComments))
	focusKey := focusKeyFor(s.Focus)
	for _, c := range s.reviewComments {
		if !visibleInFocusKey(c, focusKey, s.Focus) {
			continue
		}
		reviewComments = append(reviewComments, c)
	}

	var vcsName string
	if s.VCS != nil {
		vcsName = s.VCS.Name()
	}

	vc := s.VCS

	info := SessionInfo{
		Mode:           s.Mode,
		VCSName:        vcsName,
		Branch:         s.Branch,
		BaseRef:        s.BaseRef,
		BaseBranchName: s.BaseBranchName,
		ReviewRound:    s.ReviewRound,
		ReviewComments: reviewComments,
		Cwd:            s.RepoRoot,
		RepoName:       RepoNameFor(s.Mode, s.RepoRoot),
		SessionKey:     s.SessionKey,
		Focus:          s.Focus,
		LastRangeFocus: s.LastRangeFocus,
		Story:          s.story,
	}

	info.AvailableScopes = cachedAvailableScopes(info.BaseRef, vc)

	for _, f := range s.Files {
		visibleCount := countVisibleComments(f.Comments, s.Focus)
		// Orphaned files are surfaced solely to preserve user comments
		// across focus changes. When *no* comment on the orphan is
		// visible in the current focus, the entry is just noise — drop
		// it so navigating between layers/scopes doesn't litter the
		// file list with phantom rows from unrelated focuses.
		if f.Orphaned && visibleCount == 0 {
			continue
		}
		fi := SessionFileInfo{
			Path:         f.Path,
			OldPath:      f.OldPath,
			Status:       f.Status,
			FileType:     f.FileType,
			Lang:         s.languages.Lang(f.Path),
			CommentCount: visibleCount,
			Lazy:         f.Lazy,
			Orphaned:     f.Orphaned,
			Generated:    f.Generated,
		}
		if f.Lazy {
			// Use pre-computed stats from git diff --numstat
			fi.Additions = f.LazyAdditions
			fi.Deletions = f.LazyDeletions
			fi.FileHash = f.ListedHash
		} else {
			// Count additions/deletions from diff hunks
			for _, h := range f.DiffHunks {
				for _, l := range h.Lines {
					switch l.Type {
					case "add":
						fi.Additions++
					case "del":
						fi.Deletions++
					}
				}
			}
		}
		info.Files = append(info.Files, fi)
	}
	return info
}
