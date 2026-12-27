package server

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tomasz-tomczyk/crit/internal/auth"
	"github.com/tomasz-tomczyk/crit/internal/clicmd"
	"github.com/tomasz-tomczyk/crit/internal/comment"
	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/diff"
	"github.com/tomasz-tomczyk/crit/internal/prompt"
	"github.com/tomasz-tomczyk/crit/internal/review"
	"github.com/tomasz-tomczyk/crit/internal/session"
	"github.com/tomasz-tomczyk/crit/internal/share"
	"github.com/tomasz-tomczyk/crit/internal/vcs"
	"rsc.io/qr"
)

// sseHeartbeatInterval is the cadence for SSE keepalive comments. It's a var
// so tests can shrink it. 30s comfortably under the server's 60s IdleTimeout.
var sseHeartbeatInterval = 30 * time.Second

// agentScriptFiles lists the JS files injected into live/preview iframes.
// Used by server.go (route registration), preview.go (relative script tags),
// and proxy.go (absolute script tags). Order matters: protocol first, then
// helpers, then the main agent entry point last.
var AgentScriptFiles = []string{
	"agent-protocol.js",
	"agent-anchor-utils.js",
	"agent-scroll-utils.js",
	"agent-marker-overlay.js",
	"agent-mutation-batcher.js",
	"agent-resolution.js",
	"agent-reanchor-state.js",
	"crit-agent.js",
}

// Server handles HTTP requests for the crit review UI.
type Server struct {
	session atomic.Pointer[Session]
	// remoteFinishMu guards remoteFinishedIDs: the crit-web responses that
	// already finished a round here (see finishFromRemote).
	remoteFinishMu    sync.Mutex
	remoteFinishedIDs map[string]bool
	// remotePollInterval is how often a waiting daemon polls crit-web's
	// status endpoint; zero means share.DefaultStatusPollInterval.
	remotePollInterval  time.Duration
	mux                 *http.ServeMux
	assets              fs.FS
	shareURL            string
	proxyAuth           bool
	authMu              sync.RWMutex // guards authToken + cfg.Auth* fields
	authToken           string
	prInfo              *PRInfo
	prInfoMu            sync.RWMutex
	author              string
	agentCmd            string
	currentVersion      string
	latestVersion       string
	installationSource  string
	versionMu           sync.RWMutex
	staleIntegrations   []StaleIntegration
	missingIntegrations []string
	githubAPIURL        string // override for testing; defaults to "https://api.github.com"
	port                int
	status              *Status
	initErr             atomic.Pointer[error]
	projectDir          string
	homeDir             string
	cfg                 Config
	configConfigured    bool
	reviewPath          string
	cliArgs             []string     // positional file args; flags (--pr, --range, etc.) are not preserved
	prList              *PRListCache // 60s cache for picker "Other PRs"
	title               string       // --title: browser tab title, sent in /api/session

	// reviewClients counts review-cycle requests waiting for a finish, so
	// /api/health can report when a client is ready to receive one.
	reviewClients atomic.Int32

	// listenHost is the host the server is bound to (e.g. "127.0.0.1" or
	// "0.0.0.0"). Set via SetListenHost after construction. When set to a
	// loopback address, ServeHTTP enforces that the request Host header is
	// also a loopback hostname, blocking DNS-rebinding attacks — unless
	// SetPublicURL was called with a reverse-proxy hostname (e.g. tailscale serve).
	listenHost string
	// publicURLHost is the hostname from --public-url / CRIT_PUBLIC_URL, allowed
	// through the DNS-rebinding guard when requests arrive via a reverse proxy.
	publicURLHost string

	// shutdownCtx is the daemon's signal-handled context; child operations
	// (e.g. runAgentCmd subprocesses) derive their context from this so a
	// SIGINT/SIGTERM cancels them instead of leaking. Set via
	// SetShutdownCtx; nil in tests, in which case a background context is used.
	shutdownCtx context.Context
	// stopDaemon cancels shutdownCtx. Set via SetStopFunc; nil in tests.
	stopDaemon func()
	// bgWG tracks long-running background goroutines (e.g. agent subprocess
	// runners) that must complete before the daemon writes the review file
	// during shutdown. The shutdown path Wait()s on this with a timeout.
	bgWG sync.WaitGroup

	// relaySharedLines holds the comment lines of the last payload built for
	// the browser's proxy relay. The browser uploads it itself, and crit only
	// learns of success from the POST /api/share-url that follows, which is
	// where the lines are recorded. Guarded by relaySharedLinesMu.
	relaySharedLines   map[string]session.SharedLine
	relaySharedLinesMu sync.Mutex

	// sessionStartedAt records when the daemon started, used by stats recording.
	sessionStartedAt time.Time
	// statsRecorded is set after the first stats write so shutdown doesn't
	// double-count. Accessed only from handleFinish (serialized by HTTP) and
	// the shutdown path (after the server has stopped), so no mutex needed.
	statsRecorded bool

	// codeFontFamilies is populated on the first /api/code-fonts request. Scanning
	// font files can be relatively expensive, so keep it per daemon rather than
	// repeating it whenever the Settings panel is opened.
	codeFontFamiliesMu     sync.Mutex
	codeFontFamiliesLoaded bool
	codeFontFamilies       []string
	codeFontDiscovery      func() ([]string, error)
}

// NewServer creates a Server with the given session and configuration.
func NewServer(session *Session, frontendFS embed.FS, shareURL string, proxyAuth bool, authToken string, author string, currentVersion string, port int, agentCmd string) (*Server, error) {
	s := &Server{assets: frontendFS, shareURL: shareURL, proxyAuth: proxyAuth, authToken: authToken, author: author, agentCmd: agentCmd, currentVersion: currentVersion, installationSource: detectInstallationSource(), port: port, prList: &PRListCache{}, codeFontDiscovery: discoverCodeFontFamilies}
	if session != nil {
		s.session.Store(session)
	}

	mux := http.NewServeMux()

	// Endpoints that work without a ready session
	mux.HandleFunc("/api/health", s.handleHealth)
	mux.HandleFunc("/api/qr", s.handleQR)

	// Preview-mode routes — NOT wrapped in withReady (page loads before session).
	mux.HandleFunc("/preview", s.serveIndexHTML())
	mux.HandleFunc("/preview-content/", s.handlePreviewContent)
	mux.HandleFunc("/preview-content", s.handlePreviewContent)

	// Click-to-load frame for one remote image (see csp.go). No session needed.
	mux.HandleFunc("/remote-image", s.handleRemoteImage)

	// Theme preview page — static samples, no session needed.
	mux.HandleFunc("/themes", s.serveHTML("themes.html"))

	// The user's own stylesheet, linked last from index.html and themes.html.
	mux.HandleFunc("/custom.css", s.handleCustomCSS)

	// Live-mode routes — NOT wrapped in withReady.
	mux.HandleFunc("/live", s.serveIndexHTML())
	for _, f := range AgentScriptFiles {
		if f == "crit-agent.js" {
			mux.HandleFunc("/"+f, s.handleCritAgentJS)
		} else {
			mux.HandleFunc("/"+f, s.serveEmbeddedJS(f))
		}
	}
	mux.HandleFunc("/agent-marker.css", s.serveEmbeddedCSS("agent-marker.css"))
	mux.HandleFunc("/live-mode-pin-filter.js", s.serveEmbeddedJS("live-mode-pin-filter.js"))
	mux.HandleFunc("/live-mode-resolution-gate.js", s.serveEmbeddedJS("live-mode-resolution-gate.js"))
	mux.HandleFunc("/live-mode-drift-tray.js", s.serveEmbeddedJS("live-mode-drift-tray.js"))
	mux.HandleFunc("/live-mode-pin-state.js", s.serveEmbeddedJS("live-mode-pin-state.js"))
	mux.HandleFunc("/live-mode-thread-scroll.js", s.serveEmbeddedJS("live-mode-thread-scroll.js"))
	mux.HandleFunc("/live-mode-reanchor-click.js", s.serveEmbeddedJS("live-mode-reanchor-click.js"))
	mux.HandleFunc("/live-mode-reanchor-put.js", s.serveEmbeddedJS("live-mode-reanchor-put.js"))
	mux.HandleFunc("/live-mode-deeplink.js", s.serveEmbeddedJS("live-mode-deeplink.js"))
	mux.HandleFunc("/live-mode-round-resolve.js", s.serveEmbeddedJS("live-mode-round-resolve.js"))
	mux.HandleFunc("/live-mode-round-tooltip.js", s.serveEmbeddedJS("live-mode-round-tooltip.js"))
	mux.HandleFunc("/live-mode.menu-controller.js", s.serveEmbeddedJS("live-mode.menu-controller.js"))
	mux.HandleFunc("/crit-settings-panes.js", s.serveEmbeddedJS("crit-settings-panes.js"))

	// Session-dependent endpoints (guarded by withReady middleware)
	mux.HandleFunc("/api/review-cycle", s.withReady(s.handleReviewCycle))
	mux.HandleFunc("/api/config", s.withReady(s.handleConfig))
	mux.HandleFunc("/api/code-fonts", s.withReady(s.handleCodeFonts))
	mux.HandleFunc("/api/session", s.withReady(s.handleSession))
	mux.HandleFunc("/api/share", s.withReady(s.handleShare))
	mux.HandleFunc("/api/share-consent", s.withReady(s.handleShareConsent))
	mux.HandleFunc("/api/project-prompts/trust", s.withReady(s.handleProjectPromptTrust))
	mux.HandleFunc("/api/share/payload", s.withReady(s.handleSharePayload))
	mux.HandleFunc("/api/share/preview-payload", s.withReady(s.handlePreviewPayload))
	mux.HandleFunc("/api/share/upsert-payload", s.withReady(s.handleUpsertPayload))
	mux.HandleFunc("/api/share/pull", s.withReady(s.handleSharePull))
	mux.HandleFunc("/api/share/reshare", s.withReady(s.handleShareReshare))
	mux.HandleFunc("/api/share-policy", s.withReady(s.handleSharePolicy))
	mux.HandleFunc("/api/share-url", s.withReady(s.handleShareURL))
	mux.HandleFunc("/api/comments/merge", s.withReady(s.handleMergeComments))
	mux.HandleFunc("/api/finish", s.withReady(s.handleFinish))
	mux.HandleFunc("/api/responses", s.withReady(s.handleResponses))
	mux.HandleFunc("/api/responses/merge", s.withReady(s.handleMergeResponses))
	mux.HandleFunc("/api/shutdown", s.handleShutdown)
	mux.HandleFunc("/api/events", s.withReady(s.handleEvents))
	mux.HandleFunc("/api/wait-for-event", s.withReady(s.handleWaitForEvent))
	mux.HandleFunc("/api/round-complete", s.withReady(s.handleRoundComplete))
	mux.HandleFunc("/api/rounds", s.withReady(s.handleRounds))
	mux.HandleFunc("/api/focus", s.withReady(s.handleFocus))
	mux.HandleFunc("/api/picker", s.withReady(s.handlePicker))

	mux.HandleFunc("/api/auth/orgs", s.withReady(s.handleAuthOrgs))
	mux.HandleFunc("/api/agent/request", s.withReady(s.handleAgentRequest))
	mux.HandleFunc("/api/branches", s.withReady(s.handleBranches))
	mux.HandleFunc("/api/base-branch", s.withReady(s.handleBaseBranch))
	mux.HandleFunc("/api/commits", s.withReady(s.handleCommits))
	mux.HandleFunc("/api/comments", s.withReady(s.handleReviewComments))
	mux.HandleFunc("/api/review-comment/", s.withReady(s.handleReviewCommentByID))
	mux.HandleFunc("/api/files/list", s.withReady(s.handleFilesList))
	mux.HandleFunc("/api/files/comments", s.withReady(s.handleAllFileComments))
	mux.HandleFunc("/api/viewed", s.withReady(s.handleViewed))
	mux.HandleFunc("/api/story", s.withReady(s.handleStory))

	// File-scoped endpoints (use ?path= query param)
	mux.HandleFunc("/api/file", s.withReady(s.handleFile))
	mux.HandleFunc("/api/file/diff", s.withReady(s.handleFileDiff))
	mux.HandleFunc("/api/file/comments", s.withReady(s.handleFileComments))
	mux.HandleFunc("/api/comment/", s.withReady(s.handleCommentByID))

	// Read-only repository browsing endpoints (git/VCS mode)
	mux.HandleFunc("/api/repo/files", s.withReady(s.handleRepoFiles))
	mux.HandleFunc("/api/repo/file", s.withReady(s.handleRepoFile))

	// Attachment upload (POST) and serving (GET /api/attachments/{filename}).
	// The trailing slash form ServeMux uses means the bare /api/attachments
	// path is matched by the same handler; we route on method + presence of
	// a suffix so both upload and fetch live in one place. Markdown stores
	// the relative form `attachments/<uuid>.<ext>`; the frontend rewrites
	// to /api/attachments/<uuid>.<ext> at render time so this URL space is
	// only ever hit through the rewrite hook (or direct curl).
	mux.HandleFunc("/api/attachments", s.withReady(s.handleAttachments))
	mux.HandleFunc("/api/attachments/", s.withReady(s.handleAttachments))

	// Static file serving (repo files need session; embedded assets do not)
	mux.HandleFunc("/files/", s.withReady(s.handleFiles))
	mux.Handle(precompressedPrefix, servePrecompressed(frontendFS))
	mux.Handle("/", s.serveAssets(frontendFS))

	s.mux = mux
	return s, nil
}

// SetListenHost records the host the server is bound to. Call once after
// construction, before serving requests. When the host is a loopback address,
// ServeHTTP rejects requests whose Host header is not also a loopback address,
// preventing DNS-rebinding attacks. When the host is non-loopback (e.g.
// "0.0.0.0"), the check is skipped — the user has explicitly opted into
// network exposure.
func (s *Server) SetListenHost(host string) {
	s.listenHost = host
}

// SetPublicURL records the user-facing base URL (e.g. https://machine.ts.net).
// When set, requests whose Host header matches the URL hostname are allowed even
// if the server is bound to loopback — needed for tailscale serve and similar proxies.
func (s *Server) SetPublicURL(publicURL string) {
	s.publicURLHost = config.PublicURLHost(publicURL)
}

// SetTitle sets the browser tab title from --title. Empty keeps the default
// repo/branch title.
func (s *Server) SetTitle(title string) {
	s.title = title
}

// isLoopbackHost reports whether host (no port) is a loopback address.
func isLoopbackHost(host string) bool {
	return config.IsLoopbackHost(host)
}

