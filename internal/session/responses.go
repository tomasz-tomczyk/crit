package session

import (
	"slices"
	"time"
)

// Response states. They match the states of a GitHub pull request review and
// of a crit-web response.
const (
	ResponseCommented        = "commented"
	ResponseApproved         = "approved"
	ResponseChangesRequested = "changes_requested"
)

// Response origins. A local response is written by Finish in this daemon; a
// web response came from crit-web through a pull.
const (
	ResponseOriginLocal = "local"
	ResponseOriginWeb   = "web"
)

// Response is one finished review: the reviewer's decision for a round, an
// optional summary, and the comments they wrote in that round. The review
// file keeps every response, oldest first.
type Response struct {
	ID          string `json:"id"`
	ReviewRound int    `json:"review_round"`
	State       string `json:"state"`
	Body        string `json:"body,omitempty"`
	Author      string `json:"author,omitempty"`
	// AuthorType is crit-web's "user" or "service_account" for a web
	// response; empty for a local one.
	AuthorType  string   `json:"author_type,omitempty"`
	UserID      string   `json:"user_id,omitempty"`
	SubmittedAt string   `json:"submitted_at"`
	CommentIDs  []string `json:"comment_ids,omitempty"`
	// ExternalID is the id the response has on the other side of a share:
	// crit-web's id for a web response. A local response is sent with its own
	// ID as external_id, so re-sharing it is idempotent.
	ExternalID string `json:"external_id,omitempty"`
	Origin     string `json:"origin"`
}

// ValidResponseState reports whether state is one of the three response
// states.
func ValidResponseState(state string) bool {
	switch state {
	case ResponseCommented, ResponseApproved, ResponseChangesRequested:
		return true
	}
	return false
}

// InferResponseState is the state of a finish that names none: approved when
// no comment is unresolved, otherwise commented. Older clients post
// /api/finish without a state and get this.
func InferResponseState(unresolved int) string {
	if unresolved == 0 {
		return ResponseApproved
	}
	return ResponseCommented
}

func randomResponseID() string { return randomID("resp_") }

// AddLocalResponse records a response from this daemon's reviewer for the
// current round and schedules a write. commentIDs are the comments the
// reviewer wrote in the round. It returns the stored response.
func (s *Session) AddLocalResponse(state, body, author, userID string, commentIDs []string) Response {
	s.mu.Lock()
	r := Response{
		ID:          randomResponseID(),
		ReviewRound: s.ReviewRound,
		State:       state,
		Body:        body,
		Author:      author,
		UserID:      userID,
		SubmittedAt: time.Now().UTC().Format(time.RFC3339),
		CommentIDs:  commentIDs,
		Origin:      ResponseOriginLocal,
	}
	s.responses = append(s.responses, r)
	s.mu.Unlock()
	s.scheduleWrite()
	return r
}

// Responses returns a copy of the session's responses, oldest first. It is
// never nil, so the JSON form is [] rather than null.
func (s *Session) Responses() []Response {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Response, len(s.responses))
	copy(out, s.responses)
	return out
}

// MergeResponses adds responses that came from elsewhere (crit-web through a
// pull) and schedules a write. It is idempotent: a response already known by
// ID or by ExternalID is skipped, so merging the same list twice changes
// nothing. It reports whether anything was added.
func (s *Session) MergeResponses(incoming []Response) bool {
	s.mu.Lock()
	merged, added := mergeResponseLists(s.responses, incoming)
	s.responses = merged
	s.mu.Unlock()
	if added {
		s.scheduleWrite()
		s.notify(SSEEvent{Type: "comments-changed"})
	}
	return added
}

// MergeResponsesInto adds incoming responses to a review file's list with
// the same idempotent rule as MergeResponses. It is for code that edits
// review.json without a daemon (a terminal pull). It reports whether anything
// was added.
func MergeResponsesInto(cj *CritJSON, incoming []Response) bool {
	var added bool
	cj.Responses, added = mergeResponseLists(cj.Responses, incoming)
	return added
}

// CommentIDsForRound returns the ids of the comments written in round by
// author (or with no author), leaving out comments carried forward from an
// earlier round. These are the comments a local response groups.
func (s *Session) CommentIDsForRound(round int, author string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var ids []string
	add := func(c Comment) {
		if c.CarriedForward || c.ReviewRound != round {
			return
		}
		if c.Author != "" && c.Author != author {
			return
		}
		ids = append(ids, c.ID)
	}
	for _, f := range s.Files {
		for _, c := range f.Comments {
			add(c)
		}
	}
	for _, c := range s.reviewComments {
		add(c)
	}
	return ids
}

// mergeResponseLists returns base plus the responses in extra that base does
// not have. Two responses are the same when their IDs match or when one's
// ExternalID matches the other's ID or ExternalID. Order is kept: base first,
// then new entries in the order they came.
func mergeResponseLists(base, extra []Response) (merged []Response, added bool) {
	if len(extra) == 0 {
		return base, false
	}
	known := make(map[string]struct{}, 2*len(base))
	for _, r := range base {
		addResponseKeys(known, r)
	}
	merged = slices.Clone(base)
	for _, r := range extra {
		if responseKnown(known, r) {
			continue
		}
		merged = append(merged, r)
		addResponseKeys(known, r)
		added = true
	}
	return merged, added
}

func addResponseKeys(known map[string]struct{}, r Response) {
	if r.ID != "" {
		known["id:"+r.ID] = struct{}{}
	}
	if r.ExternalID != "" {
		known["ext:"+r.ExternalID] = struct{}{}
	}
}

func responseKnown(known map[string]struct{}, r Response) bool {
	for _, key := range []string{r.ID, r.ExternalID} {
		if key == "" {
			continue
		}
		if _, ok := known["id:"+key]; ok {
			return true
		}
		if _, ok := known["ext:"+key]; ok {
			return true
		}
	}
	return false
}
