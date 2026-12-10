package share

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/focus"
	"github.com/tomasz-tomczyk/crit/internal/review"
	"github.com/tomasz-tomczyk/crit/internal/session"
)

// DefaultShareURL is the production crit-web service URL, used as the fallback
// when no share URL is configured via flag, env, or config.
const DefaultShareURL = "https://crit.md"

// checkShareAllowed returns an error when the review at critPath is a live
// review. Sharing live reviews is deferred (v1 spec §Non-goals).
func checkShareAllowed(critPath string) error {
	data, err := os.ReadFile(session.ReviewPathsFor(critPath).Review)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var cj session.CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		return nil //nolint:nilerr // malformed review file: do not block share
	}
	if cj.ReviewType == "live" {
		return fmt.Errorf("crit share is not supported for live reviews in v1")
	}
	return nil
}

// checkGitHubSyncAllowed gates `crit pull` and `crit push` from running on
// live reviews. Live pins have no line anchors and cannot round-trip
// through GitHub PR review comments.
func checkGitHubSyncAllowed(cj session.CritJSON, op string) error {
	if cj.ReviewType == "live" {
		return fmt.Errorf("%s is not supported for live reviews", op)
	}
	return nil
}

var ErrShareUnauthorized = errors.New("auth token rejected by share service")
var ErrShareNotFound = errors.New("shared review not found")

// shareScope computes a hash of sorted file paths, used to detect when
// share state belongs to a different file set.
func ShareScope(paths []string) string {
	sorted := make([]string, len(paths))
	copy(sorted, paths)
	sort.Strings(sorted)
	h := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(h[:8]) // 16-char hex prefix is enough
}