// checkHost returns true if the request is allowed to proceed. When the server
// is bound to a loopback address, the request's Host header must also resolve
// to a loopback hostname — this is the canonical DNS-rebinding defense.
func (s *Server) checkHost(r *http.Request) bool {
	host := config.RequestHost(r.Host)
	if s.publicURLHost != "" && strings.EqualFold(host, s.publicURLHost) {
		return true
	}
	if s.listenHost == "" || !isLoopbackHost(s.listenHost) {
		return true
	}
	return isLoopbackHost(host)
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !s.checkHost(r) {
		http.Error(w, s.hostForbiddenMessage(r), http.StatusForbidden)
		return
	}
	// CSRF defense for browser clients: modern browsers always send
	// Sec-Fetch-Site on requests they initiate. Cross-site values mean the
	// request came from another origin (e.g. evil.com → 127.0.0.1). Missing
	// header = non-browser client (CLI, curl, agent) — allow. same-origin =
	// Crit UI on this port — allow. DNS-rebinding is handled by checkHost.
	if !checkSecFetchSite(r) {
		http.Error(w, secFetchSiteForbiddenMessage(r), http.StatusForbidden)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// hostForbiddenMessage explains a checkHost rejection so a reverse-proxy /
// --public-url misconfig is diagnosable from the 403 body (see #788).
func (s *Server) hostForbiddenMessage(r *http.Request) string {
	host := config.RequestHost(r.Host)
	if s.publicURLHost == "" {
		return fmt.Sprintf(
			"Forbidden: request Host %q does not match loopback (set --public-url if reaching Crit via a reverse proxy)",
			host,
		)
	}
	return fmt.Sprintf(
		"Forbidden: request Host %q does not match loopback or --public-url %q",
		host, s.publicURLHost,
	)
}

// secFetchSiteForbiddenMessage explains a checkSecFetchSite rejection.
func secFetchSiteForbiddenMessage(r *http.Request) string {
	return fmt.Sprintf(
		"Forbidden: cross-origin browser request rejected (Sec-Fetch-Site: %q)",
		r.Header.Get("Sec-Fetch-Site"),
	)
}

// checkSecFetchSite reports whether a request is allowed under the CSRF policy.
// Safe methods (GET/HEAD/OPTIONS) always pass. For state-changing methods:
// absent Sec-Fetch-Site is allowed (CLI/curl); "same-origin" is allowed (UI);
// any other value (notably "cross-site") is rejected.
func checkSecFetchSite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	site := r.Header.Get("Sec-Fetch-Site")
	if site == "" {
		return true
	}
	return site == "same-origin"
}

// requireReady returns false and writes a 503 or 500 response if the server
// is not yet initialized. Handlers that depend on session data call this first.
func (s *Server) requireReady(w http.ResponseWriter) bool {
	if s.session.Load() != nil {
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	if errPtr := s.initErr.Load(); errPtr != nil {
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{
			"status":  "error",
			"message": (*errPtr).Error(),
		})
		return false
	}
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(http.StatusServiceUnavailable)
	json.NewEncoder(w).Encode(map[string]string{
		"status":  "loading",
		"message": "Initializing...",
	})
	return false
}

// withReady wraps a handler so that requireReady is checked before the handler
// runs. Routes that depend on an initialized session use this at registration.
func (s *Server) withReady(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.requireReady(w) {
			return
		}
		next(w, r)
	}
}

// SetShutdownCtx wires the daemon's signal-handled context into the server so
// background goroutines can react to shutdown. Call this once during daemon
// startup, before any handler can fire. Tests that don't run a real daemon may
// leave it unset; effectiveCtx then falls back to context.Background().
func (s *Server) SetShutdownCtx(ctx context.Context) {
	s.shutdownCtx = ctx
}

// SetStopFunc wires the cancel func of the daemon's shutdown context, which
// POST /api/shutdown calls.
func (s *Server) SetStopFunc(stop func()) {
	s.stopDaemon = stop
}

// effectiveCtx returns the daemon shutdown ctx if set, otherwise a background
// ctx. Used by background goroutines so test paths (which don't run a real
// daemon and never call SetShutdownCtx) keep working.
func (s *Server) effectiveCtx() context.Context {
	if s.shutdownCtx != nil {
		return s.shutdownCtx
	}
	return context.Background()
}

// WaitBackground blocks until all tracked background goroutines (currently:
// agent subprocess runners) have returned, or until timeout elapses. Returns
// true on clean drain, false on timeout. Called from the daemon shutdown path
// to give in-flight agent runs a chance to post their replies before
// session.WriteFiles() persists the final state.
func (s *Server) WaitBackground(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// SetSession attaches a fully initialized session and marks the server as ready.
// Uses atomic.Pointer to ensure the session pointer is visible to all goroutines
// immediately after store, which is critical on weakly-ordered architectures (ARM64).
//
// Also flips the session's sessionStarted flag so Session.review.LoadCritJSON can
// enforce its pre-SetSession-only lock contract (see plan v4 §Lock discipline).
//
// Ordering matters: sessionStarted MUST be stored BEFORE the session pointer
// is published. After s.session.Store, withReady (and any goroutine that
// observes the session pointer) can call session methods immediately. If
// sessionStarted were still 0 at that moment, a code path that reaches
// review.LoadCritJSON would falsely believe it's pre-SetSession and skip the guard.
func (s *Server) SetSession(session *Session) {
	if session != nil {
		session.MarkSessionStarted()
		if s.configConfigured {
			for _, problem := range s.checkFinishPrompts(session) {
				fmt.Fprintf(os.Stderr, "Warning: finish prompt %s\n", problem)
			}
		}
	}
	s.session.Store(session)
}

// SetPRInfo updates the PR metadata after the session is already ready.
func (s *Server) SetPRInfo(prInfo *PRInfo) {
	s.prInfoMu.Lock()
	s.prInfo = prInfo
	s.prInfoMu.Unlock()
}

// SetInitErr records a fatal initialization error. Subsequent API calls
// return 500 with the error message instead of retryable 503s.
func (s *Server) SetInitErr(err error) {
	e := err
	s.initErr.Store(&e)
}

// CheckForUpdates fetches the latest release tag from GitHub and stores
// it so the frontend can display an update notification. Safe to call
// from a goroutine — the result is written under versionMu.
func (s *Server) CheckForUpdates() {
	if s.currentVersion == "" || s.currentVersion == "dev" {
		return
	}
	base := s.githubAPIURL
	if base == "" {
		base = "https://api.github.com"
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(base + "/repos/tomasz-tomczyk/crit/releases/latest")
	if err != nil {
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return
	}
	var release struct {
		TagName string `json:"tag_name"`
	}
	if err := json.Unmarshal(body, &release); err != nil || release.TagName == "" {
		return
	}
	s.versionMu.Lock()
	s.latestVersion = release.TagName
	s.versionMu.Unlock()
}

func (s *Server) handleConfig(w http.ResponseWriter, r *http.Request) { //nolint:gocyclo // Response reflects multiple independent runtime capabilities.
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.versionMu.RLock()
	latestVersion := s.latestVersion
	s.versionMu.RUnlock()
	sess := s.session.Load()
	shareOrg, shareOrgName, shareVis := sess.GetShareOrgInfo()
	targets, targetErr := s.resolvedShareTargets()
	selected, selectedErr := s.targetForRequest("")
	selectedURL := ""
	if selectedErr == nil {
		selectedURL = selected.URL
	}
	resp := map[string]interface{}{
		"share_targets":       targetMetadata(targets),
		"share_base_url":      sess.GetShareBaseURL(),
		"hosted_url":          sess.GetSharedURL(),
		"hosted_token":        sess.GetToken(),
		"delete_token":        sess.GetDeleteToken(),
		"share_org":           shareOrg,
		"share_org_name":      shareOrgName,
		"share_visibility":    shareVis,
		"version":             s.currentVersion,
		"latest_version":      latestVersion,
		"installation_source": s.installationSource,
		"author":              s.author,
		"agent_cmd_enabled":   s.agentCmd != "",
		"agent_name":          agentName(s.agentCmd),
		"agent_cmd":           s.agentCmd,

		// Auth status
		"auth_logged_in":  selectedErr == nil && selected.Auth.Token != "",
		"auth_user_name":  selected.Auth.UserName,
		"auth_user_email": selected.Auth.UserEmail,

		// Review file path
		"review_path": s.reviewPath,

		// Config pass-throughs for frontend suppression
		"no_integration_check": s.cfg.NoIntegrationCheck,
		"no_update_check":      s.cfg.NoUpdateCheck,

		// Glob patterns the frontend auto-marks viewed (collapsed) once per launch
		"auto_viewed_patterns": s.cfg.AutoViewedPatterns,

		// Initial view for files with a Document/Diff toggle (markdown) in
		// git mode: "document" forces document view, anything else keeps the
		// historical default (diff in git mode, document in file mode).
		"default_markdown_view": s.cfg.DefaultMarkdownView,

		// Available integrations (always included)
		"integrations_available": availableIntegrations(),
	}
	// Compatibility fields for older external consumers; the embedded browser
	// uses share_targets exclusively.
	resp["share_url"] = selectedURL
	resp["proxy_auth"] = selectedErr == nil && selected.ProxyAuth
	resp["needs_consent"] = selectedErr == nil && selected.NeedsShareConsent()
	if !s.configConfigured {
		resp["proxy_auth"] = s.proxyAuth
		resp["auth_logged_in"] = s.authLoggedIn()
		resp["auth_user_name"] = s.authUserName()
		resp["auth_user_email"] = s.authUserEmail()
	}
	if targetErr != nil {
		resp["share_config_error"] = targetErr.Error()
	}
	if selectedErr != nil && sess.GetSharedURL() != "" {
		resp["share_target_warning"] = selectedErr.Error()
	}

	// Auto-close-after-approve delay, in ms. Omitted entirely when unset (or
	// negative) so the frontend's "key absent" check stays simple.
	if ms, enabled := s.cfg.CloseOnApproveAfterMsEnabled(); enabled {
		resp["close_on_approve_after_ms"] = ms
	}

	// Where the global config lives (XDG or legacy), for settings-panel hints.
	resp["global_config_path"] = config.GlobalConfigDisplayPath()

	// The user's own stylesheet, for the settings panel's Custom CSS card.
	if path := config.CustomCSSPath(); path != "" {
		resp["custom_css_path"] = path
		info, err := os.Stat(path)
		resp["custom_css_exists"] = err == nil && info.Mode().IsRegular()
	}

	// Integration detection
	s.addIntegrationStatus(resp)

	globalPrompts, projectPrompts, trust := s.loadPromptConfig()
	resp["project_prompts_untrusted"] = trust.Untrusted
	if trust.HasProjectPrompts {
		resp["project_prompt_sources"] = trust.Sources
		resp["project_prompt_content_hash"] = trust.ContentHash
	}
	mode := finishPromptMode(sess)
	resp["prompt_problems"] = prompt.Check(globalPrompts, projectPrompts, s.projectDir, s.homeDir, mode, trust.UseProject)
	if trust.Untrusted {
		resp["project_prompt_preview"] = prompt.PreviewProjectFinish(projectPrompts, s.projectDir, mode)
	}

	if sess.ReviewType != "" {
		resp["review_type"] = sess.ReviewType
	}

	if len(s.staleIntegrations) > 0 {
		type staleInfo struct {
			Agent    string `json:"agent"`
			Location string `json:"location"`
			Hint     string `json:"hint"`
			Hash     string `json:"hash,omitempty"`
		}
		var items []staleInfo
		seen := make(map[string]bool)
		for _, sf := range s.staleIntegrations {
			if seen[sf.Hint] {
				continue
			}
			seen[sf.Hint] = true
			items = append(items, staleInfo(sf))
		}
		resp["stale_integrations"] = items
	}
	if len(s.missingIntegrations) > 0 {
		resp["missing_integrations"] = s.missingIntegrations
	}
	s.prInfoMu.RLock()
	prInfo := s.prInfo
	s.prInfoMu.RUnlock()
	if prInfo != nil {
		resp["pr_url"] = prInfo.URL
		resp["pr_number"] = prInfo.Number
		resp["pr_title"] = prInfo.Title
		resp["pr_is_draft"] = prInfo.IsDraft
		resp["pr_state"] = prInfo.State
		resp["pr_body"] = prInfo.Body
		resp["pr_base_ref"] = prInfo.BaseRefName
		resp["pr_head_ref"] = prInfo.HeadRefName
		resp["pr_additions"] = prInfo.Additions
		resp["pr_deletions"] = prInfo.Deletions
		resp["pr_changed_files"] = prInfo.ChangedFiles
		resp["pr_author"] = prInfo.AuthorLogin
		resp["pr_created_at"] = prInfo.CreatedAt
	}
	writeJSON(w, resp)
}

// handleCodeFonts discovers installed coding fonts only when the user opens
// Settings. Keeping this out of /api/config avoids delaying normal startup.
func (s *Server) handleCodeFonts(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.codeFontFamiliesMu.Lock()
	if !s.codeFontFamiliesLoaded {
		families := []string{}
		var err error
		if s.codeFontDiscovery != nil {
			families, err = s.codeFontDiscovery()
		}
		if err != nil {
			s.codeFontFamiliesMu.Unlock()
			http.Error(w, "Code font discovery failed", http.StatusServiceUnavailable)
			return
		}
		if families == nil {
			families = []string{}
		}
		s.codeFontFamilies = families
		s.codeFontFamiliesLoaded = true
	}
	families := s.codeFontFamilies
	s.codeFontFamiliesMu.Unlock()
	writeJSON(w, map[string][]string{"code_fonts": families})
}

// addIntegrationStatus populates integration detection fields in the config response.
func (s *Server) addIntegrationStatus(resp map[string]interface{}) {
	if s.cfg.NoIntegrationCheck {
		resp["integrations"] = []IntegrationStatus{}
		resp["any_integration_installed"] = false
		return
	}
	integrations := detectInstalledIntegrations(s.projectDir, s.homeDir)
	resp["integrations"] = integrations
	resp["any_integration_installed"] = len(integrations) > 0
}

// parseRoundParam extracts and validates the ?round=N query parameter.
//
// Returns:
//   - (0, false, true): the parameter is absent or empty — caller should not
//     apply any round filter (back-compat: pre-feature clients omit it).
//   - (N, true, true):  parsed round >= 1 — caller may apply the filter.
//   - (0, false, false): invalid — the function has already written a 400
//     response and the caller MUST return without writing further.
//
// All four round-aware endpoints (/api/session, /api/file, /api/file/diff,
// /api/file/comments, /api/comments) go through this helper so the contract
// stays uniform: a malformed value (e.g. "abc", "-1", "0") always yields 400.
func parseRoundParam(w http.ResponseWriter, r *http.Request) (round int, ok bool, valid bool) {
	roundStr := r.URL.Query().Get("round")
	if roundStr == "" {
		return 0, false, true
	}
	n, err := strconv.Atoi(roundStr)
	if err != nil || n < 1 {
		http.Error(w, "invalid round", http.StatusBadRequest)
		return 0, false, false
	}
	return n, true, true
}

// parseCommitParam reads ?commit= and writes a 400 when it is not a value the
// commit picker sends. The value reaches git as an argument, and these are GET
// requests that another site can trigger, so an option such as
// "--output=<path>" must never get through.
func parseCommitParam(w http.ResponseWriter, r *http.Request) (string, bool) {
	commit := r.URL.Query().Get("commit")
	if !session.ValidCommitParam(commit) {
		http.Error(w, "invalid commit", http.StatusBadRequest)
		return "", false
	}
	return commit, true
}

// handleSession returns session metadata: mode, branch, file list with stats.
//
// GET /api/session[?scope=X&commit=Y&round=N]
//
// In files mode, ?round=N filters the file list to files that had a
// snapshot at that round (so files added in later rounds drop out when
// viewing an earlier point in the timeline). The round parameter is
// ignored in git/range mode.
func (s *Server) handleSession(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	round, hasRound, valid := parseRoundParam(w, r)
	if !valid {
		return
	}
	commit, ok := parseCommitParam(w, r)
	if !ok {
		return
	}
	scope := r.URL.Query().Get("scope")
	session := s.session.Load()
	info := session.GetSessionInfoScoped(scope, commit)

	if hasRound && session != nil && session.Mode == "files" {
		info.Files = filterFilesAtRound(session, info.Files, round)
	}
	type liveSessionResponse struct {
		SessionInfo
		ReviewType     string           `json:"review_type,omitempty"`
		Origin         string           `json:"origin,omitempty"`
		ProxyPort      int              `json:"proxy_port,omitempty"`
		PromptProblems []prompt.Problem `json:"prompt_problems,omitempty"`
		Title          string           `json:"title,omitempty"`
	}
	resp := liveSessionResponse{SessionInfo: info, Title: s.title}
	if session != nil {
		resp.ReviewType = session.ReviewType
		resp.Origin = session.Origin
		resp.ProxyPort = session.ProxyPort
		if r.URL.Query().Get("check_prompts") == "1" {
			resp.PromptProblems = s.checkFinishPrompts(session)
		}
	}
	writeJSON(w, resp)
}

// serveIndexHTML returns a handler that serves the embedded index.html shell.
// Used for routes (such as /live and /preview) that all render the same shell.
func (s *Server) serveIndexHTML() http.HandlerFunc {
	return s.serveHTML("index.html")
}

// serveHTML serves an embedded HTML page at a clean path (e.g. /themes).
func (s *Server) serveHTML(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		s.serveShell(w, name)
	}
}

// serveAssets serves the embedded frontend. The HTML shells go through
// serveShell so they carry the review page's Content-Security-Policy.
func (s *Server) serveAssets(frontendFS embed.FS) http.Handler {
	files := http.FileServer(http.FS(frontendFS))
	index := s.serveHTML("index.html")
	themes := s.serveHTML("themes.html")
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/", "/index.html":
			index(w, r)
		case "/themes.html":
			themes(w, r)
		default:
			// The Excalidraw canvas in the sandboxed preview frame has an
			// opaque origin, and FontFace loads are CORS requests. The fonts
			// are public files from the binary, like the agent scripts.
			if strings.HasPrefix(r.URL.Path, "/fonts/") {
				w.Header().Set("Access-Control-Allow-Origin", "*")
			}
			files.ServeHTTP(w, r)
		}
	})
}

