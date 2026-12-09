package review

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/daemon"
	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

// crit cleanup deletes stale reviews from every state root, not only the one
// in use: a partial move to the XDG folder leaves old reviews under ~/.crit.
func TestRunCleanup_EveryStateRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps the legacy layout without XDG variables")
	}
	home := t.TempDir()
	testutil.SetHome(t, home) // seeds ~/.crit
	xdg := filepath.Join(home, ".local", "state", "crit", "reviews", "aaaaaaaaaaaa")
	legacy := filepath.Join(home, ".crit", "reviews", "bbbbbbbbbbbb")
	for _, dir := range []string{xdg, legacy} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(`{"updated_at":"2020-01-01T00:00:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := RunCleanup([]string{"--days", "7", "--force"}); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{xdg, legacy} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("%s still exists (err=%v), want it deleted", dir, err)
		}
	}
}

// A review whose daemon runs under another state root is kept, and the session
// file of a deleted review is removed from the root it is in.
func TestRunCleanup_SessionsInEveryStateRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps the legacy layout without XDG variables")
	}
	home := t.TempDir()
	testutil.SetHome(t, home) // seeds ~/.crit
	if err := os.MkdirAll(filepath.Join(home, ".local", "state", "crit"), 0o700); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	defer ts.Close()
	port, _ := strconv.Atoi(ts.URL[strings.LastIndex(ts.URL, ":")+1:])

	legacySessions := filepath.Join(home, ".crit", "sessions")
	running := filepath.Join(home, ".crit", "reviews", "aaaaaaaaaaaa")
	gone := filepath.Join(home, ".crit", "reviews", "bbbbbbbbbbbb")
	for _, dir := range []string{running, gone, legacySessions} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, dir := range []string{running, gone} {
		if err := os.WriteFile(filepath.Join(dir, "review.json"), []byte(`{"updated_at":"2020-01-01T00:00:00Z"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	data, _ := json.Marshal(daemon.SessionEntry{PID: os.Getpid(), Port: port})
	if err := os.WriteFile(filepath.Join(legacySessions, "aaaaaaaaaaaa.json"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	goneLog := filepath.Join(legacySessions, "bbbbbbbbbbbb.log")
	if err := os.WriteFile(goneLog, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	if err := RunCleanup([]string{"--days", "7", "--force"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(running); err != nil {
		t.Errorf("review with a daemon running under ~/.crit was deleted: %v", err)
	}
	if _, err := os.Stat(gone); !os.IsNotExist(err) {
		t.Errorf("stale review still exists (err=%v)", err)
	}
	if _, err := os.Stat(goneLog); !os.IsNotExist(err) {
		t.Errorf("session log of the deleted review is still in ~/.crit (err=%v)", err)
	}
}
