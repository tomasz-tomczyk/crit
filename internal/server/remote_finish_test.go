package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/session"
)

// fakeCritWeb serves one review's comments, responses and status. The
// status lists the responses in round 1.
type fakeCritWeb struct {
	mu        sync.Mutex
	responses []map[string]any
	status    []map[string]any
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
		switch {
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
