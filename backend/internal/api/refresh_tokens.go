package api

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"time"
)

// refreshTokenTTL is the lifetime of a long-lived refresh token. It is sliding:
// every successful refresh issues a new token with a fresh TTL, so an app in
// regular use never has to re-pair. The session only ends if the token goes
// unused for this long, or is explicitly revoked.
const refreshTokenTTL = 365 * 24 * time.Hour

// newRefreshToken returns an opaque refresh token together with the hash that is
// stored at rest.
func newRefreshToken() (token, hash string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	token = hex.EncodeToString(b)
	return token, hashRefreshToken(token), nil
}

// hashRefreshToken derives the at-rest representation of a refresh token. The
// token is 256 bits of entropy, so a plain SHA-256 is sufficient — unlike a
// 6-digit PIN, there is nothing to brute-force.
func hashRefreshToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}
