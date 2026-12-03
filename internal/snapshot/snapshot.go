// Package snapshot defines the encrypted metadata snapshot format and the
// names of the small control objects Waha Pool keeps on every provider.
//
// A snapshot is the SQLite metadata database, zstd-compressed and encrypted
// with XChaCha20-Poly1305 under the pool's metadata key:
//
//	off len field
//	  0   4 magic "WAHM"
//	  4   1 version (1)
//	  5   3 reserved (0)
//	  8   8 sequence number
//	 16   8 creation time (Unix nanoseconds)
//	 24  24 nonce
//	 48   … ciphertext (header and pool id are associated data)
package snapshot

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/crypto/chacha20poly1305"
)

const (
	Magic      = "WAHM"
	Version1   = 1
	headerSize = 48
	// MaxDBSize bounds a decompressed snapshot.
	MaxDBSize = 2 << 30

	// EnvelopeName is the key envelope (no secrets in the clear).
	EnvelopeName = "waha-envelope.v1"
	// IdentityName records which pool and provider id an account belongs to.
	IdentityName = "waha-identity.v1"

	namePrefix = "waha-snapshot-"
	nameSuffix = ".v1"
)

// ErrInvalid means the snapshot is malformed, corrupt or for another pool.
var ErrInvalid = errors.New("snapshot: invalid or corrupt (or encrypted for a different pool)")

// Name returns the object name for a snapshot sequence number.
func Name(seq uint64) string { return fmt.Sprintf("%s%016d%s", namePrefix, seq, nameSuffix) }

// ParseName returns the sequence number of a snapshot object name.
func ParseName(name string) (uint64, bool) {
	if !strings.HasPrefix(name, namePrefix) || !strings.HasSuffix(name, nameSuffix) {
		return 0, false
	}
	seq, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(name, namePrefix), nameSuffix), 10, 64)
	return seq, err == nil
}

// IsControlObject reports whether a provider object belongs to Waha Pool's
// control set (envelope, identity, snapshots) rather than being a shard.
func IsControlObject(name string) bool {
	_, isSnap := ParseName(name)
	return isSnap || name == EnvelopeName || name == IdentityName
}

// Seal compresses and encrypts a database image.
func Seal(key [32]byte, poolID string, seq uint64, created time.Time, db []byte) ([]byte, error) {
	enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedDefault))
	if err != nil {
		return nil, err
	}
	compressed := enc.EncodeAll(db, nil)
	_ = enc.Close()

	hdr := make([]byte, headerSize)
	copy(hdr[0:4], Magic)
	hdr[4] = Version1
	binary.BigEndian.PutUint64(hdr[8:16], seq)
	binary.BigEndian.PutUint64(hdr[16:24], uint64(created.UnixNano())) //nolint:gosec // time after 1970
	if _, err := rand.Read(hdr[24:48]); err != nil {
		return nil, err
	}
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		return nil, err
	}
	out := make([]byte, headerSize, headerSize+len(compressed)+aead.Overhead())
	copy(out, hdr)
	return aead.Seal(out, hdr[24:48], compressed, aad(hdr, poolID)), nil
}

// Open authenticates, decrypts and decompresses a snapshot.
func Open(key [32]byte, poolID string, blob []byte) (seq uint64, created time.Time, db []byte, err error) {
	if len(blob) < headerSize+chacha20poly1305.Overhead || string(blob[0:4]) != Magic || blob[4] != Version1 ||
		blob[5] != 0 || blob[6] != 0 || blob[7] != 0 {
		return 0, time.Time{}, nil, ErrInvalid
	}
	hdr := blob[:headerSize]
	aead, err := chacha20poly1305.NewX(key[:])
	if err != nil {
		return 0, time.Time{}, nil, err
	}
	compressed, err := aead.Open(nil, hdr[24:48], blob[headerSize:], aad(hdr, poolID))
	if err != nil {
		return 0, time.Time{}, nil, ErrInvalid
	}
	dec, err := zstd.NewReader(nil, zstd.WithDecoderMaxMemory(MaxDBSize))
	if err != nil {
		return 0, time.Time{}, nil, err
	}
	defer dec.Close()
	db, err = dec.DecodeAll(compressed, nil)
	if err != nil {
		return 0, time.Time{}, nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	seq = binary.BigEndian.Uint64(hdr[8:16])
	created = time.Unix(0, int64(binary.BigEndian.Uint64(hdr[16:24]))) //nolint:gosec // authenticated value
	return seq, created, db, nil
}

func aad(hdr []byte, poolID string) []byte {
	return append(append([]byte("waha-pool/v1/snapshot/"), hdr...), poolID...)
}
