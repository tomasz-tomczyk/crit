package preview

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestRemapPreviewCommentFiles checks the re-keying primitive: per-file preview
// comments move to the crawl entry key, review-level comments are untouched.
func TestRemapPreviewCommentFiles(t *testing.T) {
	comments := []shareComment{
		{File: "sub/dir/index.html", Body: "line comment", StartLine: 3},
		{File: "", Scope: "review", Body: "review-level"},
	}
	remapPreviewCommentFiles(comments, "docs/checkout.html")

	if comments[0].File != "docs/checkout.html" {
		t.Errorf("per-file comment File = %q, want %q", comments[0].File, "docs/checkout.html")
	}
	if comments[1].File != "" {
		t.Errorf("review-level comment File = %q, want empty (untouched)", comments[1].File)
	}
}

// TestShareReviewFiles_PreviewRemapsComments is the direct-transport regression
// for the "preview share drops my comments" bug: comments are stored under the
// session's previewed-file path, but the crawled payload keys the HTML by its
// entry path (the first crawled file). shareReviewFiles must re-key them so
// crit-web attaches them to the entry. Before the fix the payload carried zero comments.
func TestShareReviewFiles_PreviewRemapsComments(t *testing.T) {
	dir := t.TempDir()
	review := filepath.Join(dir, "review.json")
	cj := CritJSON{
		ReviewRound: 1,
		Files: map[string]CritJSONFile{
			"sub/index.html": {Comments: []Comment{
				{ID: "c1", StartLine: 2, EndLine: 2, Body: "unresolved here", Author: "Alice", Scope: "line"},
				// Resolved comments are dropped at load (before the re-key); this
				// guards the filter-then-remap ordering so a future refactor can't
				// leak a resolved comment into the shared payload.
				{ID: "c2", StartLine: 4, EndLine: 4, Body: "resolved", Author: "Alice", Scope: "line", Resolved: true},
			}},
		},
	}
	if err := saveCritJSON(review, cj); err != nil {
		t.Fatalf("saveCritJSON: %v", err)
	}

	var captured []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var err error
		captured, err = io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
			http.Error(w, "read body", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		if _, err := w.Write([]byte(`{"url":"http://stub/r/x","delete_token":"tok"}`)); err != nil {
			t.Errorf("write response: %v", err)
		}
	}))
	defer srv.Close()

	// files = crawled snapshot (entry keyed "docs/checkout.html"); the
	// comment-source path is the session path "sub/index.html";
	// reviewType=preview triggers the re-key onto the entry.
	const entryPath = "docs/checkout.html"
	files := []shareFile{{Path: entryPath, Content: "<html></html>"}, {Path: "docs/style.css", Content: "body{}"}}
	if _, err := shareReviewFiles(review, files, []string{"sub/index.html"}, srv.URL, "", "Alice", "", "", "preview", ""); err != nil {
		t.Fatalf("shareReviewFiles: %v", err)
	}

	var payload map[string]any
	if err := json.Unmarshal(captured, &payload); err != nil {
		t.Fatalf("decode payload: %v\nbody=%q", err, string(captured))
	}
	comments, _ := payload["comments"].([]any)
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment in payload, got %d\nbody=%s", len(comments), captured)
	}
	if got := comments[0].(map[string]any)["file"]; got != entryPath {
		t.Errorf("shared comment file = %v, want %q", got, entryPath)
	}
}

