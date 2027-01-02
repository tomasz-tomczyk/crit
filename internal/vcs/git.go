package vcs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/tomasz-tomczyk/crit/internal/diff"
)

// FileChange represents a single file change detected by git.
type FileChange struct {
	Path    string // relative to repo root (new path for renames)
	OldPath string // previous path when Status is "renamed"
	Status  string // "added", "modified", "deleted", "renamed", "untracked"
}

// DiffHunk represents a single hunk in a unified diff.
type DiffHunk = diff.DiffHunk

// DiffLine represents a single line within a diff hunk.
type DiffLine = diff.DiffLine

// stripExternalDiffEnv returns a copy of the current process environment with
// any external-diff variables removed. Used together with `-c diff.external=`
// to guarantee diff output is the standard unified format regardless of how
// the user has configured external diff tools (e.g. difftastic). Issue #380
// surfaced cases where `--no-ext-diff` alone wasn't enough.
//
// It also removes the global pathspec variables. Git refuses to run when
// `--literal-pathspecs` is combined with GIT_GLOB_PATHSPECS or
// GIT_ICASE_PATHSPECS, and crit always passes exact file paths.
func stripExternalDiffEnv() []string {
	env := os.Environ()
	out := make([]string, 0, len(env))
	for _, e := range env {
		if strings.HasPrefix(e, "GIT_EXTERNAL_DIFF=") || strings.HasPrefix(e, "GIT_DIFF_OPTS=") ||
			strings.HasPrefix(e, "GIT_GLOB_PATHSPECS=") || strings.HasPrefix(e, "GIT_ICASE_PATHSPECS=") ||
			strings.HasPrefix(e, "GIT_NOGLOB_PATHSPECS=") || strings.HasPrefix(e, "GIT_LITERAL_PATHSPECS=") {
			continue
		}
		out = append(out, e)
	}
	return out
}

// runGit runs `git args...` in dir with hardened env (GIT_TERMINAL_PROMPT=0
// so a misconfigured credential helper can't hang the daemon waiting for tty
// input) and an optional context for cancellation. Returns stdout bytes; on
// error, the returned error includes captured stderr.
//
// This is a partial migration target: most call sites in this file still use
// exec.Command directly. New code, and any site that benefits from
// cancellation, should use runGit. Convert opportunistically.
func runGit(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	// Append rather than replace os.Environ so existing GIT_* config (auth,
	// SSH agent, etc.) is preserved. GIT_TERMINAL_PROMPT=0 prevents git from
	// blocking on a credential prompt when run from a daemon with no tty.
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		stderrTrim := strings.TrimSpace(stderr.String())
		if stderrTrim != "" {
			return stdout.Bytes(), fmt.Errorf("git %s: %w: %s", args[0], err, stderrTrim)
		}
		return stdout.Bytes(), fmt.Errorf("git %s: %w", args[0], err)
	}
	return stdout.Bytes(), nil
}

// IsGitRepo returns true if the current directory is inside a git repository.
func IsGitRepo() bool {
	out, err := runGit(context.Background(), "", "rev-parse", "--is-inside-work-tree")
	if err != nil {
		return false
	}
	return strings.TrimSpace(string(out)) == "true"
}

// RepoRoot returns the absolute path to the git repository root.
func RepoRoot() (string, error) {
	out, err := runGit(context.Background(), "", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("not a git repository")
	}
	return strings.TrimSpace(string(out)), nil
}

var (
	defaultBranchOnce     sync.Once
	defaultBranchResult   string
	defaultBranchOverride string
	defaultBranchMu       sync.RWMutex // protects defaultBranchOverride
)

// DefaultBranch returns the name of the default branch (main or master).
// The result is cached after the first call since it doesn't change during a session.
// If defaultBranchOverride is set, it is returned immediately without caching.
func DefaultBranch() string {
	defaultBranchMu.RLock()
	override := defaultBranchOverride
	defaultBranchMu.RUnlock()
	if override != "" {
		return override
	}
	defaultBranchOnce.Do(func() {
		defaultBranchResult = detectDefaultBranch()
	})
	return defaultBranchResult
}

// setDefaultBranchOverride safely updates the default branch override.
// SetDefaultBranchOverride sets the default branch for subsequent git operations.
func SetDefaultBranchOverride(branch string) {
	defaultBranchMu.Lock()
	defaultBranchOverride = branch
	defaultBranchMu.Unlock()
}

// ResetDefaultBranchOnceForTest clears cached default-branch detection (tests only).
func ResetDefaultBranchOnceForTest() {
	defaultBranchOnce = sync.Once{}
	defaultBranchResult = ""
}

// getDefaultBranchOverride safely reads the default branch override.
func getDefaultBranchOverride() string {
	defaultBranchMu.RLock()
	defer defaultBranchMu.RUnlock()
	return defaultBranchOverride
}

// defaultBaseRef returns the best ref to use as the diff base for the
// auto-detected default branch. Prefers `origin/<defaultBranch>` when that
// remote-tracking ref exists locally, otherwise falls back to the bare local
// branch name. The remote ref is preferred because the local default branch
// is often stale relative to upstream — leading to misleading diffs that
// include commits already merged on the remote.
//
// If the user has set a base-branch override (via config or CLI), this
// function honors it as-is, since the user has explicitly chosen a ref.
func DefaultBaseRef() string {
	branch := DefaultBranch()
	if getDefaultBranchOverride() != "" {
		return branch
	}
	remote := "origin/" + branch
	if exec.Command("git", "rev-parse", "--verify", "refs/remotes/"+remote).Run() == nil {
		return remote
	}
	return branch
}

func detectDefaultBranch() string {
	// Try remote HEAD first
	cmd := exec.Command("git", "symbolic-ref", "refs/remotes/origin/HEAD")
	out, err := cmd.Output()
	if err == nil {
		branch, ok := strings.CutPrefix(strings.TrimSpace(string(out)), "refs/remotes/origin/")
		if ok && branch != "" {
			return branch
		}
	}

	// Fallback: check if main exists
	if err := exec.Command("git", "rev-parse", "--verify", "main").Run(); err == nil {
		return "main"
	}
	// Fallback: check if master exists
	if err := exec.Command("git", "rev-parse", "--verify", "master").Run(); err == nil {
		return "master"
	}
	return "main"
}

// RemoteBranches returns the names of all remote branches (without the "origin/" prefix).
// The result excludes HEAD. If dir is non-empty, git runs in that directory.
func RemoteBranches(dir string) ([]string, error) {
	cmd := exec.Command("git", "for-each-ref", "--format=%(refname:lstrip=2)", "refs/remotes/origin/")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("for-each-ref failed: %w", err)
	}
	var branches []string
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		name := strings.TrimPrefix(line, "origin/")
		if name == "" || name == "HEAD" {
			continue
		}
		branches = append(branches, name)
	}
	return branches, nil
}

