package share

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/session"
)

func TestExportWrappers_Smoke(t *testing.T) {
	dir := t.TempDir()
	critPath := filepath.Join(dir, ".crit")
	cj := session.CritJSON{
		Files:       map[string]session.CritJSONFile{},
		ShareURL:    "https://example.com/r/tok",
		DeleteToken: "del",
	}
	writeCritJSONForTest(t, dir, cj)

	if err := CheckShareAllowed(critPath); err != nil {
		t.Fatalf("CheckShareAllowed: %v", err)
	}
	if err := CheckGitHubSyncAllowed(cj, "push"); err != nil {
		t.Fatalf("CheckGitHubSyncAllowed: %v", err)
	}
	loaded, ok, err := LoadExistingShareCfg(critPath, []string{"a.go"})
	if err != nil || !ok {
		t.Fatalf("LoadExistingShareCfg: ok=%v err=%v", ok, err)
	}
	_ = loaded

	files := []ShareFile{{Path: "a.go", Content: "package a\n"}}
	comments := []ShareComment{{ExternalID: "c1", File: "a.go", StartLine: 2, EndLine: 3, Body: "x"}}
	if err := UpdateShareState(critPath, files, comments, 1, true); err != nil {
		t.Fatal(err)
	}
	if got := readPlacementReview(t, critPath); got.LastShareHash == "" || got.SharedLines["c1"] != (session.SharedLine{StartLine: 2, EndLine: 3}) {
		t.Errorf("share state after UpdateShareState = %q %v", got.LastShareHash, got.SharedLines)
	}
	if err := PersistShareState(critPath, "https://x/r/t", "del", "layer", "", "", "private"); err != nil {
		t.Fatal(err)
	}
	if err := ClearShareState(critPath); err != nil {
		t.Fatal(err)
	}

	comments = []ShareComment{{Body: "x", File: "preview.html"}}
	RemapPreviewCommentFiles(comments, "docs/preview.html")
	if comments[0].File != "docs/preview.html" {
		t.Errorf("remap preview file = %q, want %q", comments[0].File, "docs/preview.html")
	}

	cfg := config.LoadCurrentConfigOrGlobal()
	_ = ResolveShareURL("", cfg, "https://fallback")
	_ = ResolveAuthToken(cfg)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPut {
			json.NewEncoder(w).Encode(map[string]any{"url": "http://example.com/r/tok", "review_round": 2, "changed": true})
		}
	}))
	defer srv.Close()
	upsertCfg := session.CritJSON{
		ShareURL:      srv.URL + "/r/tok",
		DeleteToken:   "dt",
		LastShareHash: "stale",
		ReviewRound:   1,
	}
	result, err := UpsertShareToWeb(upsertCfg, []ShareFile{{Path: "a.md", Content: "new"}}, nil, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !result.Changed {
		t.Error("expected changed=true from upsert export")
	}
}
