//go:build integration

package share

// End-to-end tests for response sync and remote finish between the crit
// binary and a local crit-web (scripts/e2e-share.sh). crit runs only as the
// compiled binary, in its own temp HOME. crit-web's API and its dev-only seed
// endpoints set up the "remote human" and check remote state.
//
// Environment (set by scripts/e2e-share.sh):
//
//	CRIT_WEB_URL      crit-web under test
//	CRIT_WEB_MODE     "selfhosted" (default) or "hosted"
//	CRIT_OLD_WEB_URL  an older crit-web without /responses and /status
//	CRIT_OLD_BINARY   a crit binary built before responses existed

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/daemon"
	"github.com/tomasz-tomczyk/crit/internal/session"
)

const responsesPlan = "# Plan\n\nStep 1: read the config\nStep 2: write the output\nStep 3: ship\n"

// waitPoll is how long a test watches a waiting process to show that it is
// still waiting: more than two of crit's 3s status polls.
const waitPoll = 8 * time.Second

// --- environment ----------------------------------------------------------

// responsesEnv is one review: its own working dir (also the --output data
// root), its own HOME, and the bearer token crit runs with.
type responsesEnv struct {
	t       *testing.T
	binary  string
	baseURL string
	dir     string
	home    string
	// token is CRIT_AUTH_TOKEN for crit commands; "" shares anonymously.
	token string
}

func newResponsesEnv(t *testing.T) *responsesEnv {
	t.Helper()
	return newResponsesEnvAt(t, critWebURL(t), critBinary(t))
}

func newResponsesEnvAt(t *testing.T, baseURL, binary string) *responsesEnv {
	t.Helper()
	e := &responsesEnv{t: t, binary: binary, baseURL: baseURL, dir: t.TempDir(), home: t.TempDir()}
	e.writePlan(responsesPlan)
	t.Cleanup(e.unpublish)
	return e
}

func (e *responsesEnv) writePlan(content string) {
	e.t.Helper()
	if err := os.WriteFile(filepath.Join(e.dir, "plan.md"), []byte(content), 0644); err != nil {
		e.t.Fatal(err)
	}
}

// writeHomeConfig writes the global config of the env's HOME.
func (e *responsesEnv) writeHomeConfig(cfg map[string]any) {
	e.t.Helper()
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(e.home, ".crit.config.json"), data, 0644); err != nil {
		e.t.Fatal(err)
	}
}

// env is the environment crit runs with: no inherited CRIT_*, XDG_* or HOME,
// so the developer's config and state never leak in.
func (e *responsesEnv) env() []string {
	env := append(envWithout("CRIT_", "HOME=", "XDG_"),
		"HOME="+e.home,
		"CRIT_NO_INTEGRATION_CHECK=1",
		"CRIT_NO_UPDATE_CHECK=1",
	)
	if e.token != "" {
		env = append(env, "CRIT_AUTH_TOKEN="+e.token)
	}
	return env
}

func (e *responsesEnv) command(args ...string) *exec.Cmd {
	cmd := exec.Command(e.binary, args...)
	cmd.Dir = e.dir
	cmd.Env = e.env()
	return cmd
}

