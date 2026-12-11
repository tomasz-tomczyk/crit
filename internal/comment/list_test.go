package comment

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/daemon"
	"github.com/tomasz-tomczyk/crit/internal/review"
	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

func writeTestReview(t *testing.T, dir string, cj CritJSON) string {
	t.Helper()
	critPath, err := review.ResolveReviewPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := saveCritJSON(critPath, cj); err != nil {
		t.Fatal(err)
	}
	return critPath
}

func TestListCommentsFromCritJSON_OrderAndFilter(t *testing.T) {
	cj := CritJSON{
		ReviewComments: []Comment{
			{ID: "r_1", Body: "review note", Scope: "review", Resolved: false},
			{ID: "r_2", Body: "resolved review", Scope: "review", Resolved: true},
		},
		Files: map[string]CritJSONFile{
			"b.go": {
				Comments: []Comment{
					{ID: "c_line", Body: "line", StartLine: 20, EndLine: 20},
					{ID: "c_file", Body: "file", Scope: "file"},
					{ID: "c_done", Body: "done", StartLine: 5, Resolved: true},
				},
			},
			"a.go": {
				Comments: []Comment{
					{ID: "c_a", Body: "earlier line", StartLine: 1},
				},
			},
		},
	}

	entries := listCommentsFromCritJSON(cj, true)
	wantIDs := []string{"r_1", "c_a", "c_file", "c_line"}
	if len(entries) != len(wantIDs) {
		t.Fatalf("got %d entries, want %d: %+v", len(entries), len(wantIDs), entries)
	}
	for i, id := range wantIDs {
		if entries[i].ID != id {
			t.Errorf("entry %d: got id %q, want %q", i, entries[i].ID, id)
		}
	}
	if entries[0].Scope != "review" {
		t.Errorf("first entry scope = %q, want review", entries[0].Scope)
	}
	if entries[2].Scope != "file" {
		t.Errorf("third entry scope = %q, want file", entries[2].Scope)
	}
}

func TestListCommentsFromCritJSON_AllIncludesResolved(t *testing.T) {
	cj := CritJSON{
		ReviewComments: []Comment{
			{ID: "r_1", Body: "open", Scope: "review"},
			{ID: "r_2", Body: "closed", Scope: "review", Resolved: true},
		},
	}
	unresolved := listCommentsFromCritJSON(cj, true)
	if len(unresolved) != 1 {
		t.Fatalf("unresolved: got %d, want 1", len(unresolved))
	}
	all := listCommentsFromCritJSON(cj, false)
	if len(all) != 2 {
		t.Fatalf("all: got %d, want 2", len(all))
	}
}

func TestFormatCommentsText_Empty(t *testing.T) {
	if got := formatCommentsText(nil, true); got != "No unresolved comments." {
		t.Errorf("got %q", got)
	}
}

func TestFormatCommentsText_WithReplies(t *testing.T) {
	path := "main.go"
	entries := []ListedComment{{
		Scope: "line", Path: &path,
		Comment: Comment{
			ID: "c_1", StartLine: 10, EndLine: 12, Body: "fix this",
			Quote: "selected text", Drifted: true,
			Replies: []Reply{{ID: "rp_1", Author: "Bot", Body: "on it"}},
		},
	}}
	out := formatCommentsText(entries, true)
	if !strings.Contains(out, "[c_1] line main.go:10-12 (drifted)") {
		t.Errorf("missing header: %s", out)
	}
	if !strings.Contains(out, "quote:  selected text") {
		t.Errorf("missing quote: %s", out)
	}
	if !strings.Contains(out, "[rp_1] Bot: on it") {
		t.Errorf("missing reply: %s", out)
	}
}

func TestEncodeCommentsJSON_EmptyIsArray(t *testing.T) {
	data, err := encodeCommentsJSON(nil)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(data))
	if got != "[]" {
		t.Fatalf("empty comments JSON = %q, want []", got)
	}
}

func TestRunComments_JSONOutput(t *testing.T) {
	tmp := t.TempDir()
	writeTestReview(t, tmp, CritJSON{
		ReviewComments: []Comment{{ID: "r_1", Body: "note", Scope: "review"}},
	})

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := RunComments([]string{"--output", tmp, "--json"})
	w.Close()
	os.Stdout = old
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	var entries []ListedComment
	if err := json.Unmarshal(buf.Bytes(), &entries); err != nil {
		t.Fatalf("json: %v\n%s", err, buf.String())
	}
	if len(entries) != 1 || entries[0].ID != "r_1" {
		t.Fatalf("got %+v", entries)
	}
}

