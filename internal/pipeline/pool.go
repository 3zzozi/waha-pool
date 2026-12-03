// Package pipeline implements Waha Pool's data path.
//
// Write: file → pack small files → content-defined chunking → keyed hash
// (dedup) → compress (adaptive zstd) → encrypt → erasure-code (k+m) → upload
// each shard to a different failure domain → verify → record in the index.
//
// Read: fetch any k valid shards (data shards on the healthiest providers
// first) → verify → decode → decrypt → decompress → verify content hash →
// reassemble.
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
	// K data and M parity shards per new chunk. Every shard goes to a
	// different failure domain, so the pool needs at least K+M domains.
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

// Placer chooses providers for the shards of a new chunk.
type Placer interface {
	// Candidates returns writable providers, one per failure domain, best
	// first. The first n are used; the rest are fallbacks if an upload fails.
	Candidates(id keys.ChunkID, n int, shardSize int64) []providers.Provider
	// UploadFailed reports a failed upload so the placer can avoid the
	// provider.
	UploadFailed(providerID string, err error)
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
	domains   [][]providers.Provider

	placer   Placer
	readRank func(providerID string) int
	onDamage func(id keys.ChunkID, rep ReadReport)
}

// New creates a Pool. provs should include every provider that may hold
// shards (also read-only or failing ones, which reads can still use).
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
	p.placer = rotation{p}
	return p, nil
}

// SetPlacer replaces the default (hash-rotation) placement.
func (p *Pool) SetPlacer(pl Placer) { p.placer = pl }

// SetReadRank sets the read preference: lower ranks are fetched first and a
// negative rank means "don't try this provider" (e.g. dead).
func (p *Pool) SetReadRank(fn func(providerID string) int) { p.readRank = fn }

// SetDamageHandler registers a callback for chunks read with missing or
// corrupt shards (used to queue repairs).
func (p *Pool) SetDamageHandler(fn func(id keys.ChunkID, rep ReadReport)) { p.onDamage = fn }

// Config returns the pool's configuration.
func (p *Pool) Config() Config { return p.cfg }

// Keys returns the pool's keys.
func (p *Pool) Keys() *keys.Keys { return p.keys }

// Provider returns a provider by id.
func (p *Pool) Provider(id string) (providers.Provider, bool) {
	pr, ok := p.providers[id]
	return pr, ok
}

func (p *Pool) rank(id string) int {
	if _, ok := p.providers[id]; !ok {
		return -1
	}
	if p.readRank == nil {
		return 0
	}
	return p.readRank(id)
}

// rotation is the default placer: one provider per domain, rotated by the
// chunk id so shards spread evenly.
type rotation struct{ p *Pool }

func (r rotation) Candidates(id keys.ChunkID, _ int, _ int64) []providers.Provider {
	n := len(r.p.domains)
	start := int(binary.BigEndian.Uint64(id[:8]) % uint64(n)) //nolint:gosec // n > 0
	out := make([]providers.Provider, 0, n)
	for i := range n {
		group := r.p.domains[(start+i)%n]
		out = append(out, group[int(binary.BigEndian.Uint32(id[8:12])%uint32(len(group)))]) //nolint:gosec // small
	}
	return out
}

func (rotation) UploadFailed(string, error) {}

// ShardName returns the object name of a shard. Generation 0 is the layout a
// chunk is first written with; re-encoded layouts use new generations so
// their names never collide with the shards they replace.
func ShardName(k *keys.Keys, id keys.ChunkID, gen, index int) string {
	return k.ShardName(id, gen<<8|index)
}

// storeChunk seals, encodes and uploads one chunk, returning its ref. Shards
// are verified with Stat before the ref is returned; on failure, uploaded
// shards are deleted on a best-effort basis (garbage collection removes
// anything left behind).
func (p *Pool) storeChunk(ctx context.Context, id keys.ChunkID, data []byte, hint string, packed bool) (ChunkRef, *chunk.Sealed, error) {
	sealed, err := chunk.Seal(p.keys, p.comp, id, data, chunk.SealOptions{NameHint: hint, Packed: packed})
	if err != nil {
		return ChunkRef{}, nil, err
	}
	ref, err := p.UploadLayout(ctx, id, sealed.Blob, p.codec, 0, nil)
	if err != nil {
		return ChunkRef{}, nil, err
	}
	ref.PlainSize = int64(len(data))
	ref.Compressed = sealed.Header.Compression != chunk.CompressionNone
	ref.Packed = packed
	return ref, sealed, nil
}

