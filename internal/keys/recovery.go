package keys

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"errors"
	"fmt"
	"strings"
)

// RecoveryKey is a random 256-bit secret shown to the user once at setup. It
// can unlock the pool instead of the passphrase.
type RecoveryKey [Size]byte

const (
	recoveryPrefix   = "WAHA-RK1-"
	recoveryChecksum = 3 // bytes; 32+3 = 35 bytes = exactly 56 base32 chars
	recoveryGroup    = 4
)

var recoveryEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// ErrInvalidRecoveryKey is returned when a recovery key is malformed or has a
// typo (it carries a checksum).
var ErrInvalidRecoveryKey = errors.New("keys: invalid recovery key (check for typos)")

// NewRecoveryKey returns a fresh random recovery key.
func NewRecoveryKey() (RecoveryKey, error) {
	var k RecoveryKey
	if _, err := rand.Read(k[:]); err != nil {
		return RecoveryKey{}, fmt.Errorf("keys: generating recovery key: %w", err)
	}
	return k, nil
}

func (RecoveryKey) String() string   { return "RecoveryKey[redacted]" }
func (RecoveryKey) GoString() string { return "keys.RecoveryKey{redacted}" }

// Encode returns the human-readable form, e.g.
// WAHA-RK1-ABCD-EFGH-...  (14 groups of 4 base32 characters).
// Only call this to show the key to the user once.
func (k RecoveryKey) Encode() string {
	payload := make([]byte, 0, Size+recoveryChecksum)
	payload = append(payload, k[:]...)
	payload = append(payload, recoverySum(k)...)
	s := recoveryEncoding.EncodeToString(payload)
	var b strings.Builder
	b.WriteString(recoveryPrefix)
	for i := 0; i < len(s); i += recoveryGroup {
		if i > 0 {
			b.WriteByte('-')
		}
		b.WriteString(s[i : i+recoveryGroup])
	}
	return b.String()
}

// ParseRecoveryKey parses a recovery key as typed by a user: case, spaces and
// dashes don't matter, and the commonly confused digits 0, 1 and 8 are read as
// O, I and B.
func ParseRecoveryKey(s string) (RecoveryKey, error) {
	var k RecoveryKey
	s = strings.Map(func(r rune) rune {
		switch r {
		case ' ', '-', '\t', '\n', '\r':
			return -1
		case '0':
			return 'O'
		case '1':
			return 'I'
		case '8':
			return 'B'
		}
		return r
	}, strings.ToUpper(s))
	// The body is exactly 56 characters, so the prefix is only stripped when
	// it is actually present in addition to a full body. ("WAHA-RK1" reads as
	// "WAHARKI" after the digit mapping above.)
	if p := "WAHARKI"; len(s) == len(p)+56 && strings.HasPrefix(s, p) {
		s = s[len(p):]
	}
	payload, err := recoveryEncoding.DecodeString(s)
	if err != nil || len(payload) != Size+recoveryChecksum {
		return k, ErrInvalidRecoveryKey
	}
	copy(k[:], payload[:Size])
	if subtle.ConstantTimeCompare(recoverySum(k), payload[Size:]) != 1 {
		return RecoveryKey{}, ErrInvalidRecoveryKey
	}
	return k, nil
}

func recoverySum(k RecoveryKey) []byte {
	h := sha256.New()
	h.Write([]byte("waha-pool/recovery-key-checksum"))
	h.Write(k[:])
	return h.Sum(nil)[:recoveryChecksum]
}
