package vcs

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
)

const (
	jjRootCommitID = "0000000000000000000000000000000000000000"
	jjTrunkRevset  = "trunk()"
)

// JJVCS implements VCS for Jujutsu repositories. Crit treats JJ's working-copy
// commit as the review head and uses trunk()/bookmark resolution only to choose
// the base revision; staged/unstaged scopes are intentionally unavailable.
type JJVCS struct {
	defaultOnce   sync.Once
	defaultBranch string
	defaultBase   string
	overrideBase  string
	mu            sync.RWMutex
}

func (j *JJVCS) Name() string { return "jj" }

// RepoRoot returns the absolute path to the Jujutsu repository root.
func (j *JJVCS) RepoRoot() (string, error) {
	out, err := JJCommandInDir("", "root")
	if err != nil {
		return "", fmt.Errorf("jj root: %w", err)
	}
	return strings.TrimSpace(out), nil
}

// CurrentBranch returns a stable session label: a bookmark at @ when present,
// otherwise JJ's short change id for the working-copy commit.
func (j *JJVCS) CurrentBranch() string {
	out, err := JJCommandInDir("", "log", "-r", "@", "--no-graph", "-T", "local_bookmarks ++ \"\\n\" ++ change_id.short() ++ \"\\n\"")
	if err != nil {
		return ""
	}
	lines := SplitNonEmpty(out)
	if len(lines) == 0 {
		return ""
	}
	bookmarks := strings.Fields(lines[0])
	if len(bookmarks) > 0 {
		return bookmarks[0]
	}
	if len(lines) > 1 {
		return strings.TrimSpace(lines[1])
	}
	return ""
}

// DefaultBranch returns the display name for the default base. trunk() is the
// primary source; when JJ resolves trunk() to root in local-only repos, exact
// main/master/trunk bookmark lookup is used as a practical fallback.
func (j *JJVCS) DefaultBranch() string {
	j.mu.RLock()
	override := j.overrideBase
	j.mu.RUnlock()
	if override != "" {
		return override
	}
	j.defaultOnce.Do(func() {
		name, sha := resolveJJDefaultBaseInDir("")
		j.mu.Lock()
		j.defaultBranch = name
		j.defaultBase = sha
		j.mu.Unlock()
	})
	j.mu.RLock()
	defer j.mu.RUnlock()
	if j.overrideBase != "" {
		return j.overrideBase
	}
	return j.defaultBranch
}

// SetDefaultBranchOverride sets the base ref used for diffs. The value may be a
// bookmark, remote bookmark, commit id, or JJ revset accepted by jj log -r.
func (j *JJVCS) SetDefaultBranchOverride(branch string) {
	j.mu.Lock()
	j.overrideBase = branch
	j.mu.Unlock()
}

func (j *JJVCS) GetDefaultBranchOverride() string {
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.overrideBase
}

// DefaultBaseRef returns the commit id behind the default base. Returning a
// commit id avoids JJ revset alias shadowing for names like `main`.
func (j *JJVCS) DefaultBaseRef() string {
	j.mu.RLock()
	override := j.overrideBase
	j.mu.RUnlock()
	if override != "" {
		if override == jjTrunkRevset {
			_, sha := resolveJJDefaultBaseInDir("")
			if sha != "" {
				return sha
			}
		}
		if sha, err := ResolveJJRevisionToCommitID("", override); err == nil {
			return sha
		}
		return override
	}
	_ = j.DefaultBranch()
	j.mu.RLock()
	defer j.mu.RUnlock()
	return j.defaultBase
}

// MergeBase returns the best common ancestor between @ and ref.
func (j *JJVCS) MergeBase(ref string) (string, error) {
	if strings.TrimSpace(ref) == "" {
		return "", fmt.Errorf("base ref is empty")
	}
	base, err := ResolveJJRevisionToCommitID("", ref)
	if err != nil {
		return "", err
	}
	return JJMergeBase("", "@", base)
}

// MergeBaseOf returns the merge-base of two arbitrary revisions (neither pinned
// to @). Delegates to JJMergeBase, which resolves both sides and intersects
// their ancestor sets — symmetric, so argument order does not matter.
func (j *JJVCS) MergeBaseOf(a, b, dir string) (string, error) {
	return JJMergeBase(dir, a, b)
}