// CurrentBranch returns the name of the current branch.
func CurrentBranch() string {
	cmd := exec.Command("git", "rev-parse", "--abbrev-ref", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// isOnDefaultBranch returns true if HEAD is on the default branch.
func isOnDefaultBranch() bool {
	return CurrentBranch() == DefaultBranch()
}

// MergeBase returns the merge base commit between HEAD and the given base ref.
// Falls back to origin/<base> when the local ref is missing — common in
// worktrees off a bare repo where only the remote-tracking ref exists.
func MergeBase(base string) (string, error) {
	out, err := exec.Command("git", "merge-base", "HEAD", base).Output()
	if err == nil {
		return strings.TrimSpace(string(out)), nil
	}
	if !strings.HasPrefix(base, "origin/") {
		fallback, fbErr := exec.Command("git", "merge-base", "HEAD", "origin/"+base).Output()
		if fbErr == nil {
			return strings.TrimSpace(string(fallback)), nil
		}
	}
	return "", fmt.Errorf("merge-base failed: %w", err)
}

// MergeBaseOf returns the merge base of two arbitrary commits, run in dir.
// Neither side is pinned to HEAD (unlike MergeBase), so it can compute a PR's
// base as merge-base(base, head).
func MergeBaseOf(a, b, dir string) (string, error) {
	out, err := runGit(context.Background(), dir, "merge-base", a, b)
	if err != nil {
		return "", fmt.Errorf("git merge-base: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}

// fileContentAtRef returns the content of a file at the given git ref.
// Returns empty string on any error (file doesn't exist at ref, not a git repo, etc.).
func FileContentAtRef(path, ref, dir string) string {
	if ref == "" {
		return ""
	}
	cmd := exec.Command("git", "show", ref+":"+path)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}

// ChangedFiles returns the list of files changed in the current working state.
// On the default branch: staged + unstaged + untracked files.
// On a feature branch: all changes since the merge base with the default branch + untracked.
func ChangedFiles() ([]FileChange, error) {
	if isOnDefaultBranch() {
		return changedFilesOnDefault()
	}
	return changedFilesOnFeature()
}

// ChangedFilesScoped returns changed files for a specific scope.
// Supported scopes: "branch", "staged", "unstaged". Any other value falls back to ChangedFiles.
func ChangedFilesScoped(scope, baseRef string) ([]FileChange, error) {
	switch scope {
	case "branch":
		return changedFilesBranch(baseRef)
	case "staged":
		return changedFilesStaged()
	case "unstaged":
		return changedFilesUnstaged()
	default:
		return ChangedFiles()
	}
}

// changedFilesStaged returns only staged (cached) changes.
func changedFilesStaged() ([]FileChange, error) {
	out, err := runGit(context.Background(), "", "diff", "--cached", "--name-status", "-z")
	if err != nil {
		return nil, fmt.Errorf("git diff --cached failed: %w", err)
	}
	return parseNameStatus(string(out)), nil
}

// changedFilesUnstaged returns unstaged modifications plus untracked files.
func changedFilesUnstaged() ([]FileChange, error) {
	out, err := runGit(context.Background(), "", "diff", "--name-status", "-z")
	if err != nil {
		return nil, fmt.Errorf("git diff failed: %w", err)
	}

	changes := parseNameStatus(string(out))

	untracked, err := untrackedFiles()
	if err != nil {
		return nil, err
	}
	changes = append(changes, untracked...)

	return dedup(changes), nil
}

// changedFilesBranch returns files changed between baseRef and HEAD.
// Returns nil if baseRef is empty.
func changedFilesBranch(baseRef string) ([]FileChange, error) {
	if baseRef == "" {
		return nil, nil
	}
	out, err := runGit(context.Background(), "", "diff", baseRef+"..HEAD", "--name-status", "-z")
	if err != nil {
		return nil, fmt.Errorf("git diff %s..HEAD failed: %w", baseRef, err)
	}
	return parseNameStatus(string(out)), nil
}

// FileDiffScoped returns parsed diff hunks for a file using a scope-appropriate git diff command.
// Supported scopes: "branch", "staged", "unstaged". Any other value delegates to fileDiffUnified.
// The dir parameter sets the working directory for git commands (use repo root for correct path resolution).
// When ignoreWhitespace is true, whitespace-only changes collapse to context ("-w").
func FileDiffScoped(path, scope, baseRef, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	base := diffBaseArgs(ignoreWhitespace)
	var cmd *exec.Cmd
	switch scope {
	case "branch":
		if baseRef == "" {
			return nil, nil
		}
		cmd = exec.Command("git", append(base, baseRef+"..HEAD", "--", path)...)
	case "staged":
		cmd = exec.Command("git", append(base, "--cached", "--", path)...)
	case "unstaged":
		cmd = exec.Command("git", append(base, "--", path)...)
	default:
		return fileDiffUnified(path, baseRef, dir, ignoreWhitespace)
	}
	cmd.Env = stripExternalDiffEnv()
	if dir != "" {
		cmd.Dir = dir
	}

	out, err := cmd.Output()
	if err != nil {
		// Exit code 1 means diff found changes (normal), check for actual errors
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// git diff exits 1 when there are differences
		} else {
			return nil, fmt.Errorf("git diff failed: %w", err)
		}
	}
	return ParseUnifiedDiff(string(out)), nil
}

// CommitInfo represents a single commit in a log.
type CommitInfo struct {
	SHA      string `json:"sha"`
	ShortSHA string `json:"short_sha"`
	Message  string `json:"message"`
	Body     string `json:"body,omitempty"`
	Author   string `json:"author"`
	Date     string `json:"date"`
	Virtual  bool   `json:"virtual,omitempty"`
}

// CommitLog returns the commits between baseRef and headRef, newest first.
// Returns nil if baseRef is empty. When headRef is empty, git's HEAD ref is used
// (working-tree behavior). Pass an explicit SHA to scope the upper bound — e.g.
// in range mode where HEAD may point past the focus.
// The dir parameter sets the working directory for the git command.
func CommitLog(baseRef, headRef, dir string) ([]CommitInfo, error) {
	if baseRef == "" {
		return nil, nil
	}
	if headRef == "" {
		headRef = "HEAD"
	}
	// NUL separates fields and RS separates records, so multi-line bodies parse safely.
	cmd := exec.Command("git", "log", "--no-show-signature", "--format=%H%x00%h%x00%s%x00%b%x00%an%x00%aI%x1e", baseRef+".."+headRef)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git log failed: %w", err)
	}
	var commits []CommitInfo
	for _, rec := range strings.Split(string(out), "\x1e") {
		rec = strings.TrimLeft(rec, "\n")
		if strings.TrimSpace(rec) == "" {
			continue
		}
		f := strings.Split(rec, "\x00")
		if len(f) != 6 {
			return nil, fmt.Errorf("unexpected git log record: %d fields", len(f))
		}
		commits = append(commits, CommitInfo{
			SHA:      f[0],
			ShortSHA: f[1],
			Message:  f[2],
			Body:     strings.TrimRight(strings.TrimLeft(f[3], "\r\n"), " \t\r\n"),
			Author:   f[4],
			Date:     strings.TrimSpace(f[5]),
		})
	}
	return commits, nil
}

// commitishRe matches a safe git ref token: a hex string 4–64 chars long
// (64 is a full SHA-256 object name). Restricting to hex rejects option
// injection (a token starting with "-"), since a commit query param is passed
// to git as an argument.
var commitishRe = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)

// IsCommitish reports whether s is a safe ref token (hex SHA, 4–64 chars).
func IsCommitish(s string) bool {
	return commitishRe.MatchString(s)
}

// splitCommitRange parses a commit query param of the form "<baseSHA>..<headSHA>".
// Returns ok=false for a single-SHA (no "..") param, which keeps single-commit
// behavior. Both parts must be valid commit-ish tokens; otherwise ok=false.
func SplitCommitRange(commit string) (base, head string, ok bool) {
	i := strings.Index(commit, "..")
	if i < 0 {
		return "", "", false
	}
	base, head = commit[:i], commit[i+2:]
	if !IsCommitish(base) || !IsCommitish(head) {
		return "", "", false
	}
	return base, head, true
}

// ChangedFilesForCommit returns the files changed in a single commit.
// Like FileDiffForCommit, it compares a merge commit with its first parent and
// a root commit with the empty tree. diff-tree given only the merge or root
// commit prints nothing.
// The dir parameter sets the working directory for the git command.
func ChangedFilesForCommit(sha, dir string) ([]FileChange, error) {
	args := []string{"diff-tree", "-r", "--name-status", "-z"}
	out, err := runGit(context.Background(), dir, append(args, sha+"^", sha)...)
	if err != nil {
		// sha^ failed (root commit)
		out, err = runGit(context.Background(), dir, append(args, "--no-commit-id", "--root", sha)...)
	}
	if err != nil {
		return nil, fmt.Errorf("git diff-tree failed: %w", err)
	}
	return parseNameStatus(string(out)), nil
}

// FileDiffForCommit returns parsed diff hunks for a file in a single commit.
// The dir parameter sets the working directory for the git command.
// For the initial (root) commit, sha^ is undefined so we diff against the empty tree.
// When ignoreWhitespace is true, whitespace-only changes collapse to context ("-w").
func FileDiffForCommit(path, sha, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	cmd := exec.Command("git", append(diffBaseArgs(ignoreWhitespace), sha+"^.."+sha, "--", path)...)
	cmd.Env = stripExternalDiffEnv()
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		switch {
		case errors.As(err, &exitErr) && exitErr.ExitCode() == 1:
			// git diff exits 1 when there are differences — not an error
		case errors.As(err, &exitErr) && exitErr.ExitCode() == 128:
			// sha^ failed (root commit) — diff against the empty tree
			emptyTree := "4b825dc642cb6eb9a060e54bf8d69288fbee4904"
			cmd2 := exec.Command("git", append(diffBaseArgs(ignoreWhitespace), emptyTree+".."+sha, "--", path)...)
			cmd2.Env = stripExternalDiffEnv()
			if dir != "" {
				cmd2.Dir = dir
			}
			out, err = cmd2.Output()
			if err != nil {
				var exitErr2 *exec.ExitError
				if errors.As(err, &exitErr2) && exitErr2.ExitCode() == 1 {
					// differences found
				} else {
					return nil, fmt.Errorf("git diff (root commit) failed: %w", err)
				}
			}
		default:
			return nil, fmt.Errorf("git diff failed: %w", err)
		}
	}
	return ParseUnifiedDiff(string(out)), nil
}

func changedFilesOnDefault() ([]FileChange, error) {
	return changedFilesOnDefaultInDir("")
}

func changedFilesOnDefaultInDir(dir string) ([]FileChange, error) {
	// Staged + unstaged changes vs HEAD
	cmd := exec.Command("git", "diff", "HEAD", "--name-status", "-z")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		// If there's no HEAD (empty repo), try diff --cached + working tree
		cmd = exec.Command("git", "diff", "--name-status", "-z")
		if dir != "" {
			cmd.Dir = dir
		}
		out, err = cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("git diff failed: %w", err)
		}
	}

	changes := parseNameStatus(string(out))

	// Add untracked files
	untracked, err := untrackedFilesInDir(dir)
	if err != nil {
		return nil, err
	}
	changes = append(changes, untracked...)

	return dedup(changes), nil
}

