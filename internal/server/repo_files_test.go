package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/session"
	"github.com/tomasz-tomczyk/crit/internal/vcs"
)

func initServerBrowseRepo(t *testing.T) (string, *session.Session, *Server) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, out)
		}
	}
	run("init", "-b", "main")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "caller.go"), []byte("package pkg\n\nfunc Call() {\n\tprintln(\"hi\")\n}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "changed.go"), []byte("package main\n\nfunc old() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "logo.bin"), []byte{0x00, 0x01, 0x02, 0x03}, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "big.txt"), bytes.Repeat([]byte("x"), int(session.MaxRepoFileBytes)+64), 0o644); err != nil {
		t.Fatal(err)
	}
	run("add", "pkg/caller.go", "changed.go", "logo.bin", "big.txt")
	run("commit", "-m", "initial")

	run("checkout", "-b", "feat/browse")
	if err := os.WriteFile(filepath.Join(dir, "changed.go"), []byte("package main\n\nfunc updated() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Untracked secret file — must NOT appear in /api/repo/files or be served by /api/repo/file.
	if err := os.WriteFile(filepath.Join(dir, ".env"), []byte("SECRET=123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Escaping symlink
	outside := t.TempDir()
	outsideFile := filepath.Join(outside, "escape.txt")
	if err := os.WriteFile(outsideFile, []byte("escaped\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideFile, filepath.Join(dir, "badlink.txt")); err != nil {
		t.Fatal(err)
	}

	reviewPath := filepath.Join(t.TempDir(), "review")
	sess := &session.Session{
		Mode:           "git",
		RepoRoot:       dir,
		BaseRef:        "main",
		Branch:         "feat/browse",
		VCS:            &vcs.GitVCS{},
		ReviewFilePath: reviewPath,
		Files: []*session.FileEntry{
			{
				Path:     "changed.go",
				AbsPath:  filepath.Join(dir, "changed.go"),
				Status:   "modified",
				FileType: "code",
				Content:  "package main\n\nfunc updated() {}\n",
			},
		},
	}
	srv, err := NewServer(sess, frontendFS, "", false, "", "reviewer", "dev", 0, "")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return dir, sess, srv
}

func TestHandleRepoFiles_ListsTrackedOnly(t *testing.T) {
	_, _, srv := initServerBrowseRepo(t)

	// Method guard
	req := httptest.NewRequest(http.MethodPost, "/api/repo/files", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/repo/files status = %d, want 405", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/api/repo/files", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/repo/files status = %d, body=%s", rec.Code, rec.Body.String())
	}

	var resp struct {
		Available bool     `json:"available"`
		Files     []string `json:"files"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if !resp.Available {
		t.Fatal("expected available=true in git mode")
	}

	got := make(map[string]bool)
	for _, f := range resp.Files {
		got[f] = true
	}
	if !got["pkg/caller.go"] || !got["changed.go"] {
		t.Errorf("expected tracked files in response, got %v", resp.Files)
	}
	if got[".env"] {
		t.Errorf("untracked .env must not be listed in /api/repo/files: %v", resp.Files)
	}
}

func TestHandleRepoFile_ReadAndGuards(t *testing.T) {
	_, _, srv := initServerBrowseRepo(t)

	// 1. Valid unchanged tracked file
	req := httptest.NewRequest(http.MethodGet, "/api/repo/file?path=pkg/caller.go", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /api/repo/file(pkg/caller.go) = %d: %s", rec.Code, rec.Body.String())
	}
	var okResp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &okResp); err != nil {
		t.Fatal(err)
	}
	if okResp["status"] != "unchanged" {
		t.Errorf("status = %v, want unchanged", okResp["status"])
	}
	if !strings.Contains(okResp["content"].(string), "func Call()") {
		t.Errorf("unexpected content: %v", okResp["content"])
	}

	// 2. Binary file guarded
	req = httptest.NewRequest(http.MethodGet, "/api/repo/file?path=logo.bin", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("binary file status = %d", rec.Code)
	}
	var binResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &binResp)
	if binResp["binary"] != true || binResp["content"] != "" {
		t.Errorf("expected binary=true & empty content, got %+v", binResp)
	}

	// 3. Oversized file guarded
	req = httptest.NewRequest(http.MethodGet, "/api/repo/file?path=big.txt", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("oversized file status = %d", rec.Code)
	}
	var bigResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &bigResp)
	if bigResp["too_large"] != true || bigResp["content"] != "" {
		t.Errorf("expected too_large=true & empty content, got %+v", bigResp)
	}

	// 4. Path traversal rejected (400)
	for _, bad := range []string{"../escape.txt", "pkg/../../etc/passwd", "/etc/passwd", ".git/config", "badlink.txt"} {
		req = httptest.NewRequest(http.MethodGet, "/api/repo/file?path="+bad, nil)
		rec = httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("GET /api/repo/file?path=%s status = %d, want 400", bad, rec.Code)
		}
	}

	// 5. Untracked file rejected (404)
	req = httptest.NewRequest(http.MethodGet, "/api/repo/file?path=.env", nil)
	rec = httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Errorf("GET /api/repo/file?path=.env status = %d, want 404", rec.Code)
	}
}

func TestUnchangedFileComment_ShowsInFinishOutput(t *testing.T) {
	_, sess, srv := initServerBrowseRepo(t)

	body := `{"start_line":3,"end_line":4,"body":"Update Call() to use updated()"}`
	req := httptest.NewRequest(http.MethodPost, "/api/file/comments?path=pkg/caller.go", strings.NewReader(body))
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("POST comment on unchanged file = %d: %s", rec.Code, rec.Body.String())
	}
	sess.WriteFiles()

	// Finish prompt context must include pkg/caller.go with exact line range.
	ctx := srv.buildPromptContext(sess, finishDecision{State: "changes_requested"}, nil)
	if ctx.UnresolvedCount != 1 {
		t.Errorf("UnresolvedCount = %d, want 1", ctx.UnresolvedCount)
	}
	foundFile := false
	for _, p := range ctx.FilesWithComments {
		if p == "pkg/caller.go" {
			foundFile = true
		}
	}
	if !foundFile {
		t.Errorf("FilesWithComments = %v, want pkg/caller.go", ctx.FilesWithComments)
	}
	if !strings.Contains(ctx.CommentsUnresolvedJSON, `"pkg/caller.go"`) ||
		!strings.Contains(ctx.CommentsUnresolvedJSON, `"start_line":3`) ||
		!strings.Contains(ctx.CommentsUnresolvedJSON, `"end_line":4`) {
		t.Errorf("CommentsUnresolvedJSON missing exact path/line anchor: %s", ctx.CommentsUnresolvedJSON)
	}
}