// computeShareHash returns a short stable hash of the current share state:
// file contents (for change detection), comment resolution states and the
// local responses. If the hash equals LastShareHash in the review file,
// nothing has changed since the last push and no new round is needed.
func computeShareHash(files []ShareFile, comments []ShareComment, responses []session.Response) string {
	sorted := make([]ShareFile, len(files))
	copy(sorted, files)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Path < sorted[j].Path })

	sortedC := make([]ShareComment, len(comments))
	copy(sortedC, comments)
	sort.Slice(sortedC, func(i, j int) bool { return sortedC[i].ExternalID < sortedC[j].ExternalID })

	h := sha256.New()
	for _, f := range sorted {
		fmt.Fprintf(h, "file:%s:%s:%s\n", f.Path, f.Content, f.Status)
	}
	for _, c := range sortedC {
		fmt.Fprintf(h, "comment:%s:%v\n", c.ExternalID, c.Resolved)
	}
	// Responses are append-only and keep their order, so no sort is needed.
	// Without any, the hash is the same as before responses existed, so an
	// upgrade alone does not trigger a re-share.
	for _, r := range ShareResponses(responses) {
		fmt.Fprintf(h, "response:%s:%s\n", r.ExternalID, r.State)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

// ShareResponse is one local response in a share or upsert payload.
// ExternalID is the local response id, so crit-web can upsert it by
// [review_id, external_id] and a re-share does not duplicate it.
// CommentExternalIDs are the local ids of the comments it grouped, which are
// also those comments' external_id in the same payload.
type ShareResponse struct {
	ExternalID         string   `json:"external_id"`
	ReviewRound        int      `json:"review_round"`
	State              string   `json:"state"`
	Body               string   `json:"body,omitempty"`
	Author             string   `json:"author_display_name,omitempty"`
	SubmittedAt        string   `json:"submitted_at"`
	CommentExternalIDs []string `json:"comment_external_ids,omitempty"`
}

// ShareResponses converts the review file's responses to their wire form.
// Only local responses are sent: a web response came from crit-web and is
// already there.
func ShareResponses(responses []session.Response) []ShareResponse {
	var out []ShareResponse
	for _, r := range responses {
		if r.Origin == session.ResponseOriginWeb {
			continue
		}
		out = append(out, ShareResponse{
			ExternalID:         r.ID,
			ReviewRound:        r.ReviewRound,
			State:              r.State,
			Body:               r.Body,
			Author:             r.Author,
			SubmittedAt:        r.SubmittedAt,
			CommentExternalIDs: r.CommentIDs,
		})
	}
	return out
}

// AddResponses sets the optional top-level "responses" key of a share or
// upsert payload. It is left out when there are none, so the payload stays
// what older crit-web servers have always received; servers that do not know
// the key ignore it.
func AddResponses(payload map[string]any, responses []session.Response) {
	if wire := ShareResponses(responses); len(wire) > 0 {
		payload["responses"] = wire
	}
}

// LoadResponses returns the responses stored in the review file at critPath,
// or nil when it cannot be read.
func LoadResponses(critPath string) []session.Response {
	cj, err := review.LoadCritJSON(critPath)
	if err != nil {
		return nil
	}
	return cj.Responses
}

// ShareFile is an alias for session.ShareFile.
type ShareFile = session.ShareFile

// ShareReply represents a reply to include in the shared review.
//
// GitHubID is the GitHub PR review-comment ID this reply was synced from
// (zero when the reply originated locally). crit-web uses a non-zero value
// as the signal that the reply was imported from GitHub and renders an
// inline marker so re-sharers can tell synced replies apart from native
// crit replies. Encoded with `omitempty` so locally-authored replies stay
// indistinguishable on the wire (issue #370).
type ShareReply struct {
	Body       string `json:"body"`
	Author     string `json:"author_display_name,omitempty"`
	UserID     string `json:"user_id,omitempty"`
	ExternalID string `json:"external_id,omitempty"`
	GitHubID   int64  `json:"github_id,omitempty"`
	// WebID is crit-web's id for a reply that came from crit-web (see
	// ShareComment.WebID).
	WebID string `json:"web_id,omitempty"`
}

// ShareComment represents a comment to include in the shared review.
//
// GitHubID is the GitHub PR review-comment ID this comment was synced from
// (zero when the comment originated locally). crit-web treats any non-zero
// value as the GitHub-synced signal so it can paint a badge on the
// re-shared review. Encoded with `omitempty` so locally-authored comments
// produce identical wire output to before this field landed (issue #370).
//
// A non-zero github_id already discriminates GitHub-synced entries from
// native crit comments, so a separate `source` field would be redundant.
// If we add other sync sources (GitLab, Gerrit) later, we can introduce a
// `source` enum at that point.
type ShareComment struct {
	File        string             `json:"file,omitempty"`
	StartLine   int                `json:"start_line,omitempty"`
	EndLine     int                `json:"end_line,omitempty"`
	Body        string             `json:"body"`
	Quote       string             `json:"quote,omitempty"`
	QuoteOffset *int               `json:"quote_offset,omitempty"`
	Author      string             `json:"author_display_name,omitempty"`
	UserID      string             `json:"user_id,omitempty"`
	Scope       string             `json:"scope,omitempty"`
	ReviewRound int                `json:"review_round,omitempty"`
	Replies     []ShareReply       `json:"replies,omitempty"`
	ExternalID  string             `json:"external_id,omitempty"`
	Resolved    bool               `json:"resolved,omitempty"`
	GitHubID    int64              `json:"github_id,omitempty"`
	DOMAnchor   *session.DOMAnchor `json:"dom_anchor,omitempty"`
	// WebID is crit-web's id for a comment that came from crit-web. Its
	// external_id is crit's local id, which crit-web never stored, so a
	// re-share names the stored comment by this id and crit-web can keep its
	// author and response. Older crit-web ignores the key.
	WebID string `json:"web_id,omitempty"`
}

// shareFileEntries serializes ShareFile values into the JSON-friendly maps
// used by both POST and PUT payloads. Keeping a single helper prevents the
// two sites from drifting out of sync as new optional fields land.
func shareFileEntries(files []ShareFile) []map[string]any {
	entries := make([]map[string]any, len(files))
	for i, f := range files {
		entry := map[string]any{"path": f.Path, "content": f.Content}
		if f.Status != "" {
			entry["status"] = f.Status
		}
		if f.Generated {
			entry["generated"] = true
		}
		if f.Encoding != "" {
			entry["encoding"] = f.Encoding
		}
		if f.Lang != "" {
			entry["lang"] = f.Lang
		}
		if f.FileType != "" {
			entry["file_type"] = f.FileType
		}
		entries[i] = entry
	}
	return entries
}

// BuildSharePayload constructs the JSON payload for POST /api/reviews.
// repoName is the repository name crit shows in its header
// (session.SessionInfo.RepoName); it is sent as the top-level "repo_name" key
// and left out when empty (plan sessions, outside a repository).
func BuildSharePayload(files []ShareFile, comments []ShareComment, reviewRound int, cliArgs []string, org, visibility, reviewType, repoName string) map[string]any {
	fileList := shareFileEntries(files)
	if comments == nil {
		comments = []ShareComment{}
	}
	payload := map[string]any{
		"files":        fileList,
		"review_round": reviewRound,
		"comments":     comments,
	}
	if len(cliArgs) > 0 {
		payload["cli_args"] = cliArgs
	}
	if org != "" {
		payload["org"] = org
	}
	if visibility != "" {
		payload["visibility"] = visibility
	}
	if reviewType != "" {
		payload["review_type"] = reviewType
	}
	addRepoName(payload, repoName)
	return payload
}

// BuildUpsertPayload constructs the JSON payload for PUT /api/reviews/:token.
// repoName is sent as in BuildSharePayload.
func BuildUpsertPayload(files []ShareFile, comments []ShareComment, deleteToken string, reviewRound int, cliArgs []string, repoName string) map[string]any {
	fileList := shareFileEntries(files)
	if comments == nil {
		comments = []ShareComment{}
	}
	payload := map[string]any{
		"delete_token": deleteToken,
		"files":        fileList,
		"comments":     comments,
		"review_round": reviewRound,
	}
	if len(cliArgs) > 0 {
		payload["cli_args"] = cliArgs
	}
	addRepoName(payload, repoName)
	return payload
}

// addRepoName sets the optional top-level "repo_name" key.
func addRepoName(payload map[string]any, repoName string) {
	if repoName != "" {
		payload["repo_name"] = repoName
	}
}

// ShareReviewFilesResult is the outcome of a fresh share upload.
type ShareReviewFilesResult struct {
	URL         string
	DeleteToken string
	ReviewRound int
	Comments    []ShareComment
}

// LoadPreviewShareComments loads ALL of a preview session's comments and re-keys
// them to entryPath (the crawled HTML's payload path, see
// session.PreviewEntryPath). Preview DOM pins live in separate "live-route"
// FileEntries keyed by the iframe pathname (/preview-content), distinct from the
// previewed HTML's "code" entry — so comments must be loaded across EVERY
// session path (sessionPaths = Session.FilePathsSnapshot()), not just the HTML's,
// then collapsed onto the single crawl entry. Used by the proxy preview-payload
// and re-share upsert-payload builders; handleShare gets the same effect by
// passing all session paths through shareReviewFiles.
func LoadPreviewShareComments(critPath string, sessionPaths []string, fallbackAuthor, entryPath string) ([]ShareComment, int) {
	comments, reviewRound := LoadCommentsForShare(critPath, previewCommentPaths(sessionPaths, entryPath), fallbackAuthor)
	remapPreviewCommentFiles(comments, entryPath)
	return comments, reviewRound
}

// LoadShareComments loads the comments for a share payload. For a preview it
// loads across sessionPaths and re-keys them onto the crawl entry (always the
// first crawled file, files[0]) so crit-web attaches them. Otherwise it loads
// the comments for filePaths.
func LoadShareComments(critPath string, files []ShareFile, sessionPaths, filePaths []string, fallbackAuthor, reviewType string) ([]ShareComment, int) {
	if reviewType == "preview" && len(files) > 0 {
		return LoadPreviewShareComments(critPath, sessionPaths, fallbackAuthor, files[0].Path)
	}
	return LoadCommentsForShare(critPath, filePaths, fallbackAuthor)
}

// ShareFilePaths returns the Path of each file, in order.
func ShareFilePaths(files []ShareFile) []string {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	return paths
}

// legacyPreviewEntryKey is the payload path older CLIs used for every preview
// entry HTML. Comments pulled from those shares are stored under it locally.
const legacyPreviewEntryKey = "index.html"

// previewCommentPaths adds the keys pulled crit-web comments are stored under
// to the session paths: the entry path (which differs from the session path
// when the file is outside the session root) and the legacy "index.html".
// Without them, pulled comments never load and a re-share deletes them on
// crit-web, which replaces the comment set with what the CLI sends.
func previewCommentPaths(sessionPaths []string, entryPath string) []string {
	paths := make([]string, 0, len(sessionPaths)+2)
	paths = append(paths, sessionPaths...)
	return append(paths, entryPath, legacyPreviewEntryKey)
}

// remapPreviewCommentFiles re-keys per-file comments to entryPath so they attach to the crawled HTML entry in a preview share payload. Review-level
// comments (empty File) are left untouched. Preview is a single rendered page,
// so every per-file comment (including DOM pins on live-route entries) collapses
// onto the one previewed HTML.
func remapPreviewCommentFiles(comments []ShareComment, entryPath string) {
	for i := range comments {
		if comments[i].File != "" {
			comments[i].File = entryPath
		}
	}
}

// shareReviewFiles loads comments + cli_args from the review file at critPath
// and POSTs the files to crit-web. Used by both the CLI (`crit share`) and the
// server's POST /api/share endpoint so payload wiring stays in one place.
func ShareReviewFiles(critPath string, files []ShareFile, filePaths []string, svcURL, authToken, fallbackAuthor, org, visibility, reviewType, repoName string) (ShareReviewFilesResult, error) {
	return ShareReviewFilesWithCLIArgs(
		critPath, files, filePaths, svcURL, authToken, fallbackAuthor,
		LoadCliArgsFromReviewFile(critPath), org, visibility, reviewType, repoName,
	)
}

// ShareReviewFilesWithCLIArgs is ShareReviewFiles with caller-supplied CLI
// metadata. Server-backed sessions use it so a first share can preserve the
// live session arguments before review.json has been written.
func ShareReviewFilesWithCLIArgs(critPath string, files []ShareFile, filePaths []string, svcURL, authToken, fallbackAuthor string, cliArgs []string, org, visibility, reviewType, repoName string) (ShareReviewFilesResult, error) {
	// For a preview, filePaths are the session's on-disk paths, which is where
	// the comments are stored.
	comments, reviewRound := LoadShareComments(critPath, files, filePaths, filePaths, fallbackAuthor, reviewType)

	url, deleteToken, err := shareFilesToWeb(files, comments, LoadResponses(critPath), svcURL, reviewRound, authToken, cliArgs, org, visibility, reviewType, repoName)
	if err != nil {
		return ShareReviewFilesResult{}, err
	}
	return ShareReviewFilesResult{
		URL:         url,
		DeleteToken: deleteToken,
		ReviewRound: reviewRound,
		Comments:    comments,
	}, nil
}

// shareFilesToWeb uploads files to a crit-web instance and returns the share URL and delete token.
func shareFilesToWeb(files []ShareFile, comments []ShareComment, responses []session.Response, shareURL string, reviewRound int, authToken string, cliArgs []string, org, visibility, reviewType, repoName string) (string, string, error) {
	payload := BuildSharePayload(files, comments, reviewRound, cliArgs, org, visibility, reviewType, repoName)
	AddResponses(payload, responses)
	body, err := json.Marshal(payload)
	if err != nil {
		return "", "", fmt.Errorf("marshaling payload: %w", err)
	}

	req, err := http.NewRequest(http.MethodPost, shareURL+"/api/reviews", bytes.NewReader(body))
	if err != nil {
		return "", "", fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	SetBearer(req, authToken)

	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: config.SameOriginRedirectPolicy}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("posting to share service: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return "", "", ErrShareUnauthorized
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		var errBody struct {
			Error string `json:"error"`
		}
		if decErr := decodeJSONOrHTMLHint(resp, &errBody); decErr != nil {
			return "", "", decErr
		}
		if errBody.Error != "" {
			return "", "", fmt.Errorf("share service error: %s", errBody.Error)
		}
		return "", "", fmt.Errorf("share service returned status %d", resp.StatusCode)
	}

	var result struct {
		URL         string `json:"url"`
		DeleteToken string `json:"delete_token"`
	}
	if err := decodeJSONOrHTMLHint(resp, &result); err != nil {
		return "", "", err
	}
	return result.URL, result.DeleteToken, nil
}

// loadCliArgsFromReviewFile reads the review file and returns the stored cli_args.
// A missing file is treated as "no args"; other read or unmarshal errors are
// logged to stderr so they don't silently disappear.
func LoadCliArgsFromReviewFile(critPath string) []string {
	data, err := session.ReadFileShared(session.ReviewPathsFor(critPath).Review)
	if err != nil {
		if !os.IsNotExist(err) {
			fmt.Fprintf(os.Stderr, "warning: failed to load cli_args from review file: %v\n", err)
		}
		return nil
	}
	var cj session.CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		fmt.Fprintf(os.Stderr, "warning: failed to load cli_args from review file: %v\n", err)
		return nil
	}
	// A range/PR/MR review records its focus key ("range:<base>..<head>") so
	// `crit --session` can restore it. That is not a runnable crit argument,
	// and crit-web shows cli_args as a command to run, so it is not shared.
	if len(cj.CliArgs) == 1 {
		for _, prefix := range []string{"range:", "pr:", "mr:"} {
			if strings.HasPrefix(cj.CliArgs[0], prefix) {
				return nil
			}
		}
	}
	return cj.CliArgs
}

