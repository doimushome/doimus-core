package registry

import (
	"database/sql"
	"errors"
	"time"
)

// SaveRefreshToken persists a hashed refresh token and its expiry.
func (s *Store) SaveRefreshToken(tokenHash string, expiresAt time.Time) error {
	_, err := s.db.Exec(
		`INSERT INTO refresh_tokens (token_hash, created_at, expires_at) VALUES (?, ?, ?)`,
		tokenHash, time.Now().UTC(), expiresAt.UTC(),
	)
	return err
}

// GetRefreshToken returns the expiry of a stored refresh token. found is false
// when the token is unknown — never issued, already rotated away, or revoked.
func (s *Store) GetRefreshToken(tokenHash string) (expiresAt time.Time, found bool, err error) {
	row := s.db.QueryRow(`SELECT expires_at FROM refresh_tokens WHERE token_hash = ?`, tokenHash)
	if err := row.Scan(&expiresAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return time.Time{}, false, nil
		}
		return time.Time{}, false, err
	}
	return expiresAt, true, nil
}

// DeleteRefreshToken drops a refresh token, used both to rotate a token after
// use and to revoke it on disconnect.
func (s *Store) DeleteRefreshToken(tokenHash string) error {
	_, err := s.db.Exec(`DELETE FROM refresh_tokens WHERE token_hash = ?`, tokenHash)
	return err
}

// PruneRefreshTokens removes refresh tokens that have expired.
func (s *Store) PruneRefreshTokens(now time.Time) error {
	_, err := s.db.Exec(`DELETE FROM refresh_tokens WHERE expires_at < ?`, now.UTC())
	return err
}
