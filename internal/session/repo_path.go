package session

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

// MaxRepoFileBytes is the maximum file size served inline by the read-only
// repo file viewer (1 MiB). Larger files return a structured too_large
// response so the UI can show a clear notice without blocking the browser.
const MaxRepoFileBytes int64 = 1 << 20

const binaryCheckLen = 8000

var (
	// ErrInvalidRepoPath indicates a path traversal, absolute path, NUL byte,
	// or .git metadata path attempt.
	ErrInvalidRepoPath = errors.New("invalid repository path")
	// ErrSymlinkEscape indicates a symlink whose target resolves outside the
	// repository root.
	ErrSymlinkEscape = errors.New("path escapes repository root")
	// ErrNotRegularFile indicates the target is a directory or special file.
	ErrNotRegularFile = errors.New("path is not a regular file")
)

func isVCSMetadataPath(slashRel string) bool {
	return slashRel == ".git" || strings.HasPrefix(slashRel, ".git/") ||
		slashRel == ".jj" || strings.HasPrefix(slashRel, ".jj/") ||
		slashRel == ".sl" || strings.HasPrefix(slashRel, ".sl/")
}

// ValidateRepoPath validates that relPath is a clean, repo-relative path that
// resolves (after symlink resolution) to a regular file strictly inside
// repoRoot, and does not point into VCS metadata directories (.git, .jj, .sl).
//
// Returns the symlink-resolved absolute path and the normalized slash-separated
// relative path.
func ValidateRepoPath(repoRoot, relPath string) (resolvedAbs string, cleanRel string, err error) {
	if repoRoot == "" || relPath == "" {
		return "", "", ErrInvalidRepoPath
	}
	if strings.ContainsRune(relPath, '\x00') {
		return "", "", ErrInvalidRepoPath
	}
	// Reject absolute paths (POSIX and Windows-style) and backslashes that
	// could hide traversal segments.
	if filepath.IsAbs(relPath) || strings.HasPrefix(relPath, "/") || strings.HasPrefix(relPath, "\\") {
		return "", "", ErrInvalidRepoPath
	}

	slash := filepath.ToSlash(relPath)
	for _, seg := range strings.Split(slash, "/") {
		if seg == ".." {
			return "", "", ErrInvalidRepoPath
		}
	}

	cleaned := filepath.ToSlash(filepath.Clean(filepath.FromSlash(slash)))
	if cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return "", "", ErrInvalidRepoPath
	}
	if isVCSMetadataPath(cleaned) {
		return "", "", ErrInvalidRepoPath
	}

	resolvedRoot, err := filepath.EvalSymlinks(repoRoot)
	if err != nil {
		return "", "", fmt.Errorf("resolving repo root: %w", err)
	}
	resolvedRoot = filepath.Clean(resolvedRoot)

	joined := filepath.Join(resolvedRoot, filepath.FromSlash(cleaned))
	rootPrefix := resolvedRoot + string(filepath.Separator)
	if !strings.HasPrefix(joined, rootPrefix) {
		return "", "", ErrInvalidRepoPath
	}

	resolved, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", "", err
	}
	resolved = filepath.Clean(resolved)
	if !strings.HasPrefix(resolved, rootPrefix) {
		return "", "", ErrSymlinkEscape
	}
	resolvedRel := filepath.ToSlash(strings.TrimPrefix(resolved, rootPrefix))
	if isVCSMetadataPath(resolvedRel) {
		return "", "", ErrInvalidRepoPath
	}

	info, err := os.Stat(resolved)
	if err != nil {
		return "", "", err
	}
	if !info.Mode().IsRegular() {
		return "", "", ErrNotRegularFile
	}

	return resolved, cleaned, nil
}

// RepoFileResult holds the safe read result of a tracked repository file.
type RepoFileResult struct {
	Path     string
	Content  string
	FileHash string
	Size     int64
	Binary   bool
	TooLarge bool
}

// IsBinaryContent reports whether data looks like binary content using Git's
// standard heuristic: presence of a NUL byte in the first 8000 bytes.
func IsBinaryContent(data []byte) bool {
	if len(data) > binaryCheckLen {
		data = data[:binaryCheckLen]
	}
	return bytes.IndexByte(data, 0) >= 0
}

// ReadRepoFile validates relPath inside repoRoot and reads its content safely,
// guarding against oversized files (> maxBytes) and binary files.
func ReadRepoFile(repoRoot, relPath string, maxBytes int64) (RepoFileResult, error) {
	resolved, cleanRel, err := ValidateRepoPath(repoRoot, relPath)
	if err != nil {
		return RepoFileResult{}, err
	}
	return readValidatedRepoFile(resolved, cleanRel, maxBytes)
}

