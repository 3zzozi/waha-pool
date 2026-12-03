// Package chunk implements the sealed-chunk format: a versioned header
// followed by the compressed (or raw) chunk encrypted with
// XChaCha20-Poly1305 under a per-chunk key.
//
// Layout (all integers big-endian), HeaderSize = 86 bytes:
//
//	off len field
//	  0   4 magic "WAHC"
//	  4   1 version (1)
//	  5   1 flags
//	  6   1 compression algorithm (0 none, 1 zstd)
//	  7   1 cipher algorithm (1 XChaCha20-Poly1305)
//	  8   2 reserved, must be zero
//	 10   8 plaintext size
//	 18   8 stored (ciphertext incl. tag) size
//	 26  24 nonce
//	 50  32 chunk id (keyed hash of the plaintext)
//	 82   4 CRC-32C of bytes 0..81
//	 86   … ciphertext
//
// The whole header is the AEAD's associated data, so it cannot be altered
// without detection. After decryption the plaintext is re-hashed and must
// match the chunk id, giving end-to-end verification.
package chunk

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/3zzozi/waha-pool/internal/compress"
	"github.com/3zzozi/waha-pool/internal/keys"
)

const (
	Magic      = "WAHC"
	Version1   = 1
	HeaderSize = 86
	// MaxPlainSize bounds a single chunk (CDC chunks are ≤ 8 MiB and packs
	// are bounded by the pack target); it protects readers from hostile sizes.
	MaxPlainSize = 64 << 20
	tagSize      = chacha20poly1305.Overhead
	nonceSize    = chacha20poly1305.NonceSizeX
)

// Compression identifies the compression algorithm.
type Compression uint8

const (
	CompressionNone Compression = 0
	CompressionZstd Compression = 1
)

// Cipher identifies the AEAD.
type Cipher uint8

const CipherXChaCha20Poly1305 Cipher = 1

// Flags are informational bits about the chunk.
type Flags uint8

const (
	// FlagPacked marks a chunk that is a pack of several small files.
	FlagPacked Flags = 1 << 0
	// FlagIncompressible marks a chunk stored raw because it did not compress.
	FlagIncompressible Flags = 1 << 1

	knownFlags = FlagPacked | FlagIncompressible
)