func changedFilesOnFeature() ([]FileChange, error) {
	mergeBase, err := MergeBase(DefaultBaseRef())
	if err != nil {
		// Fallback to HEAD diff if merge-base fails
		return changedFilesOnDefault()
	}

	return changedFilesFromBase(mergeBase)
}

// changedFilesFromBase returns files changed between a base ref and the working tree, plus untracked files.
func changedFilesFromBase(baseRef string) ([]FileChange, error) {
	return changedFilesFromBaseInDir(baseRef, "")
}

// changedFilesFromBaseInDir is like changedFilesFromBase but runs git from the specified directory.
func changedFilesFromBaseInDir(baseRef, dir string) ([]FileChange, error) {
	// All changes from base ref to working tree
	cmd := exec.Command("git", "diff", baseRef, "--name-status", "-z")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff failed: %w", err)
	}

	changes := parseNameStatus(string(out))

	// Add untracked files
	untracked, err := untrackedFilesInDir(dir)
	if err != nil {
		return nil, err
	}
	changes = append(changes, untracked...)

	return dedup(changes), nil
}

type gitStatusSnapshot struct {
	staged             []FileChange
	unstaged           []FileChange
	untracked          []FileChange
	needsUntrackedScan bool
}

// initialGitChangesAndScopes uses one status snapshot for staged, unstaged,
// and untracked state. A tree-only diff supplies committed branch changes.
// When status cannot produce a snapshot, ok=false tells the caller to fall
// back to collecting each change scope separately.
func initialGitChangesAndScopes(baseRef, dir string) ([]FileChange, []string, bool, error) {
	snapshot, err := gitStatusSnapshotInDir(dir)
	if err != nil {
		return nil, nil, false, nil //nolint:nilerr // unavailable snapshot uses the regular discovery path
	}
	if snapshot.needsUntrackedScan {
		snapshot.untracked, err = untrackedFilesFullScanInDir(dir)
		if err != nil {
			return nil, nil, true, err
		}
	}

	var branch []FileChange
	if baseRef != "" {
		out, diffErr := runGit(context.Background(), dir, "diff", baseRef+"..HEAD", "--name-status", "-z")
		if diffErr != nil {
			return nil, nil, true, fmt.Errorf("git diff %s..HEAD failed: %w", baseRef, diffErr)
		}
		branch = parseNameStatus(string(out))
	}

	comparisonBase := baseRef
	if comparisonBase == "" {
		comparisonBase = "HEAD"
	}
	tracked, err := mergeGitChangeLayers(comparisonBase, dir, branch, snapshot.staged, snapshot.unstaged)
	if err != nil {
		if baseRef == "" {
			return nil, nil, false, nil
		}
		return nil, nil, true, err
	}
	tracked = append(tracked, snapshot.untracked...)

	scopes := []string{"all"}
	if baseRef != "" && len(branch) > 0 {
		scopes = append(scopes, "branch")
	}
	if len(snapshot.staged) > 0 {
		scopes = append(scopes, "staged")
	}
	if len(snapshot.unstaged) > 0 || len(snapshot.untracked) > 0 {
		scopes = append(scopes, "unstaged")
	}
	return dedup(tracked), scopes, true, nil
}

func gitStatusSnapshotInDir(dir string) (gitStatusSnapshot, error) {
	cmd := exec.Command("git", "--no-optional-locks", "status", "--porcelain=v2", "-z", "--untracked-files=normal")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return gitStatusSnapshot{}, err
	}
	return parseGitStatusSnapshot(out), nil
}

func parseGitStatusSnapshot(out []byte) gitStatusSnapshot {
	var snapshot gitStatusSnapshot
	records := bytes.Split(out, []byte{0})
	for i := 0; i < len(records); i++ {
		record := records[i]
		if len(record) < 2 {
			continue
		}
		switch record[0] {
		case '1':
			fields := bytes.SplitN(record, []byte{' '}, 9)
			if len(fields) == 9 {
				appendGitStatusXY(&snapshot, fields[1], string(fields[8]), "")
			}
		case '2':
			fields := bytes.SplitN(record, []byte{' '}, 10)
			if len(fields) == 10 && i+1 < len(records) {
				i++
				appendGitStatusXY(&snapshot, fields[1], string(fields[9]), string(records[i]))
			}
		case 'u':
			fields := bytes.SplitN(record, []byte{' '}, 11)
			if len(fields) == 11 {
				appendGitStatusXY(&snapshot, fields[1], string(fields[10]), "")
			}
		case '?':
			if record[1] != ' ' {
				continue
			}
			path := string(record[2:])
			if strings.HasSuffix(path, "/") {
				snapshot.needsUntrackedScan = true
				continue
			}
			snapshot.untracked = append(snapshot.untracked, FileChange{Path: path, Status: "untracked"})
		}
	}
	return snapshot
}

func appendGitStatusXY(snapshot *gitStatusSnapshot, xy []byte, path, oldPath string) {
	if len(xy) != 2 {
		return
	}
	if xy[0] != '.' {
		snapshot.staged = append(snapshot.staged, gitStatusChange(xy[0], path, oldPath))
	}
	if xy[1] != '.' {
		snapshot.unstaged = append(snapshot.unstaged, gitStatusChange(xy[1], path, oldPath))
	}
}

