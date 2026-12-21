package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/doimus/backend/internal/plugin"
	"github.com/doimus/backend/internal/registry"
	"github.com/gofiber/fiber/v2"
)

// oauthState holds OAuth authorize state nonces for CSRF protection.
type oauthState struct {
	mu       sync.Mutex
	states   map[string]stateEntry // nonce → entry
	stateTTL time.Duration
}

type stateEntry struct {
	pluginID     string
	provider     string
	codeVerifier string
	createdAt    time.Time
}

func newOAuthState() *oauthState {
	os := &oauthState{
		states:   make(map[string]stateEntry),
		stateTTL: 15 * time.Minute,
	}
	go os.cleanupLoop()
	return os
}

func (os *oauthState) cleanupLoop() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()
	for range ticker.C {
		os.mu.Lock()
		now := time.Now()
		for k, v := range os.states {
			if now.Sub(v.createdAt) > os.stateTTL {
				delete(os.states, k)
			}
		}
		os.mu.Unlock()
	}
}

func (os *oauthState) generateState(pluginID string, opts ...string) string {
	// Fiber's query/param strings may point into the reusable request buffer;
	// the state entry outlives the request, so own a copy.
	pluginID = strings.Clone(pluginID)
	provider, verifier := "", ""
	if len(opts) > 0 {
		provider = strings.Clone(opts[0])
	}
	if len(opts) > 1 {
		verifier = strings.Clone(opts[1])
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return ""
	}
	nonce := hex.EncodeToString(b)
	os.mu.Lock()
	os.states[nonce] = stateEntry{
		pluginID:     pluginID,
		provider:     provider,
		codeVerifier: verifier,
		createdAt:    time.Now(),
	}
	os.mu.Unlock()
	return nonce
}

func (os *oauthState) consumeStateEntry(state string) (stateEntry, bool) {
	os.mu.Lock()
	entry, ok := os.states[state]
	if ok {
		delete(os.states, state)
	}
	os.mu.Unlock()
	if !ok {
		return stateEntry{}, false
	}
	if time.Since(entry.createdAt) > os.stateTTL {
		return stateEntry{}, false
	}
	return entry, true
}

func (os *oauthState) consumeState(state string) (string, bool) {
	entry, ok := os.consumeStateEntry(state)
	if !ok {
		return "", false
	}
	return entry.pluginID, true
}

