package share

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/clicmd"
	"github.com/tomasz-tomczyk/crit/internal/review"
	"github.com/tomasz-tomczyk/crit/internal/session"
	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

// fakeWeb stands in for crit-web's comments, responses and status
// endpoints of one review ("tok").
type fakeWeb struct {
	mu        sync.Mutex
	comments  []WebComment
	responses []WebResponse
	status    ReviewStatus
	// statusCode overrides the status endpoint's answer (404, 429, ...).
	statusCode int
	// noResponses makes /responses answer 404 like an older crit-web.
	noResponses bool
	// afterPolls swaps in nextStatus after that many status polls.
	afterPolls  int
	nextStatus  *ReviewStatus
	statusPolls int
	ifNoneMatch []string
}

func (f *fakeWeb) serve(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/reviews/tok/comments":
			_ = json.NewEncoder(w).Encode(f.comments)
		case "/api/reviews/tok/responses":
			if f.noResponses {
				http.NotFound(w, r)
				return
			}
			_ = json.NewEncoder(w).Encode(f.responses)
		case "/api/reviews/tok/status":
			f.serveStatus(w, r)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(ts.Close)
	return ts
}

func (f *fakeWeb) serveStatus(w http.ResponseWriter, r *http.Request) {
	f.statusPolls++
	f.ifNoneMatch = append(f.ifNoneMatch, r.Header.Get("If-None-Match"))
	if f.statusCode != 0 {
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(f.statusCode)
		return
	}
	if f.nextStatus != nil && f.statusPolls > f.afterPolls {
		f.status = *f.nextStatus
		f.nextStatus = nil
	}
	body, _ := json.Marshal(f.status)
	etag := `"` + string(rune('a'+len(body)%26)) + `"`
	w.Header().Set("ETag", etag)
	if r.Header.Get("If-None-Match") == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	_, _ = w.Write(body)
}

func webStatusEntry(id, state, author string) StatusResponse {
	return StatusResponse{ID: id, State: state, Author: author, AuthorType: "user", Origin: session.ResponseOriginWeb}
}

func TestWebResponsesToLocal(t *testing.T) {
	cj := session.CritJSON{
		Files: map[string]session.CritJSONFile{
			"a.md": {Comments: []session.Comment{
				{ID: "c1"},
				{ID: "web-1", WebID: "srv-c2"},
			}},
		},
	}
	in := []WebResponse{
		{ID: "srv-r1", ReviewRound: 1, State: "approved", Author: "Me", ExternalID: "resp_local", Origin: "local"},
		{ID: "srv-r2", ReviewRound: 2, State: "changes_requested", Body: "fix", Author: "Ana", AuthorType: "service_account",
			CommentIDs: []string{"srv-c1", "srv-c2", "srv-unknown"}, CommentExternalIDs: []string{"c1"}},
		{ID: "srv-r3", State: "bogus"},
		{State: "approved"},
	}
	got := WebResponsesToLocal(cj, in)
	if len(got) != 2 {
		t.Fatalf("got %d responses, want 2: %+v", len(got), got)
	}
	if got[0].ID != "resp_local" || got[0].ExternalID != "srv-r1" || got[0].Origin != session.ResponseOriginWeb {
		t.Errorf("echo of a local response = %+v, want local id kept", got[0])
	}
	r := got[1]
	if r.ID != "web_srv-r2" || r.ExternalID != "srv-r2" || r.Body != "fix" || r.AuthorType != "service_account" {
		t.Errorf("web response = %+v", r)
	}
	if strings.Join(r.CommentIDs, ",") != "c1,web-1" {
		t.Errorf("CommentIDs = %v, want [c1 web-1]", r.CommentIDs)
	}
}

func TestNewWebResponses_SkipsKnown(t *testing.T) {
	cj := session.CritJSON{Responses: []session.Response{
		{ID: "resp_a"},
		{ID: "web_srv-b", ExternalID: "srv-b"},
	}}
	in := []WebResponse{
		{ID: "srv-a", ExternalID: "resp_a"}, // echo of a local response
		{ID: "srv-b"},                       // pulled before
		{ID: "srv-c"},                       // new
		{ID: ""},                            // malformed
	}
	got := newWebResponses(cj, in)
	if len(got) != 1 || got[0].ID != "srv-c" {
		t.Errorf("newWebResponses = %+v, want only srv-c", got)
	}
}