func (s *Server) handleCritAgentJS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	f, err := s.assets.Open("crit-agent.js")
	if err != nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	w.Header().Set("Access-Control-Allow-Origin", "*")
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	io.Copy(w, f)
}

func (s *Server) serveEmbeddedJS(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		f, err := s.assets.Open(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		io.Copy(w, f)
	}
}

func (s *Server) serveEmbeddedCSS(name string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
			return
		}
		f, err := s.assets.Open(name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		io.Copy(w, f)
	}
}

// handleCustomCSS serves the user stylesheet (userdirs.CustomCSS), read on every request so edits
// apply on reload. Without one it answers 204 No Content, an empty
// stylesheet, so pages can link it unconditionally. A file that exists but
// can't be read is logged.
func (s *Server) handleCustomCSS(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-cache")
	path := config.CustomCSSPath()
	if path == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	css, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("custom.css: %v", err)
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "text/css; charset=utf-8")
	_, _ = w.Write(css)
}

// filterFilesAtRound returns the subset of files that have a snapshot recorded
// at the given round. Caller must not hold session.
func filterFilesAtRound(session *Session, files []SessionFileInfo, round int) []SessionFileInfo {
	return session.FilterFilesAtRound(files, round)
}

// handleShareConsent records that the user has consented to sharing with the
// default crit.md service. Called by the browser before the first share upload.
// POST /api/share-consent
func (s *Server) handleShareConsent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		TargetURL string `json:"target_url"`
	}
	if r.Body != nil && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
	}
	if body.TargetURL == "" && !s.configConfigured {
		body.TargetURL = config.DefaultShareURL
	}
	var target config.ShareTarget
	var err error
	if !s.configConfigured && s.shareURL == "" && body.TargetURL == config.DefaultShareURL {
		target = config.ShareTarget{URL: config.DefaultShareURL, Name: "crit.md"}
	} else {
		target, err = s.targetForRequest(body.TargetURL)
	}
	if err != nil || target.URL != config.DefaultShareURL {
		http.Error(w, "public share target not selected", http.StatusBadRequest)
		return
	}
	if err := config.SaveTargetConsent(target.URL); err != nil {
		http.Error(w, "failed to persist consent", http.StatusInternalServerError)
		return
	}
	s.authMu.Lock()
	s.cfg.ShareConsented = true
	s.authMu.Unlock()
	writeJSON(w, map[string]bool{"ok": true})
}

// handleProjectPromptTrust records the user's trust choice for project prompt hooks.
// POST /api/project-prompts/trust
// Body: {"mode":"until_change"|"always"|"defaults"}
func (s *Server) handleProjectPromptTrust(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4<<10)
	var req struct {
		Mode string `json:"mode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Bad request", http.StatusBadRequest)
		return
	}
	switch req.Mode {
	case prompt.TrustUntilChange, prompt.TrustAlways, prompt.TrustDefaults:
	default:
		http.Error(w, "invalid mode", http.StatusBadRequest)
		return
	}
	_, projectPrompts := config.LoadPromptMaps(s.projectDir)
	_, projectHooks := config.LoadHookMaps(s.projectDir)
	hash := prompt.ContentHash(projectPrompts, projectHooks, s.projectDir)
	if err := prompt.SaveTrustChoice(s.projectDir, req.Mode, hash); err != nil {
		http.Error(w, "failed to persist trust choice", http.StatusInternalServerError)
		return
	}
	writeJSON(w, map[string]bool{"ok": true})
}

// consentNeeded reports whether the user must still confirm before sharing.
// It guards reads of s.cfg.ShareConsented under s.authMu and, if the in-memory
// flag is false, re-checks the on-disk global config so consent granted by the
// CLI (crit share) on a separate process is picked up by the running daemon.
func (s *Server) consentNeeded() bool {
	if !s.configConfigured {
		s.authMu.RLock()
		consented := s.cfg.ShareConsented
		s.authMu.RUnlock()
		if s.shareURL != config.DefaultShareURL || consented {
			return false
		}
		if globalCfg, _, err := config.LoadConfigFile(config.GlobalConfigPath()); err == nil {
			if targets, resolveErr := config.ResolveShareTargets(globalCfg); resolveErr == nil {
				for _, target := range targets {
					if target.URL == config.DefaultShareURL && target.ShareConsented {
						s.authMu.Lock()
						s.cfg.ShareConsented = true
						s.authMu.Unlock()
						return false
					}
				}
			}
		}
		return true
	}
	target, err := s.targetForRequest("")
	return err == nil && target.NeedsShareConsent()
}

func (s *Server) handleShareURL(w http.ResponseWriter, r *http.Request) { //nolint:gocyclo // Method-specific persistence and target validation share this endpoint.
	switch r.Method {
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1MB
		var body struct {
			URL         string `json:"url"`
			TargetURL   string `json:"target_url"`
			DeleteToken string `json:"delete_token"`
			Org         string `json:"org"`
			OrgName     string `json:"org_name"`
			Visibility  string `json:"visibility"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.URL == "" {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		var target config.ShareTarget
		var err error
		if !s.configConfigured && s.shareURL == "" && body.TargetURL != "" {
			canonical, canonicalErr := config.CanonicalShareURL(body.TargetURL)
			err = canonicalErr
			target = config.ShareTarget{URL: canonical, Name: canonical}
		} else {
			target, err = s.targetForRequest(body.TargetURL)
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.session.Load().SetSharedTarget(body.URL, target.URL, body.DeleteToken)
		s.session.Load().SetShareOrgInfo(body.Org, body.OrgName, body.Visibility)
		// Persist the share scope from the session's file identity (matches the
		// direct POST /api/share path) so the shared status is restored on
		// restart in proxy-auth mode too, not just direct mode.
		s.session.Load().SetShareScope(share.ShareScope(s.session.Load().FilePathsSnapshot()))
		if lines := s.takeRelaySharedLines(); lines != nil {
			s.recordSharedLines(lines)
		}
		if s.configConfigured {
			_ = config.MutateShareTargets(func(_ *[]config.ShareTarget) error { return nil })
		}
		writeJSON(w, map[string]string{
			"ok":           "true",
			"hosted_token": tokenFromHostedURL(body.URL),
		})

	case http.MethodDelete:
		s.takeRelaySharedLines() // a pending relay record belongs to the share being removed
		// Unpublish from crit-web unless the caller already deleted remotely
		// (proxy_auth popup path passes local_only=1 after the relay DELETE).
		localOnly := r.URL.Query().Get("local_only") == "1"
		if !localOnly {
			target, targetErr := s.targetForRequest("")
			if targetErr != nil {
				http.Error(w, targetErr.Error(), http.StatusBadRequest)
				return
			}
			if _, dt := s.session.Load().GetShareState(); dt != "" {
				if err := share.UnpublishFromWeb(target.URL, dt, target.Auth.Token); err != nil {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadGateway)
					json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
					return
				}
			}
		}
		s.session.Load().SetSharedTarget("", "", "")
		s.session.Load().SetShareOrgInfo("", "", "")
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// shareFilesForSession returns the files to upload for the active session plus
// the review_type to tag the share with. For preview sessions it crawls the
// previewed HTML origin and its local assets; otherwise it loads the on-disk
// review files unchanged. Single source of truth for both the direct Share
// button path (handleShare) and the proxy-auth relay (handlePreviewPayload).
func (s *Server) shareFilesForSession() (files []ShareFile, reviewType string, err error) {
	sess := s.session.Load()
	if sess.ReviewType == "preview" {
		files, err = session.CrawlPreview(sess.Origin, s.previewEntryPath(sess))
		if err != nil {
			return nil, "", fmt.Errorf("crawling preview assets: %w", err)
		}
		return files, "preview", nil
	}
	return sess.LoadShareFilesFromDisk(), "", nil
}

// shareCLIArgsForSession returns the cli_args sent with a share. For preview
// sessions it is the canonical ["preview", entryPath] shape, where entryPath
// is the previewed file's path relative to the session root (see
// session.PreviewEntryPath). crit-web uses it as the review title and the
// crawl keys the entry HTML by the same value, so title and artifact path
// match. NewPreviewSession always sets Origin; a preview session without one
// gets nil. File-review sessions retain their existing review.json-only
// behavior.
func (s *Server) shareCLIArgsForSession(sess *Session) []string {
	if sess == nil {
		return nil
	}
	if sess.ReviewType != "preview" {
		return share.LoadCliArgsFromReviewFile(sess.CritJSONPath())
	}
	if sess.Origin == "" {
		return nil
	}
	return []string{"preview", s.previewEntryPath(sess)}
}

// previewEntryPath is the share-payload path of a preview session's HTML —
// the crawl key, the comment re-key and the title shareCLIArgsForSession sends.
func (s *Server) previewEntryPath(sess *Session) string {
	return session.PreviewEntryPath(sess.Origin, sess.RepoRoot)
}

func (s *Server) writeExistingShareIfPresent(w http.ResponseWriter) (bool, error) {
	target, err := s.targetForRequest("")
	if err != nil {
		return false, err
	}
	return s.writeExistingShareForTarget(w, target)
}

func (s *Server) writeExistingShareForTarget(w http.ResponseWriter, target config.ShareTarget) (bool, error) {
	// Uses GetShareState() to read both fields under a single lock (avoids TOCTOU race
	// where a concurrent DELETE /api/share-url could clear the token between two calls).
	existingURL, existingToken := s.session.Load().GetShareState()
	if existingURL == "" {
		return false, nil
	}

	_, err := share.FetchWebCommentsFromTarget(existingURL, target.URL, map[string]bool{}, map[string]bool{}, map[string]string{}, target.Auth.Token)
	if errors.Is(err, share.ErrShareNotFound) {
		s.session.Load().SetSharedTarget("", "", "")
		s.session.Load().SetShareScope("")
		s.session.Load().SetShareOrgInfo("", "", "")
		return false, nil
	}
	if err != nil {
		return false, err
	}

	writeJSON(w, map[string]any{
		"url":          existingURL,
		"delete_token": existingToken,
	})
	return true, nil
}

// handleShare uploads the current session to crit-web and returns the share URL.
// POST /api/share
func (s *Server) handleShare(w http.ResponseWriter, r *http.Request) { //nolint:gocyclo // Sharing coordinates session, target, policy, and persistence checks.
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// A direct share records its own lines; drop any left from a relay upload
	// that never confirmed, so a later POST /api/share-url can't write them.
	s.takeRelaySharedLines()
	// Read file content for the share. Preview sessions crawl the previewed
	// HTML origin + assets; other sessions use the on-disk review files (kept
	// current by review.SaveCritJSON). shareFilesForSession is the single source of
	// truth shared with the proxy-auth relay path.
	files, reviewType, err := s.shareFilesForSession()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(files) == 0 {
		http.Error(w, "no files in session", http.StatusBadRequest)
		return
	}

	filePaths := share.ShareFilePaths(files)

	// Parse optional org + visibility from request body.
	var shareReq struct {
		TargetURL  string `json:"target_url"`
		Org        string `json:"org"`
		OrgName    string `json:"org_name"`
		Visibility string `json:"visibility"`
	}
	if r.Body != nil && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&shareReq); err != nil {
			http.Error(w, "invalid request body", http.StatusBadRequest)
			return
		}
	}
	target, err := s.targetForRequest(shareReq.TargetURL)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if target.NeedsShareConsent() {
		http.Error(w, "share consent required", http.StatusForbidden)
		return
	}

	// Idempotent: existing shares always use their bound target.
	if handled, err := s.writeExistingShareForTarget(w, target); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	} else if handled {
		return
	}

	sess := s.session.Load()
	critPath := sess.CritJSONPath()

	// Comments are loaded from the review file by their session path. For a
	// preview the uploaded files are crawled (keyed by the entry path), but the
	// comments live under the session's previewed-file path — pass that so they
	// load, then shareReviewFiles re-keys them to the crawl entry. The scope is
	// always the session's file identity so restoreShareStateLocked matches it
	// on restart (it recomputes scope from s.Files, not from the crawled set).
	scopePaths := sess.FilePathsSnapshot()
	commentPaths := filePaths
	if reviewType == "preview" {
		commentPaths = scopePaths
	}

	cliArgs := s.shareCLIArgsForSession(sess)
	res, err := share.ShareReviewFilesWithCLIArgs(critPath, files, commentPaths, target.URL, target.Auth.Token, s.author, cliArgs, shareReq.Org, shareReq.Visibility, reviewType, sess.ShareRepoName())
	if err != nil {
		if errors.Is(err, share.ErrShareUnauthorized) {
			auth.ClearTargetAuth(target.URL)
			s.clearAuthState()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	sess.SetSharedTarget(res.URL, target.URL, res.DeleteToken)
	sess.SetShareScope(share.ShareScope(scopePaths))
	sess.SetShareOrgInfo(shareReq.Org, shareReq.OrgName, shareReq.Visibility)
	s.recordSharedLines(share.SharedLines(res.Comments))
	if s.configConfigured {
		_ = config.MutateShareTargets(func(_ *[]config.ShareTarget) error { return nil })
	}
	writeJSON(w, map[string]any{"url": res.URL, "delete_token": res.DeleteToken})
}

// handleRounds returns the per-round timeline for files-mode sessions. In
// git/range mode it returns 200 with an empty rounds list (the wire shape
// stays stable so the frontend doesn't need mode-specific code paths).
//
// GET /api/rounds
func (s *Server) handleRounds(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	session := s.session.Load()
	if session == nil {
		writeJSON(w, map[string]any{"current_round": 0, "rounds": []any{}})
		return
	}

	type roundEntry struct {
		N            int    `json:"n"`
		Additions    int    `json:"additions"`
		Deletions    int    `json:"deletions"`
		CommentCount int    `json:"comment_count"`
		CapturedAt   string `json:"captured_at"`
	}

	// Span current_round + rounds slice under a single RLock so a
	// round-complete that lands between the two reads can't yield an
	// internally inconsistent response (e.g. current=N with rounds ending at N-1).
	session.RLock()
	defer session.RUnlock()

	resp := map[string]any{
		"current_round": session.ReviewRound,
		"rounds":        []roundEntry{},
	}

	if session.Mode != "files" {
		writeJSON(w, resp)
		return
	}

	rounds := session.AvailableRounds()
	if len(rounds) == 0 {
		writeJSON(w, resp)
		return
	}

	// Per-round comment counts (comments where review_round == n).
	counts := make(map[int]int, len(rounds))
	for _, f := range session.Files {
		for _, c := range f.Comments {
			counts[c.ReviewRound]++
		}
	}
	for _, c := range session.ReviewComments() {
		counts[c.ReviewRound]++
	}

	out := make([]roundEntry, 0, len(rounds))
	for _, r := range rounds {
		var capturedAt string
		// Pick the EARLIEST CapturedAt across every file that snapshotted at
		// this round — Go map iteration order is randomized, so picking "the
		// first" produced a non-deterministic captured_at across requests.
		// The earliest is a meaningful representative (the moment the round
		// began capturing) and stable for any given snapshot map.
		var earliest time.Time
		for _, byRound := range session.RoundSnapshots {
			rs, ok := byRound[r]
			if !ok {
				continue
			}
			if earliest.IsZero() || rs.CapturedAt.Before(earliest) {
				earliest = rs.CapturedAt
			}
		}
		if !earliest.IsZero() {
			capturedAt = earliest.Format(time.RFC3339)
		}
		adds, dels := lineStatsForRound(session, r)
		out = append(out, roundEntry{
			N:            r,
			Additions:    adds,
			Deletions:    dels,
			CommentCount: counts[r],
			CapturedAt:   capturedAt,
		})
	}
	resp["rounds"] = out
	writeJSON(w, resp)
}

// lineStatsForRound aggregates added/removed line counts across every file
// with a snapshot at round n, comparing against round n-1. R1 (or any round
// where no n-1 snapshots exist) returns 0/0. Caller must hold session.mu
// (RLock is sufficient).
func lineStatsForRound(session *Session, n int) (int, int) {
	if n <= 1 {
		return 0, 0
	}
	var adds, dels int
	for _, byRound := range session.RoundSnapshots {
		curr, ok := byRound[n]
		if !ok {
			continue
		}
		prev, hasPrev := byRound[n-1]
		if !hasPrev {
			// New file at round n: every line counts as an addition.
			adds += len(diff.SplitLines(curr.Content))
			continue
		}
		entries := diff.ComputeLineDiff(prev.Content, curr.Content)
		for _, e := range entries {
			switch e.Type {
			case "added":
				adds++
			case "removed":
				dels++
			}
		}
	}
	return adds, dels
}

// handleSharePayload returns the JSON payload that would be POSTed to crit-web
// /api/reviews for a fresh share. Used by the popup-relay path (proxy_auth=
// true) so the browser can forward it through the authenticated popup
// instead of the Go server contacting crit-web directly. Same payload shape
// as POST /api/share would build internally.
func (s *Server) handleSharePayload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sess := s.session.Load()
	files := sess.LoadShareFilesFromDisk()
	if len(files) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "no files in session"})
		return
	}
	filePaths := share.ShareFilePaths(files)
	critPath := sess.CritJSONPath()
	comments, reviewRound := share.LoadCommentsForShare(critPath, filePaths, s.author)
	cliArgs := share.LoadCliArgsFromReviewFile(critPath)
	s.setRelaySharedLines(comments)
	payload := share.BuildSharePayload(files, comments, reviewRound, cliArgs, "", "", "", sess.ShareRepoName())
	share.AddResponses(payload, sess.Responses())
	writeJSON(w, payload)
}

