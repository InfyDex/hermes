package backup

import (
	"encoding/hex"
	"testing"
)

// TestHKDFSHA256KnownAnswers pins hkdfSHA256 against expected values
// computed independently of the Go code with python3 hmac/hashlib:
//
//	prk = HMAC-SHA256(zero-salt-32, secret)
//	T(i) = HMAC-SHA256(prk, T(i-1) || info || byte(i)),  T(0) = empty
//
// i.e. HKDF-SHA256 (RFC 5869) with the all-zero salt this package uses.
func TestHKDFSHA256KnownAnswers(t *testing.T) {
	cases := []struct {
		name   string
		secret string
		outLen int
		want   string
	}{
		{
			name:   "32-byte output",
			secret: "backup-key-must-be-at-least-32-bytes-long!",
			outLen: 32,
			want:   "4ae9c6eb64f44f8a86290ccc488de3feb02ed7ebb2c1a9b564bcef9d533f47e4",
		},
		{
			name:   "different key",
			secret: "0123456789abcdef0123456789abcdef",
			outLen: 32,
			want:   "660a35157b880e1861a0cb7829d4d4fb7c3ad1ad5387992176d0b677a80eb60a",
		},
		{
			name:   "multi-block 64-byte output",
			secret: "backup-key-must-be-at-least-32-bytes-long!",
			outLen: 64,
			want:   "4ae9c6eb64f44f8a86290ccc488de3feb02ed7ebb2c1a9b564bcef9d533f47e46c8cffbd50b48fd2b4e46c5dfad51f0cdb92c0f8405594ba3e5cbd2ce1f3ba56",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := hkdfSHA256([]byte(tc.secret), []byte(hkdfInfo), tc.outLen)
			if hex.EncodeToString(got) != tc.want {
				t.Fatalf("hkdfSHA256 = %s, want %s", hex.EncodeToString(got), tc.want)
			}
		})
	}
}
