// Package keys manages Waha Pool's key hierarchy.
//
//	passphrase ──Argon2id──▶ KEK ─┐
//	                              ├─ wraps ─▶ master key (random, 256-bit)
//	recovery key ──HKDF────▶ KEK ─┘                │
//	                                            HKDF-SHA256
//	                    ┌──────────┬───────────┬───┴────────┬─────────────┐
//	                  dedup     chunk-enc   shard-name   metadata   chunker-seed
//	                 (HMAC)    (HKDF/chunk)   (HMAC)      (AEAD)    (CDC polynomial)
//
// Only well-reviewed primitives are used: HMAC-SHA256 and HKDF-SHA256 from the
// standard library, Argon2id and XChaCha20-Poly1305 from golang.org/x/crypto.
package keys

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
)

// Size is the size in bytes of every symmetric key in the hierarchy.
const Size = 32

// infoPrefix domain-separates every derivation. Changing it changes every key,
// so it is versioned together with the on-disk formats.
const infoPrefix = "waha-pool/v1/"

// MasterKey is the root secret of a pool. It never leaves the machine
// unwrapped and is never written to logs: String and GoString are redacted.
type MasterKey [Size]byte

// NewMasterKey returns a fresh random master key.
func NewMasterKey() (MasterKey, error) {
	var k MasterKey
	if _, err := rand.Read(k[:]); err != nil {
		return MasterKey{}, fmt.Errorf("keys: generating master key: %w", err)
	}
	return k, nil
}

func (MasterKey) String() string   { return "MasterKey[redacted]" }
func (MasterKey) GoString() string { return "keys.MasterKey{redacted}" }

// ChunkID identifies a chunk by a keyed hash of its plaintext. Because the hash
// is keyed, a storage provider cannot test whether a pool contains a known file.
type ChunkID [Size]byte

func (id ChunkID) String() string { return hex.EncodeToString(id[:]) }

// ParseChunkID parses the hex form produced by ChunkID.String.
func ParseChunkID(s string) (ChunkID, error) {
	var id ChunkID
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != Size {
		return id, fmt.Errorf("keys: invalid chunk id %q", s)
	}
	copy(id[:], b)
	return id, nil
}

// Keys holds the subkeys derived from a master key.
type Keys struct {
	dedup        [Size]byte
	chunkEnc     [Size]byte
	shardName    [Size]byte
	metadata     [Size]byte
	chunkerSeed  [Size]byte
	smallFileKey [Size]byte
	secrets      [Size]byte
}

func (*Keys) String() string   { return "Keys[redacted]" }
func (*Keys) GoString() string { return "keys.Keys{redacted}" }

// Derive expands a master key into the subkeys used by the pipeline.
func Derive(master MasterKey) (*Keys, error) {
	k := &Keys{}
	for _, d := range []struct {
		info string
		dst  *[Size]byte
	}{
		{"dedup", &k.dedup},
		{"chunk-enc", &k.chunkEnc},
		{"shard-name", &k.shardName},
		{"metadata", &k.metadata},
		{"chunker-seed", &k.chunkerSeed},
		{"small-file", &k.smallFileKey},
		{"secrets", &k.secrets},
	} {
		out, err := hkdf.Key(sha256.New, master[:], nil, infoPrefix+d.info, Size)
		if err != nil {
			return nil, fmt.Errorf("keys: deriving %s key: %w", d.info, err)
		}
		copy(d.dst[:], out)
	}
	return k, nil
}

// ChunkID returns the keyed content hash of a chunk's plaintext.
func (k *Keys) ChunkID(plaintext []byte) ChunkID {
	return ChunkID(mac(k.dedup[:], plaintext))
}

// SmallFileID returns the keyed content hash of a whole small file, used to
// deduplicate packed files. It uses a separate key from ChunkID so the two
// namespaces can never collide.
func (k *Keys) SmallFileID(content []byte) ChunkID {
	return ChunkID(mac(k.smallFileKey[:], content))
}

// ChunkKey returns the unique encryption key for one chunk.
func (k *Keys) ChunkKey(id ChunkID) ([Size]byte, error) {
	var out [Size]byte
	b, err := hkdf.Expand(sha256.New, k.chunkEnc[:], infoPrefix+"chunk-key/"+id.String(), Size)
	if err != nil {
		return out, fmt.Errorf("keys: deriving chunk key: %w", err)
	}
	copy(out[:], b)
	return out, nil
}

// ShardName returns the opaque, flat object name for shard index of a chunk.
// Names are deterministic so re-uploading or rebuilding a shard is idempotent.
func (k *Keys) ShardName(id ChunkID, index int) string {
	msg := make([]byte, Size+4)
	copy(msg, id[:])
	binary.BigEndian.PutUint32(msg[Size:], uint32(index)) //nolint:gosec // index is a small shard index (< 256)
	sum := mac(k.shardName[:], msg)
	return hex.EncodeToString(sum[:20])
}

// MetadataKey returns the key used to encrypt metadata snapshots.
func (k *Keys) MetadataKey() [Size]byte { return k.metadata }

// SecretsKey returns the key for the encrypted local credentials file (used
// when the OS keyring is unavailable).
func (k *Keys) SecretsKey() [Size]byte { return k.secrets }

// ChunkerSeed returns the secret seed for the content-defined chunker's
// polynomial. Keeping it secret prevents chunk-boundary fingerprinting.
func (k *Keys) ChunkerSeed() [Size]byte { return k.chunkerSeed }

func mac(key, msg []byte) [Size]byte {
	h := hmac.New(sha256.New, key)
	h.Write(msg)
	var out [Size]byte
	copy(out[:], h.Sum(nil))
	return out
}
