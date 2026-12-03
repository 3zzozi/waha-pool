package keys

import (
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"golang.org/x/crypto/argon2"
	"golang.org/x/crypto/chacha20poly1305"
	"golang.org/x/text/unicode/norm"
)

// EnvelopeVersion is the current key-envelope format version.
const EnvelopeVersion = 1

// ErrWrongSecret is returned when a passphrase or recovery key does not
// unlock the envelope.
var ErrWrongSecret = errors.New("keys: wrong passphrase or recovery key")

// KDFParams are the Argon2id parameters used to derive the passphrase KEK.
type KDFParams struct {
	Algorithm string `json:"alg"`
	Salt      []byte `json:"salt"`
	Time      uint32 `json:"time"`
	MemoryKiB uint32 `json:"memory_kib"`
	Threads   uint8  `json:"threads"`
}

// DefaultKDFParams returns the parameters for new pools: RFC 9106's second
// recommended option (t=3, 64 MiB, p=4) with a fresh 16-byte salt.
func DefaultKDFParams() (KDFParams, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return KDFParams{}, fmt.Errorf("keys: generating salt: %w", err)
	}
	return KDFParams{Algorithm: "argon2id", Salt: salt, Time: 3, MemoryKiB: 64 * 1024, Threads: 4}, nil
}

// Upper bounds protect against a tampered envelope forcing huge allocations.
const (
	maxKDFMemoryKiB = 4 * 1024 * 1024 // 4 GiB
	maxKDFTime      = 64
)

func (p KDFParams) validate() error {
	switch {
	case p.Algorithm != "argon2id":
		return fmt.Errorf("keys: unsupported KDF %q", p.Algorithm)
	case len(p.Salt) < 16:
		return errors.New("keys: KDF salt too short")
	case p.Time < 1 || p.Time > maxKDFTime:
		return fmt.Errorf("keys: KDF time %d out of range", p.Time)
	case p.MemoryKiB < 8*uint32(p.Threads) || p.MemoryKiB > maxKDFMemoryKiB:
		return fmt.Errorf("keys: KDF memory %d KiB out of range", p.MemoryKiB)
	case p.Threads < 1:
		return errors.New("keys: KDF threads must be at least 1")
	}
	return nil
}

// WrappedKey is a master key encrypted with XChaCha20-Poly1305.
type WrappedKey struct {
	Nonce      []byte `json:"nonce"`
	Ciphertext []byte `json:"ciphertext"`
}

// Envelope stores the master key wrapped by the passphrase and by the recovery
// key. It holds no secret in the clear and is replicated to every provider so
// a pool can be recovered on a fresh machine.
type Envelope struct {
	Version    int        `json:"version"`
	PoolID     string     `json:"pool_id"`
	KDF        KDFParams  `json:"kdf"`
	Passphrase WrappedKey `json:"passphrase"`
	Recovery   WrappedKey `json:"recovery"`
}

// NewEnvelope creates the keys for a new pool. It returns the envelope to
// store, the master key, and the recovery key to show the user once.
func NewEnvelope(passphrase []byte, kdf KDFParams) (*Envelope, MasterKey, RecoveryKey, error) {
	if len(passphrase) == 0 {
		return nil, MasterKey{}, RecoveryKey{}, errors.New("keys: passphrase must not be empty")
	}
	if err := kdf.validate(); err != nil {
		return nil, MasterKey{}, RecoveryKey{}, err
	}
	master, err := NewMasterKey()
	if err != nil {
		return nil, MasterKey{}, RecoveryKey{}, err
	}
	rk, err := NewRecoveryKey()
	if err != nil {
		return nil, MasterKey{}, RecoveryKey{}, err
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, MasterKey{}, RecoveryKey{}, fmt.Errorf("keys: generating pool id: %w", err)
	}
	env := &Envelope{Version: EnvelopeVersion, PoolID: hex.EncodeToString(id), KDF: kdf}
	if env.Passphrase, err = wrap(passphraseKEK(passphrase, kdf), master, env.aad("passphrase")); err != nil {
		return nil, MasterKey{}, RecoveryKey{}, err
	}
	rkek, err := recoveryKEK(rk)
	if err != nil {
		return nil, MasterKey{}, RecoveryKey{}, err
	}
	if env.Recovery, err = wrap(rkek, master, env.aad("recovery")); err != nil {
		return nil, MasterKey{}, RecoveryKey{}, err
	}
	return env, master, rk, nil
}