// unpublishFromWeb deletes a shared review from a crit-web instance.
// Returns nil if the review was deleted or was already gone (idempotent).
func UnpublishFromWeb(shareURL string, deleteToken string, authToken string) error {
	body, _ := json.Marshal(map[string]string{"delete_token": deleteToken})
	req, err := http.NewRequest(http.MethodDelete, shareURL+"/api/reviews", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	SetBearer(req, authToken)

	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: config.SameOriginRedirectPolicy}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("contacting share service: %w", err)
	}
	defer resp.Body.Close()

	// 204 = deleted, 404 = already gone — both are success
	if resp.StatusCode == http.StatusNoContent || resp.StatusCode == http.StatusNotFound {
		return nil
	}

	var errBody struct {
		Error string `json:"error"`
	}
	if decErr := decodeJSONOrHTMLHint(resp, &errBody); decErr != nil {
		return decErr
	}
	if errBody.Error != "" {
		return fmt.Errorf("share service error: %s", errBody.Error)
	}
	return fmt.Errorf("share service returned status %d", resp.StatusCode)
}

// decodeJSONOrHTMLHint reads up to 10MB from resp.Body, detects HTML
// responses (typical of an SSO reverse proxy intercepting the request with a
// login page), and either decodes the JSON into v or returns an actionable
// error pointing the user at proxy_auth=true.
//
// Replaces direct json.NewDecoder(resp.Body).Decode(&v) at every share
// network call site so the SSO failure path produces a meaningful error
// instead of a cryptic "invalid character '<'".
func decodeJSONOrHTMLHint(resp *http.Response, v any) error {
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 10*1024*1024))
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	trimmed := bytes.TrimLeft(raw, " \t\r\n")
	if bytes.HasPrefix(trimmed, []byte("<")) {
		return fmt.Errorf("crit-web returned an HTML page instead of JSON — likely behind an SSO reverse proxy. " +
			"Set 'proxy_auth': true in your crit config and use the browser UI to share")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("decode share response: %w", err)
	}
	return nil
}

// SetBearer sets the Authorization header to "Bearer <token>" when token is non-empty.
func SetBearer(req *http.Request, token string) {
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
}

// loadCommentsForShare reads the review file at critPath and returns unresolved
// ShareComment entries for the given file paths, plus the review round.
// fallbackAuthor is used when a comment has no Author set (typically cfg.Author).
//
// ExternalID is set so the server persists it on first insert and matches it
// on subsequent upserts. This enables round-trip carry-forward of `user_id`:
// replace_comments matches incoming attrs.external_id against the
// existing-by-external_id map and preserves the verified user_id when the
// re-sharer is anonymous (rules #3/#4 of the attribution table).
//
// Used for both the initial share and the upsert path — they need identical
// payloads, so they share this loader.
func LoadCommentsForShare(critPath string, filePaths []string, fallbackAuthor string) ([]ShareComment, int) {
	return loadCommentsFromCritJSON(critPath, filePaths, false, true, fallbackAuthor)
}