func (j *JJVCS) ChangedFilesOnDefaultInDir(dir string) ([]FileChange, error) {
	out, err := JJCommandInDir(dir, "diff", "--summary", "-r", "@")
	if err != nil {
		return nil, err
	}
	return parseJJDiffSummary(out), nil
}

func (j *JJVCS) ChangedFilesFromBaseInDir(baseRef, dir string) ([]FileChange, error) {
	if strings.TrimSpace(baseRef) == "" {
		return j.ChangedFilesOnDefaultInDir(dir)
	}
	base, err := ResolveJJRevisionToCommitID(dir, baseRef)
	if err != nil {
		return nil, err
	}
	out, err := JJCommandInDir(dir, "diff", "--summary", "--from", jjCommitRevset(base), "--to", "@")
	if err != nil {
		return nil, err
	}
	return parseJJDiffSummary(out), nil
}

// ChangedFilesScoped returns changed files for supported JJ scopes. JJ has no
// staging area, so staged and unstaged scopes are intentionally empty.
func (j *JJVCS) ChangedFilesScoped(scope, baseRef string) ([]FileChange, error) {
	if scope == "branch" {
		return j.ChangedFilesFromBaseInDir(baseRef, "")
	}
	return nil, nil
}

func (j *JJVCS) ChangedFilesForCommit(sha, dir string) ([]FileChange, error) {
	rev, err := ResolveJJRevisionToCommitID(dir, sha)
	if err != nil {
		return nil, err
	}
	out, err := JJCommandInDir(dir, "diff", "--summary", "-r", jjCommitRevset(rev))
	if err != nil {
		return nil, err
	}
	return parseJJDiffSummary(out), nil
}

func (j *JJVCS) FileDiffUnified(path, baseRef, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	return j.FileDiffUnifiedCtx(context.Background(), path, baseRef, dir, ignoreWhitespace)
}

func (j *JJVCS) FileDiffUnifiedCtx(ctx context.Context, path, baseRef, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	args, err := jjDiffToWorkingCopyArgs(baseRef, dir, ignoreWhitespace)
	if err != nil {
		return nil, err
	}
	args = append(args, "--", jjFileset(path))
	out, err := jjCommandInDirCtx(ctx, dir, args...)
	if err != nil {
		return nil, err
	}
	return ParseUnifiedDiff(out), nil
}

// jjBatchDiffMaxPaths caps the filesets passed to one jj diff, keeping the
// command line well under Windows' 32K-character limit.
const jjBatchDiffMaxPaths = 100

var _ BatchFileDiffer = (*JJVCS)(nil)

// FileDiffsUnifiedCtx implements vcs.BatchFileDiffer: it diffs paths against
// baseRef with one jj command instead of one per path. Every jj command
// snapshots the working copy first, which costs most of a second on a large
// repo, and session start diffs up to 25 files.
func (j *JJVCS) FileDiffsUnifiedCtx(ctx context.Context, paths []string, baseRef, dir string, ignoreWhitespace bool) (map[string][]DiffHunk, error) {
	result := make(map[string][]DiffHunk, len(paths))
	if len(paths) == 0 {
		return result, nil
	}
	rangeArgs, err := jjDiffToWorkingCopyArgs(baseRef, dir, ignoreWhitespace)
	if err != nil {
		return nil, err
	}
	for start := 0; start < len(paths); start += jjBatchDiffMaxPaths {
		batch := paths[start:min(start+jjBatchDiffMaxPaths, len(paths))]
		args := append(append([]string{}, rangeArgs...), "--")
		for _, p := range batch {
			args = append(args, jjFileset(p))
		}
		out, err := jjCommandInDirCtx(ctx, dir, args...)
		if err != nil {
			// Keep the groups already diffed: callers diff the missing
			// paths one at a time.
			return result, err
		}
		chunks := splitGitDiffByFile(out)
		for _, p := range batch {
			// jj prints repo paths with "/" in git-format output.
			if chunk, ok := chunks[filepath.ToSlash(p)]; ok {
				result[p] = ParseUnifiedDiff(chunk)
			}
		}
	}
	return result, nil
}