func newPKCEVerifier() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func pkceChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// authorizeURLHandler returns the authorization URL for a plugin's OAuth flow.
// GET /api/v1/auth/authorize-url?plugin_id=<id>&redirect_mode=deep_link|hub_callback
//
// redirect_mode controls what redirect_uri is sent to the IdP:
//   - "deep_link" (default): doimus://auth/callback — the mobile app intercepts
//     the code via its registered URL scheme and sends it to the hub for exchange.
//     Required when the IdP needs a fixed, public redirect URI (e.g. Bold).
//   - "hub_callback": https://<hub-ip>:8765/api/v1/auth/callback — the IdP
//     redirects directly to the hub. Works when the browser is on the same LAN
//     and the IdP accepts dynamic redirect URIs.
func authorizeURLHandler(oauth *oauthState, setup *setupTokens, mgr *plugin.Manager, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		pluginID := c.Query("plugin_id")
		if pluginID == "" {
			return badRequest(c, "plugin_id is required")
		}

		providerKey := c.Query("provider")
		canonical, provider, err := mgr.ResolveOAuthProvider(pluginID, providerKey)
		if err != nil {
			// Not an OAuth plugin. If it declares a setup flow, send the app to
			// the hub's setup page instead — that is how the Tuya account link
			// reaches the user without a CLI or a bespoke screen in the app.
			// The caller may name the flow with `action` (a plugin-scoped
			// action the app just ran); the page then binds that flow's
			// (start, status) pair to the token, so the QR it renders is the
			// one the user started — not the manifest's default flow.
			_, sErr := mgr.GetPluginSetup(pluginID)
			if sErr != nil {
				// A web_login schema field is a setup flow too.
				if flow, ferr := mgr.WebLoginFlow(pluginID); ferr == nil && flow != nil {
					sErr = nil
				}
			}
			if sErr == nil {
				setupURL, uErr := SetupURL(setup, pluginID, c.Hostname())
				if uErr != nil {
					return serverError(c, log, uErr)
				}
				if action := strings.TrimSpace(c.Query("action")); action != "" {
					if _, _, ok := requestedFlow(mgr, pluginID, action); !ok {
						return badRequest(c, fmt.Sprintf("plugin declares no action %q", action))
					}
					setupURL += "?action=" + url.QueryEscape(action)
				}
				return ok(c, fiber.Map{"url": setupURL})
			}
			return badRequest(c, fmt.Sprintf("plugin has no OAuth config: %v", err))
		}
		if strings.TrimSpace(provider.AuthorizationURL) == "" || strings.TrimSpace(provider.ClientID) == "" {
			return badRequest(c, fmt.Sprintf("OAuth provider %q is not configured: missing authorization_url or client_id", canonical))
		}

		verifier := ""
		if provider.PKCE {
			verifier, err = newPKCEVerifier()
			if err != nil {
				return serverError(c, log, fmt.Errorf("generate PKCE verifier: %w", err))
			}
		}
		state := oauth.generateState(pluginID, canonical, verifier)
		if state == "" {
			return serverError(c, log, fmt.Errorf("failed to generate state nonce"))
		}

		mode := c.Query("redirect_mode", "deep_link")
		var redirectURI string
		switch mode {
		case "hub_callback":
			redirectURI = fmt.Sprintf("https://%s/api/v1/auth/callback", c.Hostname())
		default:
			// Use the plugin's configured redirect URI if set (e.g. https://doimus.com/callback).
			// The page at that URL should redirect to doimus://auth/callback?code=...&state=...
			// Fall back to the doimus:// custom URL scheme for providers that support it.
			if provider.RedirectURI != "" {
				redirectURI = provider.RedirectURI
			} else {
				redirectURI = "doimus://auth/callback"
			}
		}

		authURL := provider.AuthorizationURL
		if strings.Contains(authURL, "?") {
			authURL += "&"
		} else {
			authURL += "?"
		}
		authURL += "redirect_uri=" + url.QueryEscape(redirectURI)
		authURL += "&state=" + url.QueryEscape(state)

		if provider.ClientID != "" {
			authURL += "&client_id=" + url.QueryEscape(provider.ClientID)
		}
		if len(provider.Scopes) > 0 {
			authURL += "&scope=" + url.QueryEscape(strings.Join(provider.Scopes, " "))
		}
		authURL += "&response_type=code"
		for key, value := range provider.AuthParams {
			if key == "" {
				continue
			}
			authURL += "&" + url.QueryEscape(key) + "=" + url.QueryEscape(value)
		}
		if verifier != "" {
			authURL += "&code_challenge=" + url.QueryEscape(pkceChallenge(verifier))
			authURL += "&code_challenge_method=S256"
		}

		log.Debug("OAuth authorize URL generated",
			"plugin_id", pluginID,
			"provider", canonical,
			"redirect_mode", mode,
			"redirect_uri", redirectURI,
		)

		return ok(c, fiber.Map{"url": authURL})
	}
}

// oauthExchangeHandler receives an authorization code from the mobile app
// after the user completed OAuth in the system browser and the IdP redirected
// to the doimus://auth/callback deep link.
//
// POST /api/v1/auth/oauth/exchange
// Body: { "code": "...", "state": "..." }
func oauthExchangeHandler(oauth *oauthState, mgr *plugin.Manager, store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		var body struct {
			Code  string `json:"code"`
			State string `json:"state"`
		}
		if err := c.BodyParser(&body); err != nil {
			return badRequest(c, "invalid request body")
		}
		if body.Code == "" || body.State == "" {
			return badRequest(c, "code and state are required")
		}
		if len(body.Code) > 8192 || len(body.State) > 8192 {
			return badRequest(c, "code or state too long")
		}

		entry, valid := oauth.consumeStateEntry(body.State)
		if !valid {
			log.Warn("OAuth exchange with invalid or expired state")
			return badRequest(c, "invalid or expired state")
		}

		if err := exchangeAndSaveTokens(mgr, store, entry.pluginID, entry.provider, body.Code, entry.codeVerifier); err != nil {
			log.Error("OAuth exchange failed", "plugin_id", entry.pluginID, "provider", entry.provider, "error", err)
			return serverError(c, log, err)
		}

		log.Info("OAuth tokens saved via exchange", "plugin_id", entry.pluginID, "provider", entry.provider)
		return ok(c, fiber.Map{"status": "ok", "plugin_id": entry.pluginID, "provider": entry.provider})
	}
}