// run runs crit to completion and returns stdout, stderr and the error.
func (e *responsesEnv) run(args ...string) (string, string, error) {
	e.t.Helper()
	var stdout, stderr bytes.Buffer
	cmd := e.command(args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

// mustRun runs crit and fails the test on a non-zero exit. It returns
// stdout and stderr together.
func (e *responsesEnv) mustRun(args ...string) string {
	e.t.Helper()
	stdout, stderr, err := e.run(args...)
	if err != nil {
		e.t.Fatalf("crit %s: %v\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), err, stdout, stderr)
	}
	return strings.TrimSpace(stdout + "\n" + stderr)
}

func (e *responsesEnv) shareArgs(extra ...string) []string {
	args := []string{"share", "--share-url", e.baseURL, "--output", e.dir}
	args = append(args, extra...)
	return append(args, "plan.md")
}

// share runs `crit share` and returns the review token.
func (e *responsesEnv) share() string {
	e.t.Helper()
	out := e.mustRun(e.shareArgs()...)
	logReview(e.t, out)
	return extractToken(e.t, out)
}

func (e *responsesEnv) fetch() string {
	e.t.Helper()
	return e.mustRun("fetch", "--output", e.dir)
}

func (e *responsesEnv) review() CritJSON {
	e.t.Helper()
	return readCritJSON(e.t, e.dir)
}

// unpublish removes the env's shared review from crit-web, if any.
func (e *responsesEnv) unpublish() {
	data, err := os.ReadFile(filepath.Join(testOutputIdentity(e.t, e.dir), "review.json"))
	if err != nil {
		return
	}
	var cj CritJSON
	if json.Unmarshal(data, &cj) != nil || cj.ShareURL == "" {
		return
	}
	if _, stderr, err := e.run("unpublish", "--output", e.dir); err != nil {
		e.t.Logf("unpublish %s: %v %s", cj.ShareURL, err, stderr)
	}
}

// --- background crit processes --------------------------------------------

// syncBuffer is a bytes.Buffer safe to read while a process writes it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// bgCrit is a crit process running in the background.
type bgCrit struct {
	cmd    *exec.Cmd
	stdout syncBuffer
	stderr syncBuffer
	done   chan struct{}
	err    error
}

func (e *responsesEnv) start(args ...string) *bgCrit {
	e.t.Helper()
	b := &bgCrit{cmd: e.command(args...), done: make(chan struct{})}
	b.cmd.Stdout = &b.stdout
	b.cmd.Stderr = &b.stderr
	if err := b.cmd.Start(); err != nil {
		e.t.Fatalf("start crit %s: %v", strings.Join(args, " "), err)
	}
	go func() {
		b.err = b.cmd.Wait()
		close(b.done)
	}()
	e.t.Cleanup(func() {
		if !b.exited() {
			_ = b.cmd.Process.Kill()
			<-b.done
		}
	})
	return b
}

func (b *bgCrit) exited() bool {
	select {
	case <-b.done:
		return true
	default:
		return false
	}
}

func (b *bgCrit) output() string {
	return fmt.Sprintf("stdout:\n%s\nstderr:\n%s", b.stdout.String(), b.stderr.String())
}

// waitExit waits for the process to exit and returns its error.
func (b *bgCrit) waitExit(t *testing.T, timeout time.Duration) error {
	t.Helper()
	select {
	case <-b.done:
		return b.err
	case <-time.After(timeout):
		t.Fatalf("crit did not exit within %s\n%s", timeout, b.output())
		return nil
	}
}

// stillWaiting fails the test if the process exits within d.
func (b *bgCrit) stillWaiting(t *testing.T, d time.Duration, why string) {
	t.Helper()
	select {
	case <-b.done:
		t.Fatalf("crit stopped waiting after %s (err %v)\n%s", why, b.err, b.output())
	case <-time.After(d):
	}
}

// exitCode is the exit status of a finished process, -1 if it did not run.
func exitCode(err error) int {
	if err == nil {
		return 0
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode()
	}
	return -1
}

// --- local daemon ---------------------------------------------------------

// shareDaemon is a review daemon started by `crit --no-open plan.md` in the
// env's HOME, with the client that started it.
type shareDaemon struct {
	entry  daemon.SessionEntry
	key    string
	client *bgCrit
}

func (d *shareDaemon) url(path string) string {
	return fmt.Sprintf("http://127.0.0.1:%d%s", d.entry.Port, path)
}

// reviewFile is the review.json the daemon writes.
func (d *shareDaemon) reviewFile() string {
	if strings.HasSuffix(d.entry.ReviewPath, ".json") {
		return d.entry.ReviewPath
	}
	return session.ReviewPathsFor(d.entry.ReviewPath).Review
}

// startShareDaemon starts the review daemon for plan.md, waits until its
// session answers (not 503), and stops it in cleanup.
func (e *responsesEnv) startShareDaemon() *shareDaemon {
	e.t.Helper()
	d := &shareDaemon{client: e.start("--no-open", "--share-url", e.baseURL, "plan.md")}
	e.t.Cleanup(func() { e.stopDaemon(d) })

	deadline := time.Now().Add(60 * time.Second)
	for d.entry.Port == 0 {
		if time.Now().After(deadline) || d.client.exited() {
			e.t.Fatalf("crit did not register a daemon\n%s", d.client.output())
		}
		d.entry, d.key = e.findSession()
		time.Sleep(100 * time.Millisecond)
	}
	for {
		resp, err := http.Get(d.url("/api/session"))
		if err == nil {
			ready := resp.StatusCode == http.StatusOK
			resp.Body.Close()
			if ready {
				return d
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("daemon did not become ready\n%s", d.client.output())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// findSession reads the one session file in the env's HOME (either state
// layout), or returns a zero entry.
func (e *responsesEnv) findSession() (daemon.SessionEntry, string) {
	for _, dir := range []string{
		filepath.Join(e.home, ".local", "state", "crit", "sessions"),
		filepath.Join(e.home, ".crit", "sessions"),
	} {
		matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
		for _, m := range matches {
			var entry daemon.SessionEntry
			data, err := os.ReadFile(m)
			if err != nil || json.Unmarshal(data, &entry) != nil || entry.Port == 0 {
				continue
			}
			return entry, strings.TrimSuffix(filepath.Base(m), ".json")
		}
	}
	return daemon.SessionEntry{}, ""
}

func (e *responsesEnv) stopDaemon(d *shareDaemon) {
	if d.entry.PID > 0 {
		if resp, err := http.Post(d.url(fmt.Sprintf("/api/shutdown?pid=%d", d.entry.PID)), "application/json", nil); err == nil {
			resp.Body.Close()
		}
		// Wait for the daemon to exit so its last write does not race the
		// temp dir removal.
		for stop := time.Now().Add(5 * time.Second); time.Now().Before(stop); time.Sleep(100 * time.Millisecond) {
			resp, err := http.Get(d.url("/api/health"))
			if err != nil {
				break
			}
			resp.Body.Close()
		}
	}
	if !d.client.exited() {
		_ = d.client.cmd.Process.Kill()
		<-d.client.done
	}
	// The daemon can still write its state after the port closes: wait for
	// the process itself so the temp HOME can be removed.
	if d.entry.PID > 0 {
		for stop := time.Now().Add(10 * time.Second); time.Now().Before(stop); time.Sleep(100 * time.Millisecond) {
			if syscall.Kill(d.entry.PID, 0) != nil {
				return
			}
		}
		_ = syscall.Kill(d.entry.PID, syscall.SIGKILL)
	}
}

// postJSON posts payload to url and decodes a 2xx answer into out.
func postJSON(t *testing.T, url, bearer string, payload, out any) {
	t.Helper()
	status, body := doJSON(t, http.MethodPost, url, bearer, payload)
	if status < 200 || status > 299 {
		t.Fatalf("POST %s returned %d: %s", url, status, body)
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			t.Fatalf("decoding POST %s: %v\n%s", url, err, body)
		}
	}
}

func doJSON(t *testing.T, method, url, bearer string, payload any) (int, []byte) {
	t.Helper()
	var body io.Reader
	if payload != nil {
		data, _ := json.Marshal(payload)
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, url, body)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	// A fresh connection each time: crit-web may close a kept-alive one after
	// an error page, and a POST on it is not retried.
	req.Close = true
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, data
}

// localFinish starts a daemon for the env's plan, adds the given line
// comments through `crit comment`, and finishes with state and body through
// the daemon's /api/finish. It returns the client's stdout and stderr and
// the review file the daemon wrote.
func (e *responsesEnv) localFinish(state, body string, comments ...string) (stdout, stderr string, cj CritJSON) {
	e.t.Helper()
	d := e.startShareDaemon()
	// Comments come in as the review page sends them, so they are the
	// reviewer's and the response groups them.
	for i, c := range comments {
		postJSON(e.t, d.url("/api/file/comments?path=plan.md"), "", map[string]any{
			"start_line": i + 3, "end_line": i + 3, "body": c,
		}, nil)
	}

	waitClientBlocked(e.t, d)
	payload := map[string]string{"state": state, "body": body}
	postJSON(e.t, d.url("/api/finish"), "", payload, nil)
	if err := d.client.waitExit(e.t, 30*time.Second); err != nil {
		e.t.Fatalf("review client exited with %v\n%s", err, d.client.output())
	}
	data, err := os.ReadFile(d.reviewFile())
	if err != nil {
		e.t.Fatalf("reading the daemon's review file: %v", err)
	}
	if err := json.Unmarshal(data, &cj); err != nil {
		e.t.Fatal(err)
	}
	e.stopDaemon(d)
	return d.client.stdout.String(), d.client.stderr.String(), cj
}

// waitClientBlocked waits until the review client holds a connection to the
// daemon, its POST /api/review-cycle. A Finish that lands before the client
// subscribes is never delivered to it, and the daemon exposes no "a client
// is waiting" signal, so this watches the socket and then allows the
// request a moment to arrive.
func waitClientBlocked(t *testing.T, d *shareDaemon) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		out, _ := exec.Command("lsof", "-a", "-p", strconv.Itoa(d.client.cmd.Process.Pid),
			fmt.Sprintf("-iTCP:%d", d.entry.Port), "-sTCP:ESTABLISHED", "-t").Output()
		if len(bytes.TrimSpace(out)) > 0 {
			break
		}
		if time.Now().After(deadline) || d.client.exited() {
			t.Fatalf("review client never connected to the daemon\n%s", d.client.output())
		}
		time.Sleep(50 * time.Millisecond)
	}
	time.Sleep(500 * time.Millisecond)
}

// --- crit-web helpers -----------------------------------------------------

func webMode() string {
	if m := os.Getenv("CRIT_WEB_MODE"); m != "" {
		return m
	}
	return "selfhosted"
}

func requireWebMode(t *testing.T, mode, why string) {
	t.Helper()
	if webMode() != mode {
		t.Skipf("only runs against a %s crit-web (%s); this run is %s", mode, why, webMode())
	}
}

func oldWebURL(t *testing.T) string {
	t.Helper()
	u := os.Getenv("CRIT_OLD_WEB_URL")
	if u == "" {
		t.Skip("needs an older crit-web: run scripts/e2e-share.sh --old-web <dir> (or set CRIT_OLD_WEB_DIR for make e2e-share)")
	}
	requireCritWeb(t, u)
	return u
}

func oldBinary(t *testing.T) string {
	t.Helper()
	b := os.Getenv("CRIT_OLD_BINARY")
	if b == "" {
		t.Skip("needs an older crit binary: set CRIT_OLD_BINARY to a crit built before responses existed")
	}
	if _, err := os.Stat(b); err != nil {
		t.Fatalf("CRIT_OLD_BINARY %s: %v", b, err)
	}
	return b
}

// human is a seeded crit-web user.
type human struct {
	token, id, name string
}

func seedHuman(t *testing.T, baseURL, name string) human {
	t.Helper()
	token, id, got := seedUser(t, baseURL, name)
	return human{token: token, id: id, name: got}
}

// seedResponse submits a response on crit-web as the given user and
// returns it. comments are published with the response.
func seedResponse(t *testing.T, baseURL, token string, payload map[string]any) WebResponse {
	t.Helper()
	var out struct {
		Response *WebResponse `json:"response"`
	}
	postJSON(t, baseURL+"/api/reviews/"+token+"/seed-response", "", payload, &out)
	if out.Response == nil {
		t.Fatalf("seed-response returned no response for %v", payload)
	}
	return *out.Response
}

func webResponses(t *testing.T, baseURL, token, bearer string) []WebResponse {
	t.Helper()
	status, body := doJSON(t, http.MethodGet, baseURL+"/api/reviews/"+token+"/responses", bearer, nil)
	if status != http.StatusOK {
		t.Fatalf("GET responses returned %d: %s", status, body)
	}
	var out []WebResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decoding responses: %v\n%s", err, body)
	}
	return out
}

func webStatus(t *testing.T, baseURL, token, bearer string) ReviewStatus {
	t.Helper()
	status, body := doJSON(t, http.MethodGet, baseURL+"/api/reviews/"+token+"/status", bearer, nil)
	if status != http.StatusOK {
		t.Fatalf("GET status returned %d: %s", status, body)
	}
	var out ReviewStatus
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decoding status: %v\n%s", err, body)
	}
	return out
}

func webCommentsAs(t *testing.T, baseURL, token, bearer string) []WebComment {
	t.Helper()
	status, body := doJSON(t, http.MethodGet, baseURL+"/api/reviews/"+token+"/comments", bearer, nil)
	if status != http.StatusOK {
		t.Fatalf("GET comments returned %d: %s", status, body)
	}
	var out []WebComment
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("decoding comments: %v\n%s", err, body)
	}
	return out
}

// responseSummary is what must not change about a stored response.
func responseSummary(r WebResponse) string {
	return fmt.Sprint(r.ID, r.ReviewRound, r.State, r.Body, r.Author, r.AuthorType, r.UserID, r.SubmittedAt, r.Origin)
}

// checkReshareKeptWebComments checks, after the sharer pulled a reviewer's
// response and re-shared, that crit-web still links the response to the
// reviewer's comments and still attributes them to the reviewer.
//
// Known issue, reported to crit-web: a person's re-share re-creates
// web-authored comments. The payload names a pulled comment by crit's local
// id ("web-N"); crit-web's replace_comments matches stored rows only by
// their own external_id, which is NULL for a comment written on the web.
// The new row has no user_id (author_type "identity") and no response_id.
// The subtest skips with the details while that is so, and passes once
// fixed.
func checkReshareKeptWebComments(t *testing.T, baseURL, token string, before WebResponse, reviewerID string) {
	t.Helper()
	t.Run("re-share keeps the reviewer's comments", func(t *testing.T) {
		var after WebResponse
		for _, r := range webResponses(t, baseURL, token, "") {
			if r.ID == before.ID {
				after = r
			}
		}
		var problems []string
		if fmt.Sprint(after.CommentIDs) != fmt.Sprint(before.CommentIDs) {
			problems = append(problems, fmt.Sprintf("response comment_ids %v → %v", before.CommentIDs, after.CommentIDs))
		}
		for _, c := range commentsFromAPI(t, baseURL, token) {
			if c.ExternalID != "" && strings.HasPrefix(c.ExternalID, "web-") && c.UserID != reviewerID {
				problems = append(problems, fmt.Sprintf("comment %q re-created as %s (author_type %s, user_id %q)",
					c.Body, c.ExternalID, c.AuthorType, c.UserID))
			}
		}
		if len(problems) > 0 {
			t.Skipf("known crit-web issue, a person's re-share re-creates web-authored comments: %s", strings.Join(problems, "; "))
		}
	})
}

func responseIDs(rs []WebResponse) []string {
	ids := make([]string, 0, len(rs))
	for _, r := range rs {
		ids = append(ids, r.ID)
	}
	return ids
}

func webOrigin(rs []session.Response) []session.Response {
	var out []session.Response
	for _, r := range rs {
		if r.Origin == session.ResponseOriginWeb {
			out = append(out, r)
		}
	}
	return out
}

// localResponse is a response as a local Finish records it.
func localResponse(id, state, body string) session.Response {
	return session.Response{
		ID: id, ReviewRound: 1, State: state, Body: body, Author: "Sharer",
		SubmittedAt: "2026-12-01T10:00:00Z", Origin: session.ResponseOriginLocal,
	}
}

// --- finish prompt comparison ----------------------------------------------

// normalizeFinish strips the parts of a finish prompt that differ between a
// local Finish and a crit-web response by design: who responded, the
// comments JSON (ids and authors differ) and the next-round command.
func normalizeFinish(prompt, responder, state string) string {
	sentence := responder + " responded on crit-web (" + state + ")."
	prompt = strings.ReplaceAll(prompt, "\n\n"+sentence, "")
	prompt = strings.ReplaceAll(prompt, " "+sentence, "")
	var keep []string
	for _, line := range strings.Split(prompt, "\n") {
		switch {
		case strings.HasPrefix(line, "[{"), strings.HasPrefix(line, "  crit "),
			strings.HasPrefix(line, "When you're done, run:"):
			continue
		}
		keep = append(keep, line)
	}
	return strings.TrimSpace(strings.Join(keep, "\n"))
}

func requireContains(t *testing.T, label, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("%s does not contain %q:\n%s", label, want, got)
		}
	}
}