// jjDiffToWorkingCopyArgs returns the jj diff arguments, up to the filesets,
// that diff the working-copy commit against baseRef (or against its parent
// when baseRef is empty).
func jjDiffToWorkingCopyArgs(baseRef, dir string, ignoreWhitespace bool) ([]string, error) {
	args := jjDiffArgs(ignoreWhitespace)
	if strings.TrimSpace(baseRef) == "" {
		return append(args, "-r", "@"), nil
	}
	base, err := ResolveJJRevisionToCommitID(dir, baseRef)
	if err != nil {
		return nil, err
	}
	return append(args, "--from", jjCommitRevset(base), "--to", "@"), nil
}

func (j *JJVCS) FileDiffScoped(path, scope, baseRef, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	if scope == "branch" {
		return j.FileDiffUnified(path, baseRef, dir, ignoreWhitespace)
	}
	return nil, nil
}

func (j *JJVCS) FileDiffForCommit(path, sha, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	rev, err := ResolveJJRevisionToCommitID(dir, sha)
	if err != nil {
		return nil, err
	}
	args := append(jjDiffArgs(ignoreWhitespace), "-r", jjCommitRevset(rev), "--", jjFileset(path))
	out, err := JJCommandInDir(dir, args...)
	if err != nil {
		return nil, err
	}
	return ParseUnifiedDiff(out), nil
}

// jjDiffArgs returns the leading jj diff arguments. When ignoreWhitespace is
// true, "--ignore-all-space" is inserted right after "--git".
func jjDiffArgs(ignoreWhitespace bool) []string {
	args := []string{"diff", "--git"}
	if ignoreWhitespace {
		args = append(args, "--ignore-all-space")
	}
	return args
}

func (j *JJVCS) FileDiffUnifiedNewFile(path string) ([]DiffHunk, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return FileDiffUnifiedNewFile(string(data)), nil
}

func (j *JJVCS) CommitLog(baseRef, headRef, dir string) ([]CommitInfo, error) {
	if strings.TrimSpace(baseRef) == "" {
		return nil, nil
	}
	base, err := ResolveJJRevisionToCommitID(dir, baseRef)
	if err != nil {
		return nil, err
	}
	headRev := "@"
	if strings.TrimSpace(headRef) != "" {
		head, err := ResolveJJRevisionToCommitID(dir, headRef)
		if err != nil {
			return nil, err
		}
		headRev = jjCommitRevset(head)
	}
	tpl := "commit_id ++ \"\\n\" ++ commit_id.short() ++ \"\\n\" ++ description.first_line() ++ \"\\n\" ++ author.name() ++ \"\\n\" ++ author.timestamp().format(\"%Y-%m-%dT%H:%M:%S%:z\") ++ \"\\n---\\n\""
	revset := fmt.Sprintf("%s::%s ~ %s", jjCommitRevset(base), headRev, jjCommitRevset(base))
	out, err := JJCommandInDir(dir, "log", "-r", revset, "--no-graph", "-T", tpl)
	if err != nil {
		return nil, err
	}
	return parseSaplingCommitLog(out), nil
}

func (j *JJVCS) WorkingTreeFingerprint() string {
	out, err := JJCommandInDir("", "status")
	if err != nil {
		return ""
	}
	return out
}

// MetadataPaths returns nil: jj has no single small file that changes on
// every working-copy change, so the watcher relies on file stats and the
// periodic fingerprint.
func (j *JJVCS) MetadataPaths(_ string) []string { return nil }

func (j *JJVCS) UntrackedFiles(_ string) ([]FileChange, error) {
	return nil, nil
}

func (j *JJVCS) AllTrackedFiles(dir string) ([]string, error) {
	out, err := JJCommandInDir(dir, "file", "list")
	if err != nil {
		return nil, err
	}
	return SplitNonEmpty(out), nil
}