func writeShareReview(t *testing.T, cj session.CritJSON) string {
	t.Helper()
	critPath := fetchOutputIdentity(t, t.TempDir())
	data, err := json.Marshal(cj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(testutil.MustMkdirAll(review.ReviewPathsFor(critPath).Review), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return critPath
}

func TestFetchAndMerge_PullsResponsesAndSkipsDrafts(t *testing.T) {
	web := &fakeWeb{
		comments: []WebComment{
			{ID: "srv-c1", Body: "please fix", FilePath: "plan.md", StartLine: 1, EndLine: 1, Scope: "line", ReviewRound: 1},
			{ID: "srv-c2", Body: "a draft", FilePath: "plan.md", StartLine: 2, EndLine: 2, Scope: "line", Pending: true},
		},
		responses: []WebResponse{
			{ID: "srv-r1", ReviewRound: 1, State: "changes_requested", Body: "see comment", Author: "Ana", CommentIDs: []string{"srv-c1"}},
		},
	}
	ts := web.serve(t)
	critPath := writeShareReview(t, session.CritJSON{
		ShareURL: ts.URL + "/r/tok", ShareBaseURL: ts.URL,
		Files: map[string]session.CritJSONFile{"plan.md": {}},
	})

	cj, err := review.LoadCritJSON(critPath)
	if err != nil {
		t.Fatal(err)
	}
	fetched, err := fetchWebCommentsForReview(cj.ShareURL, ts.URL, cj, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(fetched.NewComments) != 1 || fetched.NewComments[0].Body != "please fix" {
		t.Fatalf("NewComments = %+v, want only the submitted comment", fetched.NewComments)
	}
	if err := mergeFetchedComments(critPath, fetched); err != nil {
		t.Fatal(err)
	}

	cj, err = review.LoadCritJSON(critPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cj.Responses) != 1 {
		t.Fatalf("responses = %+v, want 1", cj.Responses)
	}
	resp := cj.Responses[0]
	local := cj.Files["plan.md"].Comments[0]
	if resp.Origin != session.ResponseOriginWeb || resp.ExternalID != "srv-r1" || len(resp.CommentIDs) != 1 || resp.CommentIDs[0] != local.ID {
		t.Errorf("response = %+v, want origin web, external srv-r1, comment %s", resp, local.ID)
	}
	if local.WebID != "srv-c1" {
		t.Errorf("pulled comment WebID = %q, want srv-c1", local.WebID)
	}

	again, err := fetchWebCommentsForReview(cj.ShareURL, ts.URL, cj, "")
	if err != nil {
		t.Fatal(err)
	}
	if fetchHasUpdates(again) {
		t.Errorf("second fetch has updates: %+v", again)
	}
}

func TestFetchWebCommentsForReview_OlderServerWithoutResponses(t *testing.T) {
	web := &fakeWeb{noResponses: true, comments: []WebComment{{Body: "x", FilePath: "a.md", StartLine: 1, EndLine: 1}}}
	ts := web.serve(t)
	cj := session.CritJSON{ShareURL: ts.URL + "/r/tok", Files: map[string]session.CritJSONFile{}}
	fetched, err := fetchWebCommentsForReview(cj.ShareURL, ts.URL, cj, "")
	if err != nil {
		t.Fatalf("fetch against an older crit-web: %v", err)
	}
	if len(fetched.NewComments) != 1 || len(fetched.Responses) != 0 {
		t.Errorf("fetched = %+v", fetched)
	}
}

func TestMatchResponse(t *testing.T) {
	owner := webStatusEntry("r-owner", "approved", "Me")
	owner.IsReviewOwner = true
	echo := webStatusEntry("r-echo", "approved", "Me")
	echo.Origin = session.ResponseOriginLocal
	known := webStatusEntry("r-known", "approved", "Bo")
	commented := webStatusEntry("r-comment", "commented", "Ana")
	approved := webStatusEntry("r-approve", "approved", "Ana")

	tests := []struct {
		name   string
		round  []StatusResponse
		until  map[string]bool
		wantID string
	}{
		{"empty round", nil, nil, ""},
		{"owner, echo and known never count", []StatusResponse{owner, echo, known}, nil, ""},
		{"any state by default", []StatusResponse{owner, commented, approved}, nil, "r-comment"},
		{"until narrows the states", []StatusResponse{commented, approved}, map[string]bool{"approved": true}, "r-approve"},
		{"until with no match", []StatusResponse{commented}, map[string]bool{"changes_requested": true}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := MatchResponse(ReviewStatus{ResponsesInRound: tt.round}, map[string]bool{"r-known": true}, tt.until)
			if ok != (tt.wantID != "") || got.ID != tt.wantID {
				t.Errorf("MatchResponse = %q, %v; want %q", got.ID, ok, tt.wantID)
			}
		})
	}
}

func TestParseUntilStates(t *testing.T) {
	tests := []struct {
		in      string
		want    []string
		wantErr bool
	}{
		{"", nil, false},
		{"approved", []string{"approved"}, false},
		{" approved , changes_requested ,", []string{"approved", "changes_requested"}, false},
		{"approved,lgtm", nil, true},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			got, err := ParseUntilStates(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("got %v, want %v", got, tt.want)
			}
			for _, s := range tt.want {
				if !got[s] {
					t.Errorf("missing %q in %v", s, got)
				}
			}
		})
	}
}