// UploadLayout erasure-codes a sealed chunk with codec and uploads every
// shard to a different failure domain. excludeDomains are never used (repair
// passes the domains that must stay free). The returned ref has no
// PlainSize/Compressed/Packed; callers fill them in.
func (p *Pool) UploadLayout(ctx context.Context, id keys.ChunkID, sealed []byte, codec *erasure.Codec, gen int, excludeDomains map[string]bool) (ChunkRef, error) {
	shards, err := codec.Encode(sealed)
	if err != nil {
		return ChunkRef{}, err
	}
	ref := ChunkRef{
		ID:         id,
		SealedSize: int64(len(sealed)),
		Digest:     shards[0].Header.ChunkDigest,
		K:          codec.K(),
		M:          codec.M(),
		Gen:        gen,
		Shards:     make([]ShardRef, len(shards)),
	}
	n := len(shards)
	var cands []providers.Provider
	for _, c := range p.placer.Candidates(id, n, int64(len(shards[0].Blob))) {
		if !excludeDomains[c.FailureDomain()] {
			cands = append(cands, c)
		}
	}
	if len(cands) < n {
		return ChunkRef{}, fmt.Errorf("%w: chunk needs %d providers with free space in separate failure domains, only %d available",
			ErrNoPlacement, n, len(cands))
	}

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
			name := ShardName(p.keys, id, gen, i)
			sameTarget := 0
			for {
				err := p.PutShard(gctx, target, name, sh.Blob)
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
				p.placer.UploadFailed(target.ID(), err)
				if next := nextSpare(); next != nil {
					target, sameTarget = next, 0
					continue
				}
				// No spare domain: retry the same provider a few times for
				// transient problems (e.g. an object not yet visible after
				// upload on an eventually consistent service).
				sameTarget++
				if sameTarget >= maxSameTargetAttempts || permanentUploadError(err) {
					return fmt.Errorf("%w: uploading shard %d of chunk %s to %s: %w (no other provider left)", ErrNoPlacement, i, id, target.ID(), err)
				}
			}
		})
	}
	if err := g.Wait(); err != nil {
		p.cleanup(ref)
		return ChunkRef{}, err
	}
	return ref, nil
}

// ErrNoPlacement means a chunk could not be placed on enough failure domains.
var ErrNoPlacement = errors.New("pipeline: not enough writable providers")

const maxSameTargetAttempts = 3

func permanentUploadError(err error) bool {
	return errors.Is(err, providers.ErrQuotaExceeded) || errors.Is(err, providers.ErrReadOnly) ||
		errors.Is(err, providers.ErrUnauthorized) || errors.Is(err, providers.ErrTooLarge) ||
		errors.Is(err, providers.ErrInvalidName)
}

// PutShard uploads a shard blob and verifies it was stored completely.
func (p *Pool) PutShard(ctx context.Context, pr providers.Provider, name string, blob []byte) error {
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

// FetchShards downloads and verifies shards of a chunk. If all is false it
// stops once k valid shards are in hand (data shards on the best-ranked
// providers first). blobs[i] is nil for shards that were not fetched or are
// invalid; the report says why.
func (p *Pool) FetchShards(ctx context.Context, ref ChunkRef, all bool) ([][]byte, ReadReport) {
	var rep ReadReport
	n := len(ref.Shards)
	blobs := make([][]byte, n)

	// Order: by provider rank, data shards before parity, then index.
	order := make([]int, 0, n)
	for i := range n {
		if p.rank(ref.Shards[i].Provider) < 0 {
			rep.Unreachable = append(rep.Unreachable, i)
			continue
		}
		order = append(order, i)
	}
	slices.SortStableFunc(order, func(a, b int) int {
		ra, rb := p.rank(ref.Shards[a].Provider), p.rank(ref.Shards[b].Provider)
		if ra != rb {
			return ra - rb
		}
		da, db := b2i(a >= ref.K), b2i(b >= ref.K)
		return da - db
	})

	var mu sync.Mutex
	valid := 0
	fetch := func(indexes []int) {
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
					valid++
				case shardMissing:
					rep.Missing = append(rep.Missing, i)
				case shardCorrupt:
					rep.Corrupt = append(rep.Corrupt, i)
				case shardUnreachable:
					rep.Unreachable = append(rep.Unreachable, i)
				}
			}()
		}
		wg.Wait()
	}
	if all {
		fetch(order)
	} else {
		// Fetch k, then top up one round at a time with exactly as many as
		// are still needed.
		next := 0
		for valid < ref.K && next < len(order) && ctx.Err() == nil {
			want := min(ref.K-valid, len(order)-next)
			fetch(order[next : next+want])
			next += want
		}
	}
	slices.Sort(rep.Missing)
	slices.Sort(rep.Corrupt)
	slices.Sort(rep.Unreachable)
	return blobs, rep
}