// commentToShareComment converts a session.Comment into a ShareComment, applying the
// includeResolved and setExternalID flags. The filePath and scope fields are
// set by the caller based on context. fallbackAuthor is used when c.Author is
// empty (typically cfg.Author).
//
// critPath is the v4 review identity (folder); it's used to locate the
// attachments dir so any attachments/<uuid>.<ext> markdown references in
// the body (or its replies) get rewritten to data: URIs before the share
// payload leaves the host. crit-web has no asset endpoint, so this
// inlining is the only way pasted screenshots survive a share. Passing
// "" disables inlining (used in unit tests that don't write attachments
// to disk).
func commentToShareComment(c session.Comment, filePath, scope, fallbackAuthor, critPath string, includeResolved, setExternalID bool) ShareComment {
	author := c.Author
	if author == "" {
		author = fallbackAuthor
	}
	sc := ShareComment{
		File:        filePath,
		StartLine:   c.StartLine,
		EndLine:     c.EndLine,
		Body:        session.InlineAttachmentsAsDataURIs(critPath, c.Body),
		Quote:       c.Quote,
		Author:      author,
		UserID:      c.UserID,
		Scope:       scope,
		GitHubID:    c.GitHubID,
		DOMAnchor:   c.DOMAnchor,
		QuoteOffset: c.QuoteOffset,
		WebID:       c.WebID,
	}
	if includeResolved {
		sc.Resolved = c.Resolved
	}
	if setExternalID {
		sc.ExternalID = c.ID
	}
	if c.ReviewRound >= 1 {
		sc.ReviewRound = c.ReviewRound
	}
	for _, r := range c.Replies {
		ra := r.Author
		if ra == "" {
			ra = fallbackAuthor
		}
		sr := ShareReply{
			Body:     session.InlineAttachmentsAsDataURIs(critPath, r.Body),
			Author:   ra,
			UserID:   r.UserID,
			GitHubID: r.GitHubID,
			WebID:    r.WebID,
		}
		if setExternalID {
			sr.ExternalID = r.ID
		}
		sc.Replies = append(sc.Replies, sr)
	}
	return sc
}

// loadCommentsFromCritJSON reads the review file at critPath and returns ShareComment
// entries for the given file paths, plus the review round. When includeResolved is true,
// resolved comments are included. When setExternalID is true, ExternalID is set
// from the local comment ID for round-trip tracking. fallbackAuthor fills missing
// Author fields (typically cfg.Author).
func loadCommentsFromCritJSON(critPath string, filePaths []string, includeResolved, setExternalID bool, fallbackAuthor string) ([]ShareComment, int) {
	data, err := session.ReadFileShared(session.ReviewPathsFor(critPath).Review)
	if err != nil {
		return nil, 1
	}
	var cj session.CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		return nil, 1
	}

	round := cj.ReviewRound
	if round < 1 {
		round = 1
	}

	pathSet := make(map[string]bool, len(filePaths))
	for _, p := range filePaths {
		pathSet[p] = true
	}

	var comments []ShareComment
	for filePath, cf := range cj.Files {
		if !pathSet[filePath] {
			continue
		}
		for _, c := range cf.Comments {
			if !includeResolved && c.Resolved {
				continue
			}
			scope := c.Scope
			comments = append(comments, commentToShareComment(c, filePath, scope, fallbackAuthor, critPath, includeResolved, setExternalID))
		}
	}
	for _, c := range cj.ReviewComments {
		if !includeResolved && c.Resolved {
			continue
		}
		comments = append(comments, commentToShareComment(c, "", "review", fallbackAuthor, critPath, includeResolved, setExternalID))
	}
	return comments, round
}

// WebReply is the shape of a reply nested inside a WebComment.
type WebReply struct {
	// ID is crit-web's id for the reply.
	ID                string `json:"id,omitempty"`
	Body              string `json:"body"`
	AuthorDisplayName string `json:"author_display_name"`
	UserID            string `json:"user_id"`
	AuthorType        string `json:"author_type,omitempty"`
}

// WebComment is the shape of a comment returned by GET /api/reviews/:token/comments.
// AuthorIdentity is retained for compatibility with existing crit-web responses
// and is treated as a session-owner token for anonymous web visitors. UserID
// is the verified user id, set when the comment was authored by a logged-in
// user (either CLI with bearer token or LiveView while signed in).
type WebComment struct {
	// ID is crit-web's id for the comment.
	ID                string             `json:"id,omitempty"`
	Body              string             `json:"body"`
	FilePath          string             `json:"file_path"`
	StartLine         int                `json:"start_line"`
	EndLine           int                `json:"end_line"`
	ReviewRound       int                `json:"review_round"`
	Resolved          bool               `json:"resolved"`
	ResolvedRound     int                `json:"resolved_round"`
	ExternalID        string             `json:"external_id"`
	AuthorDisplayName string             `json:"author_display_name"`
	AuthorIdentity    string             `json:"author_identity"`
	UserID            string             `json:"user_id"`
	AuthorType        string             `json:"author_type,omitempty"`
	Quote             string             `json:"quote"`
	QuoteOffset       *int               `json:"quote_offset,omitempty"`
	Scope             string             `json:"scope"`
	Replies           []WebReply         `json:"replies"`
	DOMAnchor         *session.DOMAnchor `json:"dom_anchor,omitempty"`
	Anchor            string             `json:"anchor,omitempty"`
	Drifted           bool               `json:"drifted,omitempty"`
	// Pending marks a draft: a comment its author has not submitted with a
	// response yet. Pulls skip drafts.
	Pending bool `json:"pending,omitempty"`
	// ResponseID is the crit-web response that submitted the comment.
	ResponseID string `json:"response_id,omitempty"`
}

// buildLocalFingerprintIndex returns both the fingerprint set and a map from
// fingerprint to local comment ID. The ID map lets callers look up the local
// comment when a web comment matches by fingerprint (so replies can be merged
// instead of dropped). It also maps webIDKey(c.WebID) to the local ID for
// comments pulled from crit-web.
func buildLocalFingerprintIndex(cj session.CritJSON) (map[string]bool, map[string]string) {
	fps := make(map[string]bool)
	ids := make(map[string]string)
	add := func(key string, c session.Comment) {
		fps[key] = true
		if c.ID == "" {
			return
		}
		ids[key] = c.ID
		if c.WebID != "" {
			ids[webIDKey(c.WebID)] = c.ID
		}
	}
	for path, f := range cj.Files {
		for _, c := range f.Comments {
			add(fmt.Sprintf("%s|%s|%d|%d", c.Body, path, c.StartLine, c.EndLine), c)
		}
	}
	for _, c := range cj.ReviewComments {
		add(c.Body+"||0|0", c)
	}
	return fps, ids
}