func TestNextDelay(t *testing.T) {
	interval := time.Second
	tests := []struct {
		name    string
		err     error
		delay   time.Duration
		want    time.Duration
		wantErr error
	}{
		{"429 doubles the delay", rateLimitedError{}, 4 * time.Second, 8 * time.Second, nil},
		{"429 waits at least the interval", rateLimitedError{}, 0, interval, nil},
		{"429 honours Retry-After", rateLimitedError{retryAfter: 20 * time.Second}, time.Second, 20 * time.Second, nil},
		{"429 backoff is capped", rateLimitedError{}, 50 * time.Second, maxStatusBackoff, nil},
		{"auth rejected stops", ErrShareUnauthorized, 0, 0, ErrShareUnauthorized},
		{"network blips retry", errors.New("connection reset"), 0, interval, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := nextDelay(tt.err, tt.delay, interval, WaitOptions{})
			if !errors.Is(err, tt.wantErr) || (tt.wantErr == nil && err != nil) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("delay = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestWaitForRemoteResponse_UsesETagAndEndsOnResponse(t *testing.T) {
	web := &fakeWeb{
		status:     ReviewStatus{ReviewRound: 2},
		afterPolls: 3,
		nextStatus: &ReviewStatus{ReviewRound: 2, ResponsesInRound: []StatusResponse{webStatusEntry("srv-r1", "approved", "Ana")}},
	}
	ts := web.serve(t)
	got, err := WaitForRemoteResponse(context.Background(), WaitOptions{
		ShareURL: ts.URL + "/r/tok", ShareBaseURL: ts.URL, Interval: 5 * time.Millisecond, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != "srv-r1" || got.Responder() != "Ana" {
		t.Errorf("got %+v", got)
	}
	web.mu.Lock()
	defer web.mu.Unlock()
	if web.ifNoneMatch[0] != "" || web.ifNoneMatch[1] == "" {
		t.Errorf("If-None-Match = %q, want none on the first poll and the ETag after", web.ifNoneMatch)
	}
}

func TestWaitForRemoteResponse_Errors(t *testing.T) {
	tests := []struct {
		name    string
		web     *fakeWeb
		reviewP string
		wantErr error
	}{
		{"older crit-web fails fast", &fakeWeb{statusCode: http.StatusNotFound}, "tok", ErrRemoteFinishUnsupported},
		{"deleted review", &fakeWeb{}, "gone", ErrShareNotFound},
		{"timeout", &fakeWeb{status: ReviewStatus{ReviewRound: 1}}, "tok", ErrWaitTimeout},
		{"rate limited until timeout", &fakeWeb{statusCode: http.StatusTooManyRequests}, "tok", ErrWaitTimeout},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := tt.web.serve(t)
			_, err := WaitForRemoteResponse(context.Background(), WaitOptions{
				ShareURL: ts.URL + "/r/" + tt.reviewP, ShareBaseURL: ts.URL,
				Interval: 5 * time.Millisecond, Timeout: 200 * time.Millisecond,
			})
			if !errors.Is(err, tt.wantErr) {
				t.Errorf("err = %v, want %v", err, tt.wantErr)
			}
		})
	}
}

func TestParseFetchFlags_Wait(t *testing.T) {
	tests := []struct {
		name        string
		args        []string
		wantWait    bool
		wantTimeout time.Duration
		wantUntil   string
		wantErr     bool
	}{
		{"plain fetch", nil, false, 0, "", false},
		{"wait", []string{"--wait"}, true, 0, "", false},
		{"wait with options", []string{"--wait", "--timeout", "30m", "--until", "approved"}, true, 30 * time.Minute, "approved", false},
		{"timeout needs wait", []string{"--timeout", "1h"}, false, 0, "", true},
		{"until needs wait", []string{"--until", "approved"}, false, 0, "", true},
		{"bad duration", []string{"--wait", "--timeout", "soon"}, false, 0, "", true},
		{"bad state", []string{"--wait", "--until", "lgtm"}, false, 0, "", true},
		{"missing value", []string{"--wait", "--timeout"}, false, 0, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ff, err := parseFetchFlags(tt.args)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if tt.wantErr {
				return
			}
			if ff.wait.wait != tt.wantWait || ff.wait.timeout != tt.wantTimeout {
				t.Errorf("wait = %+v", ff.wait)
			}
			if tt.wantUntil != "" && !ff.wait.until[tt.wantUntil] {
				t.Errorf("until = %v, want %s", ff.wait.until, tt.wantUntil)
			}
		})
	}
}

func TestParseShareFlags_Wait(t *testing.T) {
	sf, err := parseShareFlags([]string{"--wait", "--until", "approved,changes_requested", "plan.md"})
	if err != nil {
		t.Fatal(err)
	}
	if !sf.wait.wait || !sf.wait.until["approved"] || len(sf.files) != 1 || sf.files[0] != "plan.md" {
		t.Errorf("flags = %+v", sf)
	}
	if _, err := parseShareFlags([]string{"--timeout", "5m", "plan.md"}); err == nil {
		t.Error("--timeout without --wait was accepted")
	}
}

func TestRunSharePreview_RejectsWait(t *testing.T) {
	err := RunShare([]string{"--preview", "page.html", "--wait"})
	var exitErr clicmd.ExitError
	if !errors.As(err, &exitErr) || !strings.Contains(err.Error(), "--wait") {
		t.Errorf("err = %v, want a usage error about --wait", err)
	}
}

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := fn()
	w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	return buf.String(), runErr
}

func TestRemoteWait_PrintsFinishPrompt(t *testing.T) {
	testutil.SetHome(t, t.TempDir())
	web := &fakeWeb{
		comments: []WebComment{{ID: "srv-c1", Body: "rename this", FilePath: "plan.md", StartLine: 1, EndLine: 1, Scope: "line", ReviewRound: 1}},
		responses: []WebResponse{{ID: "srv-r1", ReviewRound: 1, State: "changes_requested", Body: "One thing to fix.",
			Author: "Ana", CommentIDs: []string{"srv-c1"}}},
		status: ReviewStatus{ReviewRound: 1, ResponsesInRound: []StatusResponse{webStatusEntry("srv-r1", "changes_requested", "Ana")}},
	}
	ts := web.serve(t)
	critPath := writeShareReview(t, session.CritJSON{
		ShareURL: ts.URL + "/r/tok", ShareBaseURL: ts.URL,
		Files: map[string]session.CritJSONFile{"plan.md": {}},
	})

	rw := remoteWait{critPath: critPath, nextRound: "crit share --wait plan.md"}
	rw.target.URL = ts.URL
	out, err := captureStdout(t, rw.run)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"1 unresolved comment",
		"The reviewer requested changes.",
		"Ana responded on crit-web (changes_requested).",
		"Reviewer summary: One thing to fix.",
		"rename this",
		"crit share --wait plan.md",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("prompt is missing %q:\n%s", want, out)
		}
	}
}

