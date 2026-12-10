package share

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/session"
)

// MinRemoteFinishWebVersion is the first crit-web release with the
// responses and status endpoints that remote finish needs.
const MinRemoteFinishWebVersion = "v0.12.0"

// ErrRemoteFinishUnsupported means crit-web answered 404 for the status
// endpoint of a review it still serves: an older crit-web.
var ErrRemoteFinishUnsupported = fmt.Errorf("this crit-web doesn't support remote finish, upgrade it to %s or newer", MinRemoteFinishWebVersion)

// ErrWaitTimeout means no matching response arrived before --timeout.
var ErrWaitTimeout = errors.New("timed out waiting for a response")

// DefaultStatusPollInterval is how often a wait polls crit-web's status
// endpoint. crit-web allows 60 status requests a minute per review and
// caller, so a few seconds leaves room for several waiters.
const DefaultStatusPollInterval = 3 * time.Second

// maxStatusBackoff caps the delay after crit-web answers 429.
const maxStatusBackoff = time.Minute

// StatusResponse is one entry of crit-web's GET /api/reviews/:token/status.
type StatusResponse struct {
	ID            string `json:"id"`
	State         string `json:"state"`
	Round         int    `json:"round,omitempty"`
	SubmittedAt   string `json:"submitted_at"`
	Author        string `json:"author"`
	AuthorType    string `json:"author_type"`
	AuthorUserID  string `json:"author_user_id"`
	Origin        string `json:"origin"`
	IsReviewOwner bool   `json:"is_review_owner"`
}

// ReviewStatus is crit-web's GET /api/reviews/:token/status body.
type ReviewStatus struct {
	ReviewRound      int              `json:"review_round"`
	LatestResponse   *StatusResponse  `json:"latest_response"`
	ResponsesInRound []StatusResponse `json:"responses_in_round"`
}

// Responder is how prompts name whoever submitted the response.
func (r StatusResponse) Responder() string {
	return responderName(r.Author, r.AuthorType)
}

// rateLimitedError is a 429 from the status endpoint.
type rateLimitedError struct{ retryAfter time.Duration }

func (e rateLimitedError) Error() string { return "crit-web rate limited the status check" }

// statusPoller polls one review's status endpoint. It sends the last ETag
// so an unchanged status costs crit-web a 304.
type statusPoller struct {
	apiURL    string
	authToken string
	client    *http.Client
	etag      string
	last      ReviewStatus
}

func newStatusPoller(shareURL, shareBaseURL, authToken string) (*statusPoller, error) {
	apiURL, err := reviewAPIURL(shareURL, shareBaseURL, "/status")
	if err != nil {
		return nil, err
	}
	return &statusPoller{
		apiURL:    apiURL,
		authToken: authToken,
		client:    &http.Client{Timeout: 15 * time.Second, CheckRedirect: config.SameOriginRedirectPolicy},
	}, nil
}

// poll returns the review's current status. A 404 comes back as
// ErrShareNotFound; the caller tells an older crit-web from a deleted
// review.
func (p *statusPoller) poll(ctx context.Context) (ReviewStatus, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiURL, nil)
	if err != nil {
		return ReviewStatus{}, fmt.Errorf("creating request: %w", err)
	}
	SetBearer(req, p.authToken)
	if p.etag != "" {
		req.Header.Set("If-None-Match", p.etag)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return ReviewStatus{}, fmt.Errorf("checking review status: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotModified:
		return p.last, nil
	case http.StatusNotFound:
		return ReviewStatus{}, ErrShareNotFound
	case http.StatusUnauthorized:
		return ReviewStatus{}, ErrShareUnauthorized
	case http.StatusTooManyRequests:
		return ReviewStatus{}, rateLimitedError{retryAfter: parseRetryAfter(resp.Header.Get("Retry-After"))}
	default:
		return ReviewStatus{}, fmt.Errorf("review status returned status %d", resp.StatusCode)
	}
	var st ReviewStatus
	if err := decodeJSONOrHTMLHint(resp, &st); err != nil {
		return ReviewStatus{}, err
	}
	p.etag = resp.Header.Get("ETag")
	p.last = st
	return st, nil
}

func parseRetryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs <= 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// WaitOptions configures WaitForRemoteResponse.
type WaitOptions struct {
	ShareURL     string
	ShareBaseURL string
	AuthToken    string
	// Known holds crit-web ids of responses that must not end the wait:
	// the ones the review file already had when the wait started.
	Known map[string]bool
	// Until narrows the states that end the wait; empty means any state.
	Until map[string]bool
	// Timeout ends the wait with ErrWaitTimeout; zero waits forever.
	Timeout time.Duration
	// Interval is the poll interval; zero means DefaultStatusPollInterval.
	Interval time.Duration
}

// KnownResponseIDs returns the crit-web ids of the responses a review file
// already has, for WaitOptions.Known.
func KnownResponseIDs(responses []session.Response) map[string]bool {
	known := make(map[string]bool, len(responses))
	for _, r := range responses {
		if r.ExternalID != "" {
			known[r.ExternalID] = true
		}
	}
	return known
}

// ParseUntilStates parses --until: a comma-separated list of response
// states. An empty value means any state.
func ParseUntilStates(v string) (map[string]bool, error) {
	out := make(map[string]bool)
	for _, part := range strings.Split(v, ",") {
		state := strings.TrimSpace(part)
		if state == "" {
			continue
		}
		if !session.ValidResponseState(state) {
			return nil, fmt.Errorf("invalid --until state %q (use commented, approved or changes_requested)", state)
		}
		out[state] = true
	}
	return out, nil
}

// MatchResponse picks the response that ends a wait: the first one in the
// current round from someone other than the sharer, not already known, in
// one of the until states. Responses that crit-web got from the sharer's
// own review file (origin "local") never count.
func MatchResponse(st ReviewStatus, known, until map[string]bool) (StatusResponse, bool) {
	for _, r := range st.ResponsesInRound {
		if r.IsReviewOwner || r.Origin == session.ResponseOriginLocal || known[r.ID] {
			continue
		}
		if len(until) > 0 && !until[r.State] {
			continue
		}
		return r, true
	}
	return StatusResponse{}, false
}

// WaitForRemoteResponse polls crit-web until a response matches (see
// MatchResponse), the context ends, or opts.Timeout passes. An older
// crit-web without the status endpoint fails at once with
// ErrRemoteFinishUnsupported.
func WaitForRemoteResponse(ctx context.Context, opts WaitOptions) (StatusResponse, error) {
	poller, err := newStatusPoller(opts.ShareURL, opts.ShareBaseURL, opts.AuthToken)
	if err != nil {
		return StatusResponse{}, err
	}
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = DefaultStatusPollInterval
	}
	delay := time.Duration(0)
	for {
		if err := sleepCtx(ctx, delay); err != nil {
			return StatusResponse{}, waitEndError(err)
		}
		st, err := poller.poll(ctx)
		if err == nil {
			if r, ok := MatchResponse(st, opts.Known, opts.Until); ok {
				return r, nil
			}
			delay = interval
			continue
		}
		delay, err = nextDelay(err, delay, interval, opts)
		if err != nil {
			return StatusResponse{}, waitEndError(err)
		}
	}
}

// nextDelay decides what a failed poll does: back off on 429, stop on a
// missing review or endpoint or rejected auth, and retry other errors (a
// network blip should not end a long wait).
func nextDelay(err error, delay, interval time.Duration, opts WaitOptions) (time.Duration, error) {
	var limited rateLimitedError
	switch {
	case errors.As(err, &limited):
		next := max(2*delay, interval, limited.retryAfter)
		return min(next, maxStatusBackoff), nil
	case errors.Is(err, ErrShareNotFound):
		return 0, classifyStatusNotFound(opts)
	case errors.Is(err, ErrShareUnauthorized), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return 0, err
	default:
		return interval, nil
	}
}

// classifyStatusNotFound tells an older crit-web (the review's comments are
// still served) from a review that is gone.
func classifyStatusNotFound(opts WaitOptions) error {
	_, err := fetchWebCommentsFromTarget(opts.ShareURL, opts.ShareBaseURL, map[string]bool{}, map[string]bool{}, map[string]string{}, opts.AuthToken, nil)
	if err == nil {
		return ErrRemoteFinishUnsupported
	}
	if errors.Is(err, ErrShareNotFound) {
		return ErrShareNotFound
	}
	return err
}

func waitEndError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return ErrWaitTimeout
	}
	return err
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d <= 0 {
		return nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
