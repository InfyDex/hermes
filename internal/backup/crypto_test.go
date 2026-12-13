package backup_test

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
)

const testKey = "backup-key-must-be-at-least-32-bytes-long!"

func newTestSealer(t *testing.T, key string) *backup.Sealer {
	t.Helper()
	s, err := backup.NewSealer(key)
	if err != nil {
		t.Fatalf("NewSealer: %v", err)
	}
	return s
}

func TestNewSealerShortKeyRejected(t *testing.T) {
	for _, key := range []string{"", "short", string(make([]byte, 31))} {
		if _, err := backup.NewSealer(key); err == nil {
			t.Fatalf("expected error for key of length %d", len(key))
		}
	}
	s, err := backup.NewSealer(string(make([]byte, 32)))
	if err != nil {
		t.Fatalf("NewSealer with 32-byte key: %v", err)
	}
	sealed, err := s.Seal("x")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := s.Open(sealed); err != nil {
		t.Fatalf("Open: %v", err)
	}
}

func TestSealOpenRoundTrip(t *testing.T) {
	s := newTestSealer(t, testKey)
	for _, plaintext := range []string{"hello", `{"jobs":[1,2,3]}`, strings.Repeat("x", 10000)} {
		sealed, err := s.Seal(plaintext)
		if err != nil {
			t.Fatalf("Seal: %v", err)
		}
		if !strings.HasPrefix(sealed, "v1:") {
			t.Fatalf("sealed=%q, want v1: prefix", sealed)
		}
		got, err := s.Open(sealed)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if got != plaintext {
			t.Fatalf("round trip mismatch: got %q", got)
		}
	}
}

func TestSealOpenEmptyString(t *testing.T) {
	s := newTestSealer(t, testKey)
	sealed, err := s.Seal("")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	got, err := s.Open(sealed)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if got != "" {
		t.Fatalf("got %q, want empty string", got)
	}
}

func TestSealWrongKeyFails(t *testing.T) {
	s := newTestSealer(t, testKey)
	other := newTestSealer(t, "another-key-that-is-at-least-32-bytes!")
	sealed, err := s.Seal("secret data")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if _, err := other.Open(sealed); err == nil {
		t.Fatal("expected open with wrong key to fail")
	}
}

func TestSealTamperedTextFails(t *testing.T) {
	s := newTestSealer(t, testKey)
	sealed, err := s.Seal("secret data")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}

	reseal := func(mutate func([]byte)) string {
		blob, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, "v1:"))
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		mutate(blob)
		return "v1:" + base64.StdEncoding.EncodeToString(blob)
	}

	// Flip a bit in the authentication tag (last byte).
	if _, err := s.Open(reseal(func(b []byte) { b[len(b)-1] ^= 0x01 })); err == nil {
		t.Fatal("expected open of tampered tag to fail")
	}
	// Flip a bit in the nonce.
	if _, err := s.Open(reseal(func(b []byte) { b[0] ^= 0x01 })); err == nil {
		t.Fatal("expected open with tampered nonce to fail")
	}
	// Flip a bit in the ciphertext (first byte after the 12-byte nonce).
	if _, err := s.Open(reseal(func(b []byte) { b[12] ^= 0x01 })); err == nil {
		t.Fatal("expected open with tampered ciphertext to fail")
	}

	// Malformed payloads are rejected.
	for _, bad := range []string{"", "v1:", "v1:!!!not-base64", "v1:" + base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := s.Open(bad); err == nil {
			t.Fatalf("expected error for payload %q", bad)
		}
	}
}

func TestSealSameInputDifferentOutput(t *testing.T) {
	s := newTestSealer(t, testKey)
	a, err := s.Seal("same input")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	b, err := s.Seal("same input")
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	if a == b {
		t.Fatal("expected different ciphertext for the same plaintext (random nonce)")
	}
	for _, sealed := range []string{a, b} {
		got, err := s.Open(sealed)
		if err != nil || got != "same input" {
			t.Fatalf("open: err=%v got=%q", err, got)
		}
	}
}
