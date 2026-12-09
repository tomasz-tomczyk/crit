package daemon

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

	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

func writeJSON(t *testing.T, path string, v any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

// healthyPort starts a server that answers the daemon health check and
// returns its port.
func healthyPort(t *testing.T) int {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"status": "ok"})
	}))
	t.Cleanup(ts.Close)
	port, _ := strconv.Atoi(ts.URL[strings.LastIndex(ts.URL, ":")+1:])
	return port
}

// twoStateRoots makes a home with both the XDG state root (the one in use)
// and the legacy ~/.crit, and returns their sessions folders.
func twoStateRoots(t *testing.T) (home, xdgSessions, legacySessions string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps the legacy layout without XDG variables")
	}
	home = t.TempDir()
	testutil.SetHome(t, home) // seeds ~/.crit
	xdg := filepath.Join(home, ".local", "state", "crit")
	if err := os.MkdirAll(xdg, 0o755); err != nil {
		t.Fatal(err)
	}
	xdgSessions = filepath.Join(xdg, "sessions")
	legacySessions = filepath.Join(home, ".crit", "sessions")
	if dir, _ := sessionsDir(); dir != xdgSessions {
		t.Fatalf("sessionsDir = %q, want the XDG root %q", dir, xdgSessions)
	}
	return home, xdgSessions, legacySessions
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func TestLiveSessions_ReadsEveryRootAndLeavesDeadFiles(t *testing.T) {
	home, xdgSessions, legacySessions := twoStateRoots(t)
	port := healthyPort(t)

	writeJSON(t, filepath.Join(xdgSessions, "aaaaaaaaaaaa.json"), SessionEntry{PID: os.Getpid(), Port: port, CWD: "/xdg"})
	writeJSON(t, filepath.Join(legacySessions, "bbbbbbbbbbbb.json"), SessionEntry{PID: os.Getpid(), Port: port, CWD: "/legacy"})
	writeJSON(t, filepath.Join(legacySessions, "cccccccccccc.json"), SessionEntry{PID: 0, Port: port}) // dead
	if err := os.WriteFile(filepath.Join(legacySessions, "dddddddddddd.json"), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}

	live := LiveSessions(home)
	got := map[string]string{}
	for _, l := range live {
		got[l.Key] = l.Dir
	}
	want := map[string]string{"aaaaaaaaaaaa": xdgSessions, "bbbbbbbbbbbb": legacySessions}
	if len(got) != len(want) || got["aaaaaaaaaaaa"] != xdgSessions || got["bbbbbbbbbbbb"] != legacySessions {
		t.Fatalf("LiveSessions = %+v, want %v", live, want)
	}
	// Dead session files are left for the owner of that root to clean.
	if !fileExists(filepath.Join(legacySessions, "cccccccccccc.json")) {
		t.Error("dead session file removed")
	}
}

func TestListAllSessions_EveryRootCleansDeadWhereFound(t *testing.T) {
	_, xdgSessions, legacySessions := twoStateRoots(t)
	port := healthyPort(t)

	writeJSON(t, filepath.Join(xdgSessions, "aaaaaaaaaaaa.json"), SessionEntry{PID: os.Getpid(), Port: port, CWD: "/xdg"})
	writeJSON(t, filepath.Join(legacySessions, "bbbbbbbbbbbb.json"), SessionEntry{PID: os.Getpid(), Port: port, CWD: "/legacy"})
	writeJSON(t, filepath.Join(legacySessions, "cccccccccccc.json"), SessionEntry{PID: 0, Port: port}) // dead

	live := ListAllSessions()
	if len(live) != 2 {
		t.Fatalf("ListAllSessions = %+v, want the two live sessions", live)
	}
	if fileExists(filepath.Join(legacySessions, "cccccccccccc.json")) {
		t.Error("dead session file in the legacy root was not removed")
	}

	entries, keys, err := ListSessionsForCWDWithKeys("/legacy")
	if err != nil || len(entries) != 1 || keys[0] != "bbbbbbbbbbbb" {
		t.Fatalf("ListSessionsForCWDWithKeys(/legacy) = %v, %v, %v", entries, keys, err)
	}
	if _, keys := ListSessionsForRepoRoot("/legacy"); len(keys) != 1 {
		t.Fatalf("ListSessionsForRepoRoot(/legacy) keys = %v, want one", keys)
	}
}