// TestHandlePreviewPayload_IncludesRemappedComments is the proxy-transport
// counterpart: the relay payload builder previously passed nil comments, so
// sharing via popup uploaded no comments at all. It must now carry the
// previewed file's comments, re-keyed to the crawl entry.
func TestHandlePreviewPayload_IncludesRemappedComments(t *testing.T) {
	dir := t.TempDir()
	review := filepath.Join(dir, "review.json")
	origin, err := filepath.Abs(filepath.Join("..", "..", "test", "fixtures", "preview", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	// The session root is the repo root, so the entry path is the fixture's
	// repo-relative path — used for the crawled HTML, the comment re-key and
	// the cli_args title alike.
	const entryPath = "test/fixtures/preview/index.html"
	// DOM pins are stored under the iframe pathname (/preview-content) in a
	// separate "live-route" FileEntry — NOT the previewed HTML's path. This
	// mirrors how the live composer persists preview comments (AddLivePin), and
	// is exactly the case the previous paths[0]-only code missed.
	cj := CritJSON{
		ReviewRound: 1,
		Files: map[string]CritJSONFile{
			"/preview-content": {Comments: []Comment{
				{ID: "c1", StartLine: 0, EndLine: 0, Body: "pin on the page", Author: "Alice",
					DOMAnchor: &DOMAnchor{Pathname: "/preview-content", CSSSelector: "body > h1"}},
			}},
		},
	}
	if err := saveCritJSON(review, cj); err != nil {
		t.Fatalf("saveCritJSON: %v", err)
	}

	sess := previewSessionWithPin(t, origin, review)
	s, err := NewServer(sess, frontendFS, "", false, "", "Alice", "test", 0, "")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.SetSession(sess)

	req := httptest.NewRequest(http.MethodGet, "/api/share/preview-payload", nil)
	rec := httptest.NewRecorder()
	s.HandlePreviewPayloadForTest(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	comments, _ := payload["comments"].([]any)
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment, got %d\nbody=%s", len(comments), rec.Body.String())
	}
	if got := comments[0].(map[string]any)["file"]; got != entryPath {
		t.Errorf("comment file = %v, want %q", got, entryPath)
	}
	cliArgs, _ := payload["cli_args"].([]any)
	if len(cliArgs) != 2 || cliArgs[0] != "preview" || cliArgs[1] != entryPath {
		t.Errorf("cli_args = %v, want [preview %s]", cliArgs, entryPath)
	}
	files, _ := payload["files"].([]any)
	if len(files) == 0 || files[0].(map[string]any)["path"] != entryPath {
		t.Errorf("files = %v, want entry HTML at %q", files, entryPath)
	}
	for _, f := range files[1:] {
		p, _ := f.(map[string]any)["path"].(string)
		if filepath.ToSlash(filepath.Dir(p)) != "test/fixtures/preview" && !strings.HasPrefix(p, "test/fixtures/preview/") {
			t.Errorf("asset %q not keyed under the entry's directory", p)
		}
	}
}

// previewSessionWithPin builds a preview Session with two FileEntries: the
// previewed HTML ("code") and a live-route entry holding DOM pins, matching how
// a real preview session looks after the user adds a comment (AddLivePin
// auto-creates the live-route entry keyed by the iframe pathname).
func previewSessionWithPin(t *testing.T, origin, review string) *Session {
	t.Helper()
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	sessPath, err := filepath.Rel(repoRoot, origin)
	if err != nil {
		t.Fatal(err)
	}
	s := &Session{
		Mode:           "files",
		ReviewType:     "preview",
		RepoRoot:       repoRoot,
		Origin:         origin,
		CLIArgs:        []string{"preview", origin, "ignored-extra"},
		ReviewFilePath: review,
		ReviewRound:    1,
		Files: []*FileEntry{
			{Path: sessPath, AbsPath: origin, FileType: "code", Content: "<html></html>"},
			{Path: "/preview-content", FileType: "live-route", Status: "added"},
		},
	}
	s.InitTestChannels()
	return s
}

// TestHandleUpsertPayload_PreviewIncludesPins is the re-share regression for
// "no files in session" + dropped comments: the upsert builder used
// LoadShareFilesFromDisk (empty for a preview session, whose FileEntry has no
// AbsPath) and never re-keyed pins. It must crawl the preview and include the
// DOM pins, re-keyed to the crawl entry.
func TestHandleUpsertPayload_PreviewIncludesPins(t *testing.T) {
	dir := t.TempDir()
	review := filepath.Join(dir, "review.json")
	origin, err := filepath.Abs(filepath.Join("..", "..", "test", "fixtures", "preview", "index.html"))
	if err != nil {
		t.Fatal(err)
	}
	cj := CritJSON{
		ReviewRound: 2,
		ShareURL:    "https://crit.example.com/r/tok",
		DeleteToken: "dtok",
		Files: map[string]CritJSONFile{
			"/preview-content": {Comments: []Comment{
				{ID: "c1", StartLine: 0, EndLine: 0, Body: "pin", Author: "Alice",
					DOMAnchor: &DOMAnchor{Pathname: "/preview-content", CSSSelector: "body"}},
			}},
		},
	}
	if err := saveCritJSON(review, cj); err != nil {
		t.Fatalf("saveCritJSON: %v", err)
	}

	sess := previewSessionWithPin(t, origin, review)
	sess.SetSharedURLAndToken("https://crit.example.com/r/tok", "dtok")
	s, err := NewServer(sess, frontendFS, "", false, "", "Alice", "test", 0, "")
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	s.SetSession(sess)

	req := httptest.NewRequest(http.MethodGet, "/api/share/upsert-payload", nil)
	rec := httptest.NewRecorder()
	s.HandleUpsertPayloadForTest(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (want 200; 'no files in session' is the bug), body = %s", rec.Code, rec.Body.String())
	}

	var payload map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if files, _ := payload["files"].([]any); len(files) == 0 {
		t.Fatalf("upsert payload has no files — the 'no files in session' bug\nbody=%s", rec.Body.String())
	}
	comments, _ := payload["comments"].([]any)
	if len(comments) != 1 {
		t.Fatalf("expected 1 comment, got %d\nbody=%s", len(comments), rec.Body.String())
	}
	if got := comments[0].(map[string]any)["file"]; got != "test/fixtures/preview/index.html" {
		t.Errorf("comment file = %v, want %q", got, "test/fixtures/preview/index.html")
	}
}

// TestPreviewShareState_RestoresWithSessionScope is the regression for the
// "shared status lost on restart → re-share duplicates" bug. The share scope
// must be derived from the session's stable file identity (the single previewed
// file), not the crawled asset set — otherwise restoreShareStateLocked, which
// recomputes scope from s.Files, never matches and drops the share pointer.
func TestPreviewShareState_RestoresWithSessionScope(t *testing.T) {
	makeSession := func(t *testing.T) *Session {
		dir := t.TempDir()
		htmlPath := filepath.Join(dir, "sub", "index.html")
		if err := os.MkdirAll(filepath.Dir(htmlPath), 0o755); err != nil {
			t.Fatal(err)
		}
		writeTestFile(t, htmlPath, "<html></html>")
		return &Session{
			RepoRoot:    dir,
			ReviewType:  "preview",
			ReviewRound: 1,

			Files: []*FileEntry{
				{Path: "sub/index.html", AbsPath: htmlPath, FileType: "code", Content: "<html></html>"},
			},
		}
	}
	writeShare := func(t *testing.T, s *Session, scope string) {
		s.OutputDir = s.RepoRoot
		identity := filepath.Join(s.RepoRoot, ".crit")
		cj := CritJSON{
			ShareURL:    "https://crit.example.com/r/tok",
			DeleteToken: "dtok",
			ShareScope:  scope,
			Files:       map[string]CritJSONFile{},
		}
		if err := saveCritJSON(identity, cj); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("session-identity scope restores", func(t *testing.T) {
		s := makeSession(t)
		// shareScope over the session's file paths is exactly what handleShare
		// now persists (and what restoreShareStateLocked recomputes on restart).
		writeShare(t, s, shareScope(s.FilePathsSnapshot()))
		s.LoadCritJSON()
		if s.GetSharedURL() == "" || s.GetDeleteToken() == "" {
			t.Fatalf("share state not restored: url=%q token=%q", s.GetSharedURL(), s.GetDeleteToken())
		}
	})

	t.Run("crawl-set scope (pre-fix) does not restore", func(t *testing.T) {
		s := makeSession(t)
		// The old bug persisted scope over the crawled asset set; the single-file
		// session can never reproduce it, so the share pointer is dropped.
		writeShare(t, s, shareScope([]string{"index.html", "style.css", "app.js"}))
		s.LoadCritJSON()
		if s.GetSharedURL() != "" {
			t.Errorf("share state restored with crawl-set scope %q — the bug should keep it empty", s.GetSharedURL())
		}
	})
}