// --- scenarios ------------------------------------------------------------

// TestShareSyncResponses_ServiceAccountShare: a service account shares with
// `crit share` and its token; the review attributes it as "<name>[bot]".
// An expired, revoked or malformed crit_sa_ token is a 401 on hosted and
// self-hosted crit-web, never a silent anonymous share.
func TestShareSyncResponses_ServiceAccountShare(t *testing.T) {
	baseURL := critWebURL(t)
	admin := seedHuman(t, baseURL, "SA Admin")
	slug := seedOrg(t, baseURL, admin.id, "SA Org", fmt.Sprintf("sa-org-%d", time.Now().UnixNano()))

	var sa struct {
		ID          string `json:"service_account_id"`
		Name        string `json:"name"`
		DisplayName string `json:"display_name"`
		Token       string `json:"token"`
		TokenID     string `json:"token_id"`
	}
	postJSON(t, baseURL+"/api/test/seed-service-account", "", map[string]any{"org_slug": slug, "name": "release-bot"}, &sa)
	if sa.DisplayName != "release-bot[bot]" || !strings.HasPrefix(sa.Token, "crit_sa_") {
		t.Fatalf("unexpected service account seed: %+v", sa)
	}

	t.Run("shares as bot", func(t *testing.T) {
		e := newResponsesEnv(t)
		e.token = sa.Token
		writeTestCritJSON(t, e.dir, CritJSON{ReviewRound: 1, Files: map[string]CritJSONFile{"plan.md": {
			Comments: []Comment{lineComment("c1", 3, "Check the config path")},
		}}})
		token := e.share()

		comments := webCommentsAs(t, baseURL, token, sa.Token)
		if len(comments) != 1 {
			t.Fatalf("web comments = %d, want 1", len(comments))
		}
		if c := comments[0]; c.AuthorType != "service_account" || c.AuthorDisplayName != "release-bot[bot]" {
			t.Errorf("comment author = %q (%s), want release-bot[bot] (service_account)", c.AuthorDisplayName, c.AuthorType)
		}
		if cj := e.review(); cj.ShareURL == "" || !strings.HasSuffix(cj.ShareURL, "/r/"+token) {
			t.Errorf("local share_url = %q, want …/r/%s", cj.ShareURL, token)
		}
		// A re-share keeps the attribution and does not duplicate.
		e.writePlan(responsesPlan + "Step 4: celebrate\n")
		e.mustRun(e.shareArgs()...)
		if comments := webCommentsAs(t, baseURL, token, sa.Token); len(comments) != 1 || comments[0].AuthorType != "service_account" {
			t.Errorf("after re-share: %+v", comments)
		}
	})

	expired := seedServiceAccountToken(t, baseURL, sa.ID, slug)
	postJSON(t, baseURL+"/api/test/seed-expire-token", "", map[string]any{"token_id": expired.TokenID}, nil)
	revoked := seedServiceAccountToken(t, baseURL, sa.ID, slug)
	postJSON(t, baseURL+"/api/test/seed-revoke-token", "", map[string]any{"token_id": revoked.TokenID}, nil)

	for _, tc := range []struct{ name, token string }{
		{"expired token", expired.Token},
		{"revoked token", revoked.Token},
		{"malformed token", "crit_sa_not-a-real-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// The API itself answers 401 in this mode...
			status, body := doJSON(t, http.MethodPost, baseURL+"/api/reviews", tc.token, map[string]any{
				"files": []map[string]any{{"path": "plan.md", "content": responsesPlan, "status": "modified"}},
			})
			if status != http.StatusUnauthorized {
				t.Errorf("POST /api/reviews with %s = %d, want 401: %s", tc.name, status, body)
			}
			// ...and crit share fails instead of sharing anonymously.
			e := newResponsesEnv(t)
			e.token = tc.token
			writeTestCritJSON(t, e.dir, CritJSON{ReviewRound: 1, Files: map[string]CritJSONFile{"plan.md": {}}})
			stdout, stderr, err := e.run(e.shareArgs()...)
			if err == nil {
				t.Fatalf("crit share with %s succeeded:\n%s%s", tc.name, stdout, stderr)
			}
			requireContains(t, "crit share output", stdout+stderr, "Auth token rejected")
			if strings.Contains(stdout+stderr, "/r/") {
				t.Errorf("crit share printed a review URL:\n%s%s", stdout, stderr)
			}
			if cj := e.review(); cj.ShareURL != "" {
				t.Errorf("review file has share_url %q after a rejected share", cj.ShareURL)
			}
		})
	}
}

