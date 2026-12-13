// Package backup provides encryption helpers for Hermes backup payloads.
package backup

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"strings"
)

const (
	// versionPrefix marks the payload format so future versions can be
	// told apart when reading backup files.
	versionPrefix = "v1:"
	// hkdfInfo is the HKDF-SHA256 info string bound into the derived key.
	hkdfInfo = "hermes-backup-v1"
	// nonceLen is the standard GCM nonce size.
	nonceLen = 12
)

// Sealer seals and opens backup payloads with AES-256-GCM.
type Sealer struct {
	aead cipher.AEAD
}

// NewSealer derives an AES-256-GCM key from key with HKDF-SHA256
// (RFC 5869, info "hermes-backup-v1") and returns a Sealer. The key
// must be at least 32 bytes: shorter keys are rejected rather than
// deriving a predictable key from little entropy. Callers treat an
// unset backup key as disabled backups. Never derive the key from
// HERMES_SESSION_SECRET.
func NewSealer(key string) (*Sealer, error) {
	if len(key) < 32 {
		return nil, errors.New("backup: key must be at least 32 bytes")
	}
	// aes.NewCipher and cipher.NewGCM cannot fail with a 32-byte key and
	// the default nonce size, so a panic here means a programming error.
	block, err := aes.NewCipher(hkdfSHA256([]byte(key), []byte(hkdfInfo), 32))
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		panic(err)
	}
	return &Sealer{aead: aead}, nil
}

// Seal encrypts plaintext with AES-256-GCM using a fresh random nonce on
// every call, so the same plaintext produces different output each time.
// The result is "v1:" followed by base64(nonce || ciphertext || tag).
func (s *Sealer) Seal(plaintext string) (string, error) {
	nonce := make([]byte, nonceLen)
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return "", fmt.Errorf("backup: generate nonce: %w", err)
	}
	ciphertext := s.aead.Seal(nil, nonce, []byte(plaintext), nil)

	blob := make([]byte, 0, nonceLen+len(ciphertext))
	blob = append(blob, nonce...)
	blob = append(blob, ciphertext...)
	return versionPrefix + base64.StdEncoding.EncodeToString(blob), nil
}

// Open decrypts a payload produced by Seal. It fails when the payload
// lacks the "v1:" prefix, is not valid base64, is truncated, was
// tampered with, or was sealed with a different key.
func (s *Sealer) Open(sealed string) (string, error) {
	if !strings.HasPrefix(sealed, versionPrefix) {
		return "", errors.New("backup: missing v1: prefix")
	}
	blob, err := base64.StdEncoding.DecodeString(sealed[len(versionPrefix):])
	if err != nil {
		return "", fmt.Errorf("backup: invalid base64 payload: %w", err)
	}
	if len(blob) < nonceLen+s.aead.Overhead() {
		return "", errors.New("backup: payload too short")
	}
	plaintext, err := s.aead.Open(nil, blob[:nonceLen], blob[nonceLen:], nil)
	if err != nil {
		return "", fmt.Errorf("backup: open failed (wrong key or tampered data): %w", err)
	}
	return string(plaintext), nil
}

// hkdfSHA256 implements HKDF-SHA256 (RFC 5869) extract-then-expand with
// crypto/hmac and crypto/sha256. A nil salt becomes the RFC's all-zero
// salt. outLen must not exceed 255 * sha256.Size (single-byte counter).
func hkdfSHA256(secret, info []byte, outLen int) []byte {
	const hashLen = sha256.Size

	extractor := hmac.New(sha256.New, make([]byte, hashLen))
	extractor.Write(secret)
	prk := extractor.Sum(nil)

	out := make([]byte, 0, outLen)
	var prev []byte
	for len(out) < outLen {
		expander := hmac.New(sha256.New, prk)
		expander.Write(prev)
		expander.Write(info)
		expander.Write([]byte{byte(len(out)/hashLen + 1)})
		prev = expander.Sum(nil)
		out = append(out, prev...)
	}
	return out[:outLen]
}
