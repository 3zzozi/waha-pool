package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/3zzozi/waha-pool/internal/erasure"
	"github.com/3zzozi/waha-pool/internal/placement"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/resilient"
)

// AddProvider connects a new provider to an open pool: it is recorded,
// receives the pool's control objects and takes part in placement from now
// on. Run Rebalance to move existing data onto it.
func (e *Engine) AddProvider(ctx context.Context, p providers.Provider) error {
	if _, exists := e.provider(p.ID()); exists {
		return fmt.Errorf("provider %q is already connected", p.ID())
	}
	if _, err := e.store.EnsureProvider(p.ID(), p.Kind(), p.FailureDomain()); err != nil {
		return err
	}
	t := &tracked{Provider: resilient.Wrap(p, e.opts.Retry), e: e}
	e.mu.Lock()
	e.provs[p.ID()] = t
	e.dirty = true
	e.mu.Unlock()
	if err := e.writeControlObjects(ctx, t); err != nil {
		return fmt.Errorf("writing pool metadata to %s: %w", p.ID(), err)
	}
	if err := e.RefreshQuotas(ctx); err != nil {
		return err
	}
	_, err := e.Snapshot(ctx)
	return err
}

// RebalanceOptions tune Rebalance.
type RebalanceOptions struct {
	// MaxMoves bounds the work done in one call (0 = 1000).
	MaxMoves int
	// Threshold is the fill-ratio gap (0–1) between the fullest and emptiest
	// provider below which nothing is moved. 0 means the default (0.05); a
	// negative value balances as evenly as shard sizes allow.
	Threshold float64
}

type load struct {
	id       string
	domain   string
	stored   int64
	capacity int64 // stored + placeable
}

func (l load) ratio() float64 {
	if l.capacity <= 0 {
		return 1
	}
	return float64(l.stored) / float64(l.capacity)
}

// Rebalance moves shards from the fullest providers (relative to their size)
// to the emptiest, keeping every chunk's shards in distinct failure domains.
// Shards are copied as-is and verified, then the old copy is queued for
// deletion. It returns the number of shards moved.
func (e *Engine) Rebalance(ctx context.Context, opt RebalanceOptions) (int, error) {
	if opt.MaxMoves <= 0 {
		opt.MaxMoves = 1000
	}
	if opt.Threshold < 0 {
		opt.Threshold = 0
	} else if opt.Threshold == 0 {
		opt.Threshold = 0.05
	}
	pool, err := e.currentPool()
	if err != nil {
		return 0, err
	}
	st, err := e.store.Stats()
	if err != nil {
		return 0, err
	}
	recs, err := e.store.Providers()
	if err != nil {
		return 0, err
	}
	loads := map[string]*load{}
	for _, r := range recs {
		if _, ok := e.provider(r.ID); !ok || !e.writable(r.ID, r) {
			continue
		}
		placeable := placement.Placeable(providers.Quota{Used: r.QuotaUsed, Total: r.QuotaTotal, Unlimited: r.QuotaUnlimited})
		loads[r.ID] = &load{id: r.ID, domain: r.Domain, stored: st.ByProvider[r.ID], capacity: st.ByProvider[r.ID] + placeable}
	}
	moved := 0
	for moved < opt.MaxMoves && ctx.Err() == nil {
		var src, dst *load
		for _, l := range loads {
			if l.stored > 0 && (src == nil || l.ratio() > src.ratio()) {
				src = l
			}
			if dst == nil || l.ratio() < dst.ratio() {
				dst = l
			}
		}
		if src == nil || dst == nil || src == dst || src.ratio()-dst.ratio() <= opt.Threshold {
			break
		}
		ok, err := e.moveOneShard(ctx, pool, src, dst)
		if err != nil {
			return moved, err
		}
		if !ok {
			// Nothing on src can go to dst; stop considering this pair.
			delete(loads, dst.id)
			continue
		}
		moved++
	}
	return moved, ctx.Err()
}

// moveOneShard moves one shard from src to dst if a movable one exists and
// the move doesn't overshoot (dst must stay no fuller than src).
func (e *Engine) moveOneShard(ctx context.Context, pool interface {
	PutShard(context.Context, providers.Provider, string, []byte) error
}, src, dst *load) (bool, error) {
	locs, err := e.store.ShardsOnProvider(src.id)
	if err != nil {
		return false, err
	}
	srcP, ok1 := e.provider(src.id)
	dstP, ok2 := e.provider(dst.id)
	if !ok1 || !ok2 {
		return false, errors.New("provider disappeared during rebalance")
	}
	for _, loc := range locs {
		ref, ok, err := e.store.Chunk(loc.Chunk)
		if err != nil {
			return false, err
		}
		if !ok {
			continue
		}
		sh := ref.Shards[loc.Index]
		size := sh.Size
		if float64(dst.stored+size)/float64(max(dst.capacity, 1)) > float64(src.stored-size)/float64(max(src.capacity, 1)) {
			continue // would overshoot
		}
		conflict := false
		for i, other := range ref.Shards {
			if i != loc.Index && e.domainOf(other.Provider) == dst.domain {
				conflict = true
				break
			}
		}
		if conflict {
			continue
		}
		blob, err := providers.ReadAll(ctx, srcP, sh.Name)
		if err != nil {
			continue // unreadable here; repair will deal with it
		}
		h, err := erasure.VerifyShard(blob)
		if err != nil || h.DataChecksum != sh.Checksum {
			_ = e.store.EnqueueRepair(ref.ID, loc.Index, "corrupt")
			continue
		}
		if err := pool.PutShard(ctx, dstP, sh.Name, blob); err != nil {
			return false, nil //nolint:nilerr // destination failed; stop moving to it
		}
		moved := sh
		moved.Provider = dst.id
		if err := e.store.MoveShard(ref.ID, loc.Index, moved); err != nil {
			return false, err
		}
		src.stored -= size
		dst.stored += size
		return true, nil
	}
	return false, nil
}

// ReplaceProvider swaps in a freshly built adapter for an existing provider
// (after the user reconnects it with new credentials). Its data stays.
func (e *Engine) ReplaceProvider(p providers.Provider) error {
	if _, ok := e.provider(p.ID()); !ok {
		return fmt.Errorf("unknown provider %q", p.ID())
	}
	t := &tracked{Provider: resilient.Wrap(p, e.opts.Retry), e: e}
	e.mu.Lock()
	e.provs[p.ID()] = t
	e.dirty = true
	e.mu.Unlock()
	e.hmu.Lock()
	e.authFailed[p.ID()] = false
	e.hmu.Unlock()
	return nil
}