func gitStatusChange(code byte, path, oldPath string) FileChange {
	switch code {
	case 'A':
		return FileChange{Path: path, Status: "added"}
	case 'D':
		return FileChange{Path: path, Status: "deleted"}
	case 'R':
		return FileChange{Path: path, OldPath: oldPath, Status: "renamed"}
	default:
		return FileChange{Path: path, Status: "modified"}
	}
}

func mergeGitChangeLayers(baseRef, dir string, layers ...[]FileChange) ([]FileChange, error) {
	seenPaths := make(map[string]bool)
	var merged []FileChange
	for _, layer := range layers {
		for _, change := range layer {
			if seenPaths[change.Path] || (change.OldPath != "" && seenPaths[change.OldPath]) {
				out, err := runGit(context.Background(), dir, "diff", baseRef, "--name-status", "-z")
				if err != nil {
					return nil, fmt.Errorf("git diff failed: %w", err)
				}
				return parseNameStatus(string(out)), nil
			}
			seenPaths[change.Path] = true
			if change.OldPath != "" {
				seenPaths[change.OldPath] = true
			}
			merged = append(merged, change)
		}
	}

	sort.SliceStable(merged, func(i, j int) bool {
		return merged[i].Path < merged[j].Path
	})
	return merged, nil
}

// HeadSHAInDir returns the full SHA of HEAD in dir.
func HeadSHAInDir(dir string) (string, error) {
	out, err := RunGitInDir(dir, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("git rev-parse HEAD failed: %w", err)
	}
	return strings.TrimSpace(out), nil
}

var fullSHARe = regexp.MustCompile(`^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$`)

// ResolveCommitSHA resolves ref (a SHA, short SHA, branch, or HEAD) to a full
// commit SHA with git in dir. When git cannot resolve ref but it is already a
// full 40- or 64-character hex SHA (for example a shallow CI clone that lacks
// the object), ref is returned as-is, lowercased.
func ResolveCommitSHA(dir, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", errors.New("empty commit")
	}
	// A leading dash would be read as a git option.
	if !strings.HasPrefix(ref, "-") {
		out, err := RunGitInDir(dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
		if sha := strings.TrimSpace(out); err == nil && fullSHARe.MatchString(sha) {
			return strings.ToLower(sha), nil
		}
	}
	if fullSHARe.MatchString(ref) {
		return strings.ToLower(ref), nil
	}
	return "", fmt.Errorf("cannot resolve %q to a commit in this repository", ref)
}

// RunGitInDir runs `git <args...>` in dir and returns the stdout. Mirrors the
// existing inline exec.Command pattern used elsewhere in git.go.
func RunGitInDir(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	return string(out), err
}

// ResolveDefaultBranchSHA returns the tip SHA of the repo's default branch,
// preferring the remote (origin) and falling back to local. Returns
// ("", err) on failure — callers treat that as "full-stack unavailable"
// rather than fatal.
func ResolveDefaultBranchSHA(vcs VCS, repoRoot, defaultBranch string) (string, error) {
	if vcs == nil || defaultBranch == "" {
		return "", fmt.Errorf("default branch unknown")
	}
	switch vcs.Name() {
	case "git":
		if out, err := RunGitInDir(repoRoot, "rev-parse", "--verify", "origin/"+defaultBranch); err == nil {
			return strings.TrimSpace(out), nil
		}
		if out, err := RunGitInDir(repoRoot, "rev-parse", "--verify", defaultBranch); err == nil {
			return strings.TrimSpace(out), nil
		}
		return "", fmt.Errorf("could not resolve %s tip", defaultBranch)
	case "jj":
		if defaultBranch == jjTrunkRevset {
			_, sha := resolveJJDefaultBaseInDir(repoRoot)
			if sha != "" {
				return sha, nil
			}
		}
		if sha, err := ResolveJJRevisionToCommitID(repoRoot, defaultBranch); err == nil && strings.TrimSpace(sha) != "" {
			return strings.TrimSpace(sha), nil
		}
		return "", fmt.Errorf("could not resolve %s tip", defaultBranch)
	default:
		// Sapling: try remote bookmark, then local.
		if out, err := SLCommandInDir(repoRoot, "log", "-r", "remote/"+defaultBranch, "-T", "{node}"); err == nil && strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out), nil
		}
		if out, err := SLCommandInDir(repoRoot, "log", "-r", defaultBranch, "-T", "{node}"); err == nil && strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out), nil
		}
		return "", fmt.Errorf("could not resolve %s tip", defaultBranch)
	}
}

// ResolveCommitOID resolves ref (branch name, tag, abbreviated SHA, or full
// OID) to a full commit object id. Used to canonicalize Focus.BaseSHA/HeadSHA
// so comment focus_keys stay stable when stack navigation switches between
// symbolic refs and resolved OIDs.
func ResolveCommitOID(v VCS, ref, dir string) (string, error) {
	if v == nil {
		return "", fmt.Errorf("nil VCS")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("empty ref")
	}
	switch v.Name() {
	case "git":
		out, err := RunGitInDir(dir, "rev-parse", "--verify", ref+"^{commit}")
		if err != nil {
			return "", fmt.Errorf("resolve %q: %w", ref, err)
		}
		return strings.TrimSpace(out), nil
	case "jj":
		sha, err := ResolveJJRevisionToCommitID(dir, ref)
		if err != nil {
			return "", fmt.Errorf("resolve %q: %w", ref, err)
		}
		sha = strings.TrimSpace(sha)
		if sha == "" {
			return "", fmt.Errorf("resolve %q: empty commit id", ref)
		}
		return sha, nil
	case "sl":
		out, err := SLCommandInDir(dir, "log", "-r", ref, "-T", "{node}", "-l", "1")
		if err != nil {
			return "", fmt.Errorf("resolve %q: %w", ref, err)
		}
		out = strings.TrimSpace(out)
		if out == "" {
			return "", fmt.Errorf("resolve %q: empty node", ref)
		}
		return out, nil
	default:
		return "", fmt.Errorf("resolve not supported for vcs=%q", v.Name())
	}
}

// walkAncestors enumerates HEAD-first the recent ancestor SHAs that are
// candidates for stack stops. Capped at maxDepth.
func WalkAncestors(vcs VCS, repoRoot string, maxDepth int) ([]string, error) {
	if vcs == nil {
		return nil, nil
	}
	switch vcs.Name() {
	case "git":
		out, err := RunGitInDir(repoRoot, "rev-list", "--first-parent", "-n", strconv.Itoa(maxDepth), "HEAD")
		if err != nil {
			return nil, err
		}
		return SplitNonEmpty(out), nil
	case "jj":
		out, err := JJCommandInDir(repoRoot, "log", "-r", JJTopicChainRevset(repoRoot, maxDepth), "--no-graph", "-T", "commit_id ++ \"\\n\"")
		if err != nil {
			return nil, err
		}
		return SplitNonEmpty(out), nil
	default:
		// Sapling: ancestors of `.` that are still draft.
		out, err := SLCommandInDir(repoRoot, "log", "-r",
			fmt.Sprintf("ancestors(., %d) & draft()", maxDepth),
			"-T", "{node}\n")
		if err != nil {
			return nil, err
		}
		return SplitNonEmpty(out), nil
	}
}

// localBranchTips returns SHAs that have a useful local label, mapped to that
// label. For git: refs/heads/ entries. For sapling/JJ: bookmarks when present,
// plus in-progress commit descriptions for stack labels.
func LocalBranchTips(vcs VCS, repoRoot string) (map[string]string, error) {
	if vcs == nil {
		return nil, nil
	}
	switch vcs.Name() {
	case "git":
		return localBranchTipsGit(repoRoot)
	case "jj":
		return localBranchTipsJJ(repoRoot), nil
	default:
		return localBranchTipsSapling(repoRoot), nil
	}
}

func localBranchTipsGit(repoRoot string) (map[string]string, error) {
	out, err := RunGitInDir(repoRoot, "for-each-ref", "--format=%(objectname) %(refname:short)", "refs/heads/")
	if err != nil {
		return nil, err
	}
	result := make(map[string]string)
	addLabelLines(result, out, true)
	return result, nil
}