// A CLI must find a review's daemon in another state root instead of
// starting a second daemon for it.
func TestFindAliveSession_OtherRoot(t *testing.T) {
	_, xdgSessions, legacySessions := twoStateRoots(t)
	port := healthyPort(t)
	const key = "aaaaaaaaaaaa"

	writeJSON(t, filepath.Join(xdgSessions, key+".json"), SessionEntry{PID: 0, Port: port}) // dead
	writeJSON(t, filepath.Join(legacySessions, key+".json"), SessionEntry{PID: os.Getpid(), Port: port, CWD: "/legacy"})

	entry, alive := FindAliveSession(key)
	if !alive || entry.CWD != "/legacy" {
		t.Fatalf("FindAliveSession = %+v, %v; want the legacy daemon", entry, alive)
	}
	if fileExists(filepath.Join(xdgSessions, key+".json")) {
		t.Error("dead session file in the XDG root was not removed")
	}
	if got, err := ReadSessionFile(key); err != nil || got.CWD != "/legacy" {
		t.Fatalf("ReadSessionFile = %+v, %v; want the legacy entry", got, err)
	}
}

// StopDaemon acts on the session file in the root where it was found.
func TestStopDaemon_DeadSessionInOtherRoot(t *testing.T) {
	_, _, legacySessions := twoStateRoots(t)
	const key = "aaaaaaaaaaaa"
	path := filepath.Join(legacySessions, key+".json")
	writeJSON(t, path, SessionEntry{PID: 0, Port: 1})

	if err := StopDaemon(key); err != nil {
		t.Fatalf("StopDaemon: %v", err)
	}
	if fileExists(path) {
		t.Error("StopDaemon left the session file in the legacy root")
	}
	if err := StopDaemon(key); err == nil {
		t.Error("StopDaemon with no session file anywhere should fail")
	}
}

func TestAllReviewsDirsAndFindReviewDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps the legacy layout without XDG variables")
	}
	home := t.TempDir()
	testutil.SetHome(t, home) // seeds ~/.crit
	xdg := filepath.Join(home, ".local", "state", "crit")
	if err := os.MkdirAll(xdg, 0o755); err != nil {
		t.Fatal(err)
	}

	dirs, err := AllReviewsDirs()
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(xdg, "reviews"), filepath.Join(home, ".crit", "reviews")}
	if len(dirs) != 2 || dirs[0] != want[0] || dirs[1] != want[1] {
		t.Fatalf("AllReviewsDirs = %q, want %q", dirs, want)
	}

	if _, ok := FindReviewDir("aaaaaaaaaaaa"); ok {
		t.Fatal("found a review that does not exist")
	}
	legacyReview := filepath.Join(home, ".crit", "reviews", "aaaaaaaaaaaa")
	writeJSON(t, filepath.Join(legacyReview, "review.json"), map[string]string{})
	if got, ok := FindReviewDir("aaaaaaaaaaaa"); !ok || got != legacyReview {
		t.Fatalf("FindReviewDir = %q, %v; want the legacy copy", got, ok)
	}
	// The root in use wins when both have the review.
	xdgReview := filepath.Join(xdg, "reviews", "aaaaaaaaaaaa")
	writeJSON(t, filepath.Join(xdgReview, "review.json"), map[string]string{})
	if got, ok := FindReviewDir("aaaaaaaaaaaa"); !ok || got != xdgReview {
		t.Fatalf("FindReviewDir = %q, %v; want the XDG copy", got, ok)
	}
}