// webIDKey is the localFingerprintIDs key for a comment's crit-web id. The
// NUL byte keeps it apart from body fingerprint keys.
func webIDKey(webID string) string {
	return "web_id\x00" + webID
}

// fetchWebCommentsResult holds both new comments and reply updates for existing ones.
type fetchWebCommentsResult struct {
	NewComments  []WebComment
	ReplyUpdates map[string][]WebReply      // external_id -> replies from web
	Placements   map[string]session.Comment // local comment ID -> carried line, anchor, drifted
	Responses    []WebResponse              // responses the review file does not have yet
}

// fetchWebComments fetches all comments from crit-web, returning new comments
// and reply updates for existing comments that have replies added on the web.
// localFingerprintIDs maps body+file+line fingerprints to the local comment ID,
// so that web comments matching a previously-imported web-N comment by
// fingerprint can have their replies merged instead of dropped.
func fetchWebComments(shareURL string, localIDs map[string]bool, localFingerprints map[string]bool, localFingerprintIDs map[string]string, authToken string) (fetchWebCommentsResult, error) {
	return fetchWebCommentsFromTarget(shareURL, "", localIDs, localFingerprints, localFingerprintIDs, authToken, nil)
}

// fetchWebCommentsForReview fetches web comments for the review in cj and
// also reports placements crit-web carried for local comments. A placement
// is only taken for a comment still on the lines it was last shared with
// (cj.SharedLines); a comment the local carry moved since keeps its local
// placement.
func fetchWebCommentsForReview(shareURL, shareBaseURL string, cj session.CritJSON, authToken string) (fetchWebCommentsResult, error) {
	localIDs := buildLocalIDSet(cj)
	localFingerprints, localFingerprintIDs := buildLocalFingerprintIndex(cj)
	result, err := fetchWebCommentsFromTarget(shareURL, shareBaseURL, localIDs, localFingerprints, localFingerprintIDs, authToken, localCommentsByID(cj))
	if err != nil {
		return result, err
	}
	responses, err := fetchWebResponses(shareURL, shareBaseURL, authToken)
	if errors.Is(err, ErrShareUnauthorized) {
		return result, err
	}
	if err != nil {
		// Comments still merge; the responses come with the next pull.
		fmt.Fprintf(os.Stderr, "warning: %v\n", err)
	}
	result.Responses = newWebResponses(cj, responses)
	return result, nil
}