func localBranchTipsJJ(repoRoot string) map[string]string {
	result := make(map[string]string)
	if bookmarks, err := JJCommandInDir(repoRoot, "bookmark", "list", "-T", "normal_target.commit_id() ++ \" \" ++ name ++ \"\\n\""); err == nil {
		addLabelLines(result, bookmarks, true)
	}
	if drafts, err := JJCommandInDir(repoRoot, "log", "-r", JJTopicChainRevset(repoRoot, 0), "--no-graph", "-T", "commit_id ++ \" \" ++ description.first_line() ++ \"\\n\""); err == nil {
		addLabelLines(result, drafts, false)
	}
	return result
}

func localBranchTipsSapling(repoRoot string) map[string]string {
	result := make(map[string]string)
	if bookmarks, err := SLCommandInDir(repoRoot, "bookmarks", "-T", "{node} {bookmark}\n"); err == nil {
		addLabelLines(result, bookmarks, true)
	}
	if drafts, err := SLCommandInDir(repoRoot, "log", "-r", "draft()", "-T", "{node} {desc|firstline}\n"); err == nil {
		addLabelLines(result, drafts, false)
	}
	return result
}

func addLabelLines(result map[string]string, output string, overwrite bool) {
	for _, line := range SplitNonEmpty(output) {
		parts := strings.SplitN(line, " ", 2)
		if len(parts) != 2 {
			continue
		}
		if _, ok := result[parts[0]]; ok && !overwrite {
			continue
		}
		result[parts[0]] = parts[1]
	}
}

// BranchEntry is one row in the picker's "Remote branches" section.
type BranchEntry struct {
	Name    string `json:"name"`
	HeadSHA string `json:"head_sha"`
}

// RemoteBranchTips returns up to 20 remote branches sorted by recency,
// excluding the default branch and any HEAD pointers. Caller subtracts SHAs
// already covered by other picker sections.
func RemoteBranchTips(vcs VCS, repoRoot, defaultBranch string) ([]BranchEntry, error) {
	if vcs == nil {
		return nil, nil
	}
	switch vcs.Name() {
	case "git":
		return remoteBranchTipsGit(repoRoot, defaultBranch)
	case "jj":
		return remoteBranchTipsJJ(repoRoot, defaultBranch)
	default:
		return remoteBranchTipsSapling(repoRoot, defaultBranch)
	}
}

func remoteBranchTipsGit(repoRoot, defaultBranch string) ([]BranchEntry, error) {
	out, err := RunGitInDir(repoRoot, "for-each-ref",
		"--sort=-committerdate", "--count=40",
		"--format=%(objectname) %(refname:lstrip=2)",
		"refs/remotes/")
	if err != nil {
		return nil, err
	}
	var entries []BranchEntry
	for _, line := range SplitNonEmpty(out) {
		parts := strings.SplitN(line, " ", 2)
		if len(parts) != 2 {
			continue
		}
		name := parts[1]
		if strings.HasSuffix(name, "/HEAD") {
			continue
		}
		if name == "origin/"+defaultBranch || name == defaultBranch {
			continue
		}
		entries = append(entries, BranchEntry{Name: name, HeadSHA: parts[0]})
		if len(entries) >= 20 {
			break
		}
	}
	return entries, nil
}

func remoteBranchTipsJJ(repoRoot, defaultBranch string) ([]BranchEntry, error) {
	out, err := JJCommandInDir(repoRoot, "bookmark", "list", "--all-remotes", "-T", "normal_target.commit_id() ++ \" \" ++ name ++ \"@\" ++ remote ++ \"\\n\"")
	if err != nil {
		return nil, nil //nolint:nilerr // best-effort; remote bookmarks may not be configured
	}
	seen := make(map[string]bool)
	var entries []BranchEntry
	for _, line := range SplitNonEmpty(out) {
		parts := strings.SplitN(line, " ", 2)
		if len(parts) != 2 {
			continue
		}
		name := strings.TrimSpace(parts[1])
		if !strings.Contains(name, "@") || strings.HasSuffix(name, "@") || strings.HasSuffix(name, "@git") || name == "@" {
			continue
		}
		if strings.TrimSuffix(name, "@origin") == defaultBranch || strings.TrimSuffix(name, "@upstream") == defaultBranch {
			continue
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		entries = append(entries, BranchEntry{Name: name, HeadSHA: parts[0]})
		if len(entries) >= 20 {
			break
		}
	}
	return entries, nil
}

func remoteBranchTipsSapling(repoRoot, defaultBranch string) ([]BranchEntry, error) {
	out, err := SLCommandInDir(repoRoot, "log", "-r",
		"sort(remote(), -date)", "--limit", "40",
		"-T", "{node} {remotebookmarks}\n")
	if err != nil {
		return nil, nil //nolint:nilerr // best-effort; missing is fine
	}
	var entries []BranchEntry
	for _, line := range SplitNonEmpty(out) {
		parts := strings.SplitN(line, " ", 2)
		if len(parts) != 2 || parts[1] == "" {
			continue
		}
		bookmark := strings.SplitN(parts[1], " ", 2)[0]
		if bookmark == defaultBranch || strings.HasSuffix(bookmark, "/"+defaultBranch) {
			continue
		}
		entries = append(entries, BranchEntry{Name: bookmark, HeadSHA: parts[0]})
		if len(entries) >= 20 {
			break
		}
	}
	return entries, nil
}

// ChangedFilesBetweenSHAs returns the files changed in the range baseSHA..headSHA.
// Renames are reported with status "renamed", OldPath set to the previous path,
// and Path set to the new path.
// Untracked working-tree files are NOT included — this is a pure git-history range.
func ChangedFilesBetweenSHAs(baseSHA, headSHA, dir string) ([]FileChange, error) {
	cmd := exec.Command("git", "diff", "--name-status", "-z", "-M", baseSHA+".."+headSHA)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git diff %s..%s --name-status: %w", baseSHA, headSHA, err)
	}
	return parseNameStatus(string(out)), nil
}

// FileDiffBetweenSHAs returns parsed diff hunks for path in the range
// baseSHA..headSHA. Pass oldPath when status is "renamed" so git pairs the
// rename instead of treating the new path as a full-file add.
// Returns nil hunks when there is no diff.
// When ignoreWhitespace is true, whitespace-only changes collapse to context ("-w").
func FileDiffBetweenSHAs(path, oldPath, baseSHA, headSHA, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	pathArgs := diffPathArgs(oldPath, path)
	cmd := exec.Command("git", append(diffBaseArgs(ignoreWhitespace), append([]string{baseSHA + ".." + headSHA, "--"}, pathArgs...)...)...)
	cmd.Env = stripExternalDiffEnv()
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		// git diff exits 1 when there are differences — that's normal.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
			return nil, fmt.Errorf("git diff: %w", err)
		}
	}
	return ParseUnifiedDiff(string(out)), nil
}

// ReadFileAtSHA returns the bytes of path at the given SHA.
// Returns (nil, nil) when the file does not exist at that SHA (deleted/added cases).
// Errors are reserved for "git command failed" (e.g. SHA not present locally).
func ReadFileAtSHA(sha, path, dir string) ([]byte, error) {
	cmd := exec.Command("git", "show", sha+":"+path)
	if dir != "" {
		cmd.Dir = dir
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 128 {
			// Distinguish "path missing at sha" (not an error) from
			// "sha missing entirely" (error). git show prints "fatal:
			// path 'foo' exists on disk, but not in 'sha'" or similar
			// for missing path; "fatal: bad object sha" for missing sha.
			msg := strings.TrimSpace(stderr.String())
			lower := strings.ToLower(msg)
			if strings.Contains(lower, "path") || strings.Contains(lower, "does not exist") {
				return nil, nil
			}
			// A submodule (gitlink) entry hits a third message shape: "fatal:
			// bad object <sha>:<path>". Gitlinks aren't blobs — git can never
			// show their "content" this way, regardless of whether the
			// submodule is initialized locally — so this isn't the "sha
			// missing entirely" case the branch above guards against (that one
			// reads "fatal: invalid object name '<sha>'", with no path
			// suffix). Treat it like a missing path rather than failing the
			// whole focus rebuild.
			if strings.Contains(lower, "bad object") && strings.Contains(msg, sha+":"+path) {
				return nil, nil
			}
			return nil, fmt.Errorf("git show %s:%s: %s", sha, path, msg)
		}
		return nil, fmt.Errorf("git show %s:%s: %w", sha, path, err)
	}
	return out, nil
}

