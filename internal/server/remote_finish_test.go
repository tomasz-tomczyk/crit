package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/session"
	"github.com/tomasz-tomczyk/crit/internal/share"
)

// fakeCritWeb serves one review's comments, responses and status. The
// status lists the responses in round 1. failPull makes the comments and
// responses endpoints fail; noStatus answers the status endpoint with 404,
// as a crit-web without remote finish does.
type fakeCritWeb struct {
	mu        sync.Mutex
	responses []map[string]any
	status    []map[string]any
	failPull  bool
	noStatus  bool
}

func (f *fakeCritWeb) addResponse(id, state, author string, owner bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.responses = append(f.responses, map[string]any{
		"id": id, "review_round": 1, "state": state, "body": "summary from " + author,
		"author": author, "author_type": "user", "origin": "web",
	})
	f.status = append(f.status, map[string]any{
		"id": id, "state": state, "author": author, "author_type": "user",
		"origin": "web", "is_review_owner": owner,
	})
}

func (f *fakeCritWeb) serve(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		isPull := strings.HasSuffix(r.URL.Path, "/comments") || strings.HasSuffix(r.URL.Path, "/responses")
		switch {
		case f.failPull && isPull:
			http.Error(w, "boom", http.StatusInternalServerError)
		case f.noStatus && strings.HasSuffix(r.URL.Path, "/status"):
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/comments"):
			_, _ = w.Write([]byte("[]"))
		case strings.HasSuffix(r.URL.Path, "/responses"):
			_ = json.NewEncoder(w).Encode(f.responses)
		case strings.HasSuffix(r.URL.Path, "/status"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"review_round": 1, "latest_response": nil, "responses_in_round": f.status,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

// startReviewCycle starts a waiting review-cycle client and returns the
// channel its response arrives on.
func startReviewCycle(t *testing.T, s *Server, sess *Session) <-chan *httptest.ResponseRecorder {
	t.Helper()
	sess.SetAwaitingFirstReview(true)
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/review-cycle", nil))
		done <- w
	}()
	waitForSubscriberCount(t, sess, 1)
	return done
}

// remoteFinishBody is the part of a review-cycle finish these tests check.
type remoteFinishBody struct {
	Approved bool             `json:"approved"`
	State    string           `json:"state"`
	Prompt   string           `json:"prompt"`
	Response session.Response `json:"response"`
}

// newRemoteFinishServer is a shared review served by web, polled every 10ms.
func newRemoteFinishServer(t *testing.T, web *fakeCritWeb) (*Server, *Session) {
	t.Helper()
	ts := web.serve(t)
	s, sess := newShareTestServer(t, ts.URL, true)
	s.remotePollInterval = 10 * time.Millisecond
	sess.SetSharedTarget(ts.URL+"/r/abc123", ts.URL, "delete-tok")
	return s, sess
}

// requireNoFinish fails if the review-cycle client returns within d.
func requireNoFinish(t *testing.T, done <-chan *httptest.ResponseRecorder, d time.Duration) {
	t.Helper()
	select {
	case w := <-done:
		t.Fatalf("review-cycle returned early: %s", w.Body.String())
	case <-time.After(d):
	}
}

// awaitFinish waits for the review-cycle client and decodes its finish.
func awaitFinish(t *testing.T, done <-chan *httptest.ResponseRecorder) remoteFinishBody {
	t.Helper()
	var w *httptest.ResponseRecorder
	select {
	case w = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("review-cycle did not return after a crit-web response")
	}
	var resp remoteFinishBody
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding %s: %v", w.Body.String(), err)
	}
	return resp
}

func TestReviewCycle_RemoteResponseFinishes(t *testing.T) {
	web := &fakeCritWeb{}
	ts := web.serve(t)
	s, sess := newShareTestServer(t, ts.URL, true)
	s.remotePollInterval = 10 * time.Millisecond
	sess.SetSharedTarget(ts.URL+"/r/abc123", ts.URL, "delete-tok")

	// Already pulled before the wait started: must not end it.
	web.addResponse("srv-old", "commented", "Bo", false)
	sess.MergeResponses([]session.Response{{ID: "web_srv-old", ExternalID: "srv-old", State: "commented", Origin: "web", ReviewRound: 1}})
	// The sharer's own response never ends the wait.
	web.addResponse("srv-own", "approved", "Me", true)

	done := startReviewCycle(t, s, sess)
	select {
	case w := <-done:
		t.Fatalf("review-cycle returned before a new response: %s", w.Body.String())
	case <-time.After(150 * time.Millisecond):
	}

	web.addResponse("srv-new", "changes_requested", "Ana", false)
	var w *httptest.ResponseRecorder
	select {
	case w = <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("review-cycle did not return after a crit-web response")
	}
	var resp struct {
		Approved bool             `json:"approved"`
		State    string           `json:"state"`
		Prompt   string           `json:"prompt"`
		Response session.Response `json:"response"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decoding %s: %v", w.Body.String(), err)
	}
	if resp.Approved || resp.State != "changes_requested" {
		t.Errorf("approved=%v state=%q, want changes_requested", resp.Approved, resp.State)
	}
	for _, want := range []string{"Ana responded on crit-web (changes_requested).", "Reviewer summary: summary from Ana"} {
		if !strings.Contains(resp.Prompt, want) {
			t.Errorf("prompt is missing %q:\n%s", want, resp.Prompt)
		}
	}
	if resp.Response.ExternalID != "srv-new" || resp.Response.Origin != session.ResponseOriginWeb {
		t.Errorf("response = %+v, want the pulled web response", resp.Response)
	}
	for _, r := range sess.Responses() {
		if r.Origin == session.ResponseOriginLocal {
			t.Errorf("a remote finish recorded a local response: %+v", r)
		}
	}
}

func TestRemoteWaitOptions(t *testing.T) {
	s, sess := newShareTestServer(t, "https://crit.example", true)
	if _, ok := s.remoteWaitOptions(sess, nil); ok {
		t.Error("an unshared review has something to poll")
	}
	sess.SetSharedTarget("https://crit.example/r/abc123", "https://crit.example", "del")
	opts, ok := s.remoteWaitOptions(sess, map[string]bool{"x": true})
	if !ok || opts.ShareURL != "https://crit.example/r/abc123" || !opts.Known["x"] {
		t.Errorf("opts = %+v, ok = %v", opts, ok)
	}
}

func TestClaimRemoteFinish_OnlyOnce(t *testing.T) {
	s, _ := newTestServer(t)
	if !s.claimRemoteFinish("r1") || s.claimRemoteFinish("r1") {
		t.Error("a crit-web response finished twice")
	}
	if !s.claimRemoteFinish("r2") {
		t.Error("a second response could not finish")
	}
}

func TestMergeResponsesEndpoint(t *testing.T) {
	body := `{"responses":[{"id":"srv-r1","review_round":1,"state":"approved","author":"Ana","origin":"web"}]}`
	tests := []struct {
		name       string
		method     string
		body       string
		shared     bool
		wantStatus int
		wantMerged int
	}{
		{"merges", http.MethodPost, body, true, http.StatusOK, 1},
		{"not shared", http.MethodPost, body, false, http.StatusBadRequest, 0},
		{"bad JSON", http.MethodPost, "{", true, http.StatusBadRequest, 0},
		{"wrong method", http.MethodGet, "", true, http.StatusMethodNotAllowed, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, sess := newShareTestServer(t, "https://crit.example", true)
			if tt.shared {
				sess.SetSharedTarget("https://crit.example/r/abc123", "https://crit.example", "del")
			}
			req := httptest.NewRequest(tt.method, "/api/responses/merge", strings.NewReader(tt.body))
			w := httptest.NewRecorder()
			s.ServeHTTP(w, req)
			if w.Code != tt.wantStatus {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
			if tt.wantStatus != http.StatusOK {
				return
			}
			var got map[string]int
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			if got["merged"] != tt.wantMerged {
				t.Errorf("merged = %d, want %d", got["merged"], tt.wantMerged)
			}
			// Merging the same responses again adds nothing.
			w = httptest.NewRecorder()
			s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/responses/merge", strings.NewReader(tt.body)))
			_ = json.Unmarshal(w.Body.Bytes(), &got)
			if got["merged"] != 0 || len(sess.Responses()) != 1 {
				t.Errorf("second merge = %d, responses = %d", got["merged"], len(sess.Responses()))
			}
		})
	}
}

func TestReviewCycle_RemoteFinishWhenPullFails(t *testing.T) {
	web := &fakeCritWeb{failPull: true}
	s, sess := newRemoteFinishServer(t, web)

	done := startReviewCycle(t, s, sess)
	web.addResponse("srv-a", "approved", "Ana", false)
	resp := awaitFinish(t, done)

	if !resp.Approved || resp.State != "approved" {
		t.Errorf("approved=%v state=%q, want approved", resp.Approved, resp.State)
	}
	r := resp.Response
	if r.ExternalID != "srv-a" || r.State != "approved" || r.Author != "Ana" || r.Origin != session.ResponseOriginWeb {
		t.Errorf("response = %+v, want one built from the status poll", r)
	}
	if !strings.Contains(resp.Prompt, "Ana responded on crit-web (approved).") {
		t.Errorf("prompt does not name the responder:\n%s", resp.Prompt)
	}
}

func TestReviewCycle_RemoteFinishSkipsClaimedResponse(t *testing.T) {
	web := &fakeCritWeb{}
	s, sess := newRemoteFinishServer(t, web)
	// Another waiting client already finished for srv-a.
	s.claimRemoteFinish("srv-a")
	web.addResponse("srv-a", "approved", "Ana", false)

	done := startReviewCycle(t, s, sess)
	requireNoFinish(t, done, 150*time.Millisecond)

	web.addResponse("srv-b", "changes_requested", "Bo", false)
	resp := awaitFinish(t, done)
	if resp.Response.ExternalID != "srv-b" || resp.State != "changes_requested" {
		t.Errorf("finished with %+v (state %q), want srv-b", resp.Response, resp.State)
	}
}

func TestReviewCycle_RemoteFinishKeepsWaitingAfterRenderFailure(t *testing.T) {
	web := &fakeCritWeb{}
	s, sess := newRemoteFinishServer(t, web)
	s.projectDir = sess.RepoRoot
	// Untrusted project prompts: the daemon refuses to render the finish.
	cfgPath := filepath.Join(sess.RepoRoot, ".crit.config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"prompts":{"on_finish_approved":"inline:custom"}}`), 0o644); err != nil {
		t.Fatal(err)
	}

	done := startReviewCycle(t, s, sess)
	web.addResponse("srv-a", "approved", "Ana", false)
	// Wait until the watcher has claimed srv-a, so the config is still
	// untrusted when it renders; a fixed sleep fails on a loaded machine.
	waitForClaim(t, s, "srv-a")
	requireNoFinish(t, done, 200*time.Millisecond)

	if err := os.Remove(cfgPath); err != nil {
		t.Fatal(err)
	}
	web.addResponse("srv-b", "commented", "Bo", false)
	resp := awaitFinish(t, done)
	if resp.Response.ExternalID != "srv-b" {
		t.Errorf("finished with %+v, want srv-b", resp.Response)
	}
}

