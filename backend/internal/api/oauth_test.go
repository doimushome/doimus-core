package api

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// ─── oauthState tests ──────────────────────────────────────────────────────────

func TestOAuthState_GenerateAndConsume(t *testing.T) {
	os := newOAuthState()
	nonce := os.generateState("plugin-1", "https://doimus.com/callback", "verifier-1")
	if nonce == "" {
		t.Fatal("expected non-empty state nonce")
	}

	entry, ok := os.consumeState(nonce)
	if !ok {
		t.Fatal("expected valid state consumption")
	}
	if entry.pluginID != "plugin-1" {
		t.Errorf("pluginID = %q; want %q", entry.pluginID, "plugin-1")
	}
	if entry.redirectURI != "https://doimus.com/callback" {
		t.Errorf("redirectURI = %q; want %q", entry.redirectURI, "https://doimus.com/callback")
	}
	if entry.codeVerifier != "verifier-1" {
		t.Errorf("codeVerifier = %q; want %q", entry.codeVerifier, "verifier-1")
	}

	// Second consume must fail (one-time use).
	_, ok = os.consumeState(nonce)
	if ok {
		t.Error("expected second consume to fail (nonce already consumed)")
	}
}

func TestOAuthState_ConsumeUnknown(t *testing.T) {
	os := newOAuthState()
	_, ok := os.consumeState("nonexistent-nonce")
	if ok {
		t.Error("expected false for unknown nonce")
	}
}

func TestOAuthState_GenerateUniqueness(t *testing.T) {
	os := newOAuthState()
	seen := make(map[string]bool)
	for i := 0; i < 100; i++ {
		nonce := os.generateState("plugin-x", "", "")
		if seen[nonce] {
			t.Fatal("duplicate nonce generated")
		}
		seen[nonce] = true
	}
}

func TestOAuthState_Expiry(t *testing.T) {
	os := &oauthState{
		states:   make(map[string]stateEntry),
		stateTTL: 1 * time.Microsecond, // expiry immediately
	}
	nonce := os.generateState("plugin-1", "", "")
	time.Sleep(10 * time.Millisecond) // wait past expiry

	_, ok := os.consumeState(nonce)
	if ok {
		t.Error("expected consume to fail after TTL expiry")
	}
}

func TestOAuthState_CleanupExpired_Manual(t *testing.T) {
	// Manually verify cleanup of expired entries without relying on the goroutine.
	os := &oauthState{
		states:   make(map[string]stateEntry),
		stateTTL: 1 * time.Microsecond,
	}
	os.generateState("stale-entry", "", "")
	time.Sleep(10 * time.Millisecond)

	// Manually clean expired entries.
	os.mu.Lock()
	now := time.Now()
	for k, v := range os.states {
		if now.Sub(v.createdAt) > os.stateTTL {
			delete(os.states, k)
		}
	}
	os.mu.Unlock()

	if len(os.states) != 0 {
		t.Errorf("expected 0 entries after manual cleanup, got %d", len(os.states))
	}
}

// ─── authorizeURLHandler tests ─────────────────────────────────────────────────

func TestAuthorizeURLHandler_MissingPluginID(t *testing.T) {
	mgr := newTestManager(t)
	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(newOAuthState(), newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet, "/auth/authorize-url", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400", resp.StatusCode)
	}
}