// handlePreviewPayload returns the share payload for a preview session: it
// crawls the previewed HTML origin and its local assets, then builds the same
// POST /api/reviews payload the direct Share path produces, tagged with
// review_type=preview. Used by the proxy-auth relay so the browser popup can
// forward the snapshot through an authenticated session (relay is transport,
// not protocol — same endpoint, same payload shape).
func (s *Server) handlePreviewPayload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sess := s.session.Load()
	if sess == nil || sess.ReviewType != "preview" {
		http.Error(w, "not a preview session", http.StatusBadRequest)
		return
	}
	entryPath := s.previewEntryPath(sess)
	files, err := session.CrawlPreview(sess.Origin, entryPath)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// Include the previewed file's comments, re-keyed to the crawl entry, so the
	// proxy relay uploads the same payload (files + comments) as the direct
	// POST /api/share path. Comments span all session paths (DOM pins live on
	// live-route entries, not the HTML's "code" entry), so load across all of
	// them — not just the first. Without this, sharing via popup loses comments.
	comments, reviewRound := share.LoadPreviewShareComments(sess.CritJSONPath(), sess.FilePathsSnapshot(), s.author, entryPath)
	s.setRelaySharedLines(comments)
	if reviewRound == 0 {
		reviewRound = 1
	}
	payload := share.BuildSharePayload(files, comments, reviewRound, s.shareCLIArgsForSession(sess), "", "", "preview", sess.ShareRepoName())
	share.AddResponses(payload, sess.Responses())
	writeJSON(w, payload)
}

// handleUpsertPayload returns the JSON payload that would be PUT to
// crit-web /api/reviews/:token for a re-share. Used by the popup-relay path.
func (s *Server) handleUpsertPayload(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sess := s.session.Load()
	// Preview sessions have no on-disk review files (the FileEntry has no AbsPath),
	// so LoadShareFilesFromDisk returns empty → "no files in session". Use
	// shareFilesForSession, which crawls the preview HTML origin + assets (the same
	// source as the initial share) and returns on-disk files for other modes.
	files, reviewType, err := s.shareFilesForSession()
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	if len(files) == 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "no files in session"})
		return
	}
	critPath := sess.CritJSONPath()
	// Preview: load across all session paths (DOM pins on live-route entries)
	// and collapse onto the crawl entry, matching the initial-share payload.
	comments, reviewRound := share.LoadShareComments(critPath, files, sess.FilePathsSnapshot(), share.ShareFilePaths(files), s.author, reviewType)
	cliArgs := s.shareCLIArgsForSession(sess)
	deleteToken := sess.GetDeleteToken()
	s.setRelaySharedLines(comments)
	payload := share.BuildUpsertPayload(files, comments, deleteToken, reviewRound, cliArgs, sess.ShareRepoName())
	share.AddResponses(payload, sess.Responses())
	writeJSON(w, payload)
}

// setRelaySharedLines remembers the comment lines of a payload handed to the
// browser's proxy relay, until POST /api/share-url confirms the upload.
func (s *Server) setRelaySharedLines(comments []shareComment) {
	s.relaySharedLinesMu.Lock()
	s.relaySharedLines = share.SharedLines(comments)
	s.relaySharedLinesMu.Unlock()
}

func (s *Server) takeRelaySharedLines() map[string]session.SharedLine {
	s.relaySharedLinesMu.Lock()
	defer s.relaySharedLinesMu.Unlock()
	lines := s.relaySharedLines
	s.relaySharedLines = nil
	return lines
}

// recordSharedLines flushes pending session state so the review file exists
// and holds the new share fields, then writes the shared comment lines.
// Best effort: without a record, a later pull keeps local placements.
func (s *Server) recordSharedLines(lines map[string]session.SharedLine) {
	sess := s.session.Load()
	_ = sess.SyncWriteFiles()
	_ = share.RecordSharedLines(sess.CritJSONPath(), lines)
}

// handleSharePull fetches remote comments from crit-web (with the local bearer
// token) and merges them into the review file. Used by the browser Share UI
// when proxy_auth is off — the browser must not call crit-web cross-origin
// (CORS + missing Authorization on selfhosted OAuth instances).
//
// POST /api/share/pull
func (s *Server) handleSharePull(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	merged, repliesUpdated, err := s.pullAndMergeRemoteComments()
	if err != nil {
		s.writeShareTransportError(w, err)
		return
	}
	writeJSON(w, map[string]any{"merged": merged, "replies_updated": repliesUpdated})
}

// handleShareReshare pulls remote comments, merges them locally, then upserts
// the merged review to crit-web. Same direct-transport path the CLI uses for
// re-share; the browser calls this instead of cross-origin PUT/GET.
//
// POST /api/share/reshare
func (s *Server) handleShareReshare(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	s.takeRelaySharedLines() // see handleShare

	merged, repliesUpdated := s.softPullForReshare(w)
	if merged < 0 {
		return // fatal pull error already written
	}

	sess := s.session.Load()
	hostedURL, deleteToken := sess.GetShareState()
	if hostedURL == "" || deleteToken == "" {
		s.writeShareTransportError(w, errNoSharedReview)
		return
	}

	files, comments, existingCfg, err := s.reshareUpsertInputs(sess, hostedURL, deleteToken)
	if err != nil {
		status := http.StatusBadRequest
		if !errors.Is(err, errNoFilesInSession) {
			status = http.StatusInternalServerError
		}
		s.writeJSONError(w, status, err.Error())
		return
	}

	result, err := share.UpsertShareToWeb(existingCfg, files, comments, s.authTokenSnapshot(), sess.ShareRepoName())
	if err != nil {
		s.writeShareTransportError(w, err)
		return
	}
	// Non-fatal if local hash/round persistence fails — remote upsert already succeeded.
	if _, err := sess.ApplyReviewFileUpdate(func() error {
		return share.UpdateShareState(sess.CritJSONPath(), files, comments, result.ReviewRound, result.Sent)
	}); err != nil {
		log.Printf("Warning: saving share state after re-share: %v", err)
	}

	writeJSON(w, map[string]any{
		"url":             result.URL,
		"changed":         result.Changed,
		"review_round":    result.ReviewRound,
		"merged":          merged,
		"replies_updated": repliesUpdated,
	})
}

// softPullForReshare runs pull+merge. Fatal auth/not-found errors are written
// to w and return merged=-1. Other pull errors soft-fail (0, 0) like the CLI.
func (s *Server) softPullForReshare(w http.ResponseWriter) (merged, repliesUpdated int) {
	merged, repliesUpdated, err := s.pullAndMergeRemoteComments()
	if err == nil {
		return merged, repliesUpdated
	}
	if errors.Is(err, share.ErrShareUnauthorized) || errors.Is(err, share.ErrShareNotFound) {
		s.writeShareTransportError(w, err)
		return -1, 0
	}
	return 0, 0
}

// reshareUpsertInputs loads files + comments and builds the CritJSON used for
// UpsertShareToWeb, preferring on-disk LastShareHash / ReviewRound / CliArgs.
func (s *Server) reshareUpsertInputs(sess *Session, hostedURL, deleteToken string) ([]ShareFile, []shareComment, CritJSON, error) {
	files, reviewType, err := s.shareFilesForSession()
	if err != nil {
		return nil, nil, CritJSON{}, err
	}
	if len(files) == 0 {
		return nil, nil, CritJSON{}, errNoFilesInSession
	}

	critPath := sess.CritJSONPath()
	comments, _ := share.LoadShareComments(critPath, files, sess.FilePathsSnapshot(), share.ShareFilePaths(files), s.author, reviewType)

	existingCfg := CritJSON{
		ShareURL:     hostedURL,
		ShareBaseURL: sess.GetShareBaseURL(),
		DeleteToken:  deleteToken,
		ReviewRound:  sess.ReviewRound,
		CliArgs:      s.shareCLIArgsForSession(sess),
	}
	if data, readErr := session.ReadFileShared(review.ReviewPathsFor(critPath).Review); readErr == nil {
		var onDisk CritJSON
		if json.Unmarshal(data, &onDisk) == nil {
			existingCfg.LastShareHash = onDisk.LastShareHash
			existingCfg.Responses = onDisk.Responses
			if onDisk.ReviewRound > 0 {
				existingCfg.ReviewRound = onDisk.ReviewRound
			}
			if existingCfg.ShareBaseURL == "" {
				existingCfg.ShareBaseURL = onDisk.ShareBaseURL
			}
		}
	}
	return files, comments, existingCfg, nil
}

func (s *Server) writeJSONError(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": msg})
}

// pullAndMergeRemoteComments is the shared pull+merge used by /api/share/pull
// and the first half of /api/share/reshare. Returns merged/replies_updated
// counts. A successful merge is already loaded into the session.
func (s *Server) pullAndMergeRemoteComments() (merged, repliesUpdated int, err error) {
	sess := s.session.Load()
	hostedURL := sess.GetSharedURL()
	if tokenFromHostedURL(hostedURL) == "" {
		return 0, 0, errNoSharedReview
	}
	critPath := sess.CritJSONPath()
	// Flush pending edits and cancel the debounced save first. Otherwise a
	// save firing after MergeWebComments rewrites the review file from
	// in-memory state and drops the comments just pulled — and a re-share
	// then deletes them on crit-web. Skip it when there is no review file,
	// so a missing file still reports as an error below.
	if _, statErr := os.Stat(review.ReviewPathsFor(critPath).Review); statErr == nil {
		if err := sess.SyncWriteFiles(); err != nil {
			return 0, 0, fmt.Errorf("flushing review before pull: %w", err)
		}
	}
	data, readErr := session.ReadFileShared(review.ReviewPathsFor(critPath).Review)
	if readErr != nil {
		if os.IsNotExist(readErr) {
			return 0, 0, fmt.Errorf("review file not found")
		}
		return 0, 0, readErr
	}
	var cj CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		return 0, 0, err
	}

	target, targetErr := s.targetForRequest("")
	if targetErr != nil {
		return 0, 0, targetErr
	}
	fetched, err := share.FetchWebCommentsForReview(hostedURL, target.URL, cj, target.Auth.Token)
	if err != nil {
		return 0, 0, err
	}
	if !share.FetchHasUpdates(fetched) {
		sess.SyncCommentsFromDisk()
		return 0, 0, nil
	}
	rekeyPulledPreviewComments(sess, fetched.NewComments)
	if _, err := sess.ApplyReviewFileUpdate(func() error {
		_, _, daemonFocus := sess.PickerContext()
		return share.MergeFetchedCommentsFor(critPath, fetched, &daemonFocus)
	}); err != nil {
		return 0, 0, err
	}
	return len(fetched.NewComments), len(fetched.ReplyUpdates), nil
}

