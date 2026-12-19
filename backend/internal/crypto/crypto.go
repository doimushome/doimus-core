package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"io"
)

const hkdfInfo = "doimus-plugin-config"

// RandomID returns a random 128-bit identifier as a 32-character hex string.
// The ids the hub mints are opaque, so hex is enough — and it keeps the
// dependency surface at crypto/rand plus encoding/hex.
func RandomID() string {
	b := make([]byte, 16)
	// crypto/rand.Read never returns an error: it crashes the program
	// instead, which is the same contract the UUIDs used to offer.
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Static domain-specific salt differentiates HKDF context across applications.
var hkdfSalt = []byte("doimus-hkdf-salt-2024")

func deriveKey(secret string) ([]byte, error) {
	return hkdf.Key(sha256.New, []byte(secret), hkdfSalt, hkdfInfo, 32)
}

func Encrypt(plaintext, secret string) (string, error) {
	key, err := deriveKey(secret)
	if err != nil {
		return "", err
	}
	return EncryptGCM(key, []byte(plaintext))
}

func Decrypt(encoded, secret string) (string, error) {
	key, err := deriveKey(secret)
	if err != nil {
		return "", err
	}
	plaintext, err := DecryptGCM(key, encoded)
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

// EncryptGCM encrypts plaintext using AES-256-GCM with the given raw key.
// Returns base64-encoded nonce+ciphertext+tag.
func EncryptGCM(key []byte, plaintext []byte) (string, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return "", err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}

	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}

	ciphertext := gcm.Seal(nonce, nonce, plaintext, nil)
	return base64.StdEncoding.EncodeToString(ciphertext), nil
}

// DecryptGCM decrypts base64-encoded nonce+ciphertext+tag using AES-256-GCM.
func DecryptGCM(key []byte, encoded string) ([]byte, error) {
	ciphertext, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("decode ciphertext: %w", err)
	}

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}

	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}

	nonceSize := gcm.NonceSize()
	if len(ciphertext) < nonceSize {
		return nil, fmt.Errorf("ciphertext too short")
	}

	nonce, ciphertext := ciphertext[:nonceSize], ciphertext[nonceSize:]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("decrypt: %w", err)
	}

	return plaintext, nil
}
