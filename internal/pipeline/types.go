package pipeline

import (
	"sync"

	"github.com/3zzozi/waha-pool/internal/keys"
)

// ShardRef records where one shard of a chunk lives.
type ShardRef struct {
	Index    int
	Provider string // provider instance id
	Name     string
	Size     int64    // bytes stored (shard header + payload)
	Checksum [32]byte // SHA-256 of the shard payload (matches the shard header)
}

// ChunkRef records a stored chunk. Shards[i] is shard index i.
type ChunkRef struct {
	ID         keys.ChunkID
	PlainSize  int64
	SealedSize int64
	Digest     [32]byte // SHA-256 of the sealed chunk
	K, M       int
	Gen        int // layout generation; bumped when a chunk is re-encoded
	Compressed bool
	Packed     bool
	Shards     []ShardRef
}

// Extent is a byte range of a chunk. Large files are a list of whole chunks;
// a small file is one extent inside a pack.
type Extent struct {
	Chunk  keys.ChunkID
	Offset int64
	Length int64
}

// File is the result of writing one file: enough to read it back.
type File struct {
	Name    string
	Size    int64
	Extents []Extent
}

// Index looks up and records chunks and packed small files. Phase 1 uses
// MemIndex; Phase 2 backs it with SQLite.
type Index interface {
	Chunk(id keys.ChunkID) (ChunkRef, bool, error)
	AddChunk(ref ChunkRef) error
	SmallFile(id keys.ChunkID) (Extent, bool, error)
	AddSmallFile(id keys.ChunkID, ext Extent) error
}

// MemIndex is an in-memory Index.
type MemIndex struct {
	mu     sync.RWMutex
	chunks map[keys.ChunkID]ChunkRef
	small  map[keys.ChunkID]Extent
}

// NewMemIndex returns an empty in-memory index.
func NewMemIndex() *MemIndex {
	return &MemIndex{chunks: map[keys.ChunkID]ChunkRef{}, small: map[keys.ChunkID]Extent{}}
}

func (m *MemIndex) Chunk(id keys.ChunkID) (ChunkRef, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	r, ok := m.chunks[id]
	return r, ok, nil
}

func (m *MemIndex) AddChunk(ref ChunkRef) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chunks[ref.ID] = ref
	return nil
}

func (m *MemIndex) SmallFile(id keys.ChunkID) (Extent, bool, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	e, ok := m.small[id]
	return e, ok, nil
}

func (m *MemIndex) AddSmallFile(id keys.ChunkID, ext Extent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.small[id] = ext
	return nil
}

// Chunks returns all chunk refs (for tests and stats).
func (m *MemIndex) Chunks() []ChunkRef {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]ChunkRef, 0, len(m.chunks))
	for _, r := range m.chunks {
		out = append(out, r)
	}
	return out
}

// Stats summarizes a Writer's work.
type Stats struct {
	Files             int
	SmallFiles        int
	BytesIn           int64 // logical bytes added
	ChunksNew         int
	ChunksDeduped     int
	SmallFilesDeduped int
	BytesNew          int64 // plaintext bytes of newly stored chunks
	BytesSealed       int64 // after compression and encryption
	BytesUploaded     int64 // all shards incl. parity and headers
	ChunksRaw         int   // stored uncompressed (incompressible)
}

// ReadReport lists shards that could not be used during a read.
type ReadReport struct {
	Missing     []int // the provider says the shard does not exist
	Corrupt     []int // fetched but failed verification
	Unreachable []int // the provider could not be reached (or is marked dead)
}

// Damaged reports whether any shard is known to need repair. Unreachable
// shards are not counted: the provider may come back, and provider-level
// health decides when to rebuild them.
func (r ReadReport) Damaged() bool { return len(r.Missing)+len(r.Corrupt) > 0 }