func fetchWebCommentsFromTarget(shareURL, shareBaseURL string, localIDs map[string]bool, localFingerprints map[string]bool, localFingerprintIDs map[string]string, authToken string, locals map[string]session.Comment) (fetchWebCommentsResult, error) {
	var result fetchWebCommentsResult
	result.ReplyUpdates = make(map[string][]WebReply)
	result.Placements = make(map[string]session.Comment)

	token := TokenFromHostedURL(shareURL)
	u, err := url.Parse(shareURL)
	if err != nil {
		return result, fmt.Errorf("invalid share URL: %w", err)
	}
	if token == "" {
		return result, fmt.Errorf("invalid share URL: missing /r/<token> path")
	}
	if shareBaseURL == "" {
		shareBaseURL = u.Scheme + "://" + u.Host
	}
	apiURL := strings.TrimRight(shareBaseURL, "/") + "/api/reviews/" + token + "/comments"

	req, err := http.NewRequest(http.MethodGet, apiURL, nil)
	if err != nil {
		return result, fmt.Errorf("creating request: %w", err)
	}
	SetBearer(req, authToken)

	client := &http.Client{Timeout: 15 * time.Second, CheckRedirect: config.SameOriginRedirectPolicy}
	resp, err := client.Do(req)
	if err != nil {
		return result, fmt.Errorf("fetching remote comments: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return result, ErrShareNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized {
		return result, ErrShareUnauthorized
	}
	if resp.StatusCode != http.StatusOK {
		return result, fmt.Errorf("remote comments returned status %d", resp.StatusCode)
	}

	var all []WebComment
	if err := decodeJSONOrHTMLHint(resp, &all); err != nil {
		return result, err
	}

	for _, wc := range all {
		if wc.Pending {
			continue
		}
		if dropDuplicateWebComment(wc, localIDs, localFingerprints, localFingerprintIDs, result.ReplyUpdates) {
			if updated, ok := carriedPlacement(wc, locals); ok {
				result.Placements[wc.ExternalID] = updated
			}
			continue
		}
		result.NewComments = append(result.NewComments, wc)
	}
	return result, nil
}

// carriedPlacement reports a local comment whose shared copy has moved or
// been marked drifted. The local id is the external_id the CLI sent.
//
// crit-web's carry-forward is still anchor-only, so a quoted comment the CLI
// marked Drifted can come back undrifted. Keep the local quote-drift flag
// until web gains the same check (OR in web Drifted; never clear local
// Drifted for a comment that still has a Quote).
func carriedPlacement(wc WebComment, locals map[string]session.Comment) (session.Comment, bool) {
	if wc.ExternalID == "" || locals == nil {
		return session.Comment{}, false
	}
	local, ok := locals[wc.ExternalID]
	if !ok {
		return session.Comment{}, false
	}
	drifted := wc.Drifted
	if local.Quote != "" {
		drifted = local.Drifted || wc.Drifted
	}
	if local.StartLine == wc.StartLine && local.EndLine == wc.EndLine && local.Anchor == wc.Anchor && local.Drifted == drifted {
		return session.Comment{}, false
	}
	local.StartLine = wc.StartLine
	local.EndLine = wc.EndLine
	local.Anchor = wc.Anchor
	local.Drifted = drifted
	return local, true
}

// localCommentsByID indexes the local comments that crit-web may place: those
// still on the lines they were last shared with. Comments with no record
// (no id, never shared, or a review shared before SharedLines existed) are
// left out, so they keep their local placement.
func localCommentsByID(cj session.CritJSON) map[string]session.Comment {
	out := make(map[string]session.Comment)
	add := func(c session.Comment) {
		shared, ok := cj.SharedLines[c.ID]
		if c.ID == "" || !ok || shared.StartLine != c.StartLine || shared.EndLine != c.EndLine {
			return
		}
		out[c.ID] = c
	}
	for _, f := range cj.Files {
		for _, c := range f.Comments {
			add(c)
		}
	}
	for _, c := range cj.ReviewComments {
		add(c)
	}
	return out
}

// sharedLines records the lines each comment was sent with, keyed by the
// local comment id (the external_id crit-web stores).
func sharedLines(comments []ShareComment) map[string]session.SharedLine {
	out := make(map[string]session.SharedLine, len(comments))
	for _, c := range comments {
		if c.ExternalID != "" {
			out[c.ExternalID] = session.SharedLine{StartLine: c.StartLine, EndLine: c.EndLine}
		}
	}
	return out
}

// dropDuplicateWebComment returns true if wc is already represented locally
// (by external_id or fingerprint match) and therefore should not be appended
// to NewComments. Any new replies on the duplicate are recorded in updates.
func dropDuplicateWebComment(
	wc WebComment,
	localIDs map[string]bool,
	localFingerprints map[string]bool,
	localFingerprintIDs map[string]string,
	updates map[string][]WebReply,
) bool {
	if wc.ExternalID != "" && localIDs[wc.ExternalID] {
		if len(wc.Replies) > 0 {
			updates[wc.ExternalID] = wc.Replies
		}
		return true
	}
	// A comment pulled before keeps its crit-web id, and crit-web keeps the
	// row when a re-share names it by web_id, so its external_id stays empty.
	if localID, ok := localFingerprintIDs[webIDKey(wc.ID)]; ok && wc.ID != "" {
		if len(wc.Replies) > 0 {
			updates[localID] = wc.Replies
		}
		return true
	}
	if wc.ExternalID != "" {
		return false
	}
	fp := fmt.Sprintf("%s|%s|%d|%d", wc.Body, wc.FilePath, wc.StartLine, wc.EndLine)
	if !localFingerprints[fp] {
		return false
	}
	if localID, ok := localFingerprintIDs[fp]; ok && len(wc.Replies) > 0 {
		updates[localID] = wc.Replies
	}
	return true
}

// upsertResult holds the response from an upsert (PUT) to crit-web.
// Sent is false when the hash matched and no PUT was made, so crit-web
// still holds the comments from the share before.
type upsertResult struct {
	URL         string
	ReviewRound int
	Changed     bool
	Sent        bool
}

// upsertShareToWeb pushes an updated review to crit-web via PUT.
// If the content hash matches LastShareHash (no changes), returns without calling PUT.
func upsertShareToWeb(cfg session.CritJSON, files []ShareFile, comments []ShareComment, authToken, repoName string) (upsertResult, error) {
	result := upsertResult{URL: cfg.ShareURL, ReviewRound: cfg.ReviewRound}

	currentHash := computeShareHash(files, comments, cfg.Responses)
	if currentHash == cfg.LastShareHash {
		return result, nil // nothing changed
	}

	token := TokenFromHostedURL(cfg.ShareURL)
	u, err := url.Parse(cfg.ShareURL)
	if err != nil {
		return result, fmt.Errorf("invalid share URL: %w", err)
	}
	if token == "" {
		return result, fmt.Errorf("invalid share URL: missing /r/<token> path")
	}
	baseURL := cfg.ShareBaseURL
	if baseURL == "" {
		baseURL = u.Scheme + "://" + u.Host
	}
	apiURL := strings.TrimRight(baseURL, "/") + "/api/reviews/" + token

	payload := BuildUpsertPayload(files, comments, cfg.DeleteToken, cfg.ReviewRound, cfg.CliArgs, repoName)
	AddResponses(payload, cfg.Responses)

	body, err := json.Marshal(payload)
	if err != nil {
		return result, fmt.Errorf("marshaling upsert payload: %w", err)
	}

	req, err := http.NewRequest(http.MethodPut, apiURL, bytes.NewReader(body))
	if err != nil {
		return result, err
	}
	req.Header.Set("Content-Type", "application/json")
	SetBearer(req, authToken)

	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: config.SameOriginRedirectPolicy}
	resp, err := client.Do(req)
	if err != nil {
		return result, fmt.Errorf("PUT %s: %w", apiURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusUnauthorized {
		return result, ErrShareUnauthorized
	}
	if resp.StatusCode == http.StatusNotFound {
		return result, ErrShareNotFound
	}
	if resp.StatusCode >= 400 {
		return result, fmt.Errorf("upsert failed with status %d", resp.StatusCode)
	}

	var respBody struct {
		URL         string `json:"url"`
		ReviewRound int    `json:"review_round"`
		Changed     bool   `json:"changed"`
	}
	if err := decodeJSONOrHTMLHint(resp, &respBody); err != nil {
		return result, err
	}

	result.Sent = true
	result.Changed = respBody.Changed
	result.ReviewRound = respBody.ReviewRound
	if respBody.URL != "" {
		result.URL = respBody.URL
	}
	return result, nil
}

// loadExistingShareCfg returns the full session.CritJSON if a matching share exists
// (same file scope). The bool is true only when an existing share is found.
// A missing review file is reported as (zero, false, nil) so callers can fall
// back to creating a new share. Parse errors and other I/O errors are surfaced
// so callers can refuse to clobber a corrupted file.
func loadExistingShareCfg(critPath string, paths []string) (session.CritJSON, bool, error) {
	data, err := session.ReadFileShared(session.ReviewPathsFor(critPath).Review)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return session.CritJSON{}, false, nil
		}
		return session.CritJSON{}, false, fmt.Errorf("reading review file %q: %w", critPath, err)
	}
	var cj session.CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		return session.CritJSON{}, false, fmt.Errorf("parsing review file %q: %w", critPath, err)
	}
	if cj.ShareURL == "" {
		return session.CritJSON{}, false, nil
	}
	if cj.ShareScope != "" && cj.ShareScope != ShareScope(paths) {
		return session.CritJSON{}, false, nil
	}
	return cj, true, nil
}

// DedupWebComments filters incoming web comments against the local review state.
func DedupWebComments(cj session.CritJSON, incoming []WebComment) ([]WebComment, map[string][]WebReply) {
	localIDs := buildLocalIDSet(cj)
	localFingerprints, localFingerprintIDs := buildLocalFingerprintIndex(cj)
	replyUpdates := make(map[string][]WebReply)

	var newComments []WebComment
	for _, wc := range incoming {
		if wc.Pending {
			continue
		}
		if dropDuplicateWebComment(wc, localIDs, localFingerprints, localFingerprintIDs, replyUpdates) {
			continue
		}
		newComments = append(newComments, wc)
	}
	return newComments, replyUpdates
}

// buildLocalIDSet collects all local comment IDs across all files and review comments.
func buildLocalIDSet(cj session.CritJSON) map[string]bool {
	ids := make(map[string]bool)
	for _, f := range cj.Files {
		for _, c := range f.Comments {
			if c.ID != "" {
				ids[c.ID] = true
			}
		}
	}
	for _, c := range cj.ReviewComments {
		if c.ID != "" {
			ids[c.ID] = true
		}
	}
	return ids
}

// highestWebIndex returns the highest numeric suffix among "web-N" comment IDs
// in a session.CritJSON structure. This ensures new web comment IDs are globally unique.
func highestWebIndex(cj session.CritJSON) int {
	max := 0
	for _, f := range cj.Files {
		for _, c := range f.Comments {
			if strings.HasPrefix(c.ID, "web-") {
				if n, err := strconv.Atoi(strings.TrimPrefix(c.ID, "web-")); err == nil && n > max {
					max = n
				}
			}
		}
	}
	for _, c := range cj.ReviewComments {
		if strings.HasPrefix(c.ID, "web-") {
			if n, err := strconv.Atoi(strings.TrimPrefix(c.ID, "web-")); err == nil && n > max {
				max = n
			}
		}
	}
	return max
}

