// Package erasure splits a sealed chunk into k data shards plus m parity
// shards with Reed-Solomon coding (klauspost/reedsolomon). Any k valid shards
// rebuild the chunk. Each shard is self-describing and checksummed, so
// corrupt shards are detected and treated as missing.
//
// Shard layout (big-endian), ShardHeaderSize = 84 bytes:
//
//	off len field
//	  0   4 magic "WAHS"
//	  4   1 version (1)
//	  5   1 k (data shards)
//	  6   1 m (parity shards)
//	  7   1 shard index (0..k+m-1; < k are data shards)
//	  8   8 sealed chunk size (before padding)
//	 16  32 SHA-256 of the whole sealed chunk (ties shards of one seal together)
//	 48  32 SHA-256 of this shard's payload
//	 80   4 CRC-32C of bytes 0..79
//	 84   … payload
package erasure

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"sync"

	"github.com/klauspost/reedsolomon"
)

const (
	ShardMagic      = "WAHS"
	ShardVersion1   = 1
	ShardHeaderSize = 84
	// MaxShards caps k+m. Placement needs a distinct failure domain per shard,
	// so real pools are far below this.
	MaxShards = 64
	// MaxSealedSize bounds the chunk size a shard header may claim.
	MaxSealedSize = 80 << 20
)