func TestFinishFromRemote_RenderFailureReportsNoFinish(t *testing.T) {
	web := &fakeCritWeb{}
	s, sess := newRemoteFinishServer(t, web)
	s.projectDir = sess.RepoRoot
	if err := os.WriteFile(filepath.Join(sess.RepoRoot, ".crit.config.json"), []byte(`{"prompts":{"on_finish_approved":"inline:custom"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	web.addResponse("srv-a", "approved", "Ana", false)
	if s.finishFromRemote(sess, share.StatusResponse{ID: "srv-a", State: "approved", Author: "Ana", AuthorType: "user"}) {
		t.Error("finishFromRemote reported a finish it could not render")
	}
}

func TestWatchRemoteFinish_StopsOnOlderCritWeb(t *testing.T) {
	web := &fakeCritWeb{noStatus: true}
	s, sess := newRemoteFinishServer(t, web)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	returned := make(chan struct{})
	go func() {
		s.watchRemoteFinish(ctx, sess)
		close(returned)
	}()
	select {
	case <-returned:
	case <-ctx.Done():
		t.Fatal("watcher kept running against a crit-web without remote finish")
	}
	if ctx.Err() != nil {
		t.Fatal("watcher returned only because its context ended")
	}
}

func waitForClaim(t *testing.T, s *Server, id string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		s.remoteFinishMu.Lock()
		claimed := s.remoteFinishedIDs[id]
		s.remoteFinishMu.Unlock()
		if claimed {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("watcher never claimed %s", id)
}
