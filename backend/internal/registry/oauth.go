package registry

import (
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/doimus/backend/internal/crypto"
)

// OAuthProvider holds the OAuth2 provider configuration for a plugin.
// This is read from the plugin's package.json `doimus.oauth` field.
type OAuthProvider struct {
	AuthorizationURL string            `json:"authorization_url"`
	TokenURL         string            `json:"token_url"`
	ClientID         string            `json:"client_id"`
	ClientSecret     string            `json:"client_secret,omitempty"`
	ClientSecretEnv  string            `json:"client_secret_env,omitempty"` // SEC-14: env var name holding the secret
	Scopes           []string          `json:"scopes,omitempty"`
	RedirectURI      string            `json:"redirect_uri,omitempty"`
	AuthParams       map[string]string `json:"auth_params,omitempty"`
	PKCE             bool              `json:"pkce,omitempty"`
}

// ResolvedClientSecret returns the client secret, preferring the environment variable
// specified by ClientSecretEnv over the hardcoded ClientSecret value.
func (p *OAuthProvider) ResolvedClientSecret() string {
	if p.ClientSecretEnv != "" {
		if env := os.Getenv(p.ClientSecretEnv); env != "" {
			return env
		}
	}
	return p.ClientSecret
}

// OAuthTokens holds the current OAuth2 tokens for a plugin.
type OAuthTokens struct {
	PluginID     string     `json:"plugin_id"`
	Provider     string     `json:"provider,omitempty"`
	AccessToken  string     `json:"access_token,omitempty"`
	RefreshToken string     `json:"refresh_token,omitempty"`
	TokenType    string     `json:"token_type"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// SaveOAuthTokens persists encrypted OAuth tokens for a plugin and provider.
// The empty provider is the legacy single-provider slot.
func (s *Store) SaveOAuthTokens(pluginID, provider, accessToken, refreshToken, tokenType string, expiresAt *time.Time) error {
	encryptedAccess, err := crypto.Encrypt(accessToken, s.secret)
	if err != nil {
		return fmt.Errorf("encrypt access token: %w", err)
	}
	encryptedRefresh, err := crypto.Encrypt(refreshToken, s.secret)
	if err != nil {
		return fmt.Errorf("encrypt refresh token: %w", err)
	}
	now := time.Now().UTC()
	_, err = s.db.Exec(`
		INSERT INTO plugin_oauth (plugin_id, provider, encrypted_access_token, encrypted_refresh_token, token_type, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(plugin_id, provider) DO UPDATE SET
			encrypted_access_token  = excluded.encrypted_access_token,
			encrypted_refresh_token = excluded.encrypted_refresh_token,
			token_type              = excluded.token_type,
			expires_at              = excluded.expires_at,
			updated_at              = excluded.updated_at
	`, pluginID, provider, encryptedAccess, encryptedRefresh, tokenType, expiresAt, now, now)
	return err
}

// GetOAuthTokens retrieves and decrypts OAuth tokens for a plugin and provider.
func (s *Store) GetOAuthTokens(pluginID, provider string) (*OAuthTokens, error) {
	var encryptedAccess, encryptedRefresh, tokenType string
	var expiresAt sql.NullTime
	var updatedAt time.Time
	err := s.db.QueryRow(`
		SELECT encrypted_access_token, encrypted_refresh_token, token_type, expires_at, updated_at
		FROM plugin_oauth WHERE plugin_id = ? AND provider = ?
	`, pluginID, provider).Scan(&encryptedAccess, &encryptedRefresh, &tokenType, &expiresAt, &updatedAt)
	if err != nil {
		return nil, err
	}

	accessToken, err := crypto.Decrypt(encryptedAccess, s.secret)
	if err != nil {
		return nil, fmt.Errorf("decrypt access token: %w", err)
	}
	refreshToken, err := crypto.Decrypt(encryptedRefresh, s.secret)
	if err != nil {
		return nil, fmt.Errorf("decrypt refresh token: %w", err)
	}

	t := &OAuthTokens{
		PluginID:     pluginID,
		Provider:     provider,
		AccessToken:  accessToken,
		RefreshToken: refreshToken,
		TokenType:    tokenType,
		UpdatedAt:    updatedAt,
	}
	if expiresAt.Valid {
		t.ExpiresAt = &expiresAt.Time
	}
	return t, nil
}

// GetAllOAuthTokens returns every stored provider token for a plugin.
func (s *Store) GetAllOAuthTokens(pluginID string) ([]*OAuthTokens, error) {
	rows, err := s.db.Query(`
		SELECT provider, encrypted_access_token, encrypted_refresh_token, token_type, expires_at, updated_at
		FROM plugin_oauth WHERE plugin_id = ? ORDER BY provider
	`, pluginID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*OAuthTokens
	for rows.Next() {
		var provider, encryptedAccess, encryptedRefresh, tokenType string
		var expiresAt sql.NullTime
		var updatedAt time.Time
		if err := rows.Scan(&provider, &encryptedAccess, &encryptedRefresh, &tokenType, &expiresAt, &updatedAt); err != nil {
			return nil, err
		}
		accessToken, err := crypto.Decrypt(encryptedAccess, s.secret)
		if err != nil {
			return nil, fmt.Errorf("decrypt access token: %w", err)
		}
		refreshToken, err := crypto.Decrypt(encryptedRefresh, s.secret)
		if err != nil {
			return nil, fmt.Errorf("decrypt refresh token: %w", err)
		}
		t := &OAuthTokens{
			PluginID:     pluginID,
			Provider:     provider,
			AccessToken:  accessToken,
			RefreshToken: refreshToken,
			TokenType:    tokenType,
			UpdatedAt:    updatedAt,
		}
		if expiresAt.Valid {
			t.ExpiresAt = &expiresAt.Time
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// SaveOAuthClientSecret encrypts and persists the client_secret for a plugin
// and provider. This is used instead of storing the secret in plaintext in
// package.json (SEC-29).
func (s *Store) SaveOAuthClientSecret(pluginID, provider, clientSecret string) error {
	encrypted, err := crypto.Encrypt(clientSecret, s.secret)
	if err != nil {
		return fmt.Errorf("encrypt client secret: %w", err)
	}
	now := time.Now().UTC()
	_, err = s.db.Exec(`
		INSERT INTO plugin_oauth (plugin_id, provider, encrypted_client_secret, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(plugin_id, provider) DO UPDATE SET
			encrypted_client_secret = excluded.encrypted_client_secret,
			updated_at              = excluded.updated_at
	`, pluginID, provider, encrypted, now, now)
	return err
}

// GetOAuthClientSecret retrieves and decrypts the stored client_secret for a
// plugin and provider. Returns empty string if none is stored (SEC-29).
func (s *Store) GetOAuthClientSecret(pluginID, provider string) (string, error) {
	var encrypted string
	err := s.db.QueryRow(`
		SELECT encrypted_client_secret FROM plugin_oauth
		WHERE plugin_id = ? AND provider = ?
	`, pluginID, provider).Scan(&encrypted)
	if err != nil {
		if err == sql.ErrNoRows {
			return "", nil
		}
		return "", err
	}
	if encrypted == "" {
		return "", nil
	}
	secret, err := crypto.Decrypt(encrypted, s.secret)
	if err != nil {
		return "", fmt.Errorf("decrypt client secret: %w", err)
	}
	return secret, nil
}