func (j *JJVCS) RemoteBranches(dir string) ([]string, error) {
	out, err := JJCommandInDir(dir, "bookmark", "list", "--all-remotes", "-T", "name ++ \"|\" ++ remote ++ \"\\n\"")
	if err != nil {
		return nil, nil //nolint:nilerr // remote bookmarks may not be configured
	}
	seen := map[string]bool{}
	var branches []string
	for _, line := range SplitNonEmpty(out) {
		parts := strings.SplitN(line, "|", 2)
		if len(parts) != 2 || parts[1] == "" || parts[1] == "git" {
			continue
		}
		if !seen[parts[0]] {
			seen[parts[0]] = true
			branches = append(branches, parts[0])
		}
	}
	return branches, nil
}

func (j *JJVCS) DiffNumstat(baseRef, dir string) (map[string]NumstatEntry, error) {
	if strings.TrimSpace(baseRef) == "" {
		return nil, nil
	}
	base, err := ResolveJJRevisionToCommitID(dir, baseRef)
	if err != nil {
		return nil, err
	}
	return jjNumstat(dir, jjCommitRevset(base), "@")
}

func (j *JJVCS) DiffNumstatBetweenSHAs(baseSHA, headSHA, dir string) (map[string]NumstatEntry, error) {
	if strings.TrimSpace(baseSHA) == "" || strings.TrimSpace(headSHA) == "" {
		return nil, fmt.Errorf("diff numstat between SHAs requires both base and head")
	}
	base, err := ResolveJJRevisionToCommitID(dir, baseSHA)
	if err != nil {
		return nil, err
	}
	head, err := ResolveJJRevisionToCommitID(dir, headSHA)
	if err != nil {
		return nil, err
	}
	return jjNumstat(dir, jjCommitRevset(base), jjCommitRevset(head))
}

// jj diff --stat scales its bars and truncates paths to fit the terminal.
// Request the path prefixes that gitDiffChunkPath expects even if disabled locally.
func jjNumstat(dir, from, to string) (map[string]NumstatEntry, error) {
	out, err := JJCommandInDir(dir, "diff", "--git", "--config", "diff.git.show-path-prefix=true",
		"--context", "0", "--from", from, "--to", to)
	if err != nil {
		return nil, err
	}
	return parseJJDiffStat(out), nil
}

func (j *JJVCS) UserName() string { return jjUserName() }

func (j *JJVCS) FileContentAtRef(path, ref, dir string) (string, error) {
	data, err := j.ReadFileAtSHA(ref, path, dir)
	if err != nil || data == nil {
		return "", err
	}
	return string(data), nil
}

func (j *JJVCS) ChangedFilesBetweenSHAs(baseSHA, headSHA, dir string) ([]FileChange, error) {
	base, err := ResolveJJRevisionToCommitID(dir, baseSHA)
	if err != nil {
		return nil, err
	}
	head, err := ResolveJJRevisionToCommitID(dir, headSHA)
	if err != nil {
		return nil, err
	}
	out, err := JJCommandInDir(dir, "diff", "--summary", "--from", jjCommitRevset(base), "--to", jjCommitRevset(head))
	if err != nil {
		return nil, err
	}
	return parseJJDiffSummary(out), nil
}

func (j *JJVCS) FileDiffBetweenSHAs(path, _ string, baseSHA, headSHA, dir string, ignoreWhitespace bool) ([]DiffHunk, error) {
	base, err := ResolveJJRevisionToCommitID(dir, baseSHA)
	if err != nil {
		return nil, err
	}
	head, err := ResolveJJRevisionToCommitID(dir, headSHA)
	if err != nil {
		return nil, err
	}
	args := append(jjDiffArgs(ignoreWhitespace), "--from", jjCommitRevset(base), "--to", jjCommitRevset(head), "--", jjFileset(path))
	out, err := JJCommandInDir(dir, args...)
	if err != nil {
		return nil, err
	}
	return ParseUnifiedDiff(out), nil
}

func (j *JJVCS) ReadFileAtSHA(sha, path, dir string) ([]byte, error) {
	rev, err := ResolveJJRevisionToCommitID(dir, sha)
	if err != nil {
		return nil, err
	}
	out, err := jjCommandBytesInDir(dir, "file", "show", "-r", jjCommitRevset(rev), "--", jjFileset(path))
	if err != nil {
		return nil, nil //nolint:nilerr // a missing path at a valid commit is not an error for callers
	}
	return out, nil
}

