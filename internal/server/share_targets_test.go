package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/tomasz-tomczyk/crit/internal/config"
	"github.com/tomasz-tomczyk/crit/internal/testutil"
)

func TestHandleConfigShareTargetsNeverExposesTokens(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	if err := os.WriteFile(filepath.Join(home, ".crit.config.json"), []byte(`{"share_targets":[{"name":"Acme","url":"https://acme.example","auth":{"token":"secret","user_email":"a@example.com"}}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, _ := newTestServer(t)
	s.configConfigured = true
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "secret") {
		t.Fatal("target token leaked through /api/config")
	}
	var body struct {
		ShareTargets []struct {
			URL      string `json:"url"`
			LoggedIn bool   `json:"auth_logged_in"`
		} `json:"share_targets"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.ShareTargets) != 1 || body.ShareTargets[0].URL != "https://acme.example" || !body.ShareTargets[0].LoggedIn {
		t.Fatalf("targets=%+v", body.ShareTargets)
	}
}

func TestTargetAwareEndpointRejectsUnknownURL(t *testing.T) {
	s, _ := newTestServer(t)
	s.configConfigured = true
	s.cfg = config.Config{ShareTargets: []config.ShareTarget{{URL: "https://acme.example"}}}
	s.projectDir = ""
	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/auth/orgs?target_url=https%3A%2F%2Fevil.example", nil))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
}

func TestPullUsesBoundShareBaseURLPathPrefix(t *testing.T) {
	var gotPaths []string
	var mu sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotPaths = append(gotPaths, r.URL.Path)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode([]any{})
	}))
	t.Cleanup(upstream.Close)
	base := upstream.URL + "/crit"

	s, sess := newShareTestServer(t, base, true)
	cfg := `{"share_targets":[{"name":"Prefixed","url":"` + base + `","default":true}]}`
	if err := os.WriteFile(filepath.Join(os.Getenv("HOME"), ".crit.config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configConfigured = true
	s.projectDir = sess.RepoRoot
	sess.SetSharedTarget(base+"/r/abc123", base, "delete-tok")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/share/pull", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	want := []string{"/crit/api/reviews/abc123/comments", "/crit/api/reviews/abc123/responses"}
	if strings.Join(gotPaths, " ") != strings.Join(want, " ") {
		t.Fatalf("pull paths=%q, want %q", gotPaths, want)
	}
}

func TestPullUnauthorizedClearsTargetAuth(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "authentication required"})
	}))
	t.Cleanup(upstream.Close)

	s, sess := newShareTestServer(t, upstream.URL, true)
	home := os.Getenv("HOME")
	cfg := `{"share_targets":[{"name":"Acme","url":"` + upstream.URL + `","default":true,"auth":{"token":"secret-token"}}]}`
	if err := os.WriteFile(filepath.Join(home, ".crit.config.json"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	s.configConfigured = true
	s.projectDir = sess.RepoRoot
	sess.SetSharedTarget(upstream.URL+"/r/abc123", upstream.URL, "delete-tok")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/share/pull", nil))
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}

	raw, err := os.ReadFile(filepath.Join(home, ".crit.config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "secret-token") {
		t.Fatalf("target auth token still present after 401: %s", raw)
	}
}

func TestFreshShareConfigRuntimeOverride(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	if err := os.WriteFile(filepath.Join(home, ".crit.config.json"), []byte(`{"share_targets":[{"url":"https://a.example"},{"url":"https://b.example","default":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, sess := newTestServer(t)
	s.configConfigured = true
	s.projectDir = sess.RepoRoot
	empty := ""
	s.cfg.RuntimeShareURL = &empty
	cfg := s.freshShareConfig()
	targets, err := config.ResolveShareTargets(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 0 {
		t.Fatalf("empty runtime override should disable targets, got %#v", targets)
	}

	override := "https://a.example"
	s.cfg.RuntimeShareURL = &override
	cfg = s.freshShareConfig()
	targets, err = config.ResolveShareTargets(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].URL != "https://a.example" {
		t.Fatalf("runtime override targets=%#v", targets)
	}
}

func TestTargetForRequestBoundAndDisabled(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	if err := os.WriteFile(filepath.Join(home, ".crit.config.json"), []byte(`{"share_targets":[{"url":"https://a.example"},{"url":"https://b.example","default":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, sess := newTestServer(t)
	s.configConfigured = true
	s.projectDir = sess.RepoRoot
	sess.SetSharedTarget("https://a.example/r/tok", "https://a.example", "del")

	if _, err := s.targetForRequest("https://b.example"); err == nil || !strings.Contains(err.Error(), "bound") {
		t.Fatalf("expected bound error, got %v", err)
	}
	got, err := s.targetForRequest("")
	if err != nil || got.URL != "https://a.example" {
		t.Fatalf("bound default got=%#v err=%v", got, err)
	}
	got, err = s.targetForRequest("https://a.example")
	if err != nil || got.URL != "https://a.example" {
		t.Fatalf("explicit bound got=%#v err=%v", got, err)
	}

	empty := ""
	s.cfg.RuntimeShareURL = &empty
	if _, err := s.targetForRequest(""); err == nil || !strings.Contains(err.Error(), "disabled") {
		t.Fatalf("expected disabled, got %v", err)
	}
}

func TestTargetForRequestLegacyReviewDoesNotUseDefault(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	if err := os.WriteFile(filepath.Join(home, ".crit.config.json"), []byte(`{"share_targets":[{"url":"https://a.example"},{"url":"https://b.example","default":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, sess := newTestServer(t)
	s.configConfigured = true
	s.projectDir = sess.RepoRoot
	sess.SetSharedTarget("https://a.example/r/tok", "", "del")

	got, err := s.targetForRequest("")
	if err != nil || got.URL != "https://a.example" {
		t.Fatalf("legacy review got=%#v err=%v, want https://a.example", got, err)
	}
	got, err = s.targetForRequest("https://a.example")
	if err != nil || got.URL != "https://a.example" {
		t.Fatalf("explicit confirmation got=%#v err=%v", got, err)
	}

	// A review URL that cannot be inferred still uses the configured default,
	// matching v0.23.1 rather than failing the request.
	sess.SetSharedTarget("https://nope.example/reviews/tok", "", "del")
	got, err = s.targetForRequest("")
	if err != nil || got.URL != "https://b.example" {
		t.Fatalf("unmatched legacy review got=%#v err=%v, want default https://b.example", got, err)
	}
}

func TestGetConfigLegacyReviewShareURL(t *testing.T) {
	home := t.TempDir()
	testutil.SetHome(t, home)
	if err := os.WriteFile(filepath.Join(home, ".crit.config.json"), []byte(`{"share_targets":[{"url":"https://a.example"},{"url":"https://b.example","default":true}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s, sess := newTestServer(t)
	s.configConfigured = true
	s.projectDir = sess.RepoRoot
	sess.SetSharedTarget("https://a.example/r/tok", "", "del")

	rr := httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["share_url"] != "https://a.example" {
		t.Fatalf("share_url=%v, want https://a.example", body["share_url"])
	}
	if _, ok := body["share_target_warning"]; ok {
		t.Fatalf("share_target_warning=%v", body["share_target_warning"])
	}

	sess.SetSharedTarget("https://nope.example/reviews/tok", "", "del")
	rr = httptest.NewRecorder()
	s.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/config", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("unmatched status=%d body=%s", rr.Code, rr.Body.String())
	}
	body = map[string]any{}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body["share_url"] != "https://b.example" {
		t.Fatalf("unmatched share_url=%v, want default https://b.example", body["share_url"])
	}
}

func TestResolvedShareTargetsLegacyConstructor(t *testing.T) {
	s, _ := newTestServer(t)
	s.configConfigured = false
	s.shareURL = "https://legacy.example"
	s.proxyAuth = true
	s.authToken = "tok"
	targets, err := s.resolvedShareTargets()
	if err != nil {
		t.Fatal(err)
	}
	if len(targets) != 1 || targets[0].URL != "https://legacy.example" || !targets[0].ProxyAuth || targets[0].Auth.Token != "tok" {
		t.Fatalf("targets=%#v", targets)
	}
	meta := targetMetadata(targets)
	if len(meta) != 1 || !meta[0].AuthLoggedIn || !meta[0].ProxyAuth {
		t.Fatalf("meta=%#v", meta)
	}
}