func readValidatedRepoFile(resolved, cleanRel string, maxBytes int64) (RepoFileResult, error) {

	info, err := os.Stat(resolved)
	if err != nil {
		return RepoFileResult{}, err
	}
	size := info.Size()
	if maxBytes > 0 && size > maxBytes {
		return RepoFileResult{
			Path:     cleanRel,
			Size:     size,
			TooLarge: true,
		}, nil
	}

	f, err := os.Open(resolved)
	if err != nil {
		return RepoFileResult{}, err
	}
	defer f.Close()

	var data []byte
	if maxBytes > 0 {
		// Read up to maxBytes+1 to detect concurrent growth past the limit.
		limited, rerr := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if rerr != nil {
			return RepoFileResult{}, rerr
		}
		if int64(len(limited)) > maxBytes {
			return RepoFileResult{
				Path:     cleanRel,
				Size:     int64(len(limited)),
				TooLarge: true,
			}, nil
		}
		data = limited
	} else {
		data, err = io.ReadAll(f)
		if err != nil {
			return RepoFileResult{}, err
		}
	}

	if IsBinaryContent(data) {
		return RepoFileResult{
			Path:   cleanRel,
			Size:   int64(len(data)),
			Binary: true,
		}, nil
	}

	return RepoFileResult{
		Path:     cleanRel,
		Content:  string(data),
		FileHash: fileHash(data),
		Size:     int64(len(data)),
	}, nil
}

// ErrNotTracked indicates a requested file is not tracked by the repository VCS.
var ErrNotTracked = errors.New("file is not tracked in repository")

// ListRepoTrackedFiles returns tracked repository files relative to RepoRoot
// (via `git ls-files -z` for git repos, or VCS.AllTrackedFiles for other VCS
// backends). Returns (nil, false, nil) when the session is not backed by a VCS
// repository.
func (s *Session) ListRepoTrackedFiles() ([]string, bool, error) {
	s.mu.RLock()
	repoRoot := s.RepoRoot
	v := s.VCS
	mode := s.Mode
	remoteFiles := s.RemoteFiles
	s.mu.RUnlock()

	if mode != "git" || repoRoot == "" || v == nil || remoteFiles {
		return nil, false, nil
	}

	var (
		paths []string
		err   error
	)
	if v.Name() == "git" {
		paths, err = vcs.TrackedFiles(repoRoot)
	} else {
		paths, err = v.AllTrackedFiles(repoRoot)
	}
	if err != nil {
		return nil, true, err
	}
	return paths, true, nil
}

// GetRepoFileSnapshot reads a tracked repository file for read-only viewing,
// enforcing strict path safety, tracked-file verification, and binary/size guards.
func (s *Session) GetRepoFileSnapshot(relPath string) (map[string]any, error) {
	s.mu.RLock()
	repoRoot := s.RepoRoot
	v := s.VCS
	langs := s.languages
	remoteFiles := s.RemoteFiles
	existing := s.fileByPathLocked(relPath)
	existingStatus := ""
	if existing != nil {
		existingStatus = existing.Status
	}
	s.mu.RUnlock()

	if repoRoot == "" || remoteFiles {
		return nil, ErrInvalidRepoPath
	}

	// Validate path safety before reading anything.
	resolved, cleanRel, err := ValidateRepoPath(repoRoot, relPath)
	if err != nil {
		return nil, err
	}

	// Re-check session membership under the cleaned path.
	if existing == nil && cleanRel != relPath {
		s.mu.RLock()
		if f := s.fileByPathLocked(cleanRel); f != nil {
			existing = f
			existingStatus = f.Status
		}
		s.mu.RUnlock()
	}

	// Enforce tracked-only access for files not already in the session diff.
	if existing == nil && v != nil {
		if v.Name() == "git" {
			if !vcs.IsTrackedFile(cleanRel, repoRoot) {
				return nil, ErrNotTracked
			}
		} else {
			tracked, terr := v.AllTrackedFiles(repoRoot)
			if terr != nil {
				return nil, terr
			}
			found := false
			for _, p := range tracked {
				if p == cleanRel {
					found = true
					break
				}
			}
			if !found {
				return nil, ErrNotTracked
			}
		}
	}

	res, err := readValidatedRepoFile(resolved, cleanRel, MaxRepoFileBytes)
	if err != nil {
		return nil, err
	}

	status := existingStatus
	if status == "" {
		status = "unchanged"
	}

	return map[string]any{
		"path":      res.Path,
		"status":    status,
		"file_type": detectFileType(langs, res.Path),
		"lang":      langs.Lang(res.Path),
		"content":   res.Content,
		"file_hash": res.FileHash,
		"size":      res.Size,
		"binary":    res.Binary,
		"too_large": res.TooLarge,
		"max_size":  MaxRepoFileBytes,
	}, nil
}