// rekeyPulledPreviewComments files comments pulled into a preview session
// under the previewed HTML's session path. crit-web keys them by the payload
// path (the entry path, or "index.html" for older shares), which is not a
// session file when the HTML is outside the session root. Under such a key
// the session never loads them and drops them on its next save, and the next
// re-share then deletes them on crit-web.
func rekeyPulledPreviewComments(sess *Session, comments []share.WebComment) {
	if sess == nil || sess.ReviewType != "preview" {
		return
	}
	paths := sess.FilePathsSnapshot()
	if len(paths) == 0 {
		return
	}
	for i := range comments {
		if comments[i].Scope != "review" && comments[i].FilePath != "" {
			comments[i].FilePath = paths[0]
		}
	}
}

var (
	errNoSharedReview   = errors.New("no shared review in this session")
	errNoFilesInSession = errors.New("no files in session")
)

func (s *Server) writeShareTransportError(w http.ResponseWriter, err error) {
	w.Header().Set("Content-Type", "application/json")
	switch {
	case errors.Is(err, errNoSharedReview):
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	case errors.Is(err, share.ErrShareUnauthorized):
		if target, terr := s.targetForRequest(""); terr == nil {
			auth.ClearTargetAuth(target.URL)
		} else if base := s.session.Load().GetShareBaseURL(); base != "" {
			auth.ClearTargetAuth(base)
		}
		auth.ClearAuthIdentity()
		s.clearAuthState()
		w.WriteHeader(http.StatusUnauthorized)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	case errors.Is(err, share.ErrShareNotFound):
		w.WriteHeader(http.StatusNotFound)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	default:
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
	}
}