// ReadChunk fetches and decodes one chunk.
func (p *Pool) ReadChunk(ctx context.Context, id keys.ChunkID) ([]byte, ReadReport, error) {
	ref, ok, err := p.idx.Chunk(id)
	if err != nil {
		return nil, ReadReport{}, err
	}
	if !ok {
		return nil, ReadReport{}, fmt.Errorf("pipeline: chunk %s is not in the index", id)
	}
	return p.readRef(ctx, ref, false)
}

// VerifyChunk downloads every shard of a chunk and checks it fully (scrub).
func (p *Pool) VerifyChunk(ctx context.Context, ref ChunkRef) (ReadReport, error) {
	_, rep, err := p.readRef(ctx, ref, true)
	return rep, err
}

func (p *Pool) readRef(ctx context.Context, ref ChunkRef, all bool) ([]byte, ReadReport, error) {
	codec, err := erasure.NewCodec(ref.K, ref.M)
	if err != nil {
		return nil, ReadReport{}, err
	}
	if len(ref.Shards) != ref.K+ref.M {
		return nil, ReadReport{}, fmt.Errorf("pipeline: chunk %s has %d shard refs, want %d", ref.ID, len(ref.Shards), ref.K+ref.M)
	}
	blobs, rep := p.FetchShards(ctx, ref, all)
	if err := ctx.Err(); err != nil {
		return nil, rep, err
	}
	sealed, dec, err := codec.Decode(blobs, &ref.Digest)
	for _, i := range dec.Invalid {
		if !slices.Contains(rep.Corrupt, i) {
			rep.Corrupt = append(rep.Corrupt, i)
		}
	}
	slices.Sort(rep.Corrupt)
	if rep.Damaged() && p.onDamage != nil {
		p.onDamage(ref.ID, rep)
	}
	if err != nil {
		return nil, rep, fmt.Errorf("pipeline: chunk %s: %w (missing shards %v, corrupt %v, unreachable %v)",
			ref.ID, err, rep.Missing, rep.Corrupt, rep.Unreachable)
	}
	plain, _, err := chunk.Open(p.keys, p.comp, sealed, &ref.ID)
	if err != nil {
		return nil, rep, fmt.Errorf("pipeline: chunk %s: %w", ref.ID, err)
	}
	return plain, rep, nil
}

// DecodeSealed rebuilds the sealed chunk from fetched shards (for repair).
func DecodeSealed(ref ChunkRef, blobs [][]byte) ([]byte, error) {
	codec, err := erasure.NewCodec(ref.K, ref.M)
	if err != nil {
		return nil, err
	}
	sealed, _, err := codec.Decode(blobs, &ref.Digest)
	return sealed, err
}

type shardStatus int

const (
	shardOK shardStatus = iota
	shardMissing
	shardCorrupt
	shardUnreachable
)

func (p *Pool) fetchShard(ctx context.Context, s ShardRef) ([]byte, shardStatus) {
	pr, ok := p.providers[s.Provider]
	if !ok {
		return nil, shardUnreachable
	}
	b, err := providers.ReadAll(ctx, pr, s.Name)
	if errors.Is(err, providers.ErrNotFound) {
		return nil, shardMissing
	}
	if err != nil {
		return nil, shardUnreachable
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
			total.Unreachable = append(total.Unreachable, rep.Unreachable...)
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

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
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