// HasObject reports whether sha is reachable as a commit object in the local store.
// Cheap (no walk).
func HasObject(sha, dir string) bool {
	cmd := exec.Command("git", "cat-file", "-e", sha+"^{commit}")
	if dir != "" {
		cmd.Dir = dir
	}
	return cmd.Run() == nil
}

func untrackedFiles() ([]FileChange, error) {
	return untrackedFilesInDir("")
}

// untrackedFilesInDir returns untracked files, running from the specified
// directory. Start with status's cache-aware normal mode: it reports standalone
// files exactly and collapses wholly-untracked directories with a trailing slash.
// Only those directories require the slower full enumeration.
func untrackedFilesInDir(dir string) ([]FileChange, error) {
	cmd := exec.Command("git", "--no-optional-locks", "status", "--porcelain=v2", "-z", "--untracked-files=normal")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err == nil {
		changes, needsFullScan := parseNormalUntrackedStatus(out)
		if !needsFullScan {
			return changes, nil
		}
	}
	return untrackedFilesFullScanInDir(dir)
}

func parseNormalUntrackedStatus(out []byte) ([]FileChange, bool) {
	var changes []FileChange
	for _, record := range bytes.Split(out, []byte{0}) {
		if !bytes.HasPrefix(record, []byte("? ")) {
			continue
		}
		path := string(record[2:])
		if strings.HasSuffix(path, "/") {
			return nil, true
		}
		changes = append(changes, FileChange{Path: path, Status: "untracked"})
	}
	return changes, false
}

func untrackedFilesFullScanInDir(dir string) ([]FileChange, error) {
	cmd := exec.Command("git", "ls-files", "-z", "--others", "--exclude-standard")
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("ls-files failed: %w", err)
	}
	var changes []FileChange
	for _, path := range bytes.Split(out, []byte{0}) {
		if len(path) > 0 {
			changes = append(changes, FileChange{Path: string(path), Status: "untracked"})
		}
	}
	return changes, nil
}

// AllTrackedFiles returns all tracked files plus untracked non-ignored files.
// Paths are relative to the repo root. dir should be the repo root.
func AllTrackedFiles(dir string) ([]string, error) {
	// Tracked files
	out, err := runGit(context.Background(), dir, "ls-files", "-z")
	if err != nil {
		return nil, fmt.Errorf("git ls-files failed: %w", err)
	}

	seen := make(map[string]bool)
	var files []string
	for _, line := range strings.Split(string(out), "\x00") {
		if line == "" {
			continue
		}
		if !seen[line] {
			seen[line] = true
			files = append(files, line)
		}
	}

	// Untracked but not gitignored
	out2, err := runGit(context.Background(), dir, "ls-files", "-z", "--others", "--exclude-standard")
	if err != nil {
		return files, nil //nolint:nilerr // non-fatal: return tracked files only
	}
	for _, line := range strings.Split(string(out2), "\x00") {
		if line == "" {
			continue
		}
		if !seen[line] {
			seen[line] = true
			files = append(files, line)
		}
	}

	return files, nil
}

// TrackedFiles returns all git-tracked files relative to dir (the repo root)
// using `git ls-files -z`. Unlike AllTrackedFiles, it does not include
// untracked files.
func TrackedFiles(dir string) ([]string, error) {
	out, err := runGit(context.Background(), dir, "ls-files", "-z")
	if err != nil {
		return nil, fmt.Errorf("git ls-files failed: %w", err)
	}

	seen := make(map[string]bool)
	var files []string
	for _, line := range strings.Split(string(out), "\x00") {
		if line == "" {
			continue
		}
		if !seen[line] {
			seen[line] = true
			files = append(files, line)
		}
	}
	return files, nil
}

// IsTrackedFile reports whether path is tracked in the git index at dir.
func IsTrackedFile(path, dir string) bool {
	if path == "" || dir == "" {
		return false
	}
	cmd := exec.Command("git", "--literal-pathspecs", "ls-files", "--error-unmatch", "--", path)
	cmd.Dir = dir
	cmd.Env = stripExternalDiffEnv()
	return cmd.Run() == nil
}

// SkipDirs is the shared set of directory names to skip during recursive walks.
// Used by both WalkFiles (git.go) and walkDirectory (session.go) to stay in sync.
var SkipDirs = map[string]bool{
	"node_modules": true,
	"vendor":       true,
	"__pycache__":  true,
	".git":         true,
	".jj":          true,
	".sl":          true,
	"dist":         true,
	"build":        true,
	"_build":       true,
	"deps":         true,
}

// WalkFiles returns all files under root, skipping hidden directories,
// node_modules, and other common non-project directories.
// Paths are relative to root.
func WalkFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil //nolint:nilerr // best-effort walk: skip inaccessible entries
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || SkipDirs[name]) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return nil //nolint:nilerr // skip files with unresolvable relative paths
		}
		// Normalize to forward slashes — file paths flow into review JSON,
		// the picker UI, and ignore-pattern matching, all of which assume
		// POSIX-style separators across platforms.
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	return files, err
}

// parseNameStatus parses `--name-status -z` output: NUL-terminated fields, a
// status then a path. -z keeps paths verbatim; without it git C-quotes any
// path with non-ASCII or other unusual bytes ("d\303\251but.md").
func parseNameStatus(output string) []FileChange {
	var changes []FileChange
	fields := strings.Split(output, "\x00")
	for len(fields) >= 2 {
		status, path := fields[0], fields[1]
		fields = fields[2:]
		// Renames (R100) and copies (C75) add the new path as a third field.
		// A copy reports the new file as added; git lists a changed source
		// as its own M record.
		if (strings.HasPrefix(status, "R") || strings.HasPrefix(status, "C")) && len(fields) > 0 {
			newPath := fields[0]
			fields = fields[1:]
			if strings.HasPrefix(status, "R") {
				changes = append(changes, FileChange{
					Path:    newPath,
					OldPath: path,
					Status:  "renamed",
				})
			} else {
				changes = append(changes, FileChange{Path: newPath, Status: "added"})
			}
			continue
		}
		switch status {
		case "A":
			changes = append(changes, FileChange{Path: path, Status: "added"})
		case "M":
			changes = append(changes, FileChange{Path: path, Status: "modified"})
		case "D":
			changes = append(changes, FileChange{Path: path, Status: "deleted"})
		default:
			changes = append(changes, FileChange{Path: path, Status: "modified"})
		}
	}
	return changes
}