var (
	ErrFormat    = errors.New("chunk: malformed")
	ErrTampered  = errors.New("chunk: authentication failed (corrupt or tampered)")
	ErrIDMissing = errors.New("chunk: content does not match its id")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// Header is the decoded chunk header.
type Header struct {
	Version     uint8
	Flags       Flags
	Compression Compression
	Cipher      Cipher
	PlainSize   uint64
	StoredSize  uint64
	Nonce       [nonceSize]byte
	ID          keys.ChunkID
}

// Marshal encodes the header, including its CRC.
func (h *Header) Marshal() []byte {
	b := make([]byte, HeaderSize)
	copy(b[0:4], Magic)
	b[4] = h.Version
	b[5] = byte(h.Flags)
	b[6] = byte(h.Compression)
	b[7] = byte(h.Cipher)
	binary.BigEndian.PutUint64(b[10:18], h.PlainSize)
	binary.BigEndian.PutUint64(b[18:26], h.StoredSize)
	copy(b[26:50], h.Nonce[:])
	copy(b[50:82], h.ID[:])
	binary.BigEndian.PutUint32(b[82:86], crc32.Checksum(b[:82], castagnoli))
	return b
}

// ParseHeader decodes and validates a header. It never panics on any input.
func ParseHeader(b []byte) (Header, error) {
	var h Header
	if len(b) < HeaderSize {
		return h, fmt.Errorf("%w: short header (%d bytes)", ErrFormat, len(b))
	}
	if string(b[0:4]) != Magic {
		return h, fmt.Errorf("%w: bad magic", ErrFormat)
	}
	if crc32.Checksum(b[:82], castagnoli) != binary.BigEndian.Uint32(b[82:86]) {
		return h, fmt.Errorf("%w: header checksum mismatch", ErrFormat)
	}
	h.Version = b[4]
	h.Flags = Flags(b[5])
	h.Compression = Compression(b[6])
	h.Cipher = Cipher(b[7])
	h.PlainSize = binary.BigEndian.Uint64(b[10:18])
	h.StoredSize = binary.BigEndian.Uint64(b[18:26])
	copy(h.Nonce[:], b[26:50])
	copy(h.ID[:], b[50:82])

	switch {
	case h.Version != Version1:
		return h, fmt.Errorf("%w: unsupported version %d", ErrFormat, h.Version)
	case h.Flags&^knownFlags != 0:
		return h, fmt.Errorf("%w: unknown flags %#x", ErrFormat, h.Flags)
	case h.Compression != CompressionNone && h.Compression != CompressionZstd:
		return h, fmt.Errorf("%w: unknown compression %d", ErrFormat, h.Compression)
	case h.Cipher != CipherXChaCha20Poly1305:
		return h, fmt.Errorf("%w: unknown cipher %d", ErrFormat, h.Cipher)
	case b[8] != 0 || b[9] != 0:
		return h, fmt.Errorf("%w: reserved bytes set", ErrFormat)
	case h.PlainSize > MaxPlainSize:
		return h, fmt.Errorf("%w: plaintext size %d too large", ErrFormat, h.PlainSize)
	case h.StoredSize < tagSize || h.StoredSize > h.PlainSize+tagSize:
		return h, fmt.Errorf("%w: stored size %d inconsistent with plaintext size %d", ErrFormat, h.StoredSize, h.PlainSize)
	case h.Compression == CompressionNone && h.StoredSize != h.PlainSize+tagSize:
		return h, fmt.Errorf("%w: raw chunk size mismatch", ErrFormat)
	}
	return h, nil
}

// SealOptions describe the chunk being sealed.
type SealOptions struct {
	// NameHint is a file name for the compressor's known-type check, or "".
	NameHint string
	Packed   bool
}

// Sealed is the result of Seal.
type Sealed struct {
	Header   Header
	Blob     []byte // header || ciphertext
	Decision compress.Decision
}

// Seal compresses (when worthwhile) and encrypts plaintext. id must be
// k.ChunkID(plaintext); callers compute it first to check for duplicates.
func Seal(k *keys.Keys, c *compress.Compressor, id keys.ChunkID, plaintext []byte, opt SealOptions) (*Sealed, error) {
	if len(plaintext) > MaxPlainSize {
		return nil, fmt.Errorf("chunk: plaintext of %d bytes exceeds %d", len(plaintext), MaxPlainSize)
	}
	payload, decision := c.Compress(plaintext, opt.NameHint)
	h := Header{
		Version:     Version1,
		Compression: CompressionNone,
		Cipher:      CipherXChaCha20Poly1305,
		PlainSize:   uint64(len(plaintext)),
		StoredSize:  uint64(len(payload) + tagSize),
		ID:          id,
	}
	if decision == compress.Compressed {
		h.Compression = CompressionZstd
	} else if decision == compress.SkippedBySample || decision == compress.SkippedByType || decision == compress.SkippedNoGain {
		h.Flags |= FlagIncompressible
	}
	if opt.Packed {
		h.Flags |= FlagPacked
	}
	if _, err := rand.Read(h.Nonce[:]); err != nil {
		return nil, fmt.Errorf("chunk: generating nonce: %w", err)
	}
	aead, err := newAEAD(k, id)
	if err != nil {
		return nil, err
	}
	hdr := h.Marshal()
	blob := make([]byte, HeaderSize, HeaderSize+len(payload)+tagSize)
	copy(blob, hdr)
	blob = aead.Seal(blob, h.Nonce[:], payload, hdr)
	return &Sealed{Header: h, Blob: blob, Decision: decision}, nil
}

// Open authenticates, decrypts and decompresses a sealed blob, and verifies
// that the plaintext hashes to the chunk id. If want is non-nil the blob must
// belong to that chunk.
func Open(k *keys.Keys, c *compress.Compressor, blob []byte, want *keys.ChunkID) ([]byte, Header, error) {
	h, err := ParseHeader(blob)
	if err != nil {
		return nil, h, err
	}
	if uint64(len(blob)) != HeaderSize+h.StoredSize {
		return nil, h, fmt.Errorf("%w: blob is %d bytes, header says %d", ErrFormat, len(blob), HeaderSize+h.StoredSize)
	}
	if want != nil && *want != h.ID {
		return nil, h, fmt.Errorf("%w: blob belongs to a different chunk", ErrFormat)
	}
	aead, err := newAEAD(k, h.ID)
	if err != nil {
		return nil, h, err
	}
	payload, err := aead.Open(nil, h.Nonce[:], blob[HeaderSize:], blob[:HeaderSize])
	if err != nil {
		return nil, h, ErrTampered
	}
	plain := payload
	if h.Compression == CompressionZstd {
		if plain, err = c.Decompress(payload, int(h.PlainSize)); err != nil { //nolint:gosec // bounded by MaxPlainSize
			return nil, h, err
		}
	}
	if uint64(len(plain)) != h.PlainSize {
		return nil, h, fmt.Errorf("%w: plaintext size mismatch", ErrFormat)
	}
	got := k.ChunkID(plain)
	if subtle.ConstantTimeCompare(got[:], h.ID[:]) != 1 {
		return nil, h, ErrIDMissing
	}
	return plain, h, nil
}

type aeadCipher interface {
	Seal(dst, nonce, plaintext, additionalData []byte) []byte
	Open(dst, nonce, ciphertext, additionalData []byte) ([]byte, error)
}

func newAEAD(k *keys.Keys, id keys.ChunkID) (aeadCipher, error) {
	key, err := k.ChunkKey(id)
	if err != nil {
		return nil, err
	}
	return chacha20poly1305.NewX(key[:])
}