func (j *JJVCS) HasObject(sha, dir string) bool {
	_, err := ResolveJJRevisionToCommitID(dir, sha)
	return err == nil
}

func (j *JJVCS) FileStatusInRepo(path, baseRef, dir string) string {
	changes, err := j.ChangedFilesFromBaseInDir(baseRef, dir)
	if err != nil {
		return ""
	}
	for _, fc := range changes {
		if fc.Path == path {
			return fc.Status
		}
	}
	return ""
}

func (j *JJVCS) HasStagingArea() bool { return false }

func (j *JJVCS) SkipDirNames() []string { return []string{".jj", ".git"} }

func JJCommandInDir(dir string, args ...string) (string, error) {
	out, err := jjCommandBytesInDir(dir, args...)
	return string(out), err
}

func jjCommandInDirCtx(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := jjCommandBytesInDirCtx(ctx, dir, args...)
	return string(out), err
}

func jjCommandBytesInDir(dir string, args ...string) ([]byte, error) {
	return jjCommandBytesInDirCtx(context.Background(), dir, args...)
}

func jjCommandBytesInDirCtx(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmdArgs := append([]string{"--no-pager", "--color", "never"}, args...)
	cmd := exec.CommandContext(ctx, "jj", cmdArgs...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return stdout.Bytes(), fmt.Errorf("jj %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return stdout.Bytes(), fmt.Errorf("jj %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

func resolveJJDefaultBaseInDir(dir string) (name, sha string) {
	trunk, err := jjCommitIDForRevset(dir, jjTrunkRevset)
	if err == nil && trunk != "" && !isJJRootCommitID(trunk) {
		if branch := jjKnownDefaultNameForCommit(dir, trunk); branch != "" {
			return branch, trunk
		}
		return jjTrunkRevset, trunk
	}
	for _, candidate := range []string{"main", "master", "trunk"} {
		if sha, err := resolveJJBookmarkToCommitID(dir, candidate); err == nil && sha != "" && !isJJRootCommitID(sha) {
			return candidate, sha
		}
	}
	return "", ""
}

func jjKnownDefaultNameForCommit(dir, sha string) string {
	for _, candidate := range []string{"main", "master", "trunk"} {
		if refSHA, err := resolveJJBookmarkToCommitID(dir, candidate); err == nil && refSHA == sha {
			return candidate
		}
	}
	return ""
}

func resolveJJBookmarkToCommitID(dir, name string) (string, error) {
	for _, revset := range []string{
		fmt.Sprintf("remote_bookmarks(exact:%q, exact:%q)", name, "origin"),
		fmt.Sprintf("remote_bookmarks(exact:%q, exact:%q)", name, "upstream"),
		fmt.Sprintf("bookmarks(exact:%q)", name),
		fmt.Sprintf("remote_bookmarks(exact:%q, exact:%q)", name, "git"),
		fmt.Sprintf("remote_bookmarks(exact:%q)", name),
	} {
		sha, err := jjCommitIDForRevset(dir, revset)
		if err == nil && sha != "" {
			return sha, nil
		}
	}
	return "", fmt.Errorf("jj bookmark %q not found", name)
}

func ResolveJJRevisionToCommitID(dir, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return "", fmt.Errorf("empty JJ revision")
	}
	if isKnownJJCommitID(dir, ref) {
		return ref, nil
	}
	if looksLikeHexPrefix(ref) {
		if sha, err := jjCommitIDForRevset(dir, jjCommitRevset(ref)); err == nil && sha != "" {
			return sha, nil
		}
	}
	if isSimpleJJBookmarkName(ref) {
		if sha, err := resolveJJBookmarkToCommitID(dir, ref); err == nil {
			return sha, nil
		}
	}
	if sha, err := jjCommitIDForRevset(dir, ref); err == nil && sha != "" {
		return sha, nil
	}
	if sha, err := jjCommitIDForRevset(dir, jjCommitRevset(ref)); err == nil && sha != "" {
		return sha, nil
	}
	return "", fmt.Errorf("could not resolve JJ revision %q", ref)
}

func jjCommitIDForRevset(dir, revset string) (string, error) {
	out, err := JJCommandInDir(dir, "log", "-r", revset, "--no-graph", "-T", "commit_id ++ \"\\n\"")
	if err != nil {
		return "", err
	}
	ids := SplitNonEmpty(out)
	if len(ids) == 0 {
		return "", fmt.Errorf("JJ revset %q resolved to no commits", revset)
	}
	id := strings.TrimSpace(ids[0])
	rememberJJCommitID(dir, id)
	return id, nil
}

// jjKnownCommitIDs holds full commit ids that jj has printed, keyed by
// directory and id. Resolving one of them again always yields itself, so
// ResolveJJRevisionToCommitID returns it without running jj. Each jj command
// snapshots the working copy first, which costs most of a second on a large
// repo, and session start resolves the same base commit once per changed
// file. Only exact ids jj printed are recorded, never revsets such as @ or
// trunk() whose target can move.
var jjKnownCommitIDs sync.Map

func jjKnownCommitKey(dir, id string) string {
	if dir == "" {
		dir, _ = os.Getwd()
	}
	return filepath.Clean(dir) + "\x00" + id
}

func rememberJJCommitID(dir, id string) {
	if id == "" {
		return
	}
	jjKnownCommitIDs.Store(jjKnownCommitKey(dir, id), struct{}{})
}

func isKnownJJCommitID(dir, id string) bool {
	_, ok := jjKnownCommitIDs.Load(jjKnownCommitKey(dir, id))
	return ok
}

func JJMergeBase(dir, headRef, baseSHA string) (string, error) {
	head, err := ResolveJJRevisionToCommitID(dir, headRef)
	if err != nil {
		return "", err
	}
	revset := fmt.Sprintf("heads(ancestors(%s) & ancestors(%s))", jjCommitRevset(head), jjCommitRevset(baseSHA))
	return jjCommitIDForRevset(dir, revset)
}

func JJTopicChainRevset(dir string, maxDepth int) string {
	limit := ""
	if maxDepth > 0 {
		limit = fmt.Sprintf(", %d", maxDepth)
	}
	baseName, baseSHA := resolveJJDefaultBaseInDir(dir)
	if baseName != "" && baseSHA != "" && !isJJRootCommitID(baseSHA) {
		return fmt.Sprintf("ancestors(@%s) ~ ancestors(%s)", limit, jjCommitRevset(baseSHA))
	}
	return fmt.Sprintf("ancestors(@%s) ~ root()", limit)
}

func JJCommitSubject(dir, sha string) string {
	rev, err := ResolveJJRevisionToCommitID(dir, sha)
	if err != nil {
		return ""
	}
	out, err := JJCommandInDir(dir, "log", "-r", jjCommitRevset(rev), "--no-graph", "-T", "description.first_line()")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func jjCommitRevset(sha string) string {
	return fmt.Sprintf("commit_id(%q)", strings.TrimSpace(sha))
}

// jjFileset wraps a path in jj's file: pattern. jj parses path arguments as
// fileset expressions even after "--", so a bare path containing an operator
// character either fails to parse ("(") or silently matches nothing ("["),
// and the file renders as unchanged (issue #858). Next.js route groups and
// dynamic segments hit this on every path. file: keeps the cwd-relative
// resolution a bare path already had.
func jjFileset(path string) string {
	return fmt.Sprintf("file:%q", path)
}

func isJJRootCommitID(sha string) bool {
	return strings.TrimSpace(sha) == jjRootCommitID
}

func looksLikeHexPrefix(s string) bool {
	if len(s) < 4 {
		return false
	}
	for _, r := range s {
		if (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F') {
			continue
		}
		return false
	}
	return true
}

func isSimpleJJBookmarkName(s string) bool {
	if s == "" || strings.Contains(s, "@") {
		return false
	}
	return !strings.ContainsAny(s, " ()|&~:")
}

// jjUserName returns the JJ-configured user name, or empty on error.
func jjUserName() string {
	out, err := JJCommandInDir("", "config", "get", "user.name")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func hasJJDirAt(repoRoot string) bool {
	info, err := os.Stat(filepath.Join(repoRoot, ".jj"))
	return err == nil && info.IsDir()
}