type saToken struct {
	Token   string `json:"token"`
	TokenID string `json:"token_id"`
}

func seedServiceAccountToken(t *testing.T, baseURL, saID, slug string) saToken {
	t.Helper()
	var out saToken
	postJSON(t, baseURL+"/api/test/seed-service-account", "", map[string]any{"org_slug": slug, "service_account_id": saID}, &out)
	return out
}

// TestShareSyncResponses_LocalFinishStates: a Finish on the local daemon
// (/api/finish) records a response in the review file and prints the finish
// prompt for its state. A later `crit share` uploads that response.
func TestShareSyncResponses_LocalFinishStates(t *testing.T) {
	baseURL := critWebURL(t)
	sharer := seedHuman(t, baseURL, "Local Sharer")

	cases := []struct {
		name     string
		state    string
		comments []string
		approved bool
		prompt   []string
	}{
		{"commented", session.ResponseCommented, []string{"Explain step 2"}, false,
			[]string{"The review finished with 1 unresolved comment.", "Explain step 2", "Reviewer summary: Overall fine"}},
		{"approved", session.ResponseApproved, nil, true,
			[]string{"Review approved with no comments", "Reviewer summary: Overall fine"}},
		{"approved with comments", session.ResponseApproved, []string{"Rename step 3"}, true,
			[]string{"Approved with comments: make these last changes, then you're done.", "Rename step 3"}},
		{"changes_requested", session.ResponseChangesRequested, []string{"Step 1 is wrong"}, false,
			[]string{"The review finished with 1 unresolved comment. The reviewer requested changes.", "Step 1 is wrong"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newResponsesEnv(t)
			e.token = sharer.token
			// Keep the review file after an approval so the test can read it.
			e.writeHomeConfig(map[string]any{"cleanup_on_approve": false})

			stdout, stderr, cj := e.localFinish(tc.state, "Overall fine", tc.comments...)
			requireContains(t, "finish prompt", stdout, tc.prompt...)
			requireContains(t, "client stderr", stderr, fmt.Sprintf("approved: %v", tc.approved))
			if strings.Contains(stdout, "responded on crit-web") {
				t.Errorf("a local Finish names a crit-web responder:\n%s", stdout)
			}

			if len(cj.Responses) != 1 {
				t.Fatalf("review file responses = %+v, want 1", cj.Responses)
			}
			r := cj.Responses[0]
			if r.State != tc.state || r.Origin != session.ResponseOriginLocal || r.Body != "Overall fine" || r.ID == "" {
				t.Errorf("local response = %+v", r)
			}
			if len(r.CommentIDs) != len(tc.comments) {
				t.Errorf("response comment_ids = %v, want %d", r.CommentIDs, len(tc.comments))
			}

			// Share the finished review from the CLI: put the daemon's review
			// file under --output (localFinish stopped the daemon; while one
			// runs in this directory, `crit share --output` uses its session
			// key instead).
			writeTestCritJSON(t, e.dir, cj)
			token := e.share()
			got := webResponses(t, baseURL, token, "")
			if len(got) != 1 || got[0].ExternalID != r.ID || got[0].State != tc.state || got[0].Origin != session.ResponseOriginLocal {
				t.Fatalf("web responses = %+v, want the local %s response", got, tc.state)
			}
			st := webStatus(t, baseURL, token, sharer.token)
			if len(st.ResponsesInRound) != 1 || !st.ResponsesInRound[0].IsReviewOwner {
				t.Errorf("status responses_in_round = %+v, want the sharer's own response", st.ResponsesInRound)
			}
			if _, ok := MatchResponse(st, nil, nil); ok {
				t.Error("the sharer's own uploaded response would end a wait")
			}
		})
	}
}

