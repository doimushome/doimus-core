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
	AuthorizationURL string   `json:"authorization_url"`
	TokenURL         string   `json:"token_url"`
	ClientID         string   `json:"client_id"`
	ClientSecret     string   `json:"client_secret,omitempty"`
	ClientSecretEnv  string   `json:"client_secret_env,omitempty"` // SEC-14: env var name holding the secret
	Scopes           []string `json:"scopes,omitempty"`
	RedirectURI      string   `json:"redirect_uri,omitempty"`
	PKCE             bool     `json:"pkce,omitempty"`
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
	AccessToken  string     `json:"access_token,omitempty"`
	RefreshToken string     `json:"refresh_token,omitempty"`
	TokenType    string     `json:"token_type"`
	ExpiresAt    *time.Time `json:"expires_at,omitempty"`
	UpdatedAt    time.Time  `json:"updated_at"`
}

// SaveOAuthTokens persists encrypted OAuth tokens for a plugin.
func (s *Store) SaveOAuthTokens(pluginID, accessToken, refreshToken, tokenType string, expiresAt *time.Time) error {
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
		INSERT INTO plugin_oauth (plugin_id, encrypted_access_token, encrypted_refresh_token, token_type, expires_at, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(plugin_id) DO UPDATE SET
			encrypted_access_token  = excluded.encrypted_access_token,
			encrypted_refresh_token = excluded.encrypted_refresh_token,
			token_type              = excluded.token_type,
			expires_at              = excluded.expires_at,
			updated_at              = excluded.updated_at
	`, pluginID, encryptedAccess, encryptedRefresh, tokenType, expiresAt, now, now)
	return err
}

// GetOAuthTokens retrieves and decrypts OAuth tokens for a plugin.
func (s *Store) GetOAuthTokens(pluginID string) (*OAuthTokens, error) {
	var encryptedAccess, encryptedRefresh, tokenType string
	var expiresAt sql.NullTime
	var updatedAt time.Time
	err := s.db.QueryRow(`
		SELECT encrypted_access_token, encrypted_refresh_token, token_type, expires_at, updated_at
		FROM plugin_oauth WHERE plugin_id = ?
	`, pluginID).Scan(&encryptedAccess, &encryptedRefresh, &tokenType, &expiresAt, &updatedAt)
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

// SaveOAuthClientSecret encrypts and persists the client_secret for a plugin's
// OAuth provider config. This is used instead of storing the secret in
// plaintext in package.json (SEC-29).
func (s *Store) SaveOAuthClientSecret(pluginID, clientSecret string) error {
	encrypted, err := crypto.Encrypt(clientSecret, s.secret)
	if err != nil {
		return fmt.Errorf("encrypt client secret: %w", err)
	}
	now := time.Now().UTC()
	_, err = s.db.Exec(`
		INSERT INTO plugin_oauth (plugin_id, encrypted_client_secret, created_at, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(plugin_id) DO UPDATE SET
			encrypted_client_secret = excluded.encrypted_client_secret,
			updated_at              = excluded.updated_at
	`, pluginID, encrypted, now, now)
	return err
}

// GetOAuthClientSecret retrieves and decrypts the stored client_secret for
// a plugin's OAuth provider. Returns empty string if none is stored (SEC-29).
func (s *Store) GetOAuthClientSecret(pluginID string) (string, error) {
	var encrypted string
	err := s.db.QueryRow(`
		SELECT encrypted_client_secret FROM plugin_oauth WHERE plugin_id = ?
	`, pluginID).Scan(&encrypted)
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