var (
	ErrFormat       = errors.New("erasure: malformed shard")
	ErrCorrupt      = errors.New("erasure: shard checksum mismatch")
	ErrTooFewShards = errors.New("erasure: not enough valid shards to rebuild the chunk")
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// ShardHeader describes one shard.
type ShardHeader struct {
	Version      uint8
	K, M         uint8
	Index        uint8
	SealedSize   uint64
	ChunkDigest  [32]byte
	DataChecksum [32]byte
}

// Marshal encodes the header including its CRC.
func (h *ShardHeader) Marshal() []byte {
	b := make([]byte, ShardHeaderSize)
	copy(b[0:4], ShardMagic)
	b[4], b[5], b[6], b[7] = h.Version, h.K, h.M, h.Index
	binary.BigEndian.PutUint64(b[8:16], h.SealedSize)
	copy(b[16:48], h.ChunkDigest[:])
	copy(b[48:80], h.DataChecksum[:])
	binary.BigEndian.PutUint32(b[80:84], crc32.Checksum(b[:80], castagnoli))
	return b
}

// ParseShardHeader decodes and validates a shard header. It never panics.
func ParseShardHeader(b []byte) (ShardHeader, error) {
	var h ShardHeader
	if len(b) < ShardHeaderSize {
		return h, fmt.Errorf("%w: short header", ErrFormat)
	}
	if string(b[0:4]) != ShardMagic {
		return h, fmt.Errorf("%w: bad magic", ErrFormat)
	}
	if crc32.Checksum(b[:80], castagnoli) != binary.BigEndian.Uint32(b[80:84]) {
		return h, fmt.Errorf("%w: header checksum mismatch", ErrFormat)
	}
	h.Version, h.K, h.M, h.Index = b[4], b[5], b[6], b[7]
	h.SealedSize = binary.BigEndian.Uint64(b[8:16])
	copy(h.ChunkDigest[:], b[16:48])
	copy(h.DataChecksum[:], b[48:80])
	switch {
	case h.Version != ShardVersion1:
		return h, fmt.Errorf("%w: unsupported version %d", ErrFormat, h.Version)
	case h.K < 1 || int(h.K)+int(h.M) > MaxShards:
		return h, fmt.Errorf("%w: invalid k=%d m=%d", ErrFormat, h.K, h.M)
	case int(h.Index) >= int(h.K)+int(h.M):
		return h, fmt.Errorf("%w: index %d out of range", ErrFormat, h.Index)
	case h.SealedSize == 0 || h.SealedSize > MaxSealedSize:
		return h, fmt.Errorf("%w: sealed size %d out of range", ErrFormat, h.SealedSize)
	}
	return h, nil
}

// ShardSize returns the payload size of each shard for a sealed chunk.
func ShardSize(sealedSize, k int) int { return (sealedSize + k - 1) / k }

// VerifyShard checks a shard blob on its own (header, size and checksum),
// without needing the other shards or any key. Used by scrubbing.
func VerifyShard(blob []byte) (ShardHeader, error) {
	h, err := ParseShardHeader(blob)
	if err != nil {
		return h, err
	}
	payload := blob[ShardHeaderSize:]
	if len(payload) != ShardSize(int(h.SealedSize), int(h.K)) { //nolint:gosec // bounded by MaxSealedSize
		return h, fmt.Errorf("%w: payload is %d bytes, want %d", ErrFormat, len(payload), ShardSize(int(h.SealedSize), int(h.K))) //nolint:gosec // bounded
	}
	if sha256.Sum256(payload) != h.DataChecksum {
		return h, ErrCorrupt
	}
	return h, nil
}

// Codec encodes and decodes chunks for one (k, m) profile. It is safe for
// concurrent use.
type Codec struct {
	k, m int
	enc  reedsolomon.Encoder
}

var (
	codecMu    sync.Mutex
	codecCache = map[[2]int]*Codec{}
)

// NewCodec returns a (cached) codec for k data and m parity shards.
func NewCodec(k, m int) (*Codec, error) {
	if k < 1 || m < 0 || k+m > MaxShards {
		return nil, fmt.Errorf("erasure: invalid profile k=%d m=%d (need k>=1, m>=0, k+m<=%d)", k, m, MaxShards)
	}
	codecMu.Lock()
	defer codecMu.Unlock()
	if c, ok := codecCache[[2]int{k, m}]; ok {
		return c, nil
	}
	enc, err := reedsolomon.New(k, m)
	if err != nil {
		return nil, fmt.Errorf("erasure: %w", err)
	}
	c := &Codec{k: k, m: m, enc: enc}
	codecCache[[2]int{k, m}] = c
	return c, nil
}

// K returns the number of data shards.
func (c *Codec) K() int { return c.k }

// M returns the number of parity shards.
func (c *Codec) M() int { return c.m }

// Shard is one encoded shard ready to upload.
type Shard struct {
	Header ShardHeader
	Blob   []byte // header || payload
}

// Encode splits a sealed chunk into k+m shards.
func (c *Codec) Encode(sealed []byte) ([]Shard, error) {
	if len(sealed) == 0 || len(sealed) > MaxSealedSize {
		return nil, fmt.Errorf("erasure: sealed chunk size %d out of range", len(sealed))
	}
	// Split may reuse the input's spare capacity, so give it its own copy.
	parts, err := c.enc.Split(bytes.Clone(sealed))
	if err != nil {
		return nil, fmt.Errorf("erasure: %w", err)
	}
	if err := c.enc.Encode(parts); err != nil {
		return nil, fmt.Errorf("erasure: %w", err)
	}
	digest := sha256.Sum256(sealed)
	out := make([]Shard, len(parts))
	for i, p := range parts {
		h := ShardHeader{
			Version:      ShardVersion1,
			K:            uint8(c.k), //nolint:gosec // k+m <= MaxShards
			M:            uint8(c.m), //nolint:gosec // k+m <= MaxShards
			Index:        uint8(i),   //nolint:gosec // i < MaxShards
			SealedSize:   uint64(len(sealed)),
			ChunkDigest:  digest,
			DataChecksum: sha256.Sum256(p),
		}
		blob := make([]byte, 0, ShardHeaderSize+len(p))
		blob = append(blob, h.Marshal()...)
		blob = append(blob, p...)
		out[i] = Shard{Header: h, Blob: blob}
	}
	return out, nil
}

// DecodeReport says which shards were usable.
type DecodeReport struct {
	Used    []int // indexes of shards used for decoding
	Invalid []int // indexes of shards that were present but invalid
}

// Decode rebuilds the sealed chunk from shard blobs indexed by shard number
// (nil = missing). Invalid shards are ignored. If wantDigest is non-nil only
// shards of that exact seal are accepted. The result is verified against the
// chunk digest.
func (c *Codec) Decode(blobs [][]byte, wantDigest *[32]byte) ([]byte, DecodeReport, error) {
	var rep DecodeReport
	n := c.k + c.m
	if len(blobs) != n {
		return nil, rep, fmt.Errorf("erasure: got %d shard slots, want %d", len(blobs), n)
	}
	type group struct {
		size    uint64
		indexes []int
	}
	groups := map[[32]byte]*group{}
	payloads := make([][]byte, n)
	for i, b := range blobs {
		if b == nil {
			continue
		}
		h, err := VerifyShard(b)
		if err != nil || int(h.K) != c.k || int(h.M) != c.m || int(h.Index) != i ||
			(wantDigest != nil && h.ChunkDigest != *wantDigest) {
			rep.Invalid = append(rep.Invalid, i)
			continue
		}
		g := groups[h.ChunkDigest]
		if g == nil {
			g = &group{size: h.SealedSize}
			groups[h.ChunkDigest] = g
		}
		if g.size != h.SealedSize {
			rep.Invalid = append(rep.Invalid, i)
			continue
		}
		g.indexes = append(g.indexes, i)
		payloads[i] = b[ShardHeaderSize:]
	}

	// Pick the seal with the most shards (normally there is only one).
	var digest [32]byte
	var best *group
	for d, g := range groups {
		if best == nil || len(g.indexes) > len(best.indexes) {
			digest, best = d, g
		}
	}
	if best == nil || len(best.indexes) < c.k {
		return nil, rep, ErrTooFewShards
	}
	shards := make([][]byte, n)
	for _, i := range best.indexes {
		shards[i] = payloads[i]
	}
	for i, p := range payloads {
		if p != nil && shards[i] == nil {
			rep.Invalid = append(rep.Invalid, i) // valid shard of a different seal
		}
	}
	rep.Used = best.indexes
	if err := c.enc.ReconstructData(shards); err != nil {
		return nil, rep, fmt.Errorf("erasure: %w", err)
	}
	var buf bytes.Buffer
	buf.Grow(int(best.size))                                         //nolint:gosec // bounded by MaxSealedSize
	if err := c.enc.Join(&buf, shards, int(best.size)); err != nil { //nolint:gosec // bounded
		return nil, rep, fmt.Errorf("erasure: %w", err)
	}
	out := buf.Bytes()
	if sha256.Sum256(out) != digest {
		return nil, rep, fmt.Errorf("%w: rebuilt chunk does not match its digest", ErrCorrupt)
	}
	return out, rep, nil
}

// Rebuild regenerates the shards at the given indexes (for repair) from any k
// valid shards. It returns full shard blobs.
func (c *Codec) Rebuild(blobs [][]byte, wantDigest *[32]byte, indexes []int) (map[int]Shard, error) {
	sealed, _, err := c.Decode(blobs, wantDigest)
	if err != nil {
		return nil, err
	}
	all, err := c.Encode(sealed)
	if err != nil {
		return nil, err
	}
	out := make(map[int]Shard, len(indexes))
	for _, i := range indexes {
		if i < 0 || i >= len(all) {
			return nil, fmt.Errorf("erasure: shard index %d out of range", i)
		}
		out[i] = all[i]
	}
	return out, nil
}
