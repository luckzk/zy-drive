// SPDX-License-Identifier: MPL-2.0
package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"

	"golang.org/x/crypto/pbkdf2"
)

// SecretsStore encrypts tokens at rest. The master key comes from the
// system keychain when available; otherwise it is derived from a user
// password with PBKDF2 (password itself is never stored).
// Ciphertext format: salt (16B) || nonce (12B) || AES-256-GCM ciphertext.
type SecretsStore struct {
	masterKey []byte
}

// NewSecretsStore derives a master key from a password and a persisted
// salt. The caller generates the salt once, stores it (e.g. in the
// secrets table next to key_version), and passes the same salt on every
// startup. In production the password comes from the keychain, not from
// a config file.
func NewSecretsStore(password string, salt []byte) (*SecretsStore, error) {
	if password == "" {
		return nil, errors.New("auth: master password/key is required")
	}
	if len(salt) < 16 {
		return nil, errors.New("auth: salt must be at least 16 bytes (generate once, persist it)")
	}
	key := pbkdf2.Key([]byte(password), salt, 100_000, 32, sha256.New)
	return &SecretsStore{masterKey: key}, nil
}

// Encrypt encrypts plaintext. Never pass a token through any log call.
func (s *SecretsStore) Encrypt(plaintext []byte) ([]byte, error) {
	block, err := aes.NewCipher(s.masterKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return nil, err
	}
	return gcm.Seal(nonce, nonce, plaintext, nil), nil
}

// Decrypt reverses Encrypt.
func (s *SecretsStore) Decrypt(ciphertext []byte) ([]byte, error) {
	block, err := aes.NewCipher(s.masterKey)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(ciphertext) < gcm.NonceSize() {
		return nil, fmt.Errorf("auth: ciphertext too short")
	}
	nonce, ct := ciphertext[:gcm.NonceSize()], ciphertext[gcm.NonceSize():]
	return gcm.Open(nil, nonce, ct, nil)
}

// SealString encrypts a short string for local storage (v0.71.0
// vault local records): "zyv1:" + base64url(nonce||ciphertext).
// The prefix lets readers tell sealed values from legacy
// plaintext during migration.
func (s *SecretsStore) SealString(plaintext string) (string, error) {
	ct, err := s.Encrypt([]byte(plaintext))
	if err != nil {
		return "", err
	}
	return "zyv1:" + base64.RawURLEncoding.EncodeToString(ct), nil
}

// OpenString reverses SealString. A value without the prefix is
// returned as-is (legacy plaintext row not yet migrated).
func (s *SecretsStore) OpenString(stored string) (string, error) {
	if !strings.HasPrefix(stored, "zyv1:") {
		return stored, nil
	}
	ct, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(stored, "zyv1:"))
	if err != nil {
		return "", fmt.Errorf("auth: sealed value corrupt: %w", err)
	}
	pt, err := s.Decrypt(ct)
	if err != nil {
		return "", err
	}
	return string(pt), nil
}

// LookupToken derives a deterministic, non-reversible lookup key
// for a plaintext value (v0.71.0): HMAC-SHA256 under a
// domain-separated subkey of the master key, "zyv1h:" + hex.
// Equal plaintexts map to equal tokens (so primary-key upserts
// and IsFavorite-style lookups keep working) without storing the
// plaintext itself.
func (s *SecretsStore) LookupToken(domain, value string) string {
	sub := hmac.New(sha256.New, s.masterKey)
	sub.Write([]byte("zydrive-local-lookup-v1"))
	mac := hmac.New(sha256.New, sub.Sum(nil))
	mac.Write([]byte(domain))
	mac.Write([]byte{0})
	mac.Write([]byte(value))
	return "zyv1h:" + hex.EncodeToString(mac.Sum(nil))
}
