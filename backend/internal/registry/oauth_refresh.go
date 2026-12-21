package registry

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/doimus/backend/internal/crypto"
)

// OAuthRefresher handles automatic background refresh of OAuth tokens.
type OAuthRefresher struct {
	store  *Store
	log    *slog.Logger
	client *http.Client

	// providerFor resolves a plugin's OAuth provider config (package.json
	// doimus.oauth merged with the stored secret) so the refresh grant can use
	// the right token URL and client credentials.
	providerFor func(pluginID, provider string) (*OAuthProvider, error)

	// notify is called after a successful refresh so the caller can push
	// the new tokens to the plugin sandbox.
	notify func(pluginID, provider string, tokens *OAuthTokens)

	stopCh chan struct{}
	doneCh chan struct{}
}

// NewOAuthRefresher creates a background token refresher.
// checkInterval How often to scan for tokens nearing expiry.
// window Refresh tokens that expire within this duration.
func NewOAuthRefresher(store *Store, log *slog.Logger, checkInterval, window time.Duration, providerFor func(pluginID, provider string) (*OAuthProvider, error), notify func(pluginID, provider string, tokens *OAuthTokens)) *OAuthRefresher {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	r := &OAuthRefresher{
		store:       store,
		log:         log,
		client:      &http.Client{Timeout: 30 * time.Second},
		providerFor: providerFor,
		notify:      notify,
		stopCh:      make(chan struct{}),
		doneCh:      make(chan struct{}),
	}
	go r.loop(checkInterval, window)
	return r
}

// Stop gracefully stops the background refresh loop.
func (r *OAuthRefresher) Stop() {
	close(r.stopCh)
	<-r.doneCh
}

func (r *OAuthRefresher) loop(checkInterval, window time.Duration) {
	defer close(r.doneCh)
	ticker := time.NewTicker(checkInterval)
	defer ticker.Stop()

	// Run once on startup, then on each tick.
	r.refreshDueTokens(window)
	for {
		select {
		case <-r.stopCh:
			return
		case <-ticker.C:
			r.refreshDueTokens(window)
		}
	}
}

// refreshDueTokens scans all stored tokens and refreshes those nearing expiry.
func (r *OAuthRefresher) refreshDueTokens(window time.Duration) {
	rows, err := r.store.db.Query(`
		SELECT plugin_id, provider, encrypted_refresh_token, token_type, expires_at
		FROM plugin_oauth
		WHERE encrypted_refresh_token != '' AND encrypted_refresh_token IS NOT NULL
	`)
	if err != nil {
		r.log.Debug("oauth refresh: query failed", "error", err)
		return
	}
	defer rows.Close()

	for rows.Next() {
		var pluginID, provider, encryptedRefresh, tokenType string
		var expiresAt sql.NullTime
		if err := rows.Scan(&pluginID, &provider, &encryptedRefresh, &tokenType, &expiresAt); err != nil {
			continue
		}

		// Refresh if expires within the window, or if no expiry is stored
		// (treat as due for refresh to be safe).
		if expiresAt.Valid {
			timeLeft := time.Until(expiresAt.Time)
			if timeLeft > window {
				continue
			}
		}

		refreshToken, err := crypto.Decrypt(encryptedRefresh, r.store.secret)
		if err != nil {
			r.log.Warn("oauth refresh: decrypt failed",
				"plugin_id", pluginID,
				"provider", provider,
				"error", err,
			)
			continue
		}

		if err := r.refreshToken(pluginID, provider, refreshToken); err != nil {
			r.log.Warn("oauth refresh: refresh failed",
				"plugin_id", pluginID,
				"provider", provider,
				"error", err,
			)
		}
	}
}

// refreshToken performs the OAuth2 refresh grant for a single plugin provider.
func (r *OAuthRefresher) refreshToken(pluginID, providerKey, refreshToken string) error {
	if r.providerFor == nil {
		return fmt.Errorf("no oauth provider resolver configured")
	}

	// Resolve the provider config from the plugin's package.json, merged with the
	// stored client secret (SEC-29), so the grant targets the right token URL.
	provider, err := r.providerFor(pluginID, providerKey)
	if err != nil {
		return fmt.Errorf("lookup oauth provider: %w", err)
	}
	if provider.TokenURL == "" {
		return fmt.Errorf("no token_url configured for plugin")
	}

	form := url.Values{}
	form.Set("grant_type", "refresh_token")
	form.Set("refresh_token", refreshToken)
	if provider.ClientID != "" {
		form.Set("client_id", provider.ClientID)
	}
	if secret := provider.ResolvedClientSecret(); secret != "" {
		form.Set("client_secret", secret)
	}

	resp, err := r.client.PostForm(provider.TokenURL, form)
	if err != nil {
		return fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("token endpoint returned %d", resp.StatusCode)
	}

	var tokenResp struct {
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		TokenType    string `json:"token_type"`
		ExpiresIn    int    `json:"expires_in"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tokenResp); err != nil {
		return fmt.Errorf("decode token response: %w", err)
	}

	var expiresAt *time.Time
	if tokenResp.ExpiresIn > 0 {
		t := time.Now().Add(time.Duration(tokenResp.ExpiresIn) * time.Second)
		expiresAt = &t
	}

	// Use the new refresh token if provided, otherwise keep the old one.
	newRefresh := tokenResp.RefreshToken
	if newRefresh == "" {
		newRefresh = refreshToken
	}

	if err := r.store.SaveOAuthTokens(pluginID, providerKey, tokenResp.AccessToken, newRefresh, "Bearer", expiresAt); err != nil {
		return fmt.Errorf("save refreshed tokens: %w", err)
	}

	r.log.Info("oauth tokens auto-refreshed",
		"plugin_id", pluginID,
		"provider", providerKey,
	)

	if r.notify != nil {
		tokens, _ := r.store.GetOAuthTokens(pluginID, providerKey)
		r.notify(pluginID, providerKey, tokens)
	}
	return nil
}

// Refresh performs the OAuth2 refresh grant for a single plugin on demand:
// it loads the stored refresh token, exchanges it at the provider's token
// endpoint, persists the resulting tokens (owning the DB write), and notifies
// listeners. It is the exported entry point used by the API layer's manual
// refresh endpoint, so the refresh grant lives in one place.
func (r *OAuthRefresher) Refresh(pluginID, provider string) (*OAuthTokens, error) {
	tokens, err := r.store.GetOAuthTokens(pluginID, provider)
	if err != nil {
		return nil, fmt.Errorf("no stored tokens to refresh: %w", err)
	}
	if tokens.RefreshToken == "" {
		return nil, fmt.Errorf("no refresh token available")
	}

	if err := r.refreshToken(pluginID, provider, tokens.RefreshToken); err != nil {
		return nil, err
	}

	updated, err := r.store.GetOAuthTokens(pluginID, provider)
	if err != nil {
		return nil, fmt.Errorf("read refreshed tokens: %w", err)
	}
	return updated, nil
}
