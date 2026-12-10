// Package main is the share-transport E2E fixture: a minimal stand-in for a
// crit-web instance, implementing only the endpoints the local crit server
// calls when sharing (POST/PUT/DELETE /api/reviews and
// GET /api/reviews/:token/comments, /responses and /status).
//
// Its purpose is to let the share-transport Playwright project drive the real
// browser Share flow (share -> pull -> re-share -> unpublish) end to end
// without a Postgres-backed crit-web. Every /api request is recorded together
// with its Origin header, which is what makes the key regression assertion
// possible: browser-issued cross-origin fetches carry an Origin, requests
// proxied by the local Go server do not. See tests/share-transport.sharetransport.spec.ts.
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
)

// recordedRequest is one /api call the fixture received. Origin is the raw
// Origin header — empty for server-to-server calls, set for browser fetches.
type recordedRequest struct {
	Method  string `json:"method"`
	Path    string `json:"path"`
	Origin  string `json:"origin"`
	HasAuth bool   `json:"has_auth"`
}

type review struct {
	DeleteToken string            `json:"delete_token"`
	ReviewRound int               `json:"review_round"`
	Comments    []json.RawMessage `json:"comments"`
	Responses   []response        `json:"responses"`
}

// response is a response submitted on the hosted page, in the shape of
// crit-web's GET /api/reviews/:token/responses.
type response struct {
	ID          string `json:"id"`
	ReviewRound int    `json:"review_round"`
	State       string `json:"state"`
	Body        string `json:"body"`
	Author      string `json:"author"`
	AuthorType  string `json:"author_type"`
	SubmittedAt string `json:"submitted_at"`
	Origin      string `json:"origin"`
}

type fixture struct {
	origin string

	mu         sync.Mutex
	reviews    map[string]*review
	log        []recordedRequest
	nextToken  int
	failDelete bool
}

