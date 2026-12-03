// Package pipeline implements Waha Pool's data path.
//
// Write: file → pack small files → content-defined chunking → keyed hash
// (dedup) → compress (adaptive zstd) → encrypt → erasure-code (k+m) → upload
// each shard to a different failure domain → verify → record in the index.
//
// Read: fetch any k valid shards (data shards first) → verify → decode →
// decrypt → decompress → verify content hash → reassemble.
package pipeline

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	rchunker "github.com/restic/chunker"
	"golang.org/x/sync/errgroup"

	"github.com/3zzozi/waha-pool/internal/chunk"
	"github.com/3zzozi/waha-pool/internal/chunker"
	"github.com/3zzozi/waha-pool/internal/compress"
	"github.com/3zzozi/waha-pool/internal/erasure"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/providers"
)

// Config configures a Pool.
type Config struct {
	// K data and M parity shards per chunk. Every shard goes to a different
	// failure domain, so the pool needs at least K+M domains.
	K, M        int
	Chunking    chunker.Config
	Compression compress.Config
	// Files smaller than PackThreshold are packed together into chunks of
	// about PackTarget bytes.
	PackThreshold int
	PackTarget    int
	// Concurrency is how many chunks are processed and uploaded at once.
	Concurrency int
}

// DefaultConfig returns production settings for a k+m profile.
func DefaultConfig(k, m int) Config {
	return Config{
		K: k, M: m,
		Chunking:      chunker.DefaultConfig(),
		Compression:   compress.DefaultConfig(),
		PackThreshold: 1 << 20,
		PackTarget:    4 << 20,
		Concurrency:   4,
	}
}

func (c Config) validate() error {
	if err := c.Chunking.Validate(); err != nil {
		return err
	}
	switch {
	case c.K < 1 || c.M < 0 || c.K+c.M > erasure.MaxShards:
		return fmt.Errorf("pipeline: invalid profile %d+%d", c.K, c.M)
	case c.PackThreshold < 0:
		return errors.New("pipeline: pack threshold must not be negative")
	case c.PackTarget < c.PackThreshold || c.PackTarget > chunk.MaxPlainSize/2:
		return errors.New("pipeline: pack target must be >= pack threshold and well below the chunk size limit")
	case c.Concurrency < 1:
		return errors.New("pipeline: concurrency must be at least 1")
	}
	return nil
}

// Pool reads and writes data across a set of providers.
type Pool struct {
	cfg       Config
	keys      *keys.Keys
	comp      *compress.Compressor
	pol       rchunker.Pol
	codec     *erasure.Codec
	idx       Index
	providers map[string]providers.Provider
	// domains holds providers grouped by failure domain, sorted for
	// deterministic placement.
	domains [][]providers.Provider
}

// New creates a Pool.
func New(k *keys.Keys, provs []providers.Provider, idx Index, cfg Config) (*Pool, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	comp, err := compress.New(cfg.Compression)
	if err != nil {
		return nil, err
	}
	pol, err := chunker.Polynomial(k.ChunkerSeed())
	if err != nil {
		return nil, err
	}
	codec, err := erasure.NewCodec(cfg.K, cfg.M)
	if err != nil {
		return nil, err
	}
	p := &Pool{cfg: cfg, keys: k, comp: comp, pol: pol, codec: codec, idx: idx, providers: map[string]providers.Provider{}}
	byDomain := map[string][]providers.Provider{}
	for _, pr := range provs {
		if _, dup := p.providers[pr.ID()]; dup {
			return nil, fmt.Errorf("pipeline: duplicate provider id %q", pr.ID())
		}
		p.providers[pr.ID()] = pr
		byDomain[pr.FailureDomain()] = append(byDomain[pr.FailureDomain()], pr)
	}
	names := make([]string, 0, len(byDomain))
	for d := range byDomain {
		names = append(names, d)
	}
	slices.Sort(names)
	for _, d := range names {
		group := byDomain[d]
		slices.SortFunc(group, func(a, b providers.Provider) int { return cmp(a.ID(), b.ID()) })
		p.domains = append(p.domains, group)
	}
	if len(p.domains) < cfg.K+cfg.M {
		return nil, fmt.Errorf("pipeline: profile %d+%d needs %d separate providers (failure domains), only %d configured",
			cfg.K, cfg.M, cfg.K+cfg.M, len(p.domains))
	}
	return p, nil
}