// handleMergeComments accepts comments fetched from crit-web (via the popup
// relay) and merges them into the local review file. The token is derived
// server-side from the session's hosted URL — the client never supplies it.
func (s *Server) handleMergeComments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 10*1024*1024)
	var req struct {
		Comments []webComment `json:"comments"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		// http.MaxBytesError surfaces as a generic error from the decoder; we
		// translate over-limit explicitly so clients can distinguish.
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "invalid JSON: " + err.Error()})
		return
	}
	sess := s.session.Load()
	if tokenFromHostedURL(sess.GetSharedURL()) == "" {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]string{"error": "no shared review in this session"})
		return
	}
	critPath := sess.CritJSONPath()
	if _, err := os.Stat(review.ReviewPathsFor(critPath).Review); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		if os.IsNotExist(err) {
			json.NewEncoder(w).Encode(map[string]string{"error": "review file not found"})
		} else {
			json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		}
		return
	}
	data, err := session.ReadFileShared(review.ReviewPathsFor(critPath).Review)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	var cj CritJSON
	if err := json.Unmarshal(data, &cj); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}

	newComments, replyUpdates := dedupWebComments(cj, req.Comments)
	if len(newComments) == 0 && len(replyUpdates) == 0 {
		// Comments may already be on disk from a prior pull while memory is
		// still stale (e.g. pendingWrite blocked the file watcher).
		sess.SyncCommentsFromDisk()
		writeJSON(w, map[string]any{"merged": 0, "replies_updated": 0})
		return
	}
	// mergeWebComments writes review.json outside WriteFiles. Run it between
	// a flush and a reload so a debounced save cannot overwrite it, and so
	// /api/file/comments and the UI see pulled comments without waiting for
	// the 1s file watcher tick (which can also miss same-second mtime updates).
	if _, err := sess.ApplyReviewFileUpdate(func() error {
		_, _, daemonFocus := sess.PickerContext()
		return share.MergeWebCommentsFor(critPath, newComments, replyUpdates, &daemonFocus)
	}); err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		json.NewEncoder(w).Encode(map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, map[string]any{"merged": len(newComments), "replies_updated": len(replyUpdates)})
}

// handleFile returns file content + metadata for a single file.
// GET /api/file?path=server.go[&round=N]
//
// In files mode, ?round=N returns the snapshot recorded for that round. In
// git/range mode, the round parameter is ignored.
func (s *Server) handleFile(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "path query parameter required", http.StatusBadRequest)
		return
	}

	if served := serveFileAtRound(w, r, s.session.Load(), path); served {
		return
	}

	snapshot, ok := s.session.Load().GetFileSnapshot(path)
	if !ok {
		// File not in session (e.g. scoped view showing a file added after startup).
		// Try to serve it directly from disk.
		snapshot, ok = s.session.Load().GetFileSnapshotFromDisk(path)
		if !ok {
			http.Error(w, "File not found", http.StatusNotFound)
			return
		}
	}
	writeJSON(w, snapshot)
}

// serveFileAtRound writes a per-round snapshot response if the request
// includes a valid ?round=N for a files-mode session that has a snapshot for
// (path, round). Returns served=true when it has fully written the response
// (including 400/404). Returns served=false when the caller should fall
// through to the working-tree code path (no round param, git/range mode, or
// no snapshot recorded for this round).
func serveFileAtRound(w http.ResponseWriter, r *http.Request, session *Session, path string) bool {
	round, hasRound, valid := parseRoundParam(w, r)
	if !valid {
		// parseRoundParam wrote 400; signal handled.
		return true
	}
	if !hasRound {
		return false
	}
	if session == nil || session.Mode != "files" {
		return false
	}
	session.RLock()
	rs, ok := session.RoundSnapshotForFile(path, round)
	prev, hasPrev := session.RoundSnapshotForFile(path, round-1)
	session.RUnlock()
	if !ok {
		http.Error(w, "file_not_in_round", http.StatusNotFound)
		return true
	}
	resp := map[string]any{
		"path":     path,
		"round":    round,
		"content":  rs.Content,
		"status":   rs.Status,
		"position": rs.Position,
	}
	if hasPrev {
		resp["previous_content"] = prev.Content
	}
	writeJSON(w, resp)
	return true
}

// handleFileDiff returns diff hunks for a file.
// For code files: git diff hunks. For markdown files: inter-round LCS diff.
// GET /api/file/diff?path=server.go[&round=N][&w=1]
//
// In files mode, ?round=N returns the diff between round N's snapshot and
// round (N-1)'s snapshot. R1 is the baseline and has no previous content,
// so the response carries empty hunks. In git/range mode, the round
// parameter is ignored.
//
// ?w=1 recomputes the code diff with whitespace ignored (GitHub's ?w=1 parity);
// the markdown round diff always renders raw.
func (s *Server) handleFileDiff(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "path query parameter required", http.StatusBadRequest)
		return
	}

	if served := serveFileDiffAtRound(w, r, s.session.Load(), path); served {
		return
	}

	commit, ok := parseCommitParam(w, r)
	if !ok {
		return
	}
	scope := r.URL.Query().Get("scope")
	ignoreWS := r.URL.Query().Get("w") == "1"
	snapshot, ok := s.session.Load().GetFileDiffSnapshotScoped(path, scope, commit, ignoreWS)
	if !ok {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}
	writeJSON(w, snapshot)
}

// serveFileDiffAtRound writes a per-round diff response when the request
// includes a valid ?round=N for a files-mode session. Returns served=true
// when it has fully written the response (success or 400/404). Returns
// served=false when the caller should fall through to the working-tree code
// path (no round param, or git/range mode).
func serveFileDiffAtRound(w http.ResponseWriter, r *http.Request, session *Session, path string) bool {
	round, hasRound, valid := parseRoundParam(w, r)
	if !valid {
		return true
	}
	if !hasRound {
		return false
	}
	if session == nil || session.Mode != "files" {
		return false
	}
	session.RLock()
	rs, ok := session.RoundSnapshotForFile(path, round)
	prev, hasPrev := session.RoundSnapshotForFile(path, round-1)
	session.RUnlock()
	if !ok {
		http.Error(w, "file_not_in_round", http.StatusNotFound)
		return true
	}

	resp := map[string]any{
		"hunks":            []diff.DiffHunk{},
		"previous_content": prev.Content,
	}
	if hasPrev && prev.Content != rs.Content {
		entries := diff.ComputeLineDiff(prev.Content, rs.Content)
		hunks := diff.DiffEntriesToHunks(entries)
		if hunks == nil {
			hunks = []diff.DiffHunk{}
		}
		resp["hunks"] = hunks
	}
	writeJSON(w, resp)
	return true
}

// handleAllFileComments returns every file's visible comments in one
// response, keyed by path. The page loads diffs lazily on large reviews, and
// fetching comments per file costs one request each, so it reads them all
// here instead.
func (s *Server) handleAllFileComments(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	round, hasRound, valid := parseRoundParam(w, r)
	if !valid {
		return
	}
	sess := s.session.Load()
	byPath := sess.GetVisibleComments()
	if hasRound && sess.Mode == "files" {
		for path, comments := range byPath {
			if atRound := commentsAtOrBeforeRound(comments, round); len(atRound) > 0 {
				byPath[path] = atRound
			} else {
				delete(byPath, path)
			}
		}
	}
	writeJSON(w, byPath)
}

// handleFileComments handles GET (list) and POST (create) for file-scoped comments.
// GET/POST /api/file/comments?path=server.go
//
// In files mode, ?round=N filters the GET response via commentsAtOrBeforeRound:
// only comments authored at or before round N (and replies authored at or
// before N) are returned. Note that the Resolved / ResolvedRound fields on
// each returned comment reflect *current* state, not state-at-round-N — the
// frontend uses ResolvedRound to compute round-faithful resolution itself.
// See commentsAtOrBeforeRound for the full Stage 1 vs Stage 2 contract.
func (s *Server) handleFileComments(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "path query parameter required", http.StatusBadRequest)
		return
	}

	switch r.Method {
	case http.MethodGet:
		round, hasRound, valid := parseRoundParam(w, r)
		if !valid {
			return
		}
		comments := s.session.Load().GetComments(path)
		if hasRound && s.session.Load().Mode == "files" {
			comments = commentsAtOrBeforeRound(comments, round)
		}
		writeJSON(w, comments)

	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 10<<20) // 10MB
		var req struct {
			StartLine int        `json:"start_line"`
			EndLine   int        `json:"end_line"`
			Side      string     `json:"side"`
			Body      string     `json:"body"`
			Quote     string     `json:"quote"`
			Author    string     `json:"author"`
			Scope     string     `json:"scope"`
			FileHash  string     `json:"file_hash"`
			DOMAnchor *DOMAnchor `json:"dom_anchor"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if req.Body == "" {
			http.Error(w, "Comment body is required", http.StatusBadRequest)
			return
		}

		sess := s.session.Load()
		// Live pin: route to AddLivePin before line validation.
		if req.DOMAnchor != nil {
			author := req.Author
			if author == "" {
				author = s.author
			}
			c, ok := sess.AddLivePin(path, req.Body, author, s.authUserID(), req.DOMAnchor)
			if !ok {
				http.Error(w, "Live pin rejected", http.StatusBadRequest)
				return
			}
			// Fan out to SSE so other tabs (and the originating tab's review
			// panel) refresh without waiting for the watcher's 1s mtime tick.
			// The watcher's mergeExternalCritJSON path is suppressed for the
			// daemon's own writes (lastCritJSONMtime equals disk mtime after
			// WriteFiles), so cross-tab sync would otherwise stall until an
			// external mutation. Emitting here closes that gap for live pins.
			sess.Notify(SSEEvent{Type: "comments-changed"})
			writeJSONStatus(w, http.StatusCreated, c)
			return
		}

		// Ensure the file is registered in the session. Files that appear after
		// startup (e.g. user creates a new file while reviewing) may be visible in
		// scoped views but not yet in s.Files.
		sess.EnsureFileEntry(path)

		if req.Scope == "file" {
			c, ok := sess.AddFileComment(path, req.Body, req.Author, s.authUserID())
			if !ok {
				http.Error(w, "File not found", http.StatusNotFound)
				return
			}
			writeJSONStatus(w, http.StatusCreated, c)
			return
		}

		if req.StartLine < 1 || req.EndLine < req.StartLine {
			http.Error(w, "Invalid line range", http.StatusBadRequest)
			return
		}

		c, err := sess.AddCommentWithFileHash(path, req.StartLine, req.EndLine, normalizeCommentSide(req.Side), req.Body, req.Quote, req.Author, s.authUserID(), req.FileHash)
		if errors.Is(err, session.ErrCommentFileChanged) {
			http.Error(w, "File changed since the comment was opened", http.StatusConflict)
			return
		}
		if err != nil {
			http.Error(w, "File not found", http.StatusNotFound)
			return
		}
		writeJSONStatus(w, http.StatusCreated, c)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// normalizeCommentSide canonicalizes the wire `side` field to crit's internal
// representation: "" for the new (right) side and "old" for the deletion (left)
// side. Callers may pass GitHub-style "RIGHT"/"LEFT" (e.g. seeded payloads,
// pulled PR comments, third-party scripts); without normalization, those values
// flow into Comment.Side unchanged and cause the frontend's diff renderer to
// miss them when keying by `lineNumber + ':' + side`, falsely flagging fresh
// comments as "outdated" on first load.
func normalizeCommentSide(s string) string {
	switch strings.ToUpper(s) {
	case "LEFT", "OLD":
		return "old"
	case "RIGHT", "NEW", "":
		return ""
	default:
		return s
	}
}

// handleCommentByID handles PUT/DELETE for individual comments and CRUD for replies.
// PUT/DELETE /api/comment/{id}?path=server.go
// POST       /api/comment/{id}/replies?path=server.go
// PUT        /api/comment/{id}/replies/{rid}?path=server.go
// DELETE     /api/comment/{id}/replies/{rid}?path=server.go
// commentRoute holds the parsed components of a comment-by-ID URL path.
type commentRoute struct {
	kind string // "reply", "resolve", or "comment"
	id   string // the comment ID
	sub  string // for replies: the reply ID (may be empty for POST)
}

// routeCommentByID parses a URL suffix like "c5", "c5/replies", "c5/replies/r2",
// or "c5/resolve" and returns the route components. Returns false if the suffix is empty.
func routeCommentByID(trimmed string) (commentRoute, bool) {
	if trimmed == "" {
		return commentRoute{}, false
	}
	if parts := strings.SplitN(trimmed, "/replies", 2); len(parts) == 2 {
		return commentRoute{
			kind: "reply",
			id:   parts[0],
			sub:  strings.TrimPrefix(parts[1], "/"),
		}, true
	}
	if parts := strings.SplitN(trimmed, "/resolve", 2); len(parts) == 2 && parts[1] == "" {
		return commentRoute{kind: "resolve", id: parts[0]}, true
	}
	return commentRoute{kind: "comment", id: trimmed}, true
}

func (s *Server) handleCommentByID(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/comment/")
	route, ok := routeCommentByID(trimmed)
	if !ok {
		http.Error(w, "Comment ID required", http.StatusBadRequest)
		return
	}
	path := r.URL.Query().Get("path")
	if path == "" {
		http.Error(w, "path query parameter required", http.StatusBadRequest)
		return
	}

	switch route.kind {
	case "reply":
		s.handleReplyRoute(w, r, path, route.id, route.sub)
	case "resolve":
		s.handleFileCommentResolve(w, r, path, route.id)
	case "comment":
		s.handleFileCommentUpdate(w, r, path, route.id)
	}
}

// handleFileCommentResolve handles PUT /api/comment/{id}/resolve?path=X.
func (s *Server) handleFileCommentResolve(w http.ResponseWriter, r *http.Request, path, commentID string) {
	if r.Method != http.MethodPut {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Resolved bool `json:"resolved"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1MB
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	sess := s.session.Load()
	c, ok := sess.SetCommentResolved(path, commentID, req.Resolved)
	if !ok {
		http.Error(w, "Comment not found", http.StatusNotFound)
		return
	}
	// Fan out to SSE so other tabs (and the originating tab's review
	// panel) reflect the resolved-state flip without waiting for the
	// watcher's 1s mtime tick. Insert/reply/delete already broadcast;
	// resolve must too.
	sess.Notify(SSEEvent{Type: "comments-changed"})
	writeJSON(w, c)
}

// handleFileCommentPut decodes the PUT patch and applies body/anchor +
// live-mode drift patches in one shot. Extracted from handleFileCommentUpdate
// to keep that switch's cyclomatic complexity within budget.
func (s *Server) handleFileCommentPut(w http.ResponseWriter, r *http.Request, path, id string) {
	r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
	var req struct {
		Body           string     `json:"body"`
		DOMAnchor      *DOMAnchor `json:"dom_anchor"`
		Drifted        *bool      `json:"drifted,omitempty"`
		DriftedOnRound *int       `json:"drifted_on_round,omitempty"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	isDriftPatch := req.Drifted != nil || req.DriftedOnRound != nil
	if !isDriftPatch && req.Body == "" && req.DOMAnchor == nil {
		http.Error(w, "Comment body is required", http.StatusBadRequest)
		return
	}
	sess := s.session.Load()
	if isDriftPatch {
		c, ok := sess.PatchCommentDrift(path, id, req.Drifted, req.DriftedOnRound)
		if !ok {
			http.Error(w, "Comment not found", http.StatusNotFound)
			return
		}
		if req.Body == "" && req.DOMAnchor == nil {
			writeJSON(w, c)
			return
		}
	}
	c, ok, reason := sess.UpdateCommentWithAnchor(path, id, req.Body, req.DOMAnchor)
	if !ok {
		switch reason {
		case "not_found":
			http.Error(w, "Comment not found", http.StatusNotFound)
		case "anchor_on_code_comment":
			http.Error(w, "dom_anchor is only valid on live pins", http.StatusBadRequest)
		default:
			http.Error(w, "Update failed", http.StatusBadRequest)
		}
		return
	}
	writeJSON(w, c)
}

// handleFileCommentUpdate handles PUT and DELETE on /api/comment/{id}?path=X.
func (s *Server) handleFileCommentUpdate(w http.ResponseWriter, r *http.Request, path, id string) {
	switch r.Method {
	case http.MethodPut:
		s.handleFileCommentPut(w, r, path, id)

	case http.MethodDelete:
		sess := s.session.Load()
		// Authorize before delete: when the comment carries a non-empty
		// UserID, only that user (matched against the daemon's configured
		// AuthUserID) may delete it. Comments with empty UserID (legacy or
		// unauthed sessions) remain deletable by anyone — preserving
		// compatibility with file-mode reviews where AuthUserID is unset.
		// Replies cascade automatically because they're nested inside the
		// parent Comment struct.
		switch sess.DeleteFileCommentAs(path, id, s.authUserID()) {
		case DeleteResultNotFound:
			http.Error(w, "Comment not found", http.StatusNotFound)
			return
		case DeleteResultForbidden:
			http.Error(w, "Forbidden: only the comment's author may delete it", http.StatusForbidden)
			return
		}
		// Fan out to SSE so other tabs (and the originating tab's review
		// panel) drop the deleted comment without waiting for the watcher's
		// 1s mtime tick. Insert and reply paths already broadcast; delete
		// must too.
		sess.Notify(SSEEvent{Type: "comments-changed"})
		writeJSON(w, map[string]string{"status": "deleted"})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleCommits(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	commits := s.session.Load().GetCommits()
	writeJSON(w, commits)
}

// handleBranches returns grouped compare targets for the compare-against picker.
func (s *Server) handleBranches(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sess := s.session.Load()
	sess.RLock()
	repoRoot := sess.RepoRoot
	vc := sess.VCS
	sess.RUnlock()
	if vc == nil {
		writeJSON(w, vcs.CompareTargets{})
		return
	}
	targets, err := vcs.CompareTargetsFor(vc, repoRoot)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(w, targets)
}

// handleBaseBranch changes the diff base branch for the current session.
func (s *Server) handleBaseBranch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Branch string `json:"branch"`
		Ref    string `json:"ref"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, "Bad request: invalid JSON", http.StatusBadRequest)
		return
	}
	ref := strings.TrimSpace(body.Ref)
	if ref == "" {
		ref = strings.TrimSpace(body.Branch)
	}
	if ref == "" {
		http.Error(w, "Bad request: ref is required", http.StatusBadRequest)
		return
	}
	if err := s.session.Load().ChangeBaseBranch(ref); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"ok": "true"})
}

// replyOps abstracts the difference between file-scoped and review-scoped reply operations.
type replyOps struct {
	add    func(body, author string) (Reply, bool)
	update func(replyID, body string) (Reply, bool)
	delete func(replyID string) bool
}

// handleReplyCRUD handles POST/PUT/DELETE for reply routes using the provided operations.
func handleReplyCRUD(w http.ResponseWriter, r *http.Request, replyID string, ops replyOps) {
	switch {
	case r.Method == http.MethodPost && replyID == "":
		r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
		var req struct {
			Body   string `json:"body"`
			Author string `json:"author"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if req.Body == "" {
			http.Error(w, "Reply body is required", http.StatusBadRequest)
			return
		}
		reply, ok := ops.add(req.Body, req.Author)
		if !ok {
			http.Error(w, "Comment not found", http.StatusNotFound)
			return
		}
		writeJSONStatus(w, http.StatusCreated, reply)

	case r.Method == http.MethodPut && replyID != "":
		r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
		var req struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if req.Body == "" {
			http.Error(w, "Reply body is required", http.StatusBadRequest)
			return
		}
		reply, ok := ops.update(replyID, req.Body)
		if !ok {
			http.Error(w, "Reply not found", http.StatusNotFound)
			return
		}
		writeJSON(w, reply)

	case r.Method == http.MethodDelete && replyID != "":
		if !ops.delete(replyID) {
			http.Error(w, "Reply not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleReplyRoute(w http.ResponseWriter, r *http.Request, filePath, commentID, replyID string) {
	sess := s.session.Load()
	// Wrap each op so that successful mutations fan out comments-changed to
	// SSE subscribers. The watcher's mergeExternalCritJSON path is suppressed
	// for the daemon's own writes (lastCritJSONMtime equals disk mtime after
	// WriteFiles), so cross-tab sync would otherwise stall on reply CRUD in
	// live mode until an external mutation arrived.
	notify := func() { sess.Notify(SSEEvent{Type: "comments-changed"}) }
	handleReplyCRUD(w, r, replyID, replyOps{
		add: func(body, author string) (Reply, bool) {
			rep, ok := sess.AddReply(filePath, commentID, body, author, s.authUserID())
			if ok {
				notify()
			}
			return rep, ok
		},
		update: func(rid, body string) (Reply, bool) {
			rep, ok := sess.UpdateReply(filePath, commentID, rid, body)
			if ok {
				notify()
			}
			return rep, ok
		},
		delete: func(rid string) bool {
			ok := sess.DeleteReply(filePath, commentID, rid)
			if ok {
				notify()
			}
			return ok
		},
	})
}

func (s *Server) handleReviewCommentReplyRoute(w http.ResponseWriter, r *http.Request, commentID, replyID string) {
	handleReplyCRUD(w, r, replyID, replyOps{
		add: func(body, author string) (Reply, bool) {
			return s.session.Load().AddReviewCommentReply(commentID, body, author, s.authUserID())
		},
		update: func(rid, body string) (Reply, bool) {
			return s.session.Load().UpdateReviewCommentReply(commentID, rid, body)
		},
		delete: func(rid string) bool {
			return s.session.Load().DeleteReviewCommentReply(commentID, rid)
		},
	})
}

func (s *Server) handleReviewComments(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		round, hasRound, valid := parseRoundParam(w, r)
		if !valid {
			return
		}
		comments := s.session.Load().GetReviewComments()
		if hasRound && s.session.Load().Mode == "files" {
			comments = commentsAtOrBeforeRound(comments, round)
		}
		writeJSON(w, comments)

	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
		var req struct {
			Body   string `json:"body"`
			Author string `json:"author"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if req.Body == "" {
			http.Error(w, "Comment body is required", http.StatusBadRequest)
			return
		}
		c := s.session.Load().AddReviewComment(req.Body, req.Author, s.authUserID())
		writeJSONStatus(w, http.StatusCreated, c)

	case http.MethodDelete:
		s.session.Load().ClearAllComments()
		writeJSON(w, map[string]string{"status": "ok"})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleReviewCommentByID(w http.ResponseWriter, r *http.Request) {
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/review-comment/")
	route, ok := routeCommentByID(trimmed)
	if !ok {
		http.Error(w, "Comment ID required", http.StatusBadRequest)
		return
	}

	switch route.kind {
	case "reply":
		s.handleReviewCommentReplyRoute(w, r, route.id, route.sub)
	case "resolve":
		s.handleReviewCommentResolve(w, r, route.id)
	case "comment":
		s.handleReviewCommentUpdate(w, r, route.id)
	}
}

// handleReviewCommentResolve handles PUT /api/review-comment/{id}/resolve.
func (s *Server) handleReviewCommentResolve(w http.ResponseWriter, r *http.Request, commentID string) {
	if r.Method != http.MethodPut {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Resolved bool `json:"resolved"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20) // 1MB
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	sess := s.session.Load()
	c, ok := sess.ResolveReviewComment(commentID, req.Resolved)
	if !ok {
		http.Error(w, "Comment not found", http.StatusNotFound)
		return
	}
	// Fan out to SSE so other tabs (and the originating tab's review
	// panel) reflect the resolved-state flip without waiting for the
	// watcher's 1s mtime tick. Insert/reply/delete already broadcast;
	// resolve must too.
	sess.Notify(SSEEvent{Type: "comments-changed"})
	writeJSON(w, c)
}

// handleReviewCommentUpdate handles PUT and DELETE on /api/review-comment/{id}.
func (s *Server) handleReviewCommentUpdate(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodPut:
		r.Body = http.MaxBytesReader(w, r.Body, 10<<20)
		var req struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		if req.Body == "" {
			http.Error(w, "Comment body is required", http.StatusBadRequest)
			return
		}
		c, ok := s.session.Load().UpdateReviewComment(id, req.Body)
		if !ok {
			http.Error(w, "Comment not found", http.StatusNotFound)
			return
		}
		writeJSON(w, c)

	case http.MethodDelete:
		if !s.session.Load().DeleteReviewComment(id) {
			http.Error(w, "Comment not found", http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusNoContent)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleRoundComplete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	sess := s.session.Load()
	sess.RLock()
	isRange := sess.Focus.Kind == FocusRange
	sess.RUnlock()
	if isRange {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusConflict)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error": "round-complete is not meaningful in range mode",
		})
		return
	}
	sess.SignalRoundComplete()
	writeJSON(w, map[string]string{"status": "ok"})
}

// rangeHeadMovedMessage is the daemon log line for a range head that moved
// between rounds.
func rangeHeadMovedMessage(mv session.RangeHeadMove) string {
	msg := fmt.Sprintf("Range head moved: %.7s -> %.7s", mv.OldHead, mv.NewHead)
	if mv.Rewritten {
		msg += " (branch rewritten)"
	}
	if mv.Carried > 0 {
		msg += fmt.Sprintf(", %d comment(s) carried forward", mv.Carried)
	}
	return msg
}

// handleFocus accepts POST /api/focus to switch the session's focus.
// Body is a JSON Focus payload. Rejects full-stack scope without DefaultSHA
// with HTTP 400. SetFocus emits SSE focus-changed on success.
func (s *Server) handleFocus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	var req Focus
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "Bad request: "+err.Error(), http.StatusBadRequest)
		return
	}
	sess := s.session.Load()
	// A range picked at the branch tip follows HEAD from round to round.
	if err := sess.SetFocus(sess.WithHeadRefAtTip(req)); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	writeJSON(w, map[string]string{"status": "ok"})
}

func (s *Server) handleFinish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	if _, _, trust := s.loadPromptConfig(); trust.Untrusted {
		http.Error(w, "project prompt trust required", http.StatusForbidden)
		return
	}

	req, err := decodeFinishRequest(r)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	sess := s.session.Load()
	// Synchronous, serialized flush before building the agent-facing payload.
	// Bare WriteFiles races with the debounce timer (both call session.AtomicWriteFile
	// concurrently on the same target, which has manifested as ENOENT failures on
	// Windows where the read-after-write window is wider).
	if err := sess.SyncWriteFiles(); err != nil {
		http.Error(w, fmt.Sprintf("writing review file: %v", err), http.StatusInternalServerError)
		return
	}

	newComments := sess.NewCommentCount()
	unresolvedComments := sess.UnresolvedCommentCount()
	stats := s.buildSessionStats(sess)

	decision := req.decision(unresolvedComments)
	approved := decision.approved()
	finish, ok := s.renderFinishPrompt(w, sess, decision, stats)
	if !ok {
		return
	}
	response := s.recordFinishResponse(sess, decision)
	payload := s.prepareFinish(sess, finish, decision, response, stats, unresolvedComments)
	// The finish event below lets a waiting client stop the daemon at once, so
	// the browser's response must be complete on the wire before it is sent.
	finishResp := maps.Clone(payload)
	finishResp["status"] = "finished"
	writeJSONComplete(w, finishResp)

	s.publishFinish(sess, payload, approved, newComments)
}

