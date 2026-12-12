// Package secret encrypts the credentials Tagarr keeps in its database (Lidarr's API key, provider credentials,
// the metadata API key) with a key that lives outside the database: TAGARR_SECRET_KEY.
package secret

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// MinKeyLength is the shortest TAGARR_SECRET_KEY accepted.
const MinKeyLength = 32

// prefix marks an encrypted value; values without it are legacy plain text.
const prefix = "enc:v1:"

// ErrDecrypt means a value was encrypted with another key (or was damaged).
var ErrDecrypt = errors.New("can't decrypt: TAGARR_SECRET_KEY is not the key this value was encrypted with")

// Box seals and opens values.
type Box struct {
	aead   cipher.AEAD
	master []byte
}

// New derives the encryption key from the user's secret.
func New(key string) (*Box, error) {
	if key == "" {
		return nil, errors.New("TAGARR_SECRET_KEY is required: it encrypts the credentials Tagarr stores. Set it to a long random " +
			"string (`openssl rand -hex 32` or `tagarr genkey`), keep it safe and don't change it; see README, Security")
	}
	if len(key) < MinKeyLength {
		return nil, fmt.Errorf("TAGARR_SECRET_KEY must be at least %d characters (generate one with `tagarr genkey` or `openssl rand -hex 32`)", MinKeyLength)
	}
	b := &Box{master: []byte(key)}
	k, err := b.Derive("tagarr database secrets v1")
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	if b.aead, err = cipher.NewGCM(blk); err != nil {
		return nil, err
	}
	return b, nil
}

// Derive returns a 32-byte key for another purpose (e.g. signing cookies), independent of the encryption key.
func (b *Box) Derive(purpose string) ([]byte, error) {
	return hkdf.Key(sha256.New, b.master, nil, purpose, 32)
}

// IsSealed reports whether v is an encrypted value.
func IsSealed(v string) bool { return strings.HasPrefix(v, prefix) }

// Seal encrypts v. Empty stays empty (an unset credential), and sealed values are returned unchanged.
func (b *Box) Seal(v string) string {
	if v == "" || IsSealed(v) {
		return v
	}
	nonce := make([]byte, b.aead.NonceSize())
	_, _ = rand.Read(nonce) // never fails (crypto/rand panics on failure)
	return prefix + base64.RawStdEncoding.EncodeToString(b.aead.Seal(nonce, nonce, []byte(v), nil))
}

// Open decrypts v. Plain text (not yet encrypted) is returned as is.
func (b *Box) Open(v string) (string, error) {
	if !IsSealed(v) {
		return v, nil
	}
	raw, err := base64.RawStdEncoding.DecodeString(v[len(prefix):])
	if err != nil || len(raw) < b.aead.NonceSize() {
		return "", ErrDecrypt
	}
	n := b.aead.NonceSize()
	out, err := b.aead.Open(nil, raw[:n], raw[n:], nil)
	if err != nil {
		return "", ErrDecrypt
	}
	return string(out), nil
}

// GenerateKey returns a new random key for TAGARR_SECRET_KEY.
func GenerateKey() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