func TestRemoteWait_Timeout(t *testing.T) {
	web := &fakeWeb{status: ReviewStatus{ReviewRound: 1}}
	ts := web.serve(t)
	critPath := writeShareReview(t, session.CritJSON{ShareURL: ts.URL + "/r/tok", Files: map[string]session.CritJSONFile{}})
	rw := remoteWait{critPath: critPath, flags: waitFlags{wait: true, timeout: 50 * time.Millisecond}}
	rw.target.URL = ts.URL
	err := rw.run()
	var exitErr clicmd.ExitError
	if !errors.As(err, &exitErr) || exitErr.Code != 1 || !strings.Contains(err.Error(), "no response on") {
		t.Errorf("err = %v, want exit 1 with a timeout message", err)
	}
}

func TestShareWaitCommand(t *testing.T) {
	got := shareWaitCommand([]string{"plan.md", "my notes.md"}, "abc", "")
	want := "crit share --wait --session abc plan.md 'my notes.md'"
	if got != want {
		t.Errorf("shareWaitCommand = %q, want %q", got, want)
	}
}

func TestFetchNextRound(t *testing.T) {
	files := session.CritJSON{Files: map[string]session.CritJSONFile{"b.md": {}, "a.md": {}}}
	if got := fetchNextRound(files, fetchFlags{}); got != "crit share --wait a.md b.md" {
		t.Errorf("files review: %q", got)
	}
	diff := session.CritJSON{BaseRef: "main", Files: map[string]session.CritJSONFile{"a.go": {}}}
	if got := fetchNextRound(diff, fetchFlags{}); got != "" {
		t.Errorf("diff review: %q, want none", got)
	}
}