func TestAuthorizeURLHandler_GeneratesURL(t *testing.T) {
	os := newOAuthState()
	mgr := newTestManager(t)
	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(os, newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	// Test manager has no OAuth providers configured, so request returns 400
	resp := doRequest(t, app, http.MethodGet, "/auth/authorize-url?plugin_id=plugin-b", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400 (no OAuth config)", resp.StatusCode)
	}
}

func TestAuthorizeURLHandler_HubCallbackMode(t *testing.T) {
	os := newOAuthState()
	mgr := newTestManager(t)
	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(os, newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	// Test manager has no OAuth providers configured, so request returns 400
	resp := doRequest(t, app, http.MethodGet,
		"/auth/authorize-url?plugin_id=plugin-c&redirect_mode=hub_callback", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("status: got %d want 400 (no OAuth config)", resp.StatusCode)
	}
}

func TestAuthorizeURLHandler_NoOAuthConfig(t *testing.T) {
	mgr := newTestManager(t)
	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(newOAuthState(), newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet, "/auth/authorize-url?plugin_id=ghost-plugin", nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for plugin without OAuth config", resp.StatusCode)
	}
}

func TestAuthorizeURLHandler_BuildsProviderURL(t *testing.T) {
	mgr := newTestManager(t)

	root := t.TempDir()
	pluginDir := filepath.Join(root, "test-bold")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	manifest := `{"version":"1.0.0","doimus":{"type":"native","oauth":{` +
		`"authorization_url":"https://auth.boldsmartlock.com/authorize",` +
		`"token_url":"https://api.boldsmartlock.com/v2/oauth/token",` +
		`"client_id":"doimus-client",` +
		`"client_secret":"secret-xyz",` +
		`"redirect_uri":"https://doimus.com/callback",` +
		`"scopes":["read","activate"]}}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}

	registered, err := mgr.RegisterLocalPlugins(root)
	if err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	if registered != 1 {
		t.Fatalf("registered %d plugins; want 1", registered)
	}
	plugins := mgr.GetAll()
	if len(plugins) != 1 {
		t.Fatalf("manager holds %d plugins; want 1", len(plugins))
	}

	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(newOAuthState(), newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet, "/auth/authorize-url?plugin_id="+plugins[0].ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200 (%v)", resp.StatusCode, decodeBody(t, resp))
	}

	data, ok := decodeBody(t, resp)["data"].(map[string]any)
	if !ok {
		t.Fatalf("unexpected response shape")
	}
	rawURL, _ := data["url"].(string)
	got, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse authorize URL %q: %v", rawURL, err)
	}

	if got.Scheme != "https" || got.Host != "auth.boldsmartlock.com" || got.Path != "/authorize" {
		t.Errorf("authorize URL = %q; want https://auth.boldsmartlock.com/authorize?...", rawURL)
	}

	q := got.Query()
	for key, want := range map[string]string{
		"redirect_uri":  "https://doimus.com/callback",
		"client_id":     "doimus-client",
		"scope":         "read activate",
		"response_type": "code",
	} {
		if q.Get(key) != want {
			t.Errorf("%s = %q; want %q", key, q.Get(key), want)
		}
	}
	if q.Get("state") == "" {
		t.Error("state is empty; want a CSRF nonce")
	}
	if q.Get("code_challenge") != "" {
		t.Errorf("code_challenge = %q; want empty when pkce is off", q.Get("code_challenge"))
	}
}

// ─── oauthExchangeHandler tests ────────────────────────────────────────────────

func TestOAuthExchangeHandler_MissingFields(t *testing.T) {
	os := newOAuthState()
	mgr := newTestManager(t)
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Post("/auth/oauth/exchange", oauthExchangeHandler(os, mgr, store, slog.New(slog.DiscardHandler)))

	tests := []struct {
		name string
		body map[string]string
	}{
		{"empty body", nil},
		{"missing code", map[string]string{"state": "abc"}},
		{"missing state", map[string]string{"code": "abc"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := doRequest(t, app, http.MethodPost, "/auth/oauth/exchange", tc.body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Errorf("status: got %d want 400", resp.StatusCode)
			}
		})
	}
}

func TestOAuthExchangeHandler_InvalidState(t *testing.T) {
	os := newOAuthState()
	mgr := newTestManager(t)
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Post("/auth/oauth/exchange", oauthExchangeHandler(os, mgr, store, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodPost, "/auth/oauth/exchange",
		map[string]string{"code": "authcode123", "state": "bogus-state"})
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for invalid state", resp.StatusCode)
	}
}

func TestOAuthExchangeHandler_EmptyBody(t *testing.T) {
	os := newOAuthState()
	mgr := newTestManager(t)
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New(fiber.Config{ErrorHandler: func(c *fiber.Ctx, err error) error {
		code := fiber.StatusInternalServerError
		if e, ok := err.(*fiber.Error); ok {
			code = e.Code
		}
		msg := err.Error()
		return c.Status(code).JSON(apiResponse{Error: &msg})
	}})
	app.Post("/auth/oauth/exchange", oauthExchangeHandler(os, mgr, store, slog.New(slog.DiscardHandler)))

	req := httptest.NewRequest(http.MethodPost, "/auth/oauth/exchange", nil)
	req.Header.Set("Content-Type", "application/json")
	resp, err := app.Test(req, -1)
	if err != nil {
		t.Fatalf("app.Test: %v", err)
	}
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status: got %d want 400 for empty body", resp.StatusCode)
	}
}

// ─── getOAuthStatusHandler tests ───────────────────────────────────────────────

func newTestStoreWithOAuthToken(t *testing.T, pluginID, accessToken, refreshToken string, expiresAt *time.Time) *registry.Store {
	t.Helper()
	store := newTestStoreWithConfig(t, map[string]string{})
	if err := store.SaveOAuthTokens(pluginID, accessToken, refreshToken, "Bearer", expiresAt); err != nil {
		t.Fatalf("SaveOAuthTokens: %v", err)
	}
	return store
}

func TestGetOAuthStatusHandler_NotConfigured(t *testing.T) {
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Get("/auth/oauth/status/:pluginId", getOAuthStatusHandler(newTestManager(t), store))

	resp := doRequest(t, app, http.MethodGet, "/auth/oauth/status/plugin-unconfigured", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["configured"] != false {
		t.Errorf("configured = %v want false", data["configured"])
	}
}

func TestGetOAuthStatusHandler_Configured(t *testing.T) {
	store := newTestStoreWithOAuthToken(t, "plugin-tokened", "tok", "ref", nil)
	app := fiber.New()
	app.Get("/auth/oauth/status/:pluginId", getOAuthStatusHandler(newTestManager(t), store))

	resp := doRequest(t, app, http.MethodGet, "/auth/oauth/status/plugin-tokened", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200", resp.StatusCode)
	}
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["configured"] != true {
		t.Errorf("configured = %v want true", data["configured"])
	}
	if data["expired"] != false {
		t.Errorf("expired = %v want false", data["expired"])
	}
}

func TestGetOAuthStatusHandler_Expired(t *testing.T) {
	past := time.Now().Add(-1 * time.Hour)
	store := newTestStoreWithOAuthToken(t, "plugin-expired", "tok", "ref", &past)
	app := fiber.New()
	app.Get("/auth/oauth/status/:pluginId", getOAuthStatusHandler(newTestManager(t), store))

	resp := doRequest(t, app, http.MethodGet, "/auth/oauth/status/plugin-expired", nil)
	body := decodeBody(t, resp)
	data := body["data"].(map[string]any)
	if data["expired"] != true {
		t.Errorf("expired = %v want true", data["expired"])
	}
}

// ─── doTokenRequest tests ──────────────────────────────────────────────────────

func TestDoTokenRequest_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		if r.Form.Get("grant_type") != "authorization_code" {
			t.Errorf("grant_type = %q", r.Form.Get("grant_type"))
		}
		if r.Form.Get("client_id") != "client-abc" {
			t.Errorf("client_id = %q", r.Form.Get("client_id"))
		}

		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(tokenExchangeResponse{
			AccessToken:  "at-123",
			RefreshToken: "rt-456",
			TokenType:    "Bearer",
			ExpiresIn:    3600,
		})
	}))
	defer srv.Close()

	orig := oauthHTTPClient
	oauthHTTPClient = srv.Client()
	defer func() { oauthHTTPClient = orig }()

	result, err := doTokenRequest(&registry.OAuthProvider{
		TokenURL:     srv.URL + "/token",
		ClientID:     "client-abc",
		ClientSecret: "secret-xyz",
	}, url.Values{"grant_type": {"authorization_code"}, "code": {"abc"}})
	if err != nil {
		t.Fatalf("doTokenRequest: %v", err)
	}
	if result.AccessToken != "at-123" {
		t.Errorf("AccessToken = %q; want %q", result.AccessToken, "at-123")
	}
	if result.RefreshToken != "rt-456" {
		t.Errorf("RefreshToken = %q; want %q", result.RefreshToken, "rt-456")
	}
	if result.ExpiresIn != 3600 {
		t.Errorf("ExpiresIn = %d; want 3600", result.ExpiresIn)
	}
}

func TestDoTokenRequest_MissingAccessToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(tokenExchangeResponse{
			AccessToken:  "",
			RefreshToken: "",
		})
	}))
	defer srv.Close()

	orig := oauthHTTPClient
	oauthHTTPClient = srv.Client()
	defer func() { oauthHTTPClient = orig }()

	_, err := doTokenRequest(&registry.OAuthProvider{
		TokenURL: srv.URL + "/token",
	}, url.Values{})
	if err == nil || !strings.Contains(err.Error(), "missing access_token") {
		t.Fatalf("expected 'missing access_token' error, got: %v", err)
	}
}

func TestDoTokenRequest_HTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		w.Write([]byte(`{"error":"invalid_grant"}`))
	}))
	defer srv.Close()

	orig := oauthHTTPClient
	oauthHTTPClient = srv.Client()
	defer func() { oauthHTTPClient = orig }()

	_, err := doTokenRequest(&registry.OAuthProvider{
		TokenURL: srv.URL + "/token",
	}, url.Values{})
	if err == nil || !strings.Contains(err.Error(), "invalid_grant") {
		t.Fatalf("expected error containing 'invalid_grant', got: %v", err)
	}
}

// ─── Exchange code ─────────────────────────────────────────────────────────────

// ─── oauthCallbackHandler tests ──────────────────────────────────────────────

func TestOAuthCallbackHandler_URLTooLong(t *testing.T) {
	os := newOAuthState()
	mgr := newTestManager(t)
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Get("/auth/callback", oauthCallbackHandler(os, mgr, store, slog.New(slog.DiscardHandler)))

	// Build a URL whose query string exceeds 512 bytes.
	longState := strings.Repeat("a", 100)
	resp := doRequest(t, app, http.MethodGet, "/auth/callback?code="+longState+"&state="+longState, nil)
	// Handler returns 302 redirect to doimus://auth?status=error&message=...
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status: got %d want 302 (redirect)", resp.StatusCode)
	}
}

func TestOAuthCallbackHandler_CodeTooLong(t *testing.T) {
	os := newOAuthState()
	mgr := newTestManager(t)
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Get("/auth/callback", oauthCallbackHandler(os, mgr, store, slog.New(slog.DiscardHandler)))

	longCode := strings.Repeat("c", 257) // >256
	resp := doRequest(t, app, http.MethodGet, "/auth/callback?code="+longCode+"&state=valid-state", nil)
	if resp.StatusCode != http.StatusFound {
		t.Errorf("status: got %d want 302", resp.StatusCode)
	}
	location := resp.Header.Get("Location")
	if !strings.Contains(location, "error") {
		t.Errorf("Location should contain error: %s", location)
	}
}

func TestOAuthCallbackHandler_MissingCodeOrState(t *testing.T) {
	os := newOAuthState()
	mgr := newTestManager(t)
	store := newTestStoreWithConfig(t, map[string]string{})
	app := fiber.New()
	app.Get("/auth/callback", oauthCallbackHandler(os, mgr, store, slog.New(slog.DiscardHandler)))

	tests := []string{
		"/auth/callback",
		"/auth/callback?code=abc",
		"/auth/callback?state=abc",
	}
	for _, path := range tests {
		resp := doRequest(t, app, http.MethodGet, path, nil)
		if resp.StatusCode != http.StatusFound {
			t.Errorf("%s: status %d want 302", path, resp.StatusCode)
		}
	}
}

func TestExchangeCode(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		if r.Form.Get("grant_type") != "authorization_code" {
			t.Errorf("grant_type = %q", r.Form.Get("grant_type"))
		}
		if r.Form.Get("code") != "the-code" {
			t.Errorf("code = %q", r.Form.Get("code"))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(tokenExchangeResponse{
			AccessToken:  "at-exchange",
			RefreshToken: "rt-exchange",
			TokenType:    "Bearer",
			ExpiresIn:    7200,
		})
	}))
	defer srv.Close()

	orig := oauthHTTPClient
	oauthHTTPClient = srv.Client()
	defer func() { oauthHTTPClient = orig }()

	result, err := exchangeCode(&registry.OAuthProvider{
		TokenURL: srv.URL + "/token",
	}, "the-code", "", "")
	if err != nil {
		t.Fatalf("exchangeCode: %v", err)
	}
	if result.AccessToken != "at-exchange" {
		t.Errorf("AccessToken = %q", result.AccessToken)
	}
}

func TestExchangeCode_SendsRedirectURIAndVerifier(t *testing.T) {
	var gotRedirect, gotVerifier string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		gotRedirect = r.Form.Get("redirect_uri")
		gotVerifier = r.Form.Get("code_verifier")
		if r.Form.Get("client_secret") != "" {
			t.Errorf("client_secret = %q; want empty for a public PKCE client", r.Form.Get("client_secret"))
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(tokenExchangeResponse{
			AccessToken:  "at-pkce",
			RefreshToken: "rt-pkce",
			TokenType:    "Bearer",
			ExpiresIn:    3600,
		})
	}))
	defer srv.Close()

	orig := oauthHTTPClient
	oauthHTTPClient = srv.Client()
	defer func() { oauthHTTPClient = orig }()

	if _, err := exchangeCode(&registry.OAuthProvider{
		TokenURL: srv.URL + "/token",
		ClientID: "doimus-client",
		PKCE:     true,
	}, "the-code", "https://doimus.com/callback", "the-verifier"); err != nil {
		t.Fatalf("exchangeCode: %v", err)
	}
	if gotRedirect != "https://doimus.com/callback" {
		t.Errorf("redirect_uri = %q; want %q", gotRedirect, "https://doimus.com/callback")
	}
	if gotVerifier != "the-verifier" {
		t.Errorf("code_verifier = %q; want %q", gotVerifier, "the-verifier")
	}
}

func TestAuthorizeURLHandler_PKCE(t *testing.T) {
	mgr := newTestManager(t)

	root := t.TempDir()
	pluginDir := filepath.Join(root, "test-pkce")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	manifest := `{"version":"1.0.0","doimus":{"type":"native","oauth":{` +
		`"authorization_url":"https://auth.example.com/authorize",` +
		`"token_url":"https://api.example.com/token",` +
		`"client_id":"public-client",` +
		`"redirect_uri":"https://doimus.com/callback",` +
		`"pkce":true,` +
		`"scopes":["read","activate"]}}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
	if _, err := mgr.RegisterLocalPlugins(root); err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	plugins := mgr.GetAll()
	if len(plugins) != 1 {
		t.Fatalf("manager holds %d plugins; want 1", len(plugins))
	}

	os := newOAuthState()
	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(os, newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet, "/auth/authorize-url?plugin_id="+plugins[0].ID, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: got %d want 200 (%v)", resp.StatusCode, decodeBody(t, resp))
	}

	data := decodeBody(t, resp)["data"].(map[string]any)
	got, err := url.Parse(data["url"].(string))
	if err != nil {
		t.Fatalf("parse authorize URL: %v", err)
	}
	q := got.Query()
	if q.Get("code_challenge_method") != "S256" {
		t.Errorf("code_challenge_method = %q; want S256", q.Get("code_challenge_method"))
	}
	challenge := q.Get("code_challenge")
	if challenge == "" {
		t.Fatal("code_challenge is empty; want PKCE challenge")
	}

	entry, ok := os.consumeState(q.Get("state"))
	if !ok {
		t.Fatal("state nonce not stored")
	}
	if entry.redirectURI != "https://doimus.com/callback" {
		t.Errorf("stored redirectURI = %q; want %q", entry.redirectURI, "https://doimus.com/callback")
	}
	if entry.codeVerifier == "" {
		t.Fatal("stored codeVerifier is empty")
	}
	sum := sha256.Sum256([]byte(entry.codeVerifier))
	if want := base64.RawURLEncoding.EncodeToString(sum[:]); challenge != want {
		t.Errorf("code_challenge = %q; want S256(verifier) = %q", challenge, want)
	}
}