// prepareFinish does the work every finish shares once its prompt is
// rendered and its response recorded: mark the session waiting for the
// agent, run the finish hook, and build the payload.
func (s *Server) prepareFinish(sess *Session, finish prompt.FinishResult, decision finishDecision, response session.Response, stats map[string]any, unresolved int) map[string]any {
	comments := []comment.ListedComment{}
	if unresolved > 0 {
		comments = listUnresolvedComments(sess)
	}
	nextCommand := session.NextRoundCommand(sess)
	if !decision.approved() {
		sess.SetWaitingForAgent(true)
	}

	// Run the configured command hook (if any) for this finish state. Hooks run
	// synchronously after the review file is persisted so scripts can read
	// $CRIT_REVIEW_PATH; failures/timeouts are logged and never block finish.
	s.runFinishHooks(sess, decision, stats)

	return s.finishPayload(finish, decision, response, comments, nextCommand, stats)
}

// publishFinish sends the finish event to the browser and to a waiting
// review-cycle client, then does the after-finish bookkeeping.
func (s *Server) publishFinish(sess *Session, payload map[string]any, approved bool, newComments int) {
	// Encode approved status into SSE event content as JSON so review-cycle
	// clients can extract it without string matching on the prompt.
	// Mirror the finish response so review-cycle consumers see the same fields.
	eventData, _ := json.Marshal(payload)
	sess.Notify(SSEEvent{
		Type:    "finish",
		Content: string(eventData),
	})

	s.afterFinish(sess, approved, newComments)
}

// finishPayload is the body shared by the /api/finish response and the
// finish SSE event. The auto-close-after-approve delay travels with it so the
// browser does not need a second /api/config round-trip after approval. That
// round-trip races with stopDaemonOnApproval, which stops the daemon as soon
// as the approved finish response has been processed.
func (s *Server) finishPayload(finish prompt.FinishResult, decision finishDecision, response session.Response, comments []comment.ListedComment, nextCommand string, stats map[string]any) map[string]any {
	payload := map[string]any{
		"prompt":       finish.Prompt,
		"approved":     decision.approved(),
		"state":        decision.State,
		"response":     response,
		"comments":     comments,
		"next_command": nextCommand,
		"stats":        stats,
		"prompt_meta":  finish.Meta,
	}
	if ms, enabled := s.cfg.CloseOnApproveAfterMsEnabled(); enabled {
		payload["close_on_approve_after_ms"] = ms
	}
	return payload
}

// afterFinish updates the status line and records session stats once the
// finish has been sent.
func (s *Server) afterFinish(sess *Session, approved bool, newComments int) {
	if s.status != nil {
		round := sess.GetReviewRound()
		// The agent has a prompt to act on unless the review was approved,
		// whatever the unresolved count: the response state decides.
		s.status.RoundFinished(round, newComments, !approved)
		if !approved {
			s.status.WaitingForAgent()
		}
	}

	if approved && !s.statsRecorded && !s.sessionStartedAt.IsZero() && !s.cfg.DisableStats {
		recordSessionStats(sess, s.author, s.sessionStartedAt)
		s.statsRecorded = true
	}
}

// buildSessionStats returns duration/files/comments for the current session,
// or nil if the session start time was never recorded.
func (s *Server) buildSessionStats(sess *Session) map[string]any {
	if s.sessionStartedAt.IsZero() {
		return nil
	}
	duration := int(math.Round(time.Since(s.sessionStartedAt).Seconds()))
	files, comments := session.SessionActivity(sess, s.author)
	return map[string]any{
		"duration_seconds":   duration,
		"files_reviewed":     files,
		"comments_submitted": comments,
	}
}

const approvedNoCommentsPrompt = "Review approved with no comments — no changes requested."

func listUnresolvedComments(sess *Session) []comment.ListedComment {
	return listComments(sess, true)
}

func listAllComments(sess *Session) []comment.ListedComment {
	return listComments(sess, false)
}

func listComments(sess *Session, unresolvedOnly bool) []comment.ListedComment {
	cj, err := review.LoadCritJSON(sess.CritJSONPath())
	if err != nil {
		return nil
	}
	return comment.ListCommentsFromCritJSON(cj, unresolvedOnly)
}

func buildCommentsListCommand(sess *Session) string {
	return "crit comments --json " + clicmd.ShellQuoteArg(sess.CritJSONPath())
}

// APIVersion is the HTTP API protocol version returned by GET /api/health as
// api_version. Bump only for breaking changes (removed/renamed fields or
// endpoints, changed field meaning, or changed request shape). Additive
// changes do not require a bump. Clients treat a missing field as version 0.
const APIVersion = 1

// handleShutdown stops the daemon the way SIGTERM does: in-flight responses
// complete and browsers receive server-shutdown. It is readiness-gated because
// an initialising daemon cannot act on the stop until init ends.
func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	// Any page script, even a same-origin preview, sends Sec-Fetch-Site or
	// Origin; only the CLI may stop the daemon.
	if r.Header.Get("Sec-Fetch-Site") != "" || r.Header.Get("Origin") != "" {
		http.Error(w, "Forbidden: shutdown is CLI-only", http.StatusForbidden)
		return
	}
	// The caller names the daemon it means, so a stale session entry whose
	// port now belongs to another daemon cannot stop that one, even while it
	// is still initialising.
	if pid, err := strconv.Atoi(r.URL.Query().Get("pid")); err != nil || pid != os.Getpid() {
		http.Error(w, "pid does not match this daemon", http.StatusConflict)
		return
	}
	if !s.requireReady(w) {
		return
	}
	if s.stopDaemon == nil {
		http.Error(w, "shutdown not available", http.StatusServiceUnavailable)
		return
	}
	writeJSON(w, map[string]any{"status": "stopping"})
	s.stopDaemon()
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	browserClients := false
	if sess := s.session.Load(); sess != nil {
		browserClients = sess.HasBrowserClients()
	}
	writeJSON(w, map[string]any{
		"status":          "ok",
		"browser_clients": browserClients,
		"review_clients":  s.reviewClients.Load(),
		"api_version":     APIVersion,
	})
}

// handleReviewCycle is the unified endpoint for the daemon-client pattern.
// On first call (awaitingFirstReview=true): just blocks until user finishes review.
// On subsequent calls: signals round-complete first, then blocks.
// Returns the same feedback payload as handleFinish.
func (s *Server) handleReviewCycle(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sess := s.session.Load()
	// A plan hook starts the next round when the agent submits the plan
	// again. While it waits, the finish prompt says that instead of
	// `crit plan --name`.
	if planHook := planHookParam(r, sess); planHook != "" {
		sess.SetPlanHook(planHook)
		defer sess.SetPlanHook("")
	}

	// Subscribe BEFORE round-complete to avoid missing the finish event
	// if the user clicks "Finish Review" in the brief window between
	// SignalRoundComplete and Subscribe.
	ch := sess.Subscribe()
	defer sess.Unsubscribe(ch)
	s.reviewClients.Add(1)
	defer s.reviewClients.Add(-1)

	// A shared review can also be finished on crit-web: watch for a response
	// there while this client waits.
	watchCtx, stopWatch := context.WithCancel(r.Context())
	defer stopWatch()
	go s.watchRemoteFinish(watchCtx, sess)

	if !sess.IsAwaitingFirstReview() {
		// A --range review whose head is HEAD (or a branch) shows the commit
		// the agent is at now, not the one it was at when the daemon started.
		if mv, err := sess.FollowRangeHead(); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: range head not updated: %v\n", err)
		} else if mv.NewHead != "" {
			fmt.Fprintln(os.Stderr, rangeHeadMovedMessage(mv))
		}
		// Agent finished changes — signal round-complete so browser refreshes
		sess.SignalRoundComplete()
	}

	for {
		select {
		case event := <-ch:
			if event.Type == "finish" {
				sess.SetAwaitingFirstReview(false)
				// Parse the structured finish event data
				var finishData struct {
					Prompt                string                  `json:"prompt"`
					Approved              bool                    `json:"approved"`
					State                 string                  `json:"state"`
					Response              *session.Response       `json:"response"`
					Stats                 map[string]any          `json:"stats"`
					Comments              []comment.ListedComment `json:"comments"`
					PromptMeta            *prompt.Meta            `json:"prompt_meta"`
					NextCommand           string                  `json:"next_command"`
					CloseOnApproveAfterMs *int                    `json:"close_on_approve_after_ms"`
				}
				json.Unmarshal([]byte(event.Content), &finishData)
				nextCommand := finishData.NextCommand
				if nextCommand == "" {
					nextCommand = session.NextRoundCommand(sess)
				}
				cycleResp := map[string]any{
					"status":       "finished",
					"prompt":       finishData.Prompt,
					"approved":     finishData.Approved,
					"state":        finishData.State,
					"response":     finishData.Response,
					"comments":     finishData.Comments,
					"stats":        finishData.Stats,
					"next_command": nextCommand,
					"prompt_meta":  finishData.PromptMeta,
				}
				if finishData.CloseOnApproveAfterMs != nil {
					cycleResp["close_on_approve_after_ms"] = *finishData.CloseOnApproveAfterMs
				}
				writeJSON(w, cycleResp)
				return
			}
			if event.Type == "server-shutdown" {
				// Daemon is shutting down before the user finished reviewing.
				// Tell the client explicitly so it can deny rather than fall
				// through to the connection-error path and silently approve.
				writeJSONStatus(w, http.StatusServiceUnavailable, map[string]any{
					"status":   "shutdown",
					"approved": false,
					"comments": []comment.ListedComment{},
					"prompt":   "crit daemon shut down before review was finished.",
				})
				return
			}
		case <-r.Context().Done():
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
	}
}

// planHookParam returns the plan hook kind a review-cycle client declared
// (plan_mode or codex), or "" for any other client or session mode.
func planHookParam(r *http.Request, sess *Session) string {
	if sess.Mode != "plan" {
		return ""
	}
	switch v := r.URL.Query().Get("plan_hook"); v {
	case "plan_mode", "codex":
		return v
	default:
		return ""
	}
}

func (s *Server) handleWaitForEvent(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sess := s.session.Load()
	ch := sess.Subscribe()
	defer sess.Unsubscribe(ch)

	for {
		select {
		case event := <-ch:
			if event.Type == "finish" {
				writeJSON(w, event)
				return
			}
		case <-r.Context().Done():
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		}
	}
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	// Safari won't fire EventSource.onopen until it sees a body byte.
	fmt.Fprint(w, ":\n\n")
	flusher.Flush()

	sess := s.session.Load()
	sess.BrowserConnect()
	defer sess.BrowserDisconnect()

	ch := sess.Subscribe()
	defer sess.Unsubscribe(ch)

	heartbeat := time.NewTicker(sseHeartbeatInterval)
	defer heartbeat.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			fmt.Fprint(w, ":\n\n")
			flusher.Flush()
		case event, ok := <-ch:
			if !ok {
				return
			}
			data, _ := json.Marshal(event)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event.Type, data)
			flusher.Flush()
			// server-shutdown is the last event; returning lets the HTTP
			// server finish shutting down instead of waiting for the client.
			if event.Type == "server-shutdown" {
				return
			}
		}
	}
}