// mergeWebComments adds web-reviewer comments into the review file under their respective
// files or into review_comments for review-level (scope:"review") comments.
// It also merges reply updates for existing comments identified by external_id.
// Pass nil for replyUpdates to skip reply merging.
//
// When the active focus is a range mode (probed from a running daemon, or
// inferred from the on-disk ActiveDiffScope), imported comments are stamped
// with HeadSHA + DiffScope=layer so they pass visibleInFocus in range view.
// See spec §E "Write path — `mergeWebComments`".
func MergeWebComments(critPath string, newComments []WebComment, replyUpdates map[string][]WebReply) error {
	return MergeWebCommentsFor(critPath, newComments, replyUpdates, session.ProbeDaemonFocus())
}

// MergeWebCommentsFor is MergeWebComments with the daemon focus already
// known. The daemon passes its own focus rather than probing itself over HTTP.
func MergeWebCommentsFor(critPath string, newComments []WebComment, replyUpdates map[string][]WebReply, daemonFocus *focus.Focus) error {
	return updateReviewFile(critPath, func(cj *session.CritJSON) {
		mergeWebCommentsInto(cj, newComments, replyUpdates, daemonFocus)
	})
}

// updateReviewFile loads the review file, applies mutate, stamps UpdatedAt,
// and saves it, all under the review write lock. A missing review file is an
// error. A missing review folder is returned before the lock would create it.
func updateReviewFile(critPath string, mutate func(*session.CritJSON)) error {
	return updateReviewFileIf(critPath, func(cj *session.CritJSON) bool {
		mutate(cj)
		return true
	})
}

// updateReviewFileIf is updateReviewFile, but saves only when mutate returns true.
func updateReviewFileIf(critPath string, mutate func(*session.CritJSON) bool) error {
	if _, err := os.Stat(session.ReviewPathsFor(critPath).Folder); err != nil {
		return err
	}
	return session.WithReviewWriteLock(critPath, func() error {
		data, err := session.ReadFileShared(session.ReviewPathsFor(critPath).Review)
		if err != nil {
			return err
		}
		var cj session.CritJSON
		if err := json.Unmarshal(data, &cj); err != nil {
			return err
		}
		if cj.Files == nil {
			cj.Files = make(map[string]session.CritJSONFile)
		}
		if !mutate(&cj) {
			return nil
		}
		cj.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		return session.SaveCritJSON(critPath, cj)
	})
}

// mergeWebCommentsInto adds pulled comments and replies to cj. daemonFocus
// comes from session.ProbeDaemonFocus, called before the review lock because
// it makes an HTTP call.
func mergeWebCommentsInto(cj *session.CritJSON, newComments []WebComment, replyUpdates map[string][]WebReply, daemonFocus *focus.Focus) {
	// Find the highest existing web-N index so new IDs are globally unique
	// even if earlier ones were deleted from the review file.
	webCount := highestWebIndex(*cj)

	scope := session.PullScopeFor(daemonFocus, cj)

	now := time.Now().UTC().Format(time.RFC3339)
	for _, wc := range newComments {
		webCount++
		var replies []session.Reply
		for _, wr := range wc.Replies {
			replies = append(replies, session.Reply{
				ID:         session.RandomReplyID(),
				Body:       wr.Body,
				Author:     wr.AuthorDisplayName,
				UserID:     wr.UserID,
				AuthorType: wr.AuthorType,
				WebID:      wr.ID,
			})
		}
		c := session.StampWithFocus(session.Comment{
			ID:            fmt.Sprintf("web-%d", webCount),
			StartLine:     wc.StartLine,
			EndLine:       wc.EndLine,
			Body:          wc.Body,
			Quote:         wc.Quote,
			QuoteOffset:   wc.QuoteOffset,
			Anchor:        wc.Anchor,
			Drifted:       wc.Drifted,
			Author:        wc.AuthorDisplayName,
			UserID:        wc.UserID,
			AuthorType:    wc.AuthorType,
			WebID:         wc.ID,
			Scope:         wc.Scope,
			ReviewRound:   wc.ReviewRound,
			Resolved:      wc.Resolved,
			ResolvedRound: wc.ResolvedRound,
			DOMAnchor:     wc.DOMAnchor,
			Replies:       replies,
			CreatedAt:     now,
			UpdatedAt:     now,
		}, scope.AsFocus())
		if wc.Scope == "review" {
			cj.ReviewComments = append(cj.ReviewComments, c)
		} else {
			entry := cj.Files[wc.FilePath]
			entry.Comments = append(entry.Comments, c)
			cj.Files[wc.FilePath] = entry
		}
	}

	// Merge reply updates for existing comments (matched by external_id).
	if len(replyUpdates) > 0 {
		for filePath, cf := range cj.Files {
			for i := range cf.Comments {
				if webReplies, ok := replyUpdates[cf.Comments[i].ID]; ok {
					cf.Comments[i] = mergeRepliesIntoComment(cf.Comments[i], webReplies)
				}
			}
			cj.Files[filePath] = cf
		}
		for i := range cj.ReviewComments {
			if webReplies, ok := replyUpdates[cj.ReviewComments[i].ID]; ok {
				cj.ReviewComments[i] = mergeRepliesIntoComment(cj.ReviewComments[i], webReplies)
			}
		}
	}
}

// applyWebCommentPlacements sets line, anchor, and drifted on the comments in
// cj that the server carried forward. Matched by the local comment id.
func applyWebCommentPlacements(cj *session.CritJSON, placements map[string]session.Comment) {
	place := func(c *session.Comment) bool {
		placed, ok := placements[c.ID]
		if !ok {
			return false
		}
		c.StartLine = placed.StartLine
		c.EndLine = placed.EndLine
		c.Anchor = placed.Anchor
		c.Drifted = placed.Drifted
		return true
	}
	for path, cf := range cj.Files {
		changed := false
		for i := range cf.Comments {
			if place(&cf.Comments[i]) {
				changed = true
			}
		}
		if changed {
			cj.Files[path] = cf
		}
	}
	for i := range cj.ReviewComments {
		place(&cj.ReviewComments[i])
	}
}

// mergeFetchedComments writes new comments, reply updates and placements
// from one fetch in a single load and save of the review file.
func mergeFetchedComments(critPath string, fetched fetchWebCommentsResult) error {
	return mergeFetchedCommentsFor(critPath, fetched, session.ProbeDaemonFocus())
}

func mergeFetchedCommentsFor(critPath string, fetched fetchWebCommentsResult, daemonFocus *focus.Focus) error {
	if !fetchHasUpdates(fetched) {
		return nil
	}
	return updateReviewFile(critPath, func(cj *session.CritJSON) {
		mergeWebCommentsInto(cj, fetched.NewComments, fetched.ReplyUpdates, daemonFocus)
		applyWebCommentPlacements(cj, fetched.Placements)
		session.MergeResponsesInto(cj, WebResponsesToLocal(*cj, fetched.Responses))
	})
}