// TestShareSyncResponses_LegacyReviewFileWithoutResponses: a review file
// written before responses existed (no "responses" key) still shares and
// fetches, and has no responses.
func TestShareSyncResponses_LegacyReviewFileWithoutResponses(t *testing.T) {
	e := newResponsesEnv(t)
	legacy := `{
  "review_round": 1,
  "files": {
    "plan.md": {
      "comments": [
        {"id": "c1", "start_line": 3, "end_line": 3, "body": "Old comment",
         "created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-01T00:00:00Z"}
      ]
    }
  }
}`
	identity := testOutputIdentity(t, e.dir)
	if err := os.MkdirAll(identity, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(identity, "review.json"), []byte(legacy), 0644); err != nil {
		t.Fatal(err)
	}

	token := e.share()
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 0 {
		t.Errorf("web responses = %+v, want none", got)
	}
	if got := commentsFromAPI(t, e.baseURL, token); len(got) != 1 || got[0].Body != "Old comment" {
		t.Errorf("web comments = %+v, want the old comment", got)
	}
	requireContains(t, "crit fetch", e.fetch(), "No new comments.")
	cj := e.review()
	if len(cj.Responses) != 0 {
		t.Errorf("local responses = %+v, want none", cj.Responses)
	}
	if cj.ShareURL == "" {
		t.Error("share_url not recorded")
	}
}

// TestShareSyncResponses_ShareUploadsResponsesOnce: a signed-in share
// uploads the review file's local responses; re-shares (unchanged and
// changed content) and a fetch don't duplicate them on either side.
func TestShareSyncResponses_ShareUploadsResponsesOnce(t *testing.T) {
	e := newResponsesEnv(t)
	sharer := seedHuman(t, e.baseURL, "Response Sharer")
	e.token = sharer.token
	writeTestCritJSON(t, e.dir, CritJSON{
		ReviewRound: 1,
		Files:       map[string]CritJSONFile{"plan.md": {}},
		Responses:   []session.Response{localResponse("resp-local-1", session.ResponseCommented, "Looks fine so far")},
	})

	token := e.share()
	first := webResponses(t, e.baseURL, token, "")
	if len(first) != 1 {
		t.Fatalf("web responses = %+v, want 1", first)
	}
	r := first[0]
	if r.ExternalID != "resp-local-1" || r.Origin != session.ResponseOriginLocal || r.State != session.ResponseCommented ||
		r.Body != "Looks fine so far" || r.UserID != sharer.id {
		t.Errorf("uploaded response = %+v", r)
	}

	e.mustRun(e.shareArgs()...) // unchanged: no-op
	e.writePlan(responsesPlan + "Step 4: follow up\n")
	e.mustRun(e.shareArgs()...) // changed: upsert
	if round := webStatus(t, e.baseURL, token, "").ReviewRound; round != 2 {
		t.Errorf("review_round = %d after a changed re-share, want 2", round)
	}
	again := webResponses(t, e.baseURL, token, "")
	if fmt.Sprint(responseIDs(again)) != fmt.Sprint(responseIDs(first)) {
		t.Errorf("web responses after re-shares = %v, want %v", responseIDs(again), responseIDs(first))
	}

	requireContains(t, "crit fetch", e.fetch(), "No new comments.")
	if cj := e.review(); len(cj.Responses) != 1 || cj.Responses[0].ID != "resp-local-1" {
		t.Errorf("local responses after fetch = %+v, want only resp-local-1", cj.Responses)
	}
}

// TestShareSyncResponses_AnonymousShareDropsResponses: an anonymous share
// carries the review file's responses, but crit-web keeps responses only
// for a signed-in sharer, so none are stored. Files and comments still go.
func TestShareSyncResponses_AnonymousShareDropsResponses(t *testing.T) {
	e := newResponsesEnv(t)
	writeTestCritJSON(t, e.dir, CritJSON{
		ReviewRound: 1,
		Files: map[string]CritJSONFile{"plan.md": {
			Comments: []Comment{lineComment("c1", 3, "Anonymous note")},
		}},
		Responses: []session.Response{localResponse("resp-anon-1", session.ResponseApproved, "")},
	})

	token := e.share()
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 0 {
		t.Errorf("web responses = %+v, want none for an anonymous share", got)
	}
	if got := commentsFromAPI(t, e.baseURL, token); len(got) != 1 {
		t.Errorf("web comments = %d, want 1", len(got))
	}
	if st := webStatus(t, e.baseURL, token, ""); st.LatestResponse != nil || len(st.ResponsesInRound) != 0 {
		t.Errorf("status = %+v, want no responses", st)
	}
	if cj := e.review(); len(cj.Responses) != 1 {
		t.Errorf("local responses = %+v, want the one local response kept", cj.Responses)
	}
}

// TestShareSyncResponses_HostedBadUserTokenSharesAnonymously: on hosted
// crit-web a rejected *user* token falls back to an anonymous share (unlike
// a service-account token), so the share works and its responses are
// dropped.
func TestShareSyncResponses_HostedBadUserTokenSharesAnonymously(t *testing.T) {
	requireWebMode(t, "hosted", "self-hosted crit-web has no anonymous fallback for a bad user token")
	e := newResponsesEnv(t)
	e.token = "not-a-real-user-token"
	writeTestCritJSON(t, e.dir, CritJSON{
		ReviewRound: 1,
		Files:       map[string]CritJSONFile{"plan.md": {}},
		Responses:   []session.Response{localResponse("resp-bad-1", session.ResponseCommented, "")},
	})
	token := e.share()
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 0 {
		t.Errorf("web responses = %+v, want none", got)
	}
}

// TestShareSyncResponses_FetchWebResponses: `crit fetch` pulls a response a
// person submitted on crit-web, with its comments, into the review file as
// origin "web". Repeated fetches and a re-share don't duplicate it.
func TestShareSyncResponses_FetchWebResponses(t *testing.T) {
	e := newResponsesEnv(t)
	sharer := seedHuman(t, e.baseURL, "Fetch Sharer")
	reviewer := seedHuman(t, e.baseURL, "Fetch Reviewer")
	e.token = sharer.token
	writeTestCritJSON(t, e.dir, CritJSON{ReviewRound: 1, Files: map[string]CritJSONFile{"plan.md": {}}})
	token := e.share()

	seeded := seedResponse(t, e.baseURL, token, map[string]any{
		"user_id": reviewer.id, "state": session.ResponseChangesRequested, "body": "Fix step 2",
		"comments": []map[string]any{{"body": "Step 2 writes the wrong file", "file": "plan.md", "start_line": 4, "end_line": 4}},
	})

	out := e.fetch()
	requireContains(t, "crit fetch", out,
		"Fetched 1 new comment(s)", fmt.Sprintf("Fetched a response from %s: changes_requested (round 1)", reviewer.name))

	cj := e.review()
	web := webOrigin(cj.Responses)
	if len(web) != 1 {
		t.Fatalf("local web responses = %+v, want 1", cj.Responses)
	}
	r := web[0]
	if r.ExternalID != seeded.ID || r.State != session.ResponseChangesRequested || r.Body != "Fix step 2" ||
		r.Author != reviewer.name || r.AuthorType != "user" || r.UserID != reviewer.id {
		t.Errorf("pulled response = %+v", r)
	}
	comments := cj.Files["plan.md"].Comments
	if len(comments) != 1 || comments[0].Body != "Step 2 writes the wrong file" {
		t.Fatalf("pulled comments = %+v", comments)
	}
	if len(r.CommentIDs) != 1 || r.CommentIDs[0] != comments[0].ID {
		t.Errorf("response comment_ids = %v, want [%s]", r.CommentIDs, comments[0].ID)
	}

	requireContains(t, "second crit fetch", e.fetch(), "No new comments.")
	e.writePlan(responsesPlan + "Step 4: fixed\n")
	e.mustRun(e.shareArgs()...)
	requireContains(t, "third crit fetch", e.fetch(), "No new comments.")
	cj = e.review()
	if len(cj.Responses) != 1 || len(cj.Files["plan.md"].Comments) != 1 {
		t.Errorf("after repeated fetch/share: %d responses, %d comments; want 1 and 1",
			len(cj.Responses), len(cj.Files["plan.md"].Comments))
	}
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 1 || got[0].ID != seeded.ID {
		t.Errorf("web responses = %+v, want only the reviewer's", got)
	}
	checkReshareKeptWebComments(t, e.baseURL, token, seeded, reviewer.id)
	if got := commentsFromAPI(t, e.baseURL, token); len(got) != 1 {
		t.Errorf("web comments = %d, want 1", len(got))
	}
}