// fileStatusInRepo returns the git status of a single file relative to baseRef
// by running `git diff --name-status -z <baseRef> -- <path>` from the repo root.
// This mirrors the same diff approach that ChangedFiles uses (merge-base diff),
// so files committed on a branch are correctly reported as added/modified.
// Falls back to checking whether the file is tracked when baseRef is empty.
func fileStatusInRepo(path, repoRoot, baseRef string) string {
	if baseRef == "" {
		// No base ref — check if the file is tracked at all.
		cmd := exec.Command("git", "--literal-pathspecs", "ls-files", "--error-unmatch", "--", path)
		cmd.Dir = repoRoot
		cmd.Env = stripExternalDiffEnv()
		if err := cmd.Run(); err != nil {
			return "untracked"
		}
		return "modified"
	}
	cmd := exec.Command("git", "--literal-pathspecs", "diff", "--name-status", "-z", baseRef, "--", path)
	cmd.Dir = repoRoot
	cmd.Env = stripExternalDiffEnv()
	out, err := cmd.Output()
	if err != nil {
		return "untracked"
	}
	line := strings.TrimSpace(string(out))
	if line == "" {
		// File exists but is unchanged relative to baseRef.
		// Check if it's tracked; if not, it's untracked.
		chk := exec.Command("git", "--literal-pathspecs", "ls-files", "--error-unmatch", "--", path)
		chk.Dir = repoRoot
		chk.Env = stripExternalDiffEnv()
		if err := chk.Run(); err != nil {
			return "untracked"
		}
		return "modified"
	}
	changes := parseNameStatus(line)
	if len(changes) > 0 {
		return changes[0].Status
	}
	return "modified"
}

// dedup removes duplicate paths, keeping the first occurrence.
func dedup(changes []FileChange) []FileChange {
	seen := map[string]bool{}
	var result []FileChange
	for _, c := range changes {
		if !seen[c.Path] {
			seen[c.Path] = true
			result = append(result, c)
		}
	}
	return result
}

// diffBaseArgs returns the leading git diff arguments. When ignoreWhitespace
// is true, "-w" is inserted right after "--no-ext-diff" (GitHub's ?w=1 parity).
func diffBaseArgs(ignoreWhitespace bool) []string {
	args := []string{"--literal-pathspecs", "-c", "diff.external=", "diff", "--no-color", "--no-ext-diff"}
	if ignoreWhitespace {
		args = append(args, "-w")
	}
	return args
}

// diffPathArgs returns git diff path arguments for a file, pairing old+new
// paths for renames so git reports rename-only diffs instead of full adds.
func diffPathArgs(oldPath, path string) []string {
	if oldPath != "" {
		return []string{oldPath, path}
	}
	return []string{path}
}

// fileDiffUnified returns the parsed diff hunks for a file against a base ref.
// If baseRef is empty, diffs against HEAD. The dir parameter sets the working directory.
// When ignoreWhitespace is true, whitespace-only changes collapse to context ("-w").
// For renames, use diffHunksForFile which passes old+new paths via fileDiffUnifiedCtx.
func fileDiffUnified(path, baseRef, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	return FileDiffUnifiedCtx(context.Background(), path, "", baseRef, dir, ignoreWhitespace)
}

// fileDiffUnifiedCtx is like fileDiffUnified but accepts a context for timeout control.
// When ignoreWhitespace is true, whitespace-only changes collapse to context ("-w").
// FileDiffUnifiedCtx runs git diff with context cancellation support.
func FileDiffUnifiedCtx(ctx context.Context, path, oldPath, baseRef, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	ref := baseRef
	if ref == "" {
		ref = "HEAD"
	}
	pathArgs := diffPathArgs(oldPath, path)
	args := append(diffBaseArgs(ignoreWhitespace), append([]string{ref, "--"}, pathArgs...)...)
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Env = stripExternalDiffEnv()
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// git diff exits 1 when there are differences
		} else {
			return nil, fmt.Errorf("git diff failed: %w", err)
		}
	}
	return ParseUnifiedDiff(string(out)), nil
}

// FileDiffUnifiedNewFile returns parsed diff hunks showing the entire file as added.
// Used for untracked files that don't have a git diff.
func FileDiffUnifiedNewFile(content string) []DiffHunk {
	lines := strings.Split(content, "\n")
	// Remove trailing empty line from split
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	if len(lines) == 0 {
		return nil
	}
	hunk := DiffHunk{
		OldStart: 0,
		OldCount: 0,
		NewStart: 1,
		NewCount: len(lines),
		Header:   fmt.Sprintf("@@ -0,0 +1,%d @@", len(lines)),
	}
	for i, line := range lines {
		hunk.Lines = append(hunk.Lines, DiffLine{
			Type:    "add",
			Content: line,
			OldNum:  0,
			NewNum:  i + 1,
		})
	}
	return []DiffHunk{hunk}
}

// NumstatEntry holds per-file addition/deletion counts from git diff --numstat.
type NumstatEntry struct {
	Additions int
	Deletions int
}

// DiffNumstatDir runs git diff --numstat against the given base ref and returns per-file stats.
// If dir is non-empty, git runs in that directory.
func DiffNumstatDir(baseRef, dir string) (map[string]NumstatEntry, error) {
	return runDiffNumstat(dir, baseRef)
}

// DiffNumstatBetweenSHAs runs git diff --numstat baseSHA headSHA and returns
// per-file stats for that fixed range (not vs the working tree).
func DiffNumstatBetweenSHAs(baseSHA, headSHA, dir string) (map[string]NumstatEntry, error) {
	if baseSHA == "" || headSHA == "" {
		return nil, fmt.Errorf("diff numstat between SHAs requires both base and head")
	}
	return runDiffNumstat(dir, baseSHA, headSHA)
}

func runDiffNumstat(dir string, refs ...string) (map[string]NumstatEntry, error) {
	args := append([]string{"-c", "diff.external=", "diff", "--no-ext-diff", "--numstat", "-z"}, refs...)
	cmd := exec.Command("git", args...)
	cmd.Env = stripExternalDiffEnv()
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
			// git diff exits 1 when there are differences — normal
		} else {
			return nil, fmt.Errorf("git diff --numstat failed: %w", err)
		}
	}
	return parseNumstatOutput(out), nil
}

// parseNumstatOutput parses `--numstat -z` output: one NUL-terminated
// "adds\tdels\tpath" record per file. A rename or copy record has an empty path,
// followed by the old and the new path as their own fields.
func parseNumstatOutput(out []byte) map[string]NumstatEntry {
	stats := make(map[string]NumstatEntry)
	fields := strings.Split(string(out), "\x00")
	for len(fields) > 0 {
		parts := strings.SplitN(fields[0], "\t", 3)
		fields = fields[1:]
		if len(parts) != 3 {
			continue
		}
		path := parts[2]
		if path == "" {
			if len(fields) < 2 {
				continue
			}
			// Rename: index by the new path.
			path, fields = fields[1], fields[2:]
		}
		adds, err1 := strconv.Atoi(parts[0])
		dels, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil {
			adds, dels = 0, 0
		}
		stats[path] = NumstatEntry{Additions: adds, Deletions: dels}
	}
	return stats
}

var hunkHeaderRe = regexp.MustCompile(`^@@ -(\d+)(?:,(\d+))? \+(\d+)(?:,(\d+))? @@(.*)$`)

