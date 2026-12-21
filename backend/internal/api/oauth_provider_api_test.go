package api

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"testing"

	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

func newMultiProviderManager(t *testing.T, tokenURL string) (*plugin.Manager, *registry.Store) {
	t.Helper()
	store, err := registry.NewStore(":memory:", "secret")
	if err != nil {
		t.Fatalf("NewStore: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	reg, err := registry.NewRegistry(store)
	if err != nil {
		t.Fatalf("NewRegistry: %v", err)
	}
	hub := NewHub(slog.New(slog.DiscardHandler))
	mgr, err := plugin.NewManager(store, reg, hub, "node", t.TempDir(), t.TempDir(), 0, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	root := t.TempDir()
	pluginDir := filepath.Join(root, "test-backup")
	if err := os.MkdirAll(pluginDir, 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	manifest := `{"version":"1.0.0","doimus":{"type":"native","oauth":{` +
		`"google":{` +
		`"authorization_url":"https://accounts.google.com/o/oauth2/v2/auth",` +
		`"token_url":"` + tokenURL + `",` +
		`"client_id":"google-client",` +
		`"client_secret":"google-secret",` +
		`"redirect_uri":"https://doimus.com/callback",` +
		`"scopes":["https://www.googleapis.com/auth/drive.file"],` +
		`"auth_params":{"access_type":"offline","prompt":"consent"},` +
		`"pkce":true},` +
		`"dropbox":{` +
		`"authorization_url":"https://www.dropbox.com/oauth2/authorize",` +
		`"token_url":"` + tokenURL + `",` +
		`"client_id":"dropbox-client",` +
		`"redirect_uri":"https://doimus.com/callback",` +
		`"scopes":["files.content.write"],` +
		`"auth_params":{"token_access_type":"offline"},` +
		`"pkce":true}}}}`
	if err := os.WriteFile(filepath.Join(pluginDir, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatalf("write package.json: %v", err)
	}
	if _, err := mgr.RegisterLocalPlugins(root); err != nil {
		t.Fatalf("RegisterLocalPlugins: %v", err)
	}
	if len(mgr.GetAll()) != 1 {
		t.Fatalf("expected 1 plugin, got %d", len(mgr.GetAll()))
	}
	return mgr, store
}

func TestAuthorizeURLHandler_MultiProvider(t *testing.T) {
	mgr, _ := newMultiProviderManager(t, "https://oauth.example/token")
	pluginID := mgr.GetAll()[0].ID
	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(newOAuthState(), newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))

	resp := doRequest(t, app, http.MethodGet, "/auth/authorize-url?plugin_id="+pluginID+"&provider=google", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status: %d (%v)", resp.StatusCode, decodeBody(t, resp))
	}
	rawURL, _ := decodeBody(t, resp)["data"].(map[string]any)["url"].(string)
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse url %q: %v", rawURL, err)
	}
	q := u.Query()
	for key, want := range map[string]string{
		"client_id":             "google-client",
		"scope":                 "https://www.googleapis.com/auth/drive.file",
		"redirect_uri":          "https://doimus.com/callback",
		"access_type":           "offline",
		"prompt":                "consent",
		"code_challenge_method": "S256",
	} {
		if q.Get(key) != want {
			t.Errorf("%s = %q; want %q", key, q.Get(key), want)
		}
	}
	if q.Get("code_challenge") == "" {
		t.Error("missing PKCE code_challenge")
	}
	if q.Get("state") == "" {
		t.Error("missing state")
	}

	resp = doRequest(t, app, http.MethodGet, "/auth/authorize-url?plugin_id="+pluginID+"&provider=dropbox", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("dropbox status: %d", resp.StatusCode)
	}
	rawURL, _ = decodeBody(t, resp)["data"].(map[string]any)["url"].(string)
	u, _ = url.Parse(rawURL)
	if u.Query().Get("client_id") != "dropbox-client" || u.Query().Get("token_access_type") != "offline" {
		t.Fatalf("unexpected dropbox authorize URL: %s", rawURL)
	}

	// A multi-provider plugin requires the provider key.
	resp = doRequest(t, app, http.MethodGet, "/auth/authorize-url?plugin_id="+pluginID, nil)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("missing provider status = %d; want 400", resp.StatusCode)
	}
}

func TestOAuthExchange_MultiProviderSavesProviderTokensWithPKCE(t *testing.T) {
	var gotVerifier, gotClientID string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("ParseForm: %v", err)
		}
		gotVerifier = r.Form.Get("code_verifier")
		gotClientID = r.Form.Get("client_id")
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(tokenExchangeResponse{
			AccessToken:  "google-access",
			RefreshToken: "google-refresh",
			TokenType:    "Bearer",
			ExpiresIn:    3600,
		})
	}))
	defer srv.Close()
	origClient := oauthHTTPClient
	oauthHTTPClient = srv.Client()
	defer func() { oauthHTTPClient = origClient }()

	mgr, store := newMultiProviderManager(t, srv.URL+"/token")
	pluginID := mgr.GetAll()[0].ID
	oauth := newOAuthState()
	app := fiber.New()
	app.Get("/auth/authorize-url", authorizeURLHandler(oauth, newSetupTokens(), mgr, slog.New(slog.DiscardHandler)))
	app.Post("/auth/oauth/exchange", oauthExchangeHandler(oauth, mgr, store, slog.New(slog.DiscardHandler)))
	app.Get("/auth/oauth/status/:pluginId", getOAuthStatusHandler(mgr, store))

	resp := doRequest(t, app, http.MethodGet, "/auth/authorize-url?plugin_id="+pluginID+"&provider=google", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("authorize status = %d", resp.StatusCode)
	}
	rawURL, _ := decodeBody(t, resp)["data"].(map[string]any)["url"].(string)
	u, _ := url.Parse(rawURL)
	state := u.Query().Get("state")

	resp = doRequest(t, app, http.MethodPost, "/auth/oauth/exchange", map[string]string{
		"code":  "auth-code",
		"state": state,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("exchange status = %d (%v)", resp.StatusCode, decodeBody(t, resp))
	}
	if gotClientID != "google-client" {
		t.Fatalf("token request client_id = %q", gotClientID)
	}
	if gotVerifier == "" {
		t.Fatal("token request missing PKCE code_verifier")
	}
	tokens, err := store.GetOAuthTokens(pluginID, "google")
	if err != nil || tokens.AccessToken != "google-access" || tokens.RefreshToken != "google-refresh" {
		t.Fatalf("stored google tokens = %+v, err=%v", tokens, err)
	}
	if _, err := store.GetOAuthTokens(pluginID, "dropbox"); err == nil {
		t.Fatal("dropbox slot should stay empty")
	}

	resp = doRequest(t, app, http.MethodGet, "/auth/oauth/status/"+pluginID+"?provider=google", nil)
	data := decodeBody(t, resp)["data"].(map[string]any)
	if data["has_token"] != true || data["provider"] != "google" {
		t.Fatalf("google status = %v", data)
	}
	resp = doRequest(t, app, http.MethodGet, "/auth/oauth/status/"+pluginID+"?provider=dropbox", nil)
	data = decodeBody(t, resp)["data"].(map[string]any)
	if data["has_token"] != false {
		t.Fatalf("dropbox status = %v", data)
	}
}
