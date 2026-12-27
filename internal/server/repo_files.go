package server

import (
	"errors"
	"net/http"
	"os"
	"sort"

	"github.com/tomasz-tomczyk/crit/internal/session"
)

// handleRepoFiles lists all tracked repository files (via `git ls-files` from
// repo root) so reviewers in git/VCS mode can browse and comment on unchanged
// files outside the diff. Read-only (GET only).
//
// GET /api/repo/files
func (s *Server) handleRepoFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sess := s.session.Load()
	paths, available, err := sess.ListRepoTrackedFiles()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !available {
		writeJSON(w, map[string]any{
			"available": false,
			"files":     []string{},
		})
		return
	}

	paths = filterPathsIgnored(paths, sess.IgnorePatterns)

	// Merge any live session files (e.g. untracked new files in the diff) so
	// switching to "All files" never hides files visible in "Changed".
	seen := make(map[string]struct{}, len(paths))
	clean := make([]string, 0, len(paths))
	for _, p := range paths {
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		clean = append(clean, p)
	}
	sess.RLock()
	for _, f := range sess.Files {
		if f.Orphaned || f.Status == "deleted" || f.Status == "removed" {
			continue
		}
		if _, dup := seen[f.Path]; !dup {
			seen[f.Path] = struct{}{}
			clean = append(clean, f.Path)
		}
	}
	sess.RUnlock()

	sort.Strings(clean)
	writeJSON(w, map[string]any{
		"available": true,
		"files":     clean,
	})
}

// handleRepoFile serves a single tracked repository file for read-only viewing
// with strict path validation (no traversal, no symlinks escaping repo root)
// and binary/oversized file guards.
//
// GET /api/repo/file?path=internal/server/server.go
func (s *Server) handleRepoFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "path query parameter required", http.StatusBadRequest)
		return
	}

	sess := s.session.Load()
	if sess.Mode != "git" || sess.RepoRoot == "" {
		http.Error(w, "Repository browsing is only available in VCS mode", http.StatusBadRequest)
		return
	}

	snapshot, err := sess.GetRepoFileSnapshot(path)
	if err != nil {
		switch {
		case errors.Is(err, session.ErrInvalidRepoPath),
			errors.Is(err, session.ErrSymlinkEscape),
			errors.Is(err, session.ErrNotRegularFile):
			http.Error(w, "Invalid path", http.StatusBadRequest)
		case errors.Is(err, session.ErrNotTracked), os.IsNotExist(err):
			http.Error(w, "File not found", http.StatusNotFound)
		default:
			http.Error(w, "Failed to read file", http.StatusInternalServerError)
		}
		return
	}

	writeJSON(w, snapshot)
}
