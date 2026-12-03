package session

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestApproveFromSubfolderHonorsRootProjectConfig covers #1255: a repo-root
// .crit.config.json must decide cleanup_on_approve when `crit` runs from a
// subfolder. The client used to read the config from the subfolder, so the
// review file was deleted on approve even with cleanup_on_approve: false.
func TestApproveFromSubfolderHonorsRootProjectConfig(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping approve E2E in short mode")
	}
	if runtime.GOOS == "windows" {
		t.Skip("TestClientExitsOnFinish covers the Windows client lifecycle")
	}
	binary := buildCritForTest(t)

	tests := []struct {
		name       string
		config     string
		wantReview bool
	}{
		{name: "cleanup off keeps review", config: `{"cleanup_on_approve": false}`, wantReview: true},
		{name: "cleanup on deletes review", config: `{"cleanup_on_approve": true}`, wantReview: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reviewPath := approveFromSubfolder(t, binary, tt.config)
			_, err := os.Stat(reviewPath)
			if gotReview := err == nil; gotReview != tt.wantReview {
				t.Fatalf("review file exists = %v after approve, want %v (stat err: %v)", gotReview, tt.wantReview, err)
			}
		})
	}
}

func buildCritForTest(t *testing.T) string {
	t.Helper()
	binary := filepath.Join(t.TempDir(), "crit")
	_, testFile, _, _ := runtime.Caller(0)
	moduleRoot := filepath.Clean(filepath.Join(filepath.Dir(testFile), "..", ".."))
	build := exec.Command("go", "build", "-o", binary, "./cmd/crit")
	build.Dir = moduleRoot
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build crit: %v\n%s", err, out)
	}
	return binary
}

// approveFromSubfolder runs `crit` in git mode from <repo>/sub with the given
// root project config, adds and resolves one comment, approves, waits for the
// client to exit, and returns the review file path.
func approveFromSubfolder(t *testing.T, binary, projectConfig string) string {
	t.Helper()
	repoDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	homeDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	subDir := filepath.Join(repoDir, "sub")
	gitT(t, repoDir, "init")
	gitT(t, repoDir, "config", "user.email", "test@test.com")
	gitT(t, repoDir, "config", "user.name", "Test")
	gitT(t, repoDir, "checkout", "-b", "main")
	writeFile(t, filepath.Join(repoDir, ".crit.config.json"), projectConfig)
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(subDir, "doc.md"), "# Hello\n")
	gitT(t, repoDir, "add", ".")
	gitT(t, repoDir, "commit", "-m", "init")
	writeFile(t, filepath.Join(subDir, "doc.md"), "# Hello\n\nWorld\n")

	cmd := exec.Command(binary, "--no-open", "--port", "0")
	cmd.Dir = subDir
	cmd.Env = clientFinishEnv(t, homeDir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start crit: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	entry := waitForDaemonSession(t, homeDir, subDir)
	t.Cleanup(func() {
		if proc, err := os.FindProcess(entry.PID); err == nil && processExists(proc) {
			_ = proc.Kill()
		}
	})
	waitForSessionReady(t, entry.Port)

	base := fmt.Sprintf("http://127.0.0.1:%d", entry.Port)
	id := postJSONForID(t, base+"/api/file/comments?path=sub/doc.md", `{"start_line":3,"end_line":3,"body":"note"}`)
	putJSON(t, base+"/api/comment/"+id+"/resolve?path=sub/doc.md", `{"resolved":true}`)
	waitForFile(t, entry.ReviewPath)

	finishUntilExit(t, base+"/api/finish", done, &stderr)
	return entry.ReviewPath
}

func postJSONForID(t *testing.T, url, body string) string {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatalf("POST %s: %v", url, err)
	}
	defer resp.Body.Close()
	var out struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.ID == "" {
		t.Fatalf("POST %s: status %d, decode err %v", url, resp.StatusCode, err)
	}
	return out.ID
}

func putJSON(t *testing.T, url, body string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPut, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT %s: %v", url, err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT %s: status %d", url, resp.StatusCode)
	}
}

func waitForFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("review file %s was not written within 10s", path)
}

// finishUntilExit re-posts /api/finish until the client exits, because the
// client subscribes to the finish event on its own schedule.
func finishUntilExit(t *testing.T, url string, done <-chan error, stderr *bytes.Buffer) {
	t.Helper()
	deadline := time.After(15 * time.Second)
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("client exited with error: %v\nstderr:\n%s", err, stderr.String())
			}
			return
		case <-tick.C:
			if resp, err := http.Post(url, "application/json", nil); err == nil {
				resp.Body.Close()
			}
		case <-deadline:
			t.Fatalf("client did not exit within 15s of /api/finish\nstderr:\n%s", stderr.String())
		}
	}
}
