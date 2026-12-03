package server

import (
	"encoding/json"
	"net/http/httptest"
	"path/filepath"
	"testing"
)

// TestSessionInfo_RepoName: /api/session reports the base name of the
// repository root so the page can show it in the header and tab title.
func TestSessionInfo_RepoName(t *testing.T) {
	cases := []struct {
		name string
		mode string
		root string
		want string
	}{
		{"git mode", "git", filepath.Join(t.TempDir(), "my-repo"), "my-repo"},
		{"files mode", "files", filepath.Join(t.TempDir(), "notes"), "notes"},
		{"plan mode has none", "plan", filepath.Join(t.TempDir(), "plan-slug"), ""},
		{"no root", "git", "", ""},
		{"filesystem root", "files", string(filepath.Separator), ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, sess := newTestServer(t)
			sess.Mode = tc.mode
			sess.RepoRoot = tc.root
			s.StoreSessionForTest(sess)

			req := httptest.NewRequest("GET", "/api/session", nil)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != 200 {
				t.Fatalf("status = %d", w.Code)
			}
			var body map[string]any
			if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			got, present := body["repo_name"]
			if tc.want == "" {
				if present {
					t.Errorf("repo_name = %v, want it omitted", got)
				}
				return
			}
			if got != tc.want {
				t.Errorf("repo_name = %v, want %q", got, tc.want)
			}
		})
	}
}