// oauthCallbackHandler handles the OAuth2 callback from the IdP via hub-direct redirect.
// GET /api/v1/auth/callback?code=<code>&state=<state>
// Public — no JWT required — the IdP redirects here directly.
// This path is used when redirect_mode=hub_callback (the IdP redirects to the hub IP).
func oauthCallbackHandler(oauth *oauthState, mgr *plugin.Manager, store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		if len(c.Request().URI().String()) > 2048 {
			return c.Redirect(fmt.Sprintf("doimus://auth?status=error&message=%s", url.QueryEscape("request too long")), 302)
		}
		if len(c.Request().URI().QueryString()) > 512 {
			return c.Redirect(fmt.Sprintf("doimus://auth?status=error&message=%s", url.QueryEscape("too many parameters")), 302)
		}

		code := c.Query("code")
		state := c.Query("state")
		if len(code) > 256 {
			return c.Redirect(fmt.Sprintf("doimus://auth?status=error&message=%s", url.QueryEscape("code too long")), 302)
		}
		if len(state) > 64 {
			return c.Redirect(fmt.Sprintf("doimus://auth?status=error&message=%s", url.QueryEscape("state too long")), 302)
		}
		if code == "" || state == "" {
			return c.Redirect(fmt.Sprintf("doimus://auth?status=error&message=%s", url.QueryEscape("missing code or state")), 302)
		}

		entry, valid := oauth.consumeStateEntry(state)
		if !valid {
			log.Warn("OAuth callback with invalid or expired state")
			return c.Redirect(fmt.Sprintf("doimus://auth?status=error&message=%s", url.QueryEscape("invalid or expired state")), 302)
		}

		if err := exchangeAndSaveTokens(mgr, store, entry.pluginID, entry.provider, code, entry.codeVerifier); err != nil {
			log.Error("OAuth token exchange failed", "plugin_id", entry.pluginID, "provider", entry.provider, "error", err)
			return c.Redirect(fmt.Sprintf("doimus://auth?plugin=%s&status=error&message=%s", entry.pluginID, url.QueryEscape("token exchange failed")), 302)
		}

		log.Info("OAuth tokens saved for plugin", "plugin_id", entry.pluginID, "provider", entry.provider)

		return c.Redirect(fmt.Sprintf("doimus://auth?plugin=%s&status=ok", entry.pluginID), 302)
	}
}

// tokenExchangeResponse mirrors the standard OAuth2 token endpoint response.
type tokenExchangeResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
}

var oauthHTTPClient = &http.Client{Timeout: 30 * time.Second}

// doTokenRequest performs the common OAuth2 token endpoint request: sets client_id and
// client_secret on the form, POSTs to the provider's TokenURL, and returns the parsed response.
func doTokenRequest(provider *registry.OAuthProvider, form url.Values) (*tokenExchangeResponse, error) {
	if provider.ClientID != "" {
		form.Set("client_id", provider.ClientID)
	}
	secret := provider.ResolvedClientSecret()
	if secret != "" {
		form.Set("client_secret", secret)
	}

	resp, err := oauthHTTPClient.PostForm(provider.TokenURL, form)
	if err != nil {
		return nil, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read token response: %w", err)
	}

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("token request failed (HTTP %d): %s", resp.StatusCode, string(body))
	}

	var result tokenExchangeResponse
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, fmt.Errorf("parse token response: %w", err)
	}

	if result.AccessToken == "" {
		return nil, fmt.Errorf("token response missing access_token")
	}

	return &result, nil
}

// exchangeCode exchanges an authorization code for tokens at the provider's token endpoint.
func exchangeCode(provider *registry.OAuthProvider, code, codeVerifier string) (*tokenExchangeResponse, error) {
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	if codeVerifier != "" {
		form.Set("code_verifier", codeVerifier)
	}
	return doTokenRequest(provider, form)
}

// exchangeAndSaveTokens exchanges an authorization code for tokens and persists
// them under the plugin's provider key. Shared by the deep-link exchange and
// the hub-callback flows.
func exchangeAndSaveTokens(mgr *plugin.Manager, store *registry.Store, pluginID, providerKey, code, codeVerifier string) error {
	provider, err := mgr.GetOAuthProvider(pluginID, providerKey)
	if err != nil {
		return fmt.Errorf("no OAuth config: %w", err)
	}

	tokens, err := exchangeCode(provider, code, codeVerifier)
	if err != nil {
		return fmt.Errorf("token exchange failed: %w", err)
	}

	var expiresAt *time.Time
	if tokens.ExpiresIn > 0 {
		t := time.Now().Add(time.Duration(tokens.ExpiresIn) * time.Second)
		expiresAt = &t
	}

	if err := store.SaveOAuthTokens(pluginID, providerKey, tokens.AccessToken, tokens.RefreshToken, "Bearer", expiresAt); err != nil {
		return fmt.Errorf("save tokens: %w", err)
	}
	return nil
}