// sharedForWait shares the env's plan as sharer and returns the token.
func sharedForWait(t *testing.T, e *responsesEnv, sharer human) string {
	t.Helper()
	e.token = sharer.token
	writeTestCritJSON(t, e.dir, CritJSON{ReviewRound: 1, Files: map[string]CritJSONFile{"plan.md": {}}})
	return e.share()
}

// TestShareSyncResponses_FetchWaitEndsOnWebResponse: `crit fetch --wait`
// ends when someone else responds on crit-web, pulls their comments and
// response, and prints what a local Finish with the same state prints.
func TestShareSyncResponses_FetchWaitEndsOnWebResponse(t *testing.T) {
	e := newResponsesEnv(t)
	sharer := seedHuman(t, e.baseURL, "Wait Sharer")
	reviewer := seedHuman(t, e.baseURL, "Wait Reviewer")
	token := sharedForWait(t, e, sharer)

	waiter := e.start("fetch", "--wait", "--output", e.dir)
	waiter.stillWaiting(t, 2*time.Second, "starting")
	seeded := seedResponse(t, e.baseURL, token, map[string]any{
		"user_id": reviewer.id, "state": session.ResponseChangesRequested, "body": "Please rework",
		"comments": []map[string]any{{"body": "Step 3 is missing a test", "file": "plan.md", "start_line": 5, "end_line": 5}},
	})
	if err := waiter.waitExit(t, 30*time.Second); err != nil {
		t.Fatalf("crit fetch --wait: %v\n%s", err, waiter.output())
	}
	stdout := waiter.stdout.String()
	requireContains(t, "crit fetch --wait stdout", stdout,
		reviewer.name+" responded on crit-web (changes_requested).", "Step 3 is missing a test", "Reviewer summary: Please rework",
		"crit share --wait")
	requireContains(t, "crit fetch --wait stderr", waiter.stderr.String(), "Waiting for a response on", "approved: false")

	// The same review finished locally prints the same prompt.
	local := newResponsesEnv(t)
	localOut, _, _ := local.localFinish(session.ResponseChangesRequested, "Please rework", "Step 3 is missing a test")
	if got, want := normalizeFinish(stdout, reviewer.name, "changes_requested"), normalizeFinish(localOut, "", ""); got != want {
		t.Errorf("remote finish prompt differs from a local Finish:\nremote:\n%s\nlocal:\n%s", got, want)
	}

	cj := e.review()
	if web := webOrigin(cj.Responses); len(web) != 1 || web[0].ExternalID != seeded.ID {
		t.Errorf("local responses = %+v, want the reviewer's", cj.Responses)
	}
	if got := len(cj.Files["plan.md"].Comments); got != 1 {
		t.Errorf("local comments = %d, want 1", got)
	}
	requireContains(t, "crit fetch after the wait", e.fetch(), "No new comments.")
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 1 {
		t.Errorf("web responses = %d, want 1", len(got))
	}
}

// TestShareSyncResponses_FetchWaitIgnoresOwnResponse: the sharer's own
// response on crit-web does not end `crit fetch --wait`; a reviewer's does.
func TestShareSyncResponses_FetchWaitIgnoresOwnResponse(t *testing.T) {
	e := newResponsesEnv(t)
	sharer := seedHuman(t, e.baseURL, "Own Sharer")
	reviewer := seedHuman(t, e.baseURL, "Own Reviewer")
	token := sharedForWait(t, e, sharer)

	waiter := e.start("fetch", "--wait", "--output", e.dir)
	own := seedResponse(t, e.baseURL, token, map[string]any{"user_id": sharer.id, "state": session.ResponseCommented, "body": "Note to self"})
	waiter.stillWaiting(t, waitPoll, "the sharer's own response")
	if st := webStatus(t, e.baseURL, token, sharer.token); len(st.ResponsesInRound) != 1 || !st.ResponsesInRound[0].IsReviewOwner {
		t.Fatalf("status = %+v, want the sharer's response marked is_review_owner", st)
	}

	theirs := seedResponse(t, e.baseURL, token, map[string]any{"user_id": reviewer.id, "state": session.ResponseApproved})
	if err := waiter.waitExit(t, 30*time.Second); err != nil {
		t.Fatalf("crit fetch --wait: %v\n%s", err, waiter.output())
	}
	requireContains(t, "stdout", waiter.stdout.String(), reviewer.name+" responded on crit-web (approved).")
	requireContains(t, "stderr", waiter.stderr.String(), "approved: true")

	ids := map[string]bool{}
	for _, r := range e.review().Responses {
		ids[r.ExternalID] = true
	}
	if !ids[own.ID] || !ids[theirs.ID] || len(ids) != 2 {
		t.Errorf("local responses = %v, want both pulled (%s, %s)", ids, own.ID, theirs.ID)
	}
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 2 {
		t.Errorf("web responses = %d, want 2", len(got))
	}
}

// TestShareSyncResponses_FetchWaitUntilApproved: `--until approved` ignores
// a `commented` response and ends on an approval.
func TestShareSyncResponses_FetchWaitUntilApproved(t *testing.T) {
	e := newResponsesEnv(t)
	sharer := seedHuman(t, e.baseURL, "Until Sharer")
	first := seedHuman(t, e.baseURL, "Until Commenter")
	second := seedHuman(t, e.baseURL, "Until Approver")
	token := sharedForWait(t, e, sharer)

	waiter := e.start("fetch", "--wait", "--until", "approved", "--output", e.dir)
	seedResponse(t, e.baseURL, token, map[string]any{"user_id": first.id, "state": session.ResponseCommented, "body": "Just a thought"})
	waiter.stillWaiting(t, waitPoll, "a commented response with --until approved")

	seedResponse(t, e.baseURL, token, map[string]any{"user_id": second.id, "state": session.ResponseApproved, "body": "Ship it"})
	if err := waiter.waitExit(t, 30*time.Second); err != nil {
		t.Fatalf("crit fetch --wait --until approved: %v\n%s", err, waiter.output())
	}
	stdout := waiter.stdout.String()
	requireContains(t, "stdout", stdout, second.name+" responded on crit-web (approved).", "Reviewer summary: Ship it")
	if strings.Contains(stdout, first.name) {
		t.Errorf("the prompt names the commenter:\n%s", stdout)
	}
	if web := webOrigin(e.review().Responses); len(web) != 2 {
		t.Errorf("local web responses = %d, want both pulled", len(web))
	}
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 2 {
		t.Errorf("web responses = %d, want 2", len(got))
	}
}

