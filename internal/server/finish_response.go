package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/tomasz-tomczyk/crit/internal/review"
	"github.com/tomasz-tomczyk/crit/internal/session"
	"github.com/tomasz-tomczyk/crit/internal/share"
)

// maxFinishBodyBytes caps the optional POST /api/finish body (state and
// summary).
const maxFinishBodyBytes = 1 << 20

// finishRequest is the optional JSON body of POST /api/finish. Older clients
// post no body; their finish gets the inferred state.
type finishRequest struct {
	State string `json:"state"`
	Body  string `json:"body"`
}

// finishDecision is what the reviewer decided at Finish: the response state
// and an optional summary.
type finishDecision struct {
	State   string
	Summary string
	// Responder names who responded on crit-web for a remote finish.
	Responder string
}

func (d finishDecision) approved() bool {
	return d.State == session.ResponseApproved
}

// decision resolves the request against the unresolved comment count. A
// missing state is inferred the way Finish always worked: approved when no
// comment is unresolved.
func (req finishRequest) decision(unresolved int) finishDecision {
	state := req.State
	if state == "" {
		state = session.InferResponseState(unresolved)
	}
	return finishDecision{State: state, Summary: req.Body}
}

func decodeFinishRequest(r *http.Request) (finishRequest, error) {
	var req finishRequest
	if r.Body == nil {
		return req, nil
	}
	data, err := io.ReadAll(http.MaxBytesReader(nil, r.Body, maxFinishBodyBytes))
	if err != nil {
		return req, fmt.Errorf("reading finish body: %w", err)
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return req, nil
	}
	if err := json.Unmarshal(data, &req); err != nil {
		return req, fmt.Errorf("invalid finish body: %w", err)
	}
	req.State = strings.TrimSpace(req.State)
	req.Body = strings.TrimSpace(req.Body)
	if req.State != "" && !session.ValidResponseState(req.State) {
		return req, fmt.Errorf("invalid state %q: want commented, approved or changes_requested", req.State)
	}
	return req, nil
}

// recordFinishResponse appends the reviewer's response for the current round
// to the review file. The comments it groups are the ones the reviewer wrote
// in this round. A failed write is logged: the agent still gets its prompt,
// and the next debounced write retries.
func (s *Server) recordFinishResponse(sess *Session, d finishDecision) session.Response {
	ids := sess.CommentIDsForRound(sess.GetReviewRound(), s.author)
	resp := sess.AddLocalResponse(d.State, d.Summary, s.author, s.authUserID(), ids)
	if err := sess.SyncWriteFiles(); err != nil {
		log.Printf("finish: writing response: %v", err)
	}
	return resp
}

// handleResponses lists the review's responses, oldest first, as a JSON array
// (empty, never null).
func (s *Server) handleResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, s.session.Load().Responses())
}

// handleMergeResponses merges responses the browser pulled from crit-web
// through the popup relay (proxy_auth). The body is {"responses": [...]} in
// crit-web's GET /api/reviews/:token/responses shape. Run it after the
// comments merge so the comments a response submitted map to local ids.
//
// POST /api/responses/merge
func (s *Server) handleMergeResponses(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
	var req struct {
		Responses []share.WebResponse `json:"responses"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return
	}
	sess := s.session.Load()
	if tokenFromHostedURL(sess.GetSharedURL()) == "" {
		s.writeJSONError(w, http.StatusBadRequest, "no shared review in this session")
		return
	}
	if err := sess.SyncWriteFiles(); err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	cj, err := review.LoadCritJSON(sess.CritJSONPath())
	if err != nil {
		s.writeJSONError(w, http.StatusInternalServerError, err.Error())
		return
	}
	before := len(sess.Responses())
	sess.MergeResponses(share.WebResponsesToLocal(cj, req.Responses))
	writeJSON(w, map[string]any{"merged": len(sess.Responses()) - before})
}