// handleAttachments dispatches both attachment upload (POST /api/attachments)
// and fetch (GET /api/attachments/{filename}). Storage lives at
// review.ReviewPathsFor(s.reviewPath).Attachments so the v4 clearReviewFolder pass
// removes attachments alongside review.json on cleanup.
func (s *Server) handleAttachments(w http.ResponseWriter, r *http.Request) {
	if s.reviewPath == "" {
		http.Error(w, "Attachment storage unavailable (no review path)", http.StatusServiceUnavailable)
		return
	}

	suffix := strings.TrimPrefix(r.URL.Path, "/api/attachments")
	suffix = strings.TrimPrefix(suffix, "/")

	switch r.Method {
	case http.MethodPost:
		if suffix != "" {
			http.Error(w, "POST takes no path suffix", http.StatusBadRequest)
			return
		}
		s.handleAttachmentUpload(w, r)
	case http.MethodGet:
		if suffix == "" {
			http.Error(w, "Filename required", http.StatusBadRequest)
			return
		}
		s.handleAttachmentGet(w, r, suffix)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleAttachmentUpload accepts a single multipart form field named "file"
// containing image bytes. Validates MIME, persists via saveAttachment, and
// returns the *relative* URL (`attachments/<uuid>.<ext>`) the frontend
// should embed verbatim in the comment markdown — the source of truth in
// review.json is the relative form, with each render target rewriting at
// its own publish boundary.
//
// The original_filename is sanitized server-side and returned so the
// frontend can use it as alt text without trusting raw upload metadata.
func (s *Server) handleAttachmentUpload(w http.ResponseWriter, r *http.Request) {
	// Cap the entire request body. Multipart adds a small overhead beyond
	// the raw image bytes; a generous +1MB ceiling keeps the math simple.
	r.Body = http.MaxBytesReader(w, r.Body, MaxAttachmentBytes+(1<<20))

	if err := r.ParseMultipartForm(MaxAttachmentBytes + (1 << 20)); err != nil {
		http.Error(w, "Invalid multipart form: "+err.Error(), http.StatusBadRequest)
		return
	}

	file, header, err := r.FormFile("file")
	if err != nil {
		http.Error(w, "Missing 'file' field", http.StatusBadRequest)
		return
	}
	defer file.Close()

	// Read up to MaxAttachmentBytes+1 so we can detect overflow distinctly
	// from a successful read at exactly the cap.
	buf := make([]byte, MaxAttachmentBytes+1)
	n, err := io.ReadFull(file, buf)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		http.Error(w, "Read upload: "+err.Error(), http.StatusBadRequest)
		return
	}
	if n > MaxAttachmentBytes {
		http.Error(w, fmt.Sprintf("Image too large (max %d bytes)", MaxAttachmentBytes), http.StatusRequestEntityTooLarge)
		return
	}
	data := buf[:n]

	filename, err := saveAttachment(s.reviewPath, data)
	if err != nil {
		// MIME rejections deserve 415; everything else is 400.
		if strings.HasPrefix(err.Error(), "unsupported image type") {
			http.Error(w, err.Error(), http.StatusUnsupportedMediaType)
			return
		}
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// header may be nil if FormFile is called creatively in tests; guard.
	originalFilename := ""
	if header != nil {
		originalFilename = sanitizeAttachmentAltText(header.Filename)
	}

	writeJSONStatus(w, http.StatusCreated, map[string]string{
		"filename":          filename,
		"original_filename": originalFilename,
		"url":               "attachments/" + filename,
	})
}

// handleAttachmentGet serves a previously uploaded attachment by its UUID
// filename. The filename regex makes path traversal impossible without the
// caller having to look at r.URL.Path themselves.
func (s *Server) handleAttachmentGet(w http.ResponseWriter, r *http.Request, filename string) {
	path, mime, err := attachmentPathFor(s.reviewPath, filename)
	if err != nil {
		http.Error(w, "Invalid attachment filename", http.StatusBadRequest)
		return
	}
	f, err := os.Open(path)
	if err != nil {
		http.Error(w, "Attachment not found", http.StatusNotFound)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		http.Error(w, "Stat failed", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", mime)
	// UUIDs are never reused; the bytes behind a URL never change.
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	http.ServeContent(w, r, filename, info.ModTime(), f)
}

func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	reqPath := strings.TrimPrefix(r.URL.Path, "/files/")
	reqPath = filepath.ToSlash(filepath.Clean(reqPath))
	if reqPath == "" || reqPath == "." || strings.HasPrefix(reqPath, "../") || strings.Contains(reqPath, "/../") {
		http.Error(w, "Invalid file path", http.StatusBadRequest)
		return
	}

	baseDir := s.session.Load().RepoRoot
	fullPath := filepath.Join(baseDir, reqPath)
	cleanPath, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		http.Error(w, "File not found", http.StatusNotFound)
		return
	}
	resolvedBase, err := filepath.EvalSymlinks(baseDir)
	if err != nil {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}
	if !strings.HasPrefix(cleanPath, resolvedBase+string(filepath.Separator)) {
		http.Error(w, "Access denied", http.StatusForbidden)
		return
	}

	// Repo files are untrusted and share the daemon's origin. The review page
	// loads them only as <img>, which this policy does not affect; an HTML or
	// SVG file opened here directly (a link, or a sandboxed preview navigating
	// its tab) renders without script and on an opaque origin.
	w.Header().Set("Content-Security-Policy", "sandbox")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	http.ServeFile(w, r, cleanPath)
}

func (s *Server) handleQR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	url := r.URL.Query().Get("url")
	if url == "" {
		http.Error(w, "Missing url parameter", http.StatusBadRequest)
		return
	}
	code, err := qr.Encode(url, qr.L)
	if err != nil {
		http.Error(w, "QR generation failed", http.StatusInternalServerError)
		return
	}

	size := code.Size
	scale := 4
	imgSize := size * scale
	padding := 16

	var b strings.Builder
	b.WriteString(fmt.Sprintf(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d">`, imgSize+padding*2, imgSize+padding*2))
	for y := 0; y < size; y++ {
		for x := 0; x < size; x++ {
			if code.Black(x, y) {
				b.WriteString(fmt.Sprintf(`<rect x="%d" y="%d" width="%d" height="%d"/>`, x*scale+padding, y*scale+padding, scale, scale))
			}
		}
	}
	b.WriteString(`</svg>`)

	w.Header().Set("Content-Type", "image/svg+xml")
	w.Write([]byte(b.String()))
}

func (s *Server) handleFilesList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	sess := s.session.Load()
	var paths []string
	var err error

	// Try VCS first (works in both "git" and "files" mode when inside a repo),
	// fall back to filesystem walk for non-VCS directories.
	if sess.VCS != nil {
		paths, err = sess.VCS.AllTrackedFiles(sess.RepoRoot)
	} else {
		err = fmt.Errorf("no VCS")
	}
	if err != nil {
		paths, err = vcs.WalkFiles(sess.RepoRoot)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	paths = filterPathsIgnored(paths, sess.IgnorePatterns)

	query := r.URL.Query().Get("q")
	const maxResults = 10

	var results []string
	if query == "" {
		// No query: return first N paths alphabetically
		sort.Strings(paths)
		if len(paths) > maxResults {
			results = paths[:maxResults]
		} else {
			results = paths
		}
	} else {
		results = fuzzyFilterPaths(paths, query, maxResults)
	}

	if results == nil {
		results = []string{}
	}

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(results)
}

// fuzzyFilterPaths scores each path against query using fuzzy matching and
// returns the top N results sorted by score (descending).
func fuzzyFilterPaths(paths []string, query string, limit int) []string {
	query = strings.ToLower(query)

	type scored struct {
		path  string
		score float64
	}
	var matches []scored

	for _, p := range paths {
		s := fuzzyScore(query, p)
		if s >= 0 {
			matches = append(matches, scored{p, s})
		}
	}

	sort.Slice(matches, func(i, j int) bool {
		return matches[i].score > matches[j].score
	})

	if len(matches) > limit {
		matches = matches[:limit]
	}

	result := make([]string, len(matches))
	for i, m := range matches {
		result[i] = m.path
	}
	return result
}

// fuzzyScore returns a score >= 0 if all characters in query appear in text
// in order, or -1 if not. Higher scores indicate better matches.
func fuzzyScore(query, text string) float64 {
	textLower := strings.ToLower(text)
	qi := 0
	score := 0.0
	consecutive := 0
	lastMatchPos := -1

	for ti := 0; ti < len(textLower) && qi < len(query); ti++ {
		if textLower[ti] == query[qi] {
			qi++
			if ti == lastMatchPos+1 {
				consecutive++
				score += float64(consecutive) * 2
			} else {
				consecutive = 0
				score += 1
			}
			if ti == 0 || text[ti-1] == '/' || text[ti-1] == '.' || text[ti-1] == '-' || text[ti-1] == '_' {
				score += 5
			}
			lastMatchPos = ti
		}
	}

	if qi < len(query) {
		return -1
	}
	score -= float64(len(text)) * 0.1
	return score
}

// agentRequestBody is the JSON body for POST /api/agent/request.
type agentRequestBody struct {
	CommentID string `json:"comment_id"`
	FilePath  string `json:"file_path"`
}

// agentName extracts the binary name from the agent command string.
func agentName(cmd string) string {
	parts := strings.Fields(cmd)
	if len(parts) == 0 {
		return "agent"
	}
	return filepath.Base(parts[0])
}

// handleAgentRequest dispatches a comment to the configured agent command.
// POST /api/agent/request
func (s *Server) handleAgentRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.agentCmd == "" {
		http.Error(w, "agent_cmd not configured", http.StatusBadRequest)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	var body agentRequestBody
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.CommentID == "" {
		http.Error(w, "Bad request: comment_id required", http.StatusBadRequest)
		return
	}

	sess := s.session.Load()
	comment, filePath, found := sess.FindCommentByID(body.CommentID, body.FilePath)
	if found {
		sess.SetCommentLive(filePath, comment.ID)
	} else {
		comment, found = sess.FindReviewCommentByID(body.CommentID)
		if !found {
			http.Error(w, "Comment not found", http.StatusNotFound)
			return
		}
		filePath = ""
		sess.SetReviewCommentLive(comment.ID)
	}

	prompt := buildAgentPrompt(comment, filePath)

	// Run agent command asynchronously. Tracked via bgWG so the daemon
	// shutdown path can wait for the reply to be posted before WriteFiles
	// persists the final review state.
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		s.runAgentCmd(prompt, comment.ID, filePath)
	}()

	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"status":     "accepted",
		"comment_id": body.CommentID,
		"file_path":  filePath,
	})
}

// buildAgentPrompt constructs a prompt string from a comment for the agent.
func buildAgentPrompt(c Comment, filePath string) string {
	var b strings.Builder
	if filePath == "" {
		b.WriteString("A reviewer left a general comment on this review")
	} else {
		b.WriteString("A reviewer left a comment on " + filePath)
		if c.StartLine > 0 {
			if c.EndLine > c.StartLine {
				b.WriteString(fmt.Sprintf(" (lines %d-%d)", c.StartLine, c.EndLine))
			} else {
				b.WriteString(fmt.Sprintf(" (line %d)", c.StartLine))
			}
		}
	}
	b.WriteString(":\n\n")
	if c.Quote != "" {
		b.WriteString("Code:\n```\n")
		b.WriteString(c.Quote)
		b.WriteString("\n```\n\n")
	}
	b.WriteString("Comment:\n> ")
	b.WriteString(c.Body)
	b.WriteString("\n\n")
	for _, reply := range c.Replies {
		b.WriteString(fmt.Sprintf("Reply from %s:\n> %s\n\n", reply.Author, reply.Body))
	}
	b.WriteString("Address this comment. If it requires a code change, make the edit.\n\n" +
		"IMPORTANT: Do NOT run `crit comment` or `crit` commands. " +
		"Just print your response to stdout — it will be posted as a reply automatically.\n")
	return b.String()
}

// runAgentCmd executes the configured agent command with the given prompt.
// If agent_cmd contains {prompt}, the placeholder is replaced with the prompt
// as a single argument. Otherwise, the prompt is piped via stdin.
func (s *Server) runAgentCmd(prompt string, commentID string, filePath string) {
	// Parent on the daemon shutdown ctx so SIGINT/SIGTERM kills
	// the agent subprocess instead of orphaning it (the subprocess has its
	// own session id via daemonSysProcAttr). Tests that don't wire a shutdown
	// ctx fall back to context.Background() — same behavior as before.
	ctx, cancel := context.WithTimeout(s.effectiveCtx(), 10*time.Minute)
	defer cancel()

	parts := strings.Fields(s.agentCmd)
	if len(parts) == 0 {
		return
	}
	log.Printf("agent-request %s: running %q", commentID, s.agentCmd)

	// Replace {prompt} placeholder with the actual prompt as a single argument.
	hasPlaceholder := false
	for i, p := range parts {
		if p == "{prompt}" {
			parts[i] = prompt
			hasPlaceholder = true
		}
	}

	cmd := exec.CommandContext(ctx, parts[0], parts[1:]...)
	if !hasPlaceholder {
		cmd.Stdin = strings.NewReader(prompt)
	}
	sess := s.session.Load()
	cmd.Dir = sess.RepoRoot

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	if err != nil {
		log.Printf("agent-request %s: error: %v\nStderr: %s", commentID, err, stderr.String())
		return
	}

	response := strings.TrimSpace(stdout.String())
	if response == "" {
		log.Printf("agent-request %s: completed (no output)", commentID)
		return
	}

	author := agentName(s.agentCmd)
	log.Printf("agent-request %s: completed, posting reply (%d bytes)\nResponse: %s\nStderr: %s", commentID, len(response), response, stderr.String())
	// Try original path first, then search all files (path may have changed during agent run)
	_, ok := sess.AddReply(filePath, commentID, response, author, "")
	if !ok {
		if _, actualPath, found := sess.FindCommentByID(commentID, ""); found {
			_, ok = sess.AddReply(actualPath, commentID, response, author, "")
			if ok {
				filePath = actualPath
			}
		}
	}
	if !ok {
		_, ok = sess.AddReviewCommentReply(commentID, response, author, "")
	}
	if !ok {
		if filePath == "" {
			log.Printf("agent-request %s: failed to add reply (comment not found as review-level comment)", commentID)
		} else {
			log.Printf("agent-request %s: failed to add reply (comment not found in file %q)", commentID, filePath)
		}
	} else {
		// On shutdown, skip the refresh fan-out: the SSE subscribers are gone
		// and we're about to WriteFiles. The reply is already in the session
		// (added by AddReply above) and will be persisted.
		select {
		case <-s.effectiveCtx().Done():
			return
		default:
		}
		// Re-read content (and file list/diffs in git mode) so next fetch returns
		// updated data. Git mode leaves content alone: the browser still shows
		// the text it loaded and comments anchor to it; the next live session
		// fetch syncs content and moves comments together (SyncWorkingTree).
		if sess.Mode == "git" {
			sess.RefreshFileList()
			sess.RefreshDiffs()
		} else {
			sess.RefreshFileContent()
		}
		sess.Notify(SSEEvent{Type: "comments-changed"})
	}
}

// handleAuthOrgs proxies GET /api/auth/orgs to the configured crit-web service,
// forwarding the stored auth token. Returns an empty JSON array when the share
// URL is not configured, the user is not authenticated, or the upstream request
// fails — so the frontend always receives a valid orgs list.
func (s *Server) handleAuthOrgs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	emptyArray := func() { writeJSON(w, []any{}) }

	target, err := s.targetForRequest(r.URL.Query().Get("target_url"))
	if err != nil {
		if r.URL.Query().Has("target_url") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		emptyArray()
		return
	}
	token := target.Auth.Token
	if token == "" {
		emptyArray()
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL+"/api/auth/orgs", nil)
	if err != nil {
		emptyArray()
		return
	}
	share.SetBearer(req, token)

	client := &http.Client{CheckRedirect: config.SameOriginRedirectPolicy}
	resp, err := client.Do(req)
	if err != nil {
		emptyArray()
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		emptyArray()
		return
	}

	w.Header().Set("Content-Type", "application/json")
	io.Copy(w, resp.Body)
}

// handleSharePolicy proxies GET /api/share-policy to the configured crit-web
// service. Older self-hosted instances do not expose it, so every failure falls
// back to the historical client behaviour: all current share options allowed.
func (s *Server) handleSharePolicy(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	defaultPolicy := func() {
		writeJSON(w, map[string]any{
			"allowed_comment_policies":    []string{"open", "logged_in_only", "disallowed"},
			"allowed_review_visibilities": []string{"organization", "unlisted", "public"},
		})
	}

	target, err := s.targetForRequest(r.URL.Query().Get("target_url"))
	if err != nil {
		if r.URL.Query().Has("target_url") {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		defaultPolicy()
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.URL+"/api/share-policy", nil)
	if err != nil {
		defaultPolicy()
		return
	}
	share.SetBearer(req, target.Auth.Token)

	client := &http.Client{CheckRedirect: config.SameOriginRedirectPolicy}
	resp, err := client.Do(req)
	if err != nil {
		defaultPolicy()
		return
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		defaultPolicy()
		return
	}

	w.Header().Set("Content-Type", "application/json")
	io.Copy(w, resp.Body)
}

func (s *Server) authTokenSnapshot() string {
	if s.configConfigured {
		if target, err := s.targetForRequest(""); err == nil {
			return target.Auth.Token
		}
	}
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	return s.authToken
}

func (s *Server) authLoggedIn() bool {
	if s.configConfigured {
		if target, err := s.targetForRequest(""); err == nil {
			return target.Auth.Token != ""
		}
	}
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	return s.authToken != ""
}

func (s *Server) authUserID() string {
	if s.configConfigured {
		if target, err := s.targetForRequest(""); err == nil {
			return target.Auth.UserID
		}
	}
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	return s.cfg.AuthUserID
}

func (s *Server) authUserName() string {
	if s.configConfigured {
		if target, err := s.targetForRequest(""); err == nil {
			return target.Auth.UserName
		}
	}
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	return s.cfg.AuthUserName
}

func (s *Server) authUserEmail() string {
	if s.configConfigured {
		if target, err := s.targetForRequest(""); err == nil {
			return target.Auth.UserEmail
		}
	}
	s.authMu.RLock()
	defer s.authMu.RUnlock()
	return s.cfg.AuthUserEmail
}

func (s *Server) clearAuthState() {
	s.authMu.Lock()
	defer s.authMu.Unlock()
	s.authToken = ""
	s.cfg.AuthToken = ""
	s.cfg.AuthUserID = ""
	s.cfg.AuthUserName = ""
	s.cfg.AuthUserEmail = ""
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("writeJSON: encode error: %v", err)
	}
}

// writeJSONComplete writes v with a Content-Length and flushes it, so the
// response is fully delivered even if the process ends right afterwards.
func writeJSONComplete(w http.ResponseWriter, v any) {
	var body bytes.Buffer
	if err := json.NewEncoder(&body).Encode(v); err != nil {
		log.Printf("writeJSONComplete: encode error: %v", err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(body.Len()))
	_, _ = w.Write(body.Bytes())
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

// writeJSONStatus commits a JSON response with an explicit HTTP status.
// Headers must be set before WriteHeader; writeJSON alone is too late once
// the response has been committed.
func writeJSONStatus(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	writeJSON(w, v)
}
