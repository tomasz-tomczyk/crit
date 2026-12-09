package session

import (
	"errors"
	"os"
	"testing"
)

func TestAddCommentWithFileHash(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		side    string
		hash    string
		wantErr error
	}{
		{name: "no hash", path: "plan.md"},
		{name: "matching hash", path: "plan.md", hash: "sha256:test1"},
		{name: "stale hash", path: "plan.md", hash: "sha256:old", wantErr: ErrCommentFileChanged},
		{name: "stale hash on the old side", path: "plan.md", side: "old", hash: "sha256:old"},
		{name: "file not in session", path: "missing.md", hash: "sha256:test1", wantErr: os.ErrNotExist},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := newTestSession(t)
			_, err := s.AddCommentWithFileHash(tt.path, 1, 1, tt.side, "body", "", "", "", tt.hash)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if f := s.fileByPathLocked("plan.md"); tt.path == "plan.md" {
				if got, want := len(f.Comments), map[bool]int{true: 1, false: 0}[tt.wantErr == nil]; got != want {
					t.Errorf("comments = %d, want %d", got, want)
				}
			}
		})
	}
}