// A stale session file in the current root must not hide a running daemon
// with the same key in another root: crit stop would remove the stale file
// and report success while the daemon kept running.
func TestFindSessionFile_PrefersLiveDaemon(t *testing.T) {
	_, xdgSessions, legacySessions := twoStateRoots(t)
	port := healthyPort(t)
	const key = "aaaaaaaaaaaa"

	writeJSON(t, filepath.Join(xdgSessions, key+".json"), SessionEntry{PID: 0, Port: port, CWD: "/dead"})
	writeJSON(t, filepath.Join(legacySessions, key+".json"), SessionEntry{PID: os.Getpid(), Port: port, CWD: "/legacy"})

	dir, entry, err := findSessionFile(key)
	if err != nil || dir != legacySessions || entry.CWD != "/legacy" {
		t.Fatalf("findSessionFile = %q, %+v, %v; want the live legacy entry", dir, entry, err)
	}

	// With no live daemon, the first file found (current root) is used.
	writeJSON(t, filepath.Join(legacySessions, key+".json"), SessionEntry{PID: 0, Port: port, CWD: "/legacy-dead"})
	dir, entry, err = findSessionFile(key)
	if err != nil || dir != xdgSessions || entry.CWD != "/dead" {
		t.Fatalf("findSessionFile = %q, %+v, %v; want the current root's entry", dir, entry, err)
	}
}

// A ~/.crit linked to the XDG state folder is one root, so each session is
// listed once.
func TestListAllSessions_LinkedLegacyRootCountsOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows keeps the legacy layout without XDG variables")
	}
	home := t.TempDir()
	testutil.SetFreshHome(t, home)
	xdg := filepath.Join(home, ".local", "state", "crit")
	if err := os.MkdirAll(xdg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(xdg, filepath.Join(home, ".crit")); err != nil {
		t.Skipf("cannot create symlink: %v", err)
	}
	port := healthyPort(t)
	writeJSON(t, filepath.Join(xdg, "sessions", "aaaaaaaaaaaa.json"), SessionEntry{PID: os.Getpid(), Port: port, CWD: "/repo"})

	if live := ListAllSessions(); len(live) != 1 {
		t.Fatalf("ListAllSessions = %+v, want the session once", live)
	}
	if entries, _, err := ListSessionsForCWDWithKeys("/repo"); err != nil || len(entries) != 1 {
		t.Fatalf("ListSessionsForCWDWithKeys = %+v, %v; want one", entries, err)
	}
}

// A dead session file left in another state root must not count as a newer
// daemon: approve would then skip the stop and cleanup_on_approve.
func TestSessionOwnerPID_IgnoresDeadFileInOtherRoot(t *testing.T) {
	_, xdgSessions, legacySessions := twoStateRoots(t)
	port := healthyPort(t)
	const key = "ownerkey1234"

	writeJSON(t, filepath.Join(legacySessions, key+".json"), SessionEntry{PID: 999999, Port: 1}) // dead
	if pid, ok := SessionOwnerPID(key); ok {
		t.Fatalf("SessionOwnerPID = %d, true; want no owner for a dead file in another root", pid)
	}
	ran := false
	UnlessSessionTakenOver(key, 4242, func() { ran = true })
	if !ran {
		t.Error("cleanup skipped because of a dead session file in another root")
	}

	// A running daemon in another root does own the key.
	writeJSON(t, filepath.Join(legacySessions, key+".json"), SessionEntry{PID: os.Getpid(), Port: port})
	if pid, ok := SessionOwnerPID(key); !ok || pid != os.Getpid() {
		t.Fatalf("SessionOwnerPID = %d, %v; want the live daemon in the legacy root", pid, ok)
	}

	// The current root's file names the owner even when its daemon is not
	// answering yet (it registers before it serves health checks).
	writeJSON(t, filepath.Join(xdgSessions, key+".json"), SessionEntry{PID: 4343, Port: 1})
	if pid, ok := SessionOwnerPID(key); !ok || pid != 4343 {
		t.Fatalf("SessionOwnerPID = %d, %v; want the current root's PID 4343", pid, ok)
	}
}