func TestListCommentsFromCritJSON_PreservesPreviewFields(t *testing.T) {
	cj := CritJSON{
		Files: map[string]CritJSONFile{
			"/preview-content/": {
				Comments: []Comment{{
					ID: "c_pin", Body: "fix heading", StartLine: 0, EndLine: 0,
					Author: "Alice", CreatedAt: "2026-01-01T00:00:00Z",
					PinNumber: 3,
					DOMAnchor: &DOMAnchor{
						Pathname:       "/preview-content/",
						CSSSelector:    "#deck > h1",
						TagChain:       []string{"MAIN", "H1"},
						AccessibleName: "Give us the reins.",
						OuterHTML:      "<h1>Give us the reins.</h1>",
						ViewportWidth:  1280,
						ViewportHeight: 800,
					},
				}},
			},
		},
	}

	entries := listCommentsFromCritJSON(cj, true)
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	e := entries[0]
	if e.PinNumber != 3 {
		t.Errorf("pin_number = %d, want 3", e.PinNumber)
	}
	if e.Author != "Alice" {
		t.Errorf("author = %q, want Alice", e.Author)
	}
	if e.DOMAnchor == nil || e.DOMAnchor.CSSSelector != "#deck > h1" {
		t.Errorf("dom_anchor = %+v", e.DOMAnchor)
	}

	data, err := encodeCommentsJSON(entries)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"dom_anchor"`) {
		t.Fatalf("dom_anchor missing from JSON: %s", data)
	}
	var roundtrip []ListedComment
	if err := json.Unmarshal(data, &roundtrip); err != nil {
		t.Fatal(err)
	}
	if roundtrip[0].DOMAnchor == nil {
		t.Fatalf("dom_anchor missing after JSON roundtrip: %s", data)
	}
}

func TestListedCommentJSONIncludesAllCommentFields(t *testing.T) {
	offset := 4
	c := Comment{
		ID: "c_full", StartLine: 7, EndLine: 9, Side: "RIGHT", Body: "note",
		Quote: "quoted", QuoteOffset: &offset, Anchor: "anchor-text",
		Drifted: true, DriftedOnRound: 2, Author: "alice", UserID: "u1",
		CreatedAt: "2026-01-01T00:00:00Z", UpdatedAt: "2026-01-02T00:00:00Z",
		Resolved: true, ResolvedRound: 2, Live: true, CarriedForward: true,
		ReviewRound: 1, GitHubID: 99, HeadSHA: "abc", DiffScope: "layer",
		PinNumber: 5, FocusKey: "pr:42",
		DOMAnchor: &DOMAnchor{
			Pathname: "/preview-content/", CSSSelector: "#main", TagChain: []string{"MAIN"},
			AccessibleName: "title", OuterHTML: "<main/>", ViewportWidth: 100, ViewportHeight: 200,
		},
		Replies: []Reply{{ID: "rp_1", Body: "reply", Author: "bob", CreatedAt: "2026-01-03T00:00:00Z"}},
	}

	commentKeys := jsonObjectKeys(t, c)
	lc := toListedComment("line", "f.go", c)
	listedKeys := jsonObjectKeys(t, lc)

	for key := range commentKeys {
		if key == "scope" {
			continue // ListedComment.scope is the list location, not Comment.scope
		}
		if !listedKeys[key] {
			t.Errorf("ListedComment JSON missing key %q present on Comment", key)
		}
	}
	if !listedKeys["scope"] {
		t.Error("ListedComment JSON missing list-specific key scope")
	}
	if !listedKeys["path"] {
		t.Error("ListedComment JSON missing list-specific key path")
	}
}

func jsonObjectKeys(t *testing.T, v any) map[string]bool {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		t.Fatal(err)
	}
	keys := make(map[string]bool, len(obj))
	for k := range obj {
		keys[k] = true
	}
	return keys
}

func TestRunComments_ExplicitReviewJSONPath(t *testing.T) {
	tmp := t.TempDir()
	critPath := writeTestReview(t, tmp, CritJSON{
		Files: map[string]CritJSONFile{
			"x.go": {Comments: []Comment{{ID: "c_1", Body: "hello", StartLine: 1}}},
		},
	})
	reviewJSON := filepath.Join(critPath, "review.json")

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := RunComments([]string{reviewJSON})
	w.Close()
	os.Stdout = old
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	if !strings.Contains(buf.String(), "[c_1]") {
		t.Errorf("output missing comment: %s", buf.String())
	}
}

func TestRunComments_PlanAndOutputConflict(t *testing.T) {
	err := RunComments([]string{"--plan", "x", "--output", "/tmp", "--json"})
	if err == nil || !strings.Contains(err.Error(), "cannot be used together") {
		t.Fatalf("got %v", err)
	}
}

func TestResolveCommentsListFlagsOutputPrecedence(t *testing.T) {
	projectDir := t.TempDir()
	testutil.SetHome(t, t.TempDir())
	t.Chdir(projectDir)

	configuredOutput := filepath.Join(projectDir, "reviews")
	configData := outputConfigJSON(t, configuredOutput)
	if err := os.WriteFile(filepath.Join(projectDir, ".crit.config.json"), configData, 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name           string
		args           []string
		wantOutput     string
		wantConfigured string
		wantPlan       bool
	}{
		{name: "configured output", args: []string{"--json"}, wantConfigured: configuredOutput},
		{name: "explicit output wins", args: []string{"--output", "explicit", "--json"}, wantOutput: "explicit", wantConfigured: configuredOutput},
		{name: "plan storage wins without conflict", args: []string{"--plan", "my-plan", "--json"}, wantPlan: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, err := parseCommentsListFlags(tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if err := resolveCommentsListFlags(&f); err != nil {
				t.Fatal(err)
			}
			if tt.wantPlan {
				if f.outputDir == "" || f.outputDir == configuredOutput {
					t.Fatalf("outputDir = %q, want plan storage", f.outputDir)
				}
				return
			}
			if f.configuredOutput != tt.wantConfigured {
				t.Fatalf("configuredOutput = %q, want %q", f.configuredOutput, tt.wantConfigured)
			}
			if f.outputDir != tt.wantOutput {
				t.Fatalf("outputDir = %q, want %q", f.outputDir, tt.wantOutput)
			}
		})
	}
}

func TestResolveCommentsCritPathExplicitPathWinsConfiguredOutput(t *testing.T) {
	projectDir := t.TempDir()
	testutil.SetHome(t, t.TempDir())
	t.Chdir(projectDir)
	if err := os.WriteFile(
		filepath.Join(projectDir, ".crit.config.json"),
		[]byte(`{"output":"configured"}`),
		0o644,
	); err != nil {
		t.Fatal(err)
	}
	explicitPath := writeTestReview(t, t.TempDir(), CritJSON{})
	f, err := parseCommentsListFlags([]string{filepath.Join(explicitPath, "review.json")})
	if err != nil {
		t.Fatal(err)
	}
	if err := resolveCommentsListFlags(&f); err != nil {
		t.Fatal(err)
	}
	if f.configuredOutput != "" {
		t.Fatalf("configured output was loaded despite explicit review path: %q", f.configuredOutput)
	}
	got, err := resolveCommentsCritPath(f)
	if err != nil {
		t.Fatal(err)
	}
	if got != explicitPath {
		t.Fatalf("crit path = %q, want explicit review path %q", got, explicitPath)
	}
}

func TestResolveCommentsCritPath_PlanUsesColocatedCrit(t *testing.T) {
	testutil.SetHome(t, t.TempDir())
	f, err := parseCommentsListFlags([]string{"--plan", "my-plan", "--json"})
	if err != nil {
		t.Fatal(err)
	}
	if err := resolveCommentsListFlags(&f); err != nil {
		t.Fatal(err)
	}
	got, err := resolveCommentsCritPath(f)
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(f.outputDir, ".crit")
	if got != want {
		t.Fatalf("got %q, want plan colocated path %q", got, want)
	}
}

func TestResolveExplicitReviewPath(t *testing.T) {
	tmp := t.TempDir()
	critPath := filepath.Join(tmp, ".crit")
	if err := os.MkdirAll(critPath, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(critPath, "review.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := resolveExplicitReviewPath(critPath)
	if err != nil {
		t.Fatal(err)
	}
	if got != critPath {
		t.Errorf("got %q, want %q", got, critPath)
	}

	got, err = resolveExplicitReviewPath(filepath.Join(critPath, "review.json"))
	if err != nil {
		t.Fatal(err)
	}
	if got != critPath {
		t.Errorf("review.json path: got %q, want %q", got, critPath)
	}
}

func TestParseCommentsListFlagsSession(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantID  string
		wantErr string
	}{
		{name: "session", args: []string{"--session", "aaaaaaaaaaaa"}, wantID: "aaaaaaaaaaaa"},
		{name: "session with json", args: []string{"--session", "bbbbbbbbbbbb", "--json"}, wantID: "bbbbbbbbbbbb"},
		{name: "missing value", args: []string{"--session"}, wantErr: "requires a value"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseCommentsListFlags(tt.args)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got.sessionID != tt.wantID {
				t.Fatalf("sessionID = %q, want %q", got.sessionID, tt.wantID)
			}
		})
	}
}

func TestResolveCommentsListFlagsSession(t *testing.T) {
	t.Run("rejects plan", func(t *testing.T) {
		f := commentsListFlags{sessionID: "aaaaaaaaaaaa", plan: "x"}
		err := resolveCommentsListFlags(&f)
		if err == nil || !strings.Contains(err.Error(), "--session cannot be used") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("rejects output", func(t *testing.T) {
		f := commentsListFlags{sessionID: "aaaaaaaaaaaa", outputDir: "/tmp"}
		err := resolveCommentsListFlags(&f)
		if err == nil || !strings.Contains(err.Error(), "--session cannot be used") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("rejects explicit path", func(t *testing.T) {
		f := commentsListFlags{sessionID: "aaaaaaaaaaaa", explicitPath: "/tmp/r"}
		err := resolveCommentsListFlags(&f)
		if err == nil || !strings.Contains(err.Error(), "--session cannot be used") {
			t.Fatalf("error = %v", err)
		}
	})
	t.Run("skips config load", func(t *testing.T) {
		projectDir := t.TempDir()
		testutil.SetHome(t, t.TempDir())
		t.Chdir(projectDir)
		if err := os.WriteFile(filepath.Join(projectDir, ".crit.config.json"), []byte(`{"output":"configured"}`), 0o644); err != nil {
			t.Fatal(err)
		}
		f := commentsListFlags{sessionID: "aaaaaaaaaaaa"}
		if err := resolveCommentsListFlags(&f); err != nil {
			t.Fatal(err)
		}
		if f.configuredOutput != "" {
			t.Fatalf("configuredOutput = %q, want empty when --session set", f.configuredOutput)
		}
	})
}

func TestResolveCommentsCritPathSession(t *testing.T) {
	testutil.SetHome(t, t.TempDir())
	t.Chdir(t.TempDir())
	_, err := resolveCommentsCritPath(commentsListFlags{sessionID: "aaaaaaaaaaaa"})
	if err == nil || !strings.Contains(err.Error(), "no active review session") {
		t.Fatalf("error = %v, want inactive session", err)
	}
}

func TestRunCommentsSession(t *testing.T) {
	projectDir := t.TempDir()
	testutil.SetHome(t, t.TempDir())
	t.Chdir(projectDir)

	reviewPath := writeTestReview(t, t.TempDir(), CritJSON{
		ReviewComments: []Comment{{ID: "r_1", Body: "from session", Scope: "review"}},
	})

	health := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	}))
	t.Cleanup(health.Close)
	parsed, err := url.Parse(health.URL)
	if err != nil {
		t.Fatal(err)
	}
	port, err := strconv.Atoi(parsed.Port())
	if err != nil {
		t.Fatal(err)
	}
	const key = "dddddddddddd"
	if err := daemon.WriteSessionFile(key, daemon.SessionEntry{
		PID: os.Getpid(), Port: port, CWD: projectDir, ReviewPath: reviewPath,
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { daemon.RemoveSessionFile(key) })

	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := RunComments([]string{"--session", key, "--json"})
	_ = w.Close()
	os.Stdout = old
	out, _ := io.ReadAll(r)
	_ = r.Close()
	if runErr != nil {
		t.Fatal(runErr)
	}
	if !strings.Contains(string(out), "from session") {
		t.Fatalf("output = %q, want session comment body", out)
	}
}

func TestListCommentsFromCritJSON_ResponseState(t *testing.T) {
	cj := CritJSON{
		ReviewComments: []Comment{{ID: "r_1", Body: "overall"}, {ID: "r_2", Body: "no response"}},
		Files: map[string]CritJSONFile{
			"a.go": {Comments: []Comment{{ID: "c_1", StartLine: 1, EndLine: 1, Body: "fix"}}},
		},
		Responses: []Response{
			{ID: "resp_1", State: "changes_requested", CommentIDs: []string{"c_1", "r_1"}},
			{ID: "resp_2", State: "approved", CommentIDs: []string{"c_1"}},
		},
	}
	got := map[string]ListedComment{}
	for _, lc := range listCommentsFromCritJSON(cj, false) {
		got[lc.ID] = lc
	}
	if got["c_1"].ResponseState != "approved" || got["c_1"].ResponseID != "resp_2" {
		t.Errorf("c_1 = %+v, want the latest response", got["c_1"])
	}
	if got["r_1"].ResponseState != "changes_requested" {
		t.Errorf("r_1 state = %q", got["r_1"].ResponseState)
	}
	data, _ := json.Marshal(got["r_2"])
	if bytes.Contains(data, []byte("response_")) {
		t.Errorf("a comment with no response must not carry response fields: %s", data)
	}
}