func main() {
	port := flag.Int("port", 0, "TCP port to listen on (0 = pick a free port)")
	flag.Parse()

	addr := fmt.Sprintf("127.0.0.1:%d", *port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("listen: %v", err)
	}

	f := &fixture{
		origin:  "http://" + ln.Addr().String(),
		reviews: map[string]*review{},
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/reviews", f.handleReviewsCollection)
	mux.HandleFunc("/api/reviews/", f.handleReviewByToken)
	mux.HandleFunc("/api/share-policy", f.handleSharePolicy)
	mux.HandleFunc("/__seed-comment", f.handleSeedComment)
	mux.HandleFunc("/__seed-response", f.handleSeedResponse)
	mux.HandleFunc("/__config", f.handleConfig)
	mux.HandleFunc("/__log", f.handleLog)
	mux.HandleFunc("/__reset", f.handleReset)

	// Stable stdout contract used by setup-fixtures-sharetransport.sh.
	fmt.Printf("listening on %s\n", f.origin)
	_ = os.Stdout.Sync()

	srv := &http.Server{Handler: mux}
	if err := srv.Serve(ln); err != nil && !strings.Contains(err.Error(), "Server closed") {
		log.Fatal(err)
	}
}

func (f *fixture) record(r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.log = append(f.log, recordedRequest{
		Method:  r.Method,
		Path:    r.URL.Path,
		Origin:  r.Header.Get("Origin"),
		HasAuth: r.Header.Get("Authorization") != "",
	})
}

// POST /api/reviews creates a review; DELETE /api/reviews unpublishes one.
func (f *fixture) handleReviewsCollection(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	switch r.Method {
	case http.MethodPost:
		f.createReview(w)
	case http.MethodDelete:
		f.deleteReview(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (f *fixture) createReview(w http.ResponseWriter) {
	f.mu.Lock()
	f.nextToken++
	token := fmt.Sprintf("tok%d", f.nextToken)
	f.reviews[token] = &review{DeleteToken: "del-" + token, ReviewRound: 1}
	f.mu.Unlock()

	writeJSON(w, http.StatusCreated, map[string]any{
		"url":          f.origin + "/r/" + token,
		"delete_token": "del-" + token,
	})
}

func (f *fixture) deleteReview(w http.ResponseWriter, r *http.Request) {
	var body struct {
		DeleteToken string `json:"delete_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failDelete {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "unpublish rejected by fixture"})
		return
	}
	for token, rev := range f.reviews {
		if rev.DeleteToken == body.DeleteToken {
			delete(f.reviews, token)
			w.WriteHeader(http.StatusNoContent)
			return
		}
	}
	// Unknown token — crit treats 404 as "already gone", i.e. success.
	w.WriteHeader(http.StatusNotFound)
}

// GET /api/reviews/:token/comments lists seeded comments, /responses the
// seeded responses and /status the responses in the current round (with an
// ETag); PUT /api/reviews/:token upserts the review and bumps its round.
func (f *fixture) handleReviewByToken(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	token, sub, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/reviews/"), "/")

	f.mu.Lock()
	rev, ok := f.reviews[token]
	f.mu.Unlock()
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}

	switch {
	case sub == "comments" && r.Method == http.MethodGet:
		f.mu.Lock()
		comments := append([]json.RawMessage{}, rev.Comments...)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, comments)
	case sub == "responses" && r.Method == http.MethodGet:
		f.mu.Lock()
		responses := append([]response{}, rev.Responses...)
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, responses)
	case sub == "status" && r.Method == http.MethodGet:
		f.writeStatus(w, r, rev)
	case sub == "" && r.Method == http.MethodPut:
		f.mu.Lock()
		rev.ReviewRound++
		round := rev.ReviewRound
		f.mu.Unlock()
		writeJSON(w, http.StatusOK, map[string]any{
			"url":          f.origin + "/r/" + token,
			"review_round": round,
			"changed":      true,
		})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// writeStatus answers GET /api/reviews/:token/status like crit-web: the
// responses in the current round, a strong ETag, and 304 on a match.
func (f *fixture) writeStatus(w http.ResponseWriter, r *http.Request, rev *review) {
	f.mu.Lock()
	inRound := []map[string]any{}
	for _, resp := range rev.Responses {
		if resp.ReviewRound != rev.ReviewRound {
			continue
		}
		inRound = append(inRound, map[string]any{
			"id": resp.ID, "state": resp.State, "submitted_at": resp.SubmittedAt,
			"author": resp.Author, "author_type": resp.AuthorType, "author_user_id": nil,
			"origin": resp.Origin, "is_review_owner": false,
		})
	}
	body, _ := json.Marshal(map[string]any{
		"review_round": rev.ReviewRound, "latest_response": nil, "responses_in_round": inRound,
	})
	f.mu.Unlock()

	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:8]) + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "no-store")
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

// POST /__seed-response?token=<token> stands in for someone submitting a
// response on the hosted page: {"id", "state", "body", "author"} lands in
// the review's current round.
func (f *fixture) handleSeedResponse(w http.ResponseWriter, r *http.Request) {
	var resp response
	if err := json.NewDecoder(r.Body).Decode(&resp); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	rev, ok := f.reviews[r.URL.Query().Get("token")]
	if !ok {
		http.Error(w, "unknown token", http.StatusNotFound)
		return
	}
	resp.ReviewRound = rev.ReviewRound
	resp.AuthorType = "user"
	resp.Origin = "web"
	resp.SubmittedAt = "2026-01-01T00:00:00Z"
	rev.Responses = append(rev.Responses, resp)
	w.WriteHeader(http.StatusNoContent)
}

// GET /api/share-policy — the local server proxies this to populate the org
// picker. An empty policy keeps the fixture in the anonymous/no-org path.
func (f *fixture) handleSharePolicy(w http.ResponseWriter, r *http.Request) {
	f.record(r)
	writeJSON(w, http.StatusOK, map[string]any{"orgs": []any{}})
}

// POST /__seed-comment?token=<token> appends a comment to the review, standing
// in for someone commenting in the browser on the hosted page.
func (f *fixture) handleSeedComment(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	raw, err := readAllJSON(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	rev, ok := f.reviews[token]
	if !ok {
		http.Error(w, "unknown token "+token, http.StatusNotFound)
		return
	}
	rev.Comments = append(rev.Comments, raw)
	w.WriteHeader(http.StatusNoContent)
}

// POST /__config toggles fault injection, e.g. {"fail_delete": true}.
func (f *fixture) handleConfig(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FailDelete bool `json:"fail_delete"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	f.failDelete = body.FailDelete
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fixture) handleLog(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	entries := append([]recordedRequest{}, f.log...)
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, entries)
}

func (f *fixture) handleReset(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	f.reviews = map[string]*review{}
	f.log = nil
	f.failDelete = false
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func readAllJSON(r *http.Request) (json.RawMessage, error) {
	var raw json.RawMessage
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&raw); err != nil {
		return nil, fmt.Errorf("decode body: %w", err)
	}
	return raw, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