// candidates returns one provider per failure domain, in an order rotated by
// the chunk id so shards spread evenly. The first K+M are the preferred
// placement; the rest are fallbacks if an upload fails. (Phase 2 replaces
// this with capacity-aware placement.)
func (p *Pool) candidates(id keys.ChunkID) []providers.Provider {
	n := len(p.domains)
	start := int(binary.BigEndian.Uint64(id[:8]) % uint64(n)) //nolint:gosec // n > 0
	out := make([]providers.Provider, 0, n)
	for i := range n {
		group := p.domains[(start+i)%n]
		out = append(out, group[int(binary.BigEndian.Uint32(id[8:12])%uint32(len(group)))]) //nolint:gosec // small
	}
	return out
}

// storeChunk seals, encodes and uploads one chunk, returning its ref. Shards
// are verified with Stat before the ref is returned; on failure, uploaded
// shards are deleted on a best-effort basis (Phase 2 adds garbage collection
// for anything left behind).
func (p *Pool) storeChunk(ctx context.Context, id keys.ChunkID, data []byte, hint string, packed bool) (ChunkRef, *chunk.Sealed, error) {
	sealed, err := chunk.Seal(p.keys, p.comp, id, data, chunk.SealOptions{NameHint: hint, Packed: packed})
	if err != nil {
		return ChunkRef{}, nil, err
	}
	shards, err := p.codec.Encode(sealed.Blob)
	if err != nil {
		return ChunkRef{}, nil, err
	}
	ref := ChunkRef{
		ID:         id,
		PlainSize:  int64(len(data)),
		SealedSize: int64(len(sealed.Blob)),
		Digest:     shards[0].Header.ChunkDigest,
		K:          p.cfg.K,
		M:          p.cfg.M,
		Compressed: sealed.Header.Compression != chunk.CompressionNone,
		Packed:     packed,
		Shards:     make([]ShardRef, len(shards)),
	}

	cands := p.candidates(id)
	n := len(shards)
	var mu sync.Mutex
	spare := cands[n:]
	nextSpare := func() providers.Provider {
		mu.Lock()
		defer mu.Unlock()
		if len(spare) == 0 {
			return nil
		}
		s := spare[0]
		spare = spare[1:]
		return s
	}

	g, gctx := errgroup.WithContext(ctx)
	for i, sh := range shards {
		target := cands[i]
		g.Go(func() error {
			name := p.keys.ShardName(id, i)
			for {
				err := putVerified(gctx, target, name, sh.Blob)
				if err == nil {
					mu.Lock()
					ref.Shards[i] = ShardRef{
						Index: i, Provider: target.ID(), Name: name,
						Size: int64(len(sh.Blob)), Checksum: sh.Header.DataChecksum,
					}
					mu.Unlock()
					return nil
				}
				if gctx.Err() != nil {
					return gctx.Err()
				}
				next := nextSpare()
				if next == nil {
					return fmt.Errorf("pipeline: uploading shard %d of chunk %s to %s: %w (no other provider left)", i, id, target.ID(), err)
				}
				target = next
			}
		})
	}
	if err := g.Wait(); err != nil {
		p.cleanup(ref)
		return ChunkRef{}, nil, err
	}
	return ref, sealed, nil
}

func putVerified(ctx context.Context, pr providers.Provider, name string, blob []byte) error {
	if err := pr.Put(ctx, name, bytes.NewReader(blob), int64(len(blob))); err != nil {
		return err
	}
	info, err := pr.Stat(ctx, name)
	if err != nil {
		return fmt.Errorf("verifying upload: %w", err)
	}
	if info.Size != int64(len(blob)) {
		return fmt.Errorf("verifying upload: stored %d bytes, sent %d", info.Size, len(blob))
	}
	return nil
}

func (p *Pool) cleanup(ref ChunkRef) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for _, s := range ref.Shards {
		if pr, ok := p.providers[s.Provider]; ok && s.Name != "" {
			_ = pr.Delete(ctx, s.Name)
		}
	}
}