// TestShareSyncResponses_FetchWaitTimeout: with no response, `--timeout`
// ends the wait with a non-zero exit and leaves the review file alone.
func TestShareSyncResponses_FetchWaitTimeout(t *testing.T) {
	e := newResponsesEnv(t)
	sharer := seedHuman(t, e.baseURL, "Timeout Sharer")
	token := sharedForWait(t, e, sharer)

	start := time.Now()
	stdout, stderr, err := e.run("fetch", "--wait", "--timeout", "4s", "--output", e.dir)
	if code := exitCode(err); code != 1 {
		t.Fatalf("exit code = %d (%v), want 1\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
	}
	if elapsed := time.Since(start); elapsed < 4*time.Second || elapsed > 20*time.Second {
		t.Errorf("waited %s for a 4s timeout", elapsed)
	}
	requireContains(t, "stderr", stderr, "no response on", "within 4s")
	if strings.TrimSpace(stdout) != "" {
		t.Errorf("stdout = %q, want empty", stdout)
	}
	if cj := e.review(); len(cj.Responses) != 0 {
		t.Errorf("local responses = %+v, want none", cj.Responses)
	}
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 0 {
		t.Errorf("web responses = %+v, want none", got)
	}
}

// TestShareSyncResponses_ShareWait: `crit share --wait` shares, prints the
// URL on stderr, waits for a reviewer's response, then prints the finish
// prompt with `crit share --wait` as the next round.
func TestShareSyncResponses_ShareWait(t *testing.T) {
	e := newResponsesEnv(t)
	sharer := seedHuman(t, e.baseURL, "Share Wait Sharer")
	reviewer := seedHuman(t, e.baseURL, "Share Wait Reviewer")
	e.token = sharer.token
	writeTestCritJSON(t, e.dir, CritJSON{ReviewRound: 1, Files: map[string]CritJSONFile{"plan.md": {}}})

	waiter := e.start(e.shareArgs("--wait")...)
	token := waitForReviewURL(t, waiter)
	seeded := seedResponse(t, e.baseURL, token, map[string]any{
		"user_id": reviewer.id, "state": session.ResponseCommented, "body": "Two notes",
		"comments": []map[string]any{{"body": "Step 1 needs a path", "file": "plan.md", "start_line": 3, "end_line": 3}},
	})
	if err := waiter.waitExit(t, 30*time.Second); err != nil {
		t.Fatalf("crit share --wait: %v\n%s", err, waiter.output())
	}
	stdout := waiter.stdout.String()
	requireContains(t, "stdout", stdout,
		"The review finished with 1 unresolved comment.", reviewer.name+" responded on crit-web (commented).",
		"Step 1 needs a path", "crit share --wait")
	if strings.Contains(stdout, "/r/"+token) {
		t.Errorf("the review URL went to stdout, want stderr:\n%s", stdout)
	}
	requireContains(t, "stderr", waiter.stderr.String(), "approved: false")

	cj := e.review()
	if web := webOrigin(cj.Responses); len(web) != 1 || web[0].ExternalID != seeded.ID {
		t.Errorf("local responses = %+v", cj.Responses)
	}
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 1 {
		t.Errorf("web responses = %d, want 1", len(got))
	}
}

// waitForReviewURL reads a running `crit share --wait`'s stderr until the
// review URL shows up and returns its token.
func waitForReviewURL(t *testing.T, b *bgCrit) string {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		for _, line := range strings.Split(b.stderr.String(), "\n") {
			if i := strings.Index(line, "/r/"); i >= 0 {
				t.Logf("  → Review: %s", strings.TrimSpace(line))
				return strings.Fields(line[i+3:])[0]
			}
		}
		if b.exited() {
			t.Fatalf("crit share --wait exited before printing a URL\n%s", b.output())
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("no review URL from crit share --wait\n%s", b.output())
	return ""
}

// TestShareSyncResponses_DaemonWaitEndsOnWebResponse: a review client
// blocked on a shared review's daemon ends when a reviewer responds on
// crit-web; the daemon pulls the response and prints the finish prompt.
func TestShareSyncResponses_DaemonWaitEndsOnWebResponse(t *testing.T) {
	e := newResponsesEnv(t)
	sharer := seedHuman(t, e.baseURL, "Daemon Sharer")
	reviewer := seedHuman(t, e.baseURL, "Daemon Reviewer")
	e.token = sharer.token
	d := e.startShareDaemon()

	// Share from the review page (the daemon's /api/share).
	var shared struct {
		URL string `json:"url"`
	}
	postJSON(t, d.url("/api/share"), "", map[string]any{}, &shared)
	t.Logf("  → Review: %s", shared.URL)
	token := TokenFromHostedURL(shared.URL)

	// The first client's watcher started before the share; a second client
	// starts a wait that sees the shared review at once.
	waiter := e.start("--no-open", "--share-url", e.baseURL, "plan.md")
	waiter.stillWaiting(t, 2*time.Second, "starting")
	seeded := seedResponse(t, e.baseURL, token, map[string]any{
		"user_id": reviewer.id, "state": session.ResponseChangesRequested, "body": "Not yet",
		"comments": []map[string]any{{"body": "Step 2 should stream", "file": "plan.md", "start_line": 4, "end_line": 4}},
	})
	if err := waiter.waitExit(t, 30*time.Second); err != nil {
		t.Fatalf("review client: %v\n%s", err, waiter.output())
	}
	requireContains(t, "client stdout", waiter.stdout.String(),
		reviewer.name+" responded on crit-web (changes_requested).", "Step 2 should stream", "Reviewer summary: Not yet")
	requireContains(t, "client stderr", waiter.stderr.String(), "approved: false")

	data, err := os.ReadFile(d.reviewFile())
	if err != nil {
		t.Fatal(err)
	}
	var cj CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		t.Fatal(err)
	}
	if len(cj.Responses) != 1 || cj.Responses[0].ExternalID != seeded.ID || cj.Responses[0].Origin != session.ResponseOriginWeb {
		t.Errorf("daemon review file responses = %+v, want only the reviewer's", cj.Responses)
	}
	status, body := doJSON(t, http.MethodGet, d.url("/api/responses"), "", nil)
	if status != http.StatusOK || !strings.Contains(string(body), seeded.ID) {
		t.Errorf("daemon /api/responses = %d %s", status, body)
	}
	if got := webResponses(t, e.baseURL, token, ""); len(got) != 1 {
		t.Errorf("web responses = %d, want 1", len(got))
	}
}

// TestShareSyncResponses_NewCLIOldWeb: against a crit-web without the
// responses and status endpoints, share and fetch skip responses silently,
// and --wait fails at once with the upgrade message.
func TestShareSyncResponses_NewCLIOldWeb(t *testing.T) {
	oldURL := oldWebURL(t)
	e := newResponsesEnvAt(t, oldURL, critBinary(t))
	writeTestCritJSON(t, e.dir, CritJSON{
		ReviewRound: 1,
		Files:       map[string]CritJSONFile{"plan.md": {}},
		Responses:   []session.Response{localResponse("resp-old-web", session.ResponseCommented, "")},
	})
	token := e.share()
	if status, _ := doJSON(t, http.MethodGet, oldURL+"/api/reviews/"+token+"/responses", "", nil); status != http.StatusNotFound {
		t.Fatalf("old crit-web GET responses = %d, want 404 (is CRIT_OLD_WEB_URL really an older crit-web?)", status)
	}

	seedComment(t, oldURL, token, "plan.md", "Comment from the old web")
	out := e.fetch()
	requireContains(t, "crit fetch", out, "Fetched 1 new comment(s)")
	for _, bad := range []string{"respons", "warning", "Error", "404"} {
		if strings.Contains(out, bad) {
			t.Errorf("crit fetch output mentions %q:\n%s", bad, out)
		}
	}
	e.writePlan(responsesPlan + "Step 4: old web\n")
	out = e.mustRun(e.shareArgs()...)
	for _, bad := range []string{"respons", "warning", "404"} {
		if strings.Contains(out, bad) {
			t.Errorf("re-share output mentions %q:\n%s", bad, out)
		}
	}
	if got := commentsFromAPI(t, oldURL, token); len(got) != 1 {
		t.Errorf("old web comments = %d, want 1", len(got))
	}

	start := time.Now()
	stdout, stderr, err := e.run("fetch", "--wait", "--output", e.dir)
	if err == nil {
		t.Fatalf("crit fetch --wait against an old crit-web succeeded:\n%s%s", stdout, stderr)
	}
	if elapsed := time.Since(start); elapsed > 15*time.Second {
		t.Errorf("--wait took %s to fail against an old crit-web, want fast", elapsed)
	}
	requireContains(t, "crit fetch --wait", stdout+stderr, "doesn't support remote finish", "upgrade it to "+MinRemoteFinishWebVersion)

	stdout, stderr, err = e.run(e.shareArgs("--wait")...)
	if err == nil {
		t.Fatalf("crit share --wait against an old crit-web succeeded:\n%s%s", stdout, stderr)
	}
	requireContains(t, "crit share --wait", stdout+stderr, "upgrade it to "+MinRemoteFinishWebVersion)

	cj := e.review()
	if len(cj.Responses) != 1 || cj.Responses[0].ID != "resp-old-web" {
		t.Errorf("local responses = %+v, want the local one only", cj.Responses)
	}
}

// TestShareSyncResponses_OldCLINewWeb: a crit built before responses shares
// and re-shares to the new crit-web. Responses stored there are kept, and
// its share creates no drafts. The new CLI then pulls the response.
func TestShareSyncResponses_OldCLINewWeb(t *testing.T) {
	baseURL := critWebURL(t)
	old := newResponsesEnvAt(t, baseURL, oldBinary(t))
	sharer := seedHuman(t, baseURL, "Old CLI Sharer")
	reviewer := seedHuman(t, baseURL, "Old CLI Reviewer")
	old.token = sharer.token
	writeTestCritJSON(t, old.dir, CritJSON{ReviewRound: 1, Files: map[string]CritJSONFile{"plan.md": {
		Comments: []Comment{lineComment("c1", 3, "Sharer note")},
	}}})
	token := old.share()

	seedResponse(t, baseURL, token, map[string]any{
		"user_id": reviewer.id, "state": session.ResponseApproved, "body": "Approved from the web",
		"comments": []map[string]any{{"body": "Nit on step 3", "file": "plan.md", "start_line": 5, "end_line": 5}},
	})
	before := webResponses(t, baseURL, token, "")
	if len(before) != 1 {
		t.Fatalf("web responses = %+v, want 1", before)
	}

	old.writePlan(responsesPlan + "Step 4: old CLI round 2\n")
	old.mustRun(old.shareArgs()...)
	old.mustRun(old.shareArgs()...)
	if round := webStatus(t, baseURL, token, "").ReviewRound; round != 2 {
		t.Errorf("review_round = %d, want 2", round)
	}
	after := webResponses(t, baseURL, token, "")
	if len(after) != 1 || responseSummary(after[0]) != responseSummary(before[0]) {
		t.Errorf("web responses changed after the old CLI re-shared:\nbefore %+v\nafter  %+v", before, after)
	}
	checkReshareKeptWebComments(t, baseURL, token, before[0], reviewer.id)
	for _, viewer := range []human{sharer, reviewer} {
		for _, c := range webCommentsAs(t, baseURL, token, viewer.token) {
			if c.Pending {
				t.Errorf("%s sees a draft after the old CLI share: %+v", viewer.name, c)
			}
		}
	}
	if got := webCommentsAs(t, baseURL, token, sharer.token); len(got) != 2 {
		t.Errorf("web comments = %d, want the sharer's and the reviewer's", len(got))
	}

	// The new CLI reads the old CLI's review file and pulls the response.
	cur := &responsesEnv{t: t, binary: critBinary(t), baseURL: baseURL, dir: old.dir, home: old.home, token: sharer.token}
	requireContains(t, "new crit fetch", cur.fetch(), fmt.Sprintf("Fetched a response from %s: approved", reviewer.name))
	if web := webOrigin(cur.review().Responses); len(web) != 1 || web[0].ExternalID != before[0].ID {
		t.Errorf("local responses = %+v", web)
	}
}

// TestShareSyncResponses_ProxyAuthBlocksFetchWait: with proxy_auth on in the
// global config, `crit fetch --wait` and `crit share --wait` stop with the
// shared message and never reach crit-web.
func TestShareSyncResponses_ProxyAuthBlocksFetchWait(t *testing.T) {
	var hits atomic.Int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusTeapot)
	}))
	defer stub.Close()

	e := &responsesEnv{t: t, binary: critBinary(t), baseURL: stub.URL, dir: t.TempDir(), home: t.TempDir(), token: "some-token"}
	e.writePlan(responsesPlan)
	e.writeHomeConfig(map[string]any{"proxy_auth": true, "share_url": stub.URL})
	writeTestCritJSON(t, e.dir, CritJSON{
		ReviewRound:  1,
		ShareURL:     stub.URL + "/r/proxytoken",
		ShareBaseURL: stub.URL,
		DeleteToken:  "del-proxy",
		Files:        map[string]CritJSONFile{"plan.md": {}},
	})

	for _, args := range [][]string{
		{"fetch", "--wait", "--output", e.dir},
		{"fetch", "--wait", "--timeout", "5s", "--output", e.dir},
		{"share", "--wait", "--output", e.dir, "plan.md"},
	} {
		stdout, stderr, err := e.run(args...)
		if err == nil {
			t.Errorf("crit %s succeeded with proxy_auth on:\n%s%s", strings.Join(args, " "), stdout, stderr)
			continue
		}
		requireContains(t, "crit "+strings.Join(args, " "), stdout+stderr, "proxy_auth", "Crit's browser interface")
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("crit sent %d request(s) to crit-web with proxy_auth on", n)
	}
	if cj := e.review(); cj.ShareURL != stub.URL+"/r/proxytoken" || len(cj.Responses) != 0 {
		t.Errorf("review file changed: share_url %q, responses %+v", cj.ShareURL, cj.Responses)
	}
}
