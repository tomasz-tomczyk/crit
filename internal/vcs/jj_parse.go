package vcs

import (
	"path/filepath"
	"strings"
)

// jjSummaryStatusMap maps `jj diff --summary` status letters to crit status strings.
var jjSummaryStatusMap = map[byte]string{
	'M': "modified",
	'A': "added",
	'C': "added", // a copy adds the new file; jj lists a changed source as its own M line
	'D': "deleted",
	'R': "renamed",
}

// parseJJDiffSummary parses `jj diff --summary` output into crit file changes.
// Renames keep the new path so the review attaches comments to the current file.
func parseJJDiffSummary(output string) []FileChange {
	trimmed := strings.TrimSpace(output)
	if trimmed == "" {
		return nil
	}

	var changes []FileChange
	for _, line := range strings.Split(trimmed, "\n") {
		line = strings.TrimRight(line, "\r")
		if len(line) < 3 || line[1] != ' ' {
			continue
		}
		status, ok := jjSummaryStatusMap[line[0]]
		if !ok {
			continue
		}
		path := line[2:]
		var oldPath string
		if status == "renamed" {
			oldPath, path = parseJJRenamePaths(path)
		} else if line[0] == 'C' {
			_, path = parseJJRenamePaths(path)
		}
		if path == "" {
			continue
		}
		changes = append(changes, FileChange{Path: path, OldPath: oldPath, Status: status})
	}
	return changes
}

// parseJJRenamePaths extracts old and new paths from JJ's compact rename syntax.
// Examples: `{old.txt => new.txt}` -> `old.txt`, `new.txt`;
// `src/{old.go => new.go}` -> `src/old.go`, `src/new.go`.
func parseJJRenamePaths(path string) (oldPath, newPath string) {
	path = strings.TrimSpace(path)
	idx := strings.LastIndex(path, " => ")
	if idx < 0 {
		return "", strings.Trim(path, "{}")
	}

	leftBrace := strings.LastIndex(path[:idx], "{")
	rightRel := strings.Index(path[idx+4:], "}")
	if leftBrace >= 0 && rightRel >= 0 {
		rightBrace := idx + 4 + rightRel
		oldPart := path[leftBrace+1 : idx]
		newPath = path[:leftBrace] + path[idx+4:rightBrace] + path[rightBrace+1:]
		oldPath = path[:leftBrace] + oldPart + path[rightBrace+1:]
		return oldPath, newPath
	}
	oldPath = strings.Trim(strings.TrimSpace(path[:idx]), "{}")
	newPath = strings.Trim(strings.TrimSpace(path[idx+4:]), "{}")
	return oldPath, newPath
}

// parseJJDiffStat counts changes after the first hunk header, skipping the
// ---/+++ file headers without allocating a DiffLine for every changed line.
func parseJJDiffStat(out string) map[string]NumstatEntry {
	stats := make(map[string]NumstatEntry)
	for chunk := range strings.SplitSeq(out, "\ndiff --git ") {
		header, body, _ := strings.Cut(chunk, "\n@@ ")
		path := gitDiffChunkPath(strings.Split(header, "\n"))
		if path == "" {
			continue
		}
		// A path can be a substring of the entire diff. Keep only its bytes.
		stats[filepath.FromSlash(strings.Clone(path))] = NumstatEntry{
			Additions: strings.Count(body, "\n+"),
			Deletions: strings.Count(body, "\n-"),
		}
	}
	return stats
}