// ParseUnifiedDiff parses a unified diff string into hunks.
func ParseUnifiedDiff(diff string) []DiffHunk {
	var hunks []DiffHunk
	// TrimSuffix drops only the final line terminator so strings.Split doesn't
	// produce a trailing empty element, while preserving bare blank context lines
	// at the end of the last hunk (e.g. when diff.suppressBlankEmpty is set).
	lines := strings.Split(strings.TrimSuffix(diff, "\n"), "\n")

	var current *DiffHunk
	oldLine, newLine := 0, 0

	for _, line := range lines {
		if m := hunkHeaderRe.FindStringSubmatch(line); m != nil {
			if current != nil {
				hunks = append(hunks, *current)
			}
			oldStart, _ := strconv.Atoi(m[1])
			oldCount := 1
			if m[2] != "" {
				oldCount, _ = strconv.Atoi(m[2])
			}
			newStart, _ := strconv.Atoi(m[3])
			newCount := 1
			if m[4] != "" {
				newCount, _ = strconv.Atoi(m[4])
			}
			current = &DiffHunk{
				OldStart: oldStart,
				OldCount: oldCount,
				NewStart: newStart,
				NewCount: newCount,
				Header:   line,
			}
			oldLine = oldStart
			newLine = newStart
			continue
		}

		if current == nil {
			continue
		}

		switch {
		case strings.HasPrefix(line, "+"):
			current.Lines = append(current.Lines, DiffLine{
				Type:    "add",
				Content: strings.TrimPrefix(line, "+"),
				NewNum:  newLine,
			})
			newLine++
		case strings.HasPrefix(line, "-"):
			current.Lines = append(current.Lines, DiffLine{
				Type:    "del",
				Content: strings.TrimPrefix(line, "-"),
				OldNum:  oldLine,
			})
			oldLine++
		case strings.HasPrefix(line, " "):
			current.Lines = append(current.Lines, DiffLine{
				Type:    "context",
				Content: strings.TrimPrefix(line, " "),
				OldNum:  oldLine,
				NewNum:  newLine,
			})
			oldLine++
			newLine++
		case line == "" && oldLine < current.OldStart+current.OldCount && newLine < current.NewStart+current.NewCount:
			// Bare empty line within expected hunk bounds — treat as blank context line.
			// Git outputs these when diff.suppressBlankEmpty is set, stripping the
			// leading space from blank context lines. We check bounds to avoid treating
			// the trailing empty string from strings.Split as a spurious context line.
			current.Lines = append(current.Lines, DiffLine{
				Type:    "context",
				Content: "",
				OldNum:  oldLine,
				NewNum:  newLine,
			})
			oldLine++
			newLine++
		case line == `\ No newline at end of file`:
			// Skip this marker
			continue
		}
	}

	if current != nil {
		hunks = append(hunks, *current)
	}
	return hunks
}

// splitGitDiffByFile splits `diff --git` output that covers several files
// into one chunk per file, for ParseUnifiedDiff. Each chunk is keyed by the
// file's path on the new side, or the old side for a deletion. A chunk whose
// path can't be read (a rename with no content change) is left out.
func splitGitDiffByFile(out string) map[string]string {
	chunks := map[string]string{}
	var cur []string
	flush := func() {
		if len(cur) == 0 {
			return
		}
		if p := gitDiffChunkPath(cur); p != "" {
			chunks[p] = strings.Join(cur, "\n") + "\n"
		}
		cur = nil
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "diff --git ") {
			flush()
			cur = []string{line}
			continue
		}
		if cur != nil {
			cur = append(cur, line)
		}
	}
	flush()
	return chunks
}

// gitDiffChunkPath reads a file's path from its chunk of `diff --git` output:
// the +++ line, else the --- line (deletion), else the header (binary or
// mode-only changes have no ---/+++ lines).
func gitDiffChunkPath(lines []string) string {
	var oldPath, newPath string
	for _, line := range lines[1:] {
		if strings.HasPrefix(line, "@@") {
			break
		}
		if p, ok := strings.CutPrefix(line, "+++ "); ok {
			newPath = gitDiffSidePath(p, "b/")
		} else if p, ok := strings.CutPrefix(line, "--- "); ok {
			oldPath = gitDiffSidePath(p, "a/")
		}
	}
	if newPath != "" {
		return newPath
	}
	if oldPath != "" {
		return oldPath
	}
	return gitDiffHeaderPath(strings.TrimPrefix(lines[0], "diff --git "))
}

// gitDiffSidePath strips prefix ("a/" or "b/") from one side's path, undoing
// git's C-style quoting first. It returns "" for /dev/null.
func gitDiffSidePath(s, prefix string) string {
	s = strings.TrimRight(s, "\t\r")
	if strings.HasPrefix(s, `"`) {
		u, err := strconv.Unquote(s)
		if err != nil {
			return ""
		}
		s = u
	}
	p, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return ""
	}
	return p
}

// gitDiffHeaderPath reads the path from the "a/X b/X" part of a diff --git
// header. Unquoted, a path may itself contain " b/", so only the form where
// both sides name the same path is read.
func gitDiffHeaderPath(rest string) string {
	rest = strings.TrimRight(rest, "\r")
	if strings.HasPrefix(rest, `"`) {
		q, err := strconv.QuotedPrefix(rest)
		if err != nil {
			return ""
		}
		return gitDiffSidePath(strings.TrimPrefix(rest[len(q):], " "), "b/")
	}
	if len(rest)%2 == 0 {
		return ""
	}
	half := (len(rest) - 1) / 2
	a, b := rest[:half], rest[half+1:]
	if rest[half] != ' ' || !strings.HasPrefix(a, "a/") || !strings.HasPrefix(b, "b/") || a[2:] != b[2:] {
		return ""
	}
	return b[2:]
}

// absGitDir returns the absolute path of the git dir for the repo at dir. In
// a linked worktree this is .git/worktrees/<name>, not <root>/.git.
func absGitDir(dir string) (string, error) {
	out, err := runGit(context.Background(), dir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

// largeIndexSize is the index size above which git status gets slow without
// the untracked cache or fsmonitor. An index entry takes about 80-100 bytes,
// so 10 MB is roughly 100k tracked files.
const largeIndexSize = 10 << 20

// SlowStatusHint returns a one-line tip when the repo at dir is large and
// neither the untracked cache nor fsmonitor is turned on, else "". It reads
// the index size and git config only; it never runs git status.
func SlowStatusHint(dir string) string {
	return slowStatusHint(dir, largeIndexSize, runtime.GOOS)
}

func slowStatusHint(dir string, minIndexSize int64, goos string) string {
	gitDir, err := absGitDir(dir)
	if err != nil {
		return ""
	}
	// With core.splitIndex most entries live in sharedindex.<sha> and the
	// index file is small, so the hint may not show. That is acceptable.
	info, err := os.Stat(filepath.Join(gitDir, "index"))
	if err != nil || info.Size() < minIndexSize {
		return ""
	}
	if statusCacheConfigured(dir) {
		return ""
	}
	cmd := "git config core.untrackedCache true"
	// The built-in fsmonitor daemon only exists on macOS and Windows.
	if goos == "darwin" || goos == "windows" {
		cmd += " && git config core.fsmonitor true"
	}
	return "Tip: this repo is large, so git status is slow. To speed it up, run: " + cmd
}

// statusCacheConfigured reports whether git status is already sped up: the
// untracked cache is on, or fsmonitor is set. core.untrackedCache wins when
// set; otherwise feature.manyFiles turns the cache on. core.untrackedCache=keep
// and an fsmonitor hook path both count as on.
func statusCacheConfigured(dir string) bool {
	out, err := runGit(context.Background(), dir, "config", "--get-regexp",
		`^(core\.untrackedcache|core\.fsmonitor|feature\.manyfiles)$`)
	if err != nil {
		// Exit code 1 means none of the keys is set.
		return false
	}
	values := map[string]bool{}
	for _, line := range strings.Split(string(out), "\n") {
		if line == "" {
			continue
		}
		// Later lines override earlier ones, as in git.
		values[strings.ToLower(configKey(line))] = configBool(line)
	}
	untracked, ok := values["core.untrackedcache"]
	if !ok {
		untracked = values["feature.manyfiles"]
	}
	return untracked || values["core.fsmonitor"]
}

// configKey returns the key of a `git config --get-regexp` line.
func configKey(line string) string {
	key, _, _ := strings.Cut(line, " ")
	return key
}

// configBool reads the value of a `git config --get-regexp` line as git
// would. A bare key ("[core] fsmonitor") prints with no space and means true;
// an empty value ("fsmonitor =") prints with a trailing space and means false.
// Any value other than a false word counts as true (keep, a hook path).
func configBool(line string) bool {
	_, value, found := strings.Cut(line, " ")
	if !found {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "false", "no", "off", "0":
		return false
	}
	return true
}

// WorkingTreeFingerprint returns a string representing the current working tree state.
// Compare consecutive calls to detect changes.
func WorkingTreeFingerprint() string {
	cmd := exec.Command("git", "--no-optional-locks", "status", "--porcelain")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return string(out)
}
