package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/review"
	"github.com/tomasz-tomczyk/crit/internal/session"
)

func postFinish(t *testing.T, s *Server, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/finish", strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	var resp map[string]any
	if w.Code == http.StatusOK {
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatalf("decoding finish response: %v", err)
		}
	}
	return w, resp
}

func TestFinish_ResponseState(t *testing.T) {
	tests := []struct {
		name         string
		addComment   bool
		body         string
		wantState    string
		wantApproved bool
		wantPrompt   string
		wantComments int
	}{
		{"no body, no comments infers approved", false, "", "approved", true, "Review approved with no comments", 0},
		{"no body, open comment infers commented", true, "", "commented", false, "1 unresolved comment", 1},
		{"empty object infers", true, "{}", "commented", false, "1 unresolved comment", 1},
		{"approved with comments", true, `{"state":"approved"}`, "approved", true, "Approved with comments: make these last changes, then you're done. Don't start another review round.", 1},
		{"changes requested", true, `{"state":"changes_requested"}`, "changes_requested", false, "The reviewer requested changes.", 1},
		{"commented with no comments", false, `{"state":"commented","body":"Thinking about it"}`, "commented", false, "Reviewer summary: Thinking about it", 0},
		{"approved with summary", false, `{"state":"approved","body":"  Ship it  "}`, "approved", true, "Reviewer summary: Ship it", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, sess := newTestServer(t)
			if tt.addComment {
				sess.AddComment("test.md", 1, 1, "", "fix this", "", "", "")
			}
			w, resp := postFinish(t, s, tt.body)
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
			}
			if resp["state"] != tt.wantState {
				t.Errorf("state = %v, want %s", resp["state"], tt.wantState)
			}
			if resp["approved"] != tt.wantApproved {
				t.Errorf("approved = %v, want %v", resp["approved"], tt.wantApproved)
			}
			prompt, _ := resp["prompt"].(string)
			if !strings.Contains(prompt, tt.wantPrompt) {
				t.Errorf("prompt = %q, want it to contain %q", prompt, tt.wantPrompt)
			}
			comments, _ := resp["comments"].([]any)
			if len(comments) != tt.wantComments {
				t.Errorf("comments = %d, want %d", len(comments), tt.wantComments)
			}
			response, _ := resp["response"].(map[string]any)
			if response["state"] != tt.wantState || response["origin"] != "local" {
				t.Errorf("response = %v, want state %s origin local", response, tt.wantState)
			}
		})
	}
}

func TestFinish_InvalidBody(t *testing.T) {
	for _, body := range []string{`{"state":"merge"}`, `not json`} {
		t.Run(body, func(t *testing.T) {
			s, _ := newTestServer(t)
			w, _ := postFinish(t, s, body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", w.Code)
			}
			if got := s.session.Load().Responses(); len(got) != 0 {
				t.Errorf("a rejected finish recorded %d responses", len(got))
			}
		})
	}
}

func TestFinish_RecordsResponseInReviewFile(t *testing.T) {
	s, sess := newTestServer(t)
	c, _ := sess.AddComment("test.md", 1, 1, "", "fix this", "", "", "")

	if w, _ := postFinish(t, s, `{"state":"changes_requested","body":"See notes"}`); w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}

	cj, err := review.LoadCritJSON(sess.CritJSONPath())
	if err != nil {
		t.Fatal(err)
	}
	if len(cj.Responses) != 1 {
		t.Fatalf("responses = %d, want 1", len(cj.Responses))
	}
	r := cj.Responses[0]
	if r.State != session.ResponseChangesRequested || r.Body != "See notes" || r.ReviewRound != sess.GetReviewRound() {
		t.Errorf("response = %+v", r)
	}
	if r.ID == "" || r.SubmittedAt == "" || r.Origin != session.ResponseOriginLocal {
		t.Errorf("response missing id, time or origin: %+v", r)
	}
	if len(r.CommentIDs) != 1 || r.CommentIDs[0] != c.ID {
		t.Errorf("comment_ids = %v, want [%s]", r.CommentIDs, c.ID)
	}
}

func TestResponsesEndpoint(t *testing.T) {
	s, _ := newTestServer(t)

	get := func() []session.Response {
		t.Helper()
		w := httptest.NewRecorder()
		s.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/responses", nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d", w.Code)
		}
		if strings.TrimSpace(w.Body.String()) == "null" {
			t.Fatal("responses must be [] not null")
		}
		var out []session.Response
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}

	if got := get(); len(got) != 0 {
		t.Fatalf("new review has %d responses", len(got))
	}
	postFinish(t, s, `{"state":"commented"}`)
	postFinish(t, s, `{"state":"approved"}`)
	got := get()
	if len(got) != 2 || got[0].State != "commented" || got[1].State != "approved" {
		t.Errorf("responses = %+v, want commented then approved", got)
	}

	w := httptest.NewRecorder()
	s.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/responses", nil))
	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("POST status = %d, want 405", w.Code)
	}
}
