package session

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

// The background sweep deletes reviews only in the current root, but it must
// not delete one a daemon in another root is serving, and it leaves that
// root's dead session files alone.
func TestBuildActiveSessionSet_EveryStateRoot(t *testing.T) {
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
	if err := os.MkdirAll(legacySessions, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(key string, entry daemon.SessionEntry) {
		t.Helper()
		data, _ := json.Marshal(entry)
		if err := os.WriteFile(filepath.Join(legacySessions, key+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("aaaaaaaaaaaa", daemon.SessionEntry{PID: os.Getpid(), Port: port})
	write("bbbbbbbbbbbb", daemon.SessionEntry{PID: 0, Port: port})

	active := buildActiveSessionSet()
	if !active["aaaaaaaaaaaa"] || active["bbbbbbbbbbbb"] {
		t.Fatalf("active = %v, want only the daemon running under ~/.crit", active)
	}
	if _, err := os.Stat(filepath.Join(legacySessions, "bbbbbbbbbbbb.json")); err != nil {
		t.Errorf("the sweep touched a dead session file in another root: %v", err)
	}
}
