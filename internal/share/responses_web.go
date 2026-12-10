package share

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/session"
)

// WebResponse is one response as crit-web's GET /api/reviews/:token/responses
// returns it.
type WebResponse struct {
	ID                 string   `json:"id"`
	ReviewRound        int      `json:"review_round"`
	State              string   `json:"state"`
	Body               string   `json:"body"`
	Author             string   `json:"author"`
	AuthorType         string   `json:"author_type"`
	UserID             string   `json:"user_id"`
	SubmittedAt        string   `json:"submitted_at"`
	ExternalID         string   `json:"external_id"`
	Origin             string   `json:"origin"`
	CommentIDs         []string `json:"comment_ids"`
	CommentExternalIDs []string `json:"comment_external_ids"`
}

// reviewAPIURL is crit-web's /api/reviews/<token><suffix> for a shared
// review. shareBaseURL is the bound instance; empty means the share URL's
// own origin.
func reviewAPIURL(shareURL, shareBaseURL, suffix string) (string, error) {
	u, err := url.Parse(shareURL)
	if err != nil {
		return "", fmt.Errorf("invalid share URL: %w", err)
	}
	token := TokenFromHostedURL(shareURL)
	if token == "" {
		return "", fmt.Errorf("invalid share URL: missing /r/<token> path")
	}
	if shareBaseURL == "" {
		shareBaseURL = u.Scheme + "://" + u.Host
	}
	return strings.TrimRight(shareBaseURL, "/") + "/api/reviews/" + token + suffix, nil
}

// fetchWebResponses lists the review's responses on crit-web. A 404 is an
// older crit-web without responses, or a review that is gone; either way
// there is nothing to merge, and the comments fetch reports a missing review.
func fetchWebResponses(shareURL, shareBaseURL, authToken string) ([]WebResponse, error) {
	apiURL, err := reviewAPIURL(shareURL, shareBaseURL, "/responses")
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	SetBearer(req, authToken)

	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: config.SameOriginRedirectPolicy}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching remote responses: %w", err)
	}
	defer resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return nil, nil
	case http.StatusUnauthorized:
		return nil, ErrShareUnauthorized
	default:
		return nil, fmt.Errorf("remote responses returned status %d", resp.StatusCode)
	}
	var all []WebResponse
	if err := decodeJSONOrHTMLHint(resp, &all); err != nil {
		return nil, err
	}
	return all, nil
}

// newWebResponses drops the responses the review file already has: echoes
// of its own local responses (external_id is the local id) and web
// responses pulled before (the local copy's ExternalID is crit-web's id).
func newWebResponses(cj session.CritJSON, incoming []WebResponse) []WebResponse {
	known := make(map[string]bool, 2*len(cj.Responses))
	for _, r := range cj.Responses {
		known[r.ID] = true
		if r.ExternalID != "" {
			known[r.ExternalID] = true
		}
	}
	var out []WebResponse
	for _, wr := range incoming {
		if wr.ID == "" || known[wr.ID] || (wr.ExternalID != "" && known[wr.ExternalID]) {
			continue
		}
		out = append(out, wr)
	}
	return out
}

// WebResponsesToLocal converts crit-web responses into review-file responses
// with origin "web". A response crit-web got from this review file keeps its
// local id (crit-web's external_id), so merging skips it. Comment ids are
// mapped to local comment ids: comment_external_ids are already local ids,
// and comment_ids match the WebID of comments pulled from crit-web. Merge
// the comments first so the comments a response submitted are found.
func WebResponsesToLocal(cj session.CritJSON, incoming []WebResponse) []session.Response {
	byWebID := localIDsByWebID(cj)
	out := make([]session.Response, 0, len(incoming))
	for _, wr := range incoming {
		if wr.ID == "" || !session.ValidResponseState(wr.State) {
			continue
		}
		id := wr.ExternalID
		if id == "" {
			id = "web_" + wr.ID
		}
		out = append(out, session.Response{
			ID:          id,
			ReviewRound: wr.ReviewRound,
			State:       wr.State,
			Body:        wr.Body,
			Author:      wr.Author,
			AuthorType:  wr.AuthorType,
			UserID:      wr.UserID,
			SubmittedAt: wr.SubmittedAt,
			CommentIDs:  responseCommentIDs(wr, byWebID),
			ExternalID:  wr.ID,
			Origin:      session.ResponseOriginWeb,
		})
	}
	return out
}

func responseCommentIDs(wr WebResponse, byWebID map[string]string) []string {
	seen := make(map[string]bool)
	var ids []string
	add := func(id string) {
		if id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
		}
	}
	for _, ext := range wr.CommentExternalIDs {
		add(ext)
	}
	for _, webID := range wr.CommentIDs {
		add(byWebID[webID])
	}
	return ids
}

func localIDsByWebID(cj session.CritJSON) map[string]string {
	out := make(map[string]string)
	note := func(c session.Comment) {
		if c.WebID != "" {
			out[c.WebID] = c.ID
		}
	}
	for _, f := range cj.Files {
		for _, c := range f.Comments {
			note(c)
		}
	}
	for _, c := range cj.ReviewComments {
		note(c)
	}
	return out
}

// responderName is how prompts and CLI output name whoever submitted a
// response: the author's name, marked when a service account wrote it.
func responderName(author, authorType string) string {
	if author == "" {
		author = "a reviewer"
	}
	if authorType == "service_account" {
		return author + " (service account)"
	}
	return author
}