// UnlockWithPassphrase returns the master key, or ErrWrongSecret.
func (e *Envelope) UnlockWithPassphrase(passphrase []byte) (MasterKey, error) {
	if err := e.check(); err != nil {
		return MasterKey{}, err
	}
	return unwrap(passphraseKEK(passphrase, e.KDF), e.Passphrase, e.aad("passphrase"))
}

// UnlockWithRecoveryKey returns the master key, or ErrWrongSecret.
func (e *Envelope) UnlockWithRecoveryKey(rk RecoveryKey) (MasterKey, error) {
	if err := e.check(); err != nil {
		return MasterKey{}, err
	}
	kek, err := recoveryKEK(rk)
	if err != nil {
		return MasterKey{}, err
	}
	return unwrap(kek, e.Recovery, e.aad("recovery"))
}

// ChangePassphrase rewraps the master key under a new passphrase with fresh
// KDF parameters. The master key and the data are unchanged.
func (e *Envelope) ChangePassphrase(master MasterKey, newPassphrase []byte, kdf KDFParams) error {
	if len(newPassphrase) == 0 {
		return errors.New("keys: passphrase must not be empty")
	}
	if err := kdf.validate(); err != nil {
		return err
	}
	w, err := wrap(passphraseKEK(newPassphrase, kdf), master, e.aad("passphrase"))
	if err != nil {
		return err
	}
	e.KDF, e.Passphrase = kdf, w
	return nil
}

// RotateRecoveryKey replaces the recovery key and returns the new one.
func (e *Envelope) RotateRecoveryKey(master MasterKey) (RecoveryKey, error) {
	rk, err := NewRecoveryKey()
	if err != nil {
		return RecoveryKey{}, err
	}
	kek, err := recoveryKEK(rk)
	if err != nil {
		return RecoveryKey{}, err
	}
	w, err := wrap(kek, master, e.aad("recovery"))
	if err != nil {
		return RecoveryKey{}, err
	}
	e.Recovery = w
	return rk, nil
}

func (e *Envelope) check() error {
	if e.Version != EnvelopeVersion {
		return fmt.Errorf("keys: unsupported envelope version %d", e.Version)
	}
	return e.KDF.validate()
}

func (e *Envelope) aad(kind string) []byte {
	return []byte(infoPrefix + "wrap/" + kind + "/" + e.PoolID)
}

// passphraseKEK normalizes the passphrase to Unicode NFC so the same Arabic
// or accented passphrase typed on different systems derives the same key.
func passphraseKEK(passphrase []byte, p KDFParams) []byte {
	return argon2.IDKey(norm.NFC.Bytes(passphrase), p.Salt, p.Time, p.MemoryKiB, p.Threads, Size)
}

func recoveryKEK(rk RecoveryKey) ([]byte, error) {
	// The recovery key is already 256 bits of uniform randomness, so a slow
	// KDF adds nothing; HKDF gives domain separation.
	return hkdf.Key(sha256.New, rk[:], nil, infoPrefix+"recovery-kek", Size)
}

func wrap(kek []byte, master MasterKey, aad []byte) (WrappedKey, error) {
	aead, err := chacha20poly1305.NewX(kek)
	if err != nil {
		return WrappedKey{}, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return WrappedKey{}, fmt.Errorf("keys: generating nonce: %w", err)
	}
	return WrappedKey{Nonce: nonce, Ciphertext: aead.Seal(nil, nonce, master[:], aad)}, nil
}

func unwrap(kek []byte, w WrappedKey, aad []byte) (MasterKey, error) {
	aead, err := chacha20poly1305.NewX(kek)
	if err != nil {
		return MasterKey{}, err
	}
	if len(w.Nonce) != aead.NonceSize() {
		return MasterKey{}, ErrWrongSecret
	}
	pt, err := aead.Open(nil, w.Nonce, w.Ciphertext, aad)
	if err != nil || len(pt) != Size {
		return MasterKey{}, ErrWrongSecret
	}
	var m MasterKey
	copy(m[:], pt)
	return m, nil
}
