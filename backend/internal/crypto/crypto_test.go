package crypto

import (
	"encoding/hex"
	"testing"
)

func TestRandomID(t *testing.T) {
	id := RandomID()
	if len(id) != 32 {
		t.Fatalf("RandomID length = %d, want 32", len(id))
	}
	if _, err := hex.DecodeString(id); err != nil {
		t.Fatalf("RandomID is not hex: %v", err)
	}

	if other := RandomID(); other == id {
		t.Fatal("two RandomID calls returned the same value")
	}
}

func TestEncryptDecrypt(t *testing.T) {
	secret := "test-secret-key-for-encryption"
	plaintext := `{"password":"mysecret","api_key":"abc123"}`

	encrypted, err := Encrypt(plaintext, secret)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	if encrypted == plaintext {
		t.Fatal("encrypted output should differ from plaintext")
	}

	decrypted, err := Decrypt(encrypted, secret)
	if err != nil {
		t.Fatalf("Decrypt: %v", err)
	}

	if decrypted != plaintext {
		t.Errorf("decrypted mismatch: got %q, want %q", decrypted, plaintext)
	}
}

func TestEncryptDifferentSecret(t *testing.T) {
	secret1 := "secret-one"
	secret2 := "secret-two"
	plaintext := `{"password":"mysecret"}`

	encrypted, err := Encrypt(plaintext, secret1)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	_, err = Decrypt(encrypted, secret2)
	if err == nil {
		t.Fatal("expected error when decrypting with wrong key")
	}
}

func TestEncryptDeterministicNonce(t *testing.T) {
	secret := "test-secret"
	plaintext := `{"data":"test"}`

	e1, err := Encrypt(plaintext, secret)
	if err != nil {
		t.Fatalf("Encrypt 1: %v", err)
	}

	e2, err := Encrypt(plaintext, secret)
	if err != nil {
		t.Fatalf("Encrypt 2: %v", err)
	}

	if e1 == e2 {
		t.Fatal("two encryptions of same plaintext should produce different ciphertexts (random nonce)")
	}
}