// ReadChunk fetches and decodes one chunk. Data shards are fetched first;
// parity shards are fetched only if needed. The report lists damaged shards.
func (p *Pool) ReadChunk(ctx context.Context, id keys.ChunkID) ([]byte, ReadReport, error) {
	var rep ReadReport
	ref, ok, err := p.idx.Chunk(id)
	if err != nil {
		return nil, rep, err
	}
	if !ok {
		return nil, rep, fmt.Errorf("pipeline: chunk %s is not in the index", id)
	}
	codec, err := erasure.NewCodec(ref.K, ref.M)
	if err != nil {
		return nil, rep, err
	}
	n := ref.K + ref.M
	if len(ref.Shards) != n {
		return nil, rep, fmt.Errorf("pipeline: chunk %s has %d shard refs, want %d", id, len(ref.Shards), n)
	}
	blobs := make([][]byte, n)
	var mu sync.Mutex
	fetch := func(indexes []int) int {
		var wg sync.WaitGroup
		for _, i := range indexes {
			wg.Add(1)
			go func() {
				defer wg.Done()
				b, status := p.fetchShard(ctx, ref.Shards[i])
				mu.Lock()
				defer mu.Unlock()
				switch status {
				case shardOK:
					blobs[i] = b
				case shardMissing:
					rep.Missing = append(rep.Missing, i)
				case shardCorrupt:
					rep.Corrupt = append(rep.Corrupt, i)
				}
			}()
		}
		wg.Wait()
		valid := 0
		for _, b := range blobs {
			if b != nil {
				valid++
			}
		}
		return valid
	}

	all := make([]int, n)
	for i := range all {
		all[i] = i
	}
	if fetch(all[:ref.K]) < ref.K && ctx.Err() == nil {
		fetch(all[ref.K:])
	}
	if err := ctx.Err(); err != nil {
		return nil, rep, err
	}
	sealed, dec, err := codec.Decode(blobs, &ref.Digest)
	for _, i := range dec.Invalid {
		if !slices.Contains(rep.Corrupt, i) {
			rep.Corrupt = append(rep.Corrupt, i)
		}
	}
	slices.Sort(rep.Missing)
	slices.Sort(rep.Corrupt)
	if err != nil {
		return nil, rep, fmt.Errorf("pipeline: chunk %s: %w (missing shards %v, corrupt %v)", id, err, rep.Missing, rep.Corrupt)
	}
	plain, _, err := chunk.Open(p.keys, p.comp, sealed, &id)
	if err != nil {
		return nil, rep, fmt.Errorf("pipeline: chunk %s: %w", id, err)
	}
	return plain, rep, nil
}

type shardStatus int

const (
	shardOK shardStatus = iota
	shardMissing
	shardCorrupt
)

func (p *Pool) fetchShard(ctx context.Context, s ShardRef) ([]byte, shardStatus) {
	pr, ok := p.providers[s.Provider]
	if !ok {
		return nil, shardMissing
	}
	b, err := providers.ReadAll(ctx, pr, s.Name)
	if err != nil {
		return nil, shardMissing
	}
	h, err := erasure.VerifyShard(b)
	if err != nil || h.DataChecksum != s.Checksum || int(h.Index) != s.Index {
		return nil, shardCorrupt
	}
	return b, shardOK
}

// ReadFile writes a file's content to w. Every chunk is verified.
func (p *Pool) ReadFile(ctx context.Context, f *File, w io.Writer) (ReadReport, error) {
	var total ReadReport
	var cachedID keys.ChunkID
	var cached []byte
	var written int64
	for _, e := range f.Extents {
		if cached == nil || e.Chunk != cachedID {
			data, rep, err := p.ReadChunk(ctx, e.Chunk)
			total.Missing = append(total.Missing, rep.Missing...)
			total.Corrupt = append(total.Corrupt, rep.Corrupt...)
			if err != nil {
				return total, fmt.Errorf("reading %s: %w", f.Name, err)
			}
			cachedID, cached = e.Chunk, data
		}
		if e.Offset < 0 || e.Length < 0 || e.Offset+e.Length > int64(len(cached)) {
			return total, fmt.Errorf("reading %s: extent out of range", f.Name)
		}
		if _, err := w.Write(cached[e.Offset : e.Offset+e.Length]); err != nil {
			return total, err
		}
		written += e.Length
	}
	if written != f.Size {
		return total, fmt.Errorf("reading %s: got %d bytes, want %d", f.Name, written, f.Size)
	}
	return total, nil
}

func cmp(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