// getOAuthStatusHandler reports whether a plugin is connected.
// GET /api/v1/auth/oauth/status/:pluginId
//
// An OAuth plugin is connected when it holds a stored token. A plugin that
// instead declares a setup flow (doimus.setup — Tuya's Smart Life account link)
// keeps its own session rather than an OAuth token, so the hub asks the
// plugin's status action: "linked" means connected. The app renders its connect
// field from this response, so without the fallback a *linked* setup-flow
// plugin showed a permanent "Authenticate" button.
func getOAuthStatusHandler(mgr *plugin.Manager, store *registry.Store) fiber.Handler {
	return func(c *fiber.Ctx) error {
		pluginID := c.Params("pluginId")
		providerKey := c.Query("provider")
		if canonical, _, err := mgr.ResolveOAuthProvider(pluginID, providerKey); err == nil {
			providerKey = canonical
		}

		if tokens, err := store.GetOAuthTokens(pluginID, providerKey); err == nil && tokens.AccessToken != "" {
			expired := tokens.ExpiresAt != nil && time.Now().After(*tokens.ExpiresAt)
			return ok(c, fiber.Map{
				"plugin_id":  pluginID,
				"provider":   providerKey,
				"configured": true,
				"has_token":  true,
				"expired":    expired,
				"updated_at": tokens.UpdatedAt,
			})
		}

		if providerKey == "" && setupLinked(mgr, pluginID) {
			return ok(c, fiber.Map{
				"plugin_id":  pluginID,
				"configured": true,
				"has_token":  true,
				"expired":    false,
			})
		}

		return ok(c, fiber.Map{"plugin_id": pluginID, "provider": providerKey, "configured": false, "has_token": false})
	}
}

// setupLinked asks a setup-flow plugin whether its account link is in place.
// A plugin with no setup flow, one that is not running, or one that does not
// answer is simply not linked.
func setupLinked(mgr *plugin.Manager, pluginID string) bool {
	setup, err := resolvePluginSetup(mgr, pluginID)
	if err != nil {
		return false
	}
	raw, err := mgr.Action(pluginID, setup.StatusAction, nil)
	if err != nil {
		return false
	}
	var status struct {
		State string `json:"state"`
	}
	if json.Unmarshal(raw, &status) != nil {
		return false
	}
	return status.State == "linked"
}

// refreshOAuthTokensHandler manually refreshes OAuth tokens for a plugin.
// POST /api/v1/auth/oauth/refresh/:pluginId
//
// The actual refresh grant is delegated to the registry's OAuthRefresher, which
// owns the DB write (and pushes the refreshed tokens to the plugin sandbox).
func refreshOAuthTokensHandler(refresher *registry.OAuthRefresher, mgr *plugin.Manager, store *registry.Store, log *slog.Logger) fiber.Handler {
	return func(c *fiber.Ctx) error {
		pluginID := c.Params("pluginId")
		providerKey := c.Query("provider")

		canonical, _, err := mgr.ResolveOAuthProvider(pluginID, providerKey)
		if err != nil {
			return badRequest(c, fmt.Sprintf("no OAuth config: %v", err))
		}
		providerKey = canonical

		tokens, err := store.GetOAuthTokens(pluginID, providerKey)
		if err != nil {
			return badRequest(c, "no stored tokens to refresh")
		}
		if tokens.RefreshToken == "" {
			return badRequest(c, "no refresh token available")
		}

		updated, err := refresher.Refresh(pluginID, providerKey)
		if err != nil {
			log.Error("OAuth token refresh failed", "plugin_id", pluginID, "provider", providerKey, "error", err)
			return serverError(c, log, fmt.Errorf("token refresh failed: %w", err))
		}

		var expiresAt *time.Time
		if updated != nil {
			expiresAt = updated.ExpiresAt
		}

		log.Info("OAuth tokens refreshed for plugin", "plugin_id", pluginID, "provider", providerKey)
		return ok(c, fiber.Map{"refreshed": true, "provider": providerKey, "expires_at": expiresAt})
	}
}
