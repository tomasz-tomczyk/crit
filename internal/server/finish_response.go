package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/tomasz-tomczyk/crit/internal/session"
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