func fetchHasUpdates(fetched fetchWebCommentsResult) bool {
	return len(fetched.NewComments) > 0 || len(fetched.ReplyUpdates) > 0 || len(fetched.Placements) > 0 || len(fetched.Responses) > 0
}

// mergeRepliesIntoComment merges web replies into a comment, deduplicating by body.
func mergeRepliesIntoComment(c session.Comment, webReplies []WebReply) session.Comment {
	existing := make(map[string]bool)
	for _, r := range c.Replies {
		existing[r.Body] = true
	}
	for _, wr := range webReplies {
		if existing[wr.Body] {
			continue
		}
		c.Replies = append(c.Replies, session.Reply{
			ID:         session.RandomReplyID(),
			Body:       wr.Body,
			Author:     wr.AuthorDisplayName,
			UserID:     wr.UserID,
			AuthorType: wr.AuthorType,
			WebID:      wr.ID,
		})
	}
	return c
}

// updateShareState writes LastShareHash and ReviewRound back to the review
// file after a successful share. commentsSent says whether comments went to
// crit-web in this share; only then are the shared comment lines recorded.
// When the upsert skipped the PUT, crit-web still has the lines from the
// share before, so the old record is kept.
func updateShareState(critPath string, files []ShareFile, comments []ShareComment, reviewRound int, commentsSent bool) error {
	return updateReviewFile(critPath, func(cj *session.CritJSON) {
		cj.LastShareHash = computeShareHash(files, comments, cj.Responses)
		if commentsSent {
			cj.SharedLines = sharedLines(comments)
		}
		cj.ReviewRound = reviewRound
	})
}

// recordSharedLines writes only the shared comment lines, for shares whose
// upload happened outside crit (the browser's proxy relay) or that keep the
// rest of their share state elsewhere (the daemon's first share).
func recordSharedLines(critPath string, lines map[string]session.SharedLine) error {
	return updateReviewFile(critPath, func(cj *session.CritJSON) {
		cj.SharedLines = lines
	})
}

func bindShareBaseURL(critPath, baseURL string) error {
	return updateReviewFileIf(critPath, func(cj *session.CritJSON) bool {
		if cj.ShareBaseURL != "" {
			return false
		}
		cj.ShareBaseURL = baseURL
		return true
	})
}

// persistShareState writes the share URL, delete token, and scope hash to the review file,
// preserving any existing content.
func persistShareState(critPath string, shareURL string, deleteToken string, scope string, org, orgName, visibility string) error {
	return persistShareStateForTarget(critPath, shareURL, "", deleteToken, scope, org, orgName, visibility)
}

// persistShareStateForTarget writes the share fields to the review file under
// the review write lock. Unlike updateReviewFile it creates the file when it
// is missing: the first `crit share` of plain files has no review file yet.
// A file that does not read or parse is an error, so it is not overwritten.
func persistShareStateForTarget(critPath string, shareURL string, shareBaseURL string, deleteToken string, scope string, org, orgName, visibility string) error {
	return session.WithReviewWriteLock(critPath, func() error {
		var cj session.CritJSON
		data, err := session.ReadFileShared(session.ReviewPathsFor(critPath).Review)
		switch {
		case err == nil:
			if err := json.Unmarshal(data, &cj); err != nil {
				return fmt.Errorf("invalid review file: %w", err)
			}
		case !os.IsNotExist(err):
			return err
		}
		if cj.Files == nil {
			cj.Files = make(map[string]session.CritJSONFile)
		}
		cj.ShareURL = shareURL
		cj.ShareBaseURL = shareBaseURL
		cj.DeleteToken = deleteToken
		cj.ShareScope = scope
		cj.ShareOrg = org
		cj.ShareOrgName = orgName
		cj.ShareVisibility = visibility
		cj.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		return session.SaveCritJSON(critPath, cj)
	})
}

// clearShareState removes share URL, delete token, share scope, and last-share
// hash from the review file. It is the single source of truth for "undo share
// metadata" — used by both the unpublish CLI path and tests.
func clearShareState(critPath string) error {
	err := updateReviewFile(critPath, func(cj *session.CritJSON) {
		cj.ShareURL = ""
		cj.ShareBaseURL = ""
		cj.DeleteToken = ""
		cj.ShareScope = ""
		cj.LastShareHash = ""
		cj.SharedLines = nil
	})
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntaxErr), errors.As(err, &typeErr):
		return fmt.Errorf("invalid review file: %w", err)
	case err != nil && os.IsNotExist(err):
		return nil // no review file means nothing to clear
	}
	return err
}

// checkProxyAuthCLIAllowed returns an error when proxy_auth is enabled in global
// config. Terminal share/fetch/unpublish cannot authenticate to crit-web behind
// an SSO reverse proxy — those operations must use the browser UI relay instead.
func checkProxyAuthCLIAllowed(command string) error {
	if !config.LoadCurrentConfigOrGlobal().ProxyAuth {
		return nil
	}
	return fmt.Errorf(`%s is unavailable with proxy_auth enabled

Your crit-web instance is behind an SSO reverse proxy. Terminal commands cannot authenticate there — use Crit's browser interface instead

proxy_auth is set in the global crit config (global config only)`, command)
}

// resolveShareURL resolves the share service URL from flag > env > config > fallback.
// cfg is the already-loaded config.Config so callers avoid redundant config parsing.
// fallback is returned when no other source provides a value (typically
// "https://crit.md" for share/auth commands, or "" for the serve path where an
// empty URL means "sharing not configured").
func resolveShareURL(flagValue string, cfg config.Config, fallback string) string {
	if flagValue != "" {
		return flagValue
	}
	if envShare, ok := os.LookupEnv("CRIT_SHARE_URL"); ok {
		return envShare
	}
	if cfg.ShareURL != "" {
		return cfg.ShareURL
	}
	return fallback
}

// tokenFromHostedURL extracts the review token from a hosted URL of the form
// https://crit.example/r/<token> (with optional trailing slash, query, or
// fragment). Returns the empty string if the URL doesn't match the expected
// shape. Single source of truth — replaces ad-hoc path.Base / strings.Contains
// parses scattered across share.go and tests.
func TokenFromHostedURL(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	parts := strings.Split(strings.TrimSuffix(u.Path, "/"), "/")
	if len(parts) < 2 {
		return ""
	}
	if parts[len(parts)-2] != "r" {
		return ""
	}
	return parts[len(parts)-1]
}

// resolveAuthToken returns the auth token from env > config.
// cfg is the already-loaded config.Config so callers avoid redundant config parsing.
// Returns empty string if not configured.
func resolveAuthToken(cfg config.Config) string {
	if token, ok := os.LookupEnv("CRIT_AUTH_TOKEN"); ok {
		return token
	}
	return cfg.AuthToken
}
