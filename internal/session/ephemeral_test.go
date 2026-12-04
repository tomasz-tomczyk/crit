package session

import (
	"os"
	"path/filepath"
	"testing"
)

// An ephemeral session must not read or write review state, even when it has
// a review path (#1263).
func TestEphemeralSessionSkipsReviewState(t *testing.T) {
	dir := t.TempDir()
	planPath := filepath.Join(dir, "plan.md")
	if err := os.WriteFile(planPath, []byte("# Plan\n\nstep one\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := NewSessionFromFiles([]string{planPath}, nil)
	if err != nil {
		t.Fatalf("NewSessionFromFiles: %v", err)
	}
	identity := filepath.Join(dir, ".crit")
	s.ReviewFilePath = identity
	s.Ephemeral = true

	if got := s.CritJSONPath(); got != "" {
		t.Fatalf("CritJSONPath() = %q, want \"\"", got)
	}
	s.captureBaselineAndPersist()
	s.LoadCritJSON()
	if _, err := os.Stat(identity); !os.IsNotExist(err) {
		t.Fatalf("ephemeral session created %s (stat err: %v)", identity, err)
	}
}
