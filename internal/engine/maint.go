package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"time"

	"github.com/3zzozi/waha-pool/internal/erasure"
	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/pipeline"
	"github.com/3zzozi/waha-pool/internal/placement"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/snapshot"
	"github.com/3zzozi/waha-pool/internal/store"
)

// RefreshQuotas reads every reachable provider's quota and updates
// read-only state.
func (e *Engine) RefreshQuotas(ctx context.Context) error {
	for _, t := range e.providerList() {
		if !e.state(t.ID()).Readable() {
			continue
		}
		q, err := t.Quota(ctx)
		if err != nil {
			continue // observed by the health tracker
		}
		if err := e.store.SetQuota(t.ID(), q.Used, q.Total, q.Unlimited); err != nil {
			return err
		}
		e.hmu.Lock()
		old := e.status[t.ID()]
		ns, changed := health.QuotaRefreshed(old, placement.Placeable(q))
		e.status[t.ID()] = ns
		e.hmu.Unlock()
		if changed {
			e.persistHealth(t.ID(), ns)
			e.stateChanged(t.ID(), old.State, ns)
		}
	}
	e.markDirty()
	return nil
}

// CheckHealth runs a light check on every provider (also dead ones, so a
// provider that comes back is noticed) and refreshes quotas.
func (e *Engine) CheckHealth(ctx context.Context) map[string]health.State {
	out := map[string]health.State{}
	for _, t := range e.providerList() {
		_ = t.HealthCheck(ctx)
		out[t.ID()] = e.state(t.ID())
	}
	_ = e.RefreshQuotas(ctx)
	return out
}

// RepairResult summarizes a repair run.
type RepairResult struct {
	Repaired      int // shards rebuilt in place or on another provider
	Reencoded     int // chunks re-encoded to a new layout
	Failed        int // shards that will be retried later
	Unrecoverable int // chunks with fewer than k readable shards right now
}

// Repair works through the repair queue: missing or corrupt shards are
// rebuilt from parity, and shards on dead, removed or draining providers are
// moved elsewhere. Chunks that no longer fit their layout (too few failure
// domains left) are re-encoded with the current layout.
func (e *Engine) Repair(ctx context.Context) (RepairResult, error) {
	var res RepairResult
	pool, err := e.currentPool()
	if err != nil {
		return res, err
	}
	for ctx.Err() == nil {
		items, err := e.store.DueRepairs(512)
		if err != nil {
			return res, err
		}
		if len(items) == 0 {
			break
		}
		groups := map[keys.ChunkID][]store.RepairItem{}
		var order []keys.ChunkID
		for _, it := range items {
			if _, ok := groups[it.Chunk]; !ok {
				order = append(order, it.Chunk)
			}
			groups[it.Chunk] = append(groups[it.Chunk], it)
		}
		for _, id := range order {
			if ctx.Err() != nil {
				break
			}
			e.repairChunk(ctx, pool, id, groups[id], &res)
		}
	}
	return res, ctx.Err()
}

func (e *Engine) retryAt(attempts int) time.Time {
	d := time.Minute << min(attempts, 10)
	return e.opts.Clock().Add(min(d, 24*time.Hour))
}

func (e *Engine) failRepair(items []store.RepairItem, cause error, res *RepairResult) {
	for _, it := range items {
		_ = e.store.RepairFailed(it.Chunk, it.Index, cause, e.retryAt(it.Attempts))
		res.Failed++
	}
}

// domainOf returns a provider's failure domain, also for providers that are
// recorded in the pool but not configured on this machine.
func (e *Engine) domainOf(id string) string {
	if t, ok := e.provider(id); ok {
		return t.FailureDomain()
	}
	if rec, ok, _ := e.store.Provider(id); ok {
		return rec.Domain
	}
	return "unknown:" + id
}

// canHold reports whether a provider can take a repaired shard.
func (e *Engine) canHold(id string) bool {
	if _, ok := e.provider(id); !ok {
		return false
	}
	rec, ok, err := e.store.Provider(id)
	return ok && err == nil && e.writable(id, rec)
}

func (e *Engine) repairChunk(ctx context.Context, pool *pipeline.Pool, id keys.ChunkID, items []store.RepairItem, res *RepairResult) {
	ref, ok, err := e.store.Chunk(id)
	if err != nil {
		e.failRepair(items, err, res)
		return
	}
	if !ok {
		for _, it := range items {
			_ = e.store.RepairDone(it.Chunk, it.Index) // chunk was deleted meanwhile
		}
		return
	}
	blobs, rep := pool.FetchShards(ctx, ref, true)
	bad := map[int]bool{}
	for _, it := range items {
		bad[it.Index] = true
	}
	for _, i := range slices.Concat(rep.Missing, rep.Corrupt) {
		bad[i] = true
	}
	for _, i := range rep.Unreachable {
		// Shards on dead or unconfigured providers are rebuilt; shards on a
		// provider that is merely unreachable right now are left alone.
		if p := ref.Shards[i].Provider; e.state(p) == health.Dead || !e.known(p) {
			bad[i] = true
		}
	}
	for i, sh := range ref.Shards {
		if rec, ok, _ := e.store.Provider(sh.Provider); ok && rec.Draining {
			bad[i] = true
		}
	}
	sealed, err := pipeline.DecodeSealed(ref, blobs)
	if err != nil {
		_ = e.store.AddHealthEvent("", "chunk-at-risk", false,
			fmt.Sprintf("chunk %s has fewer than %d readable shards right now; will retry", id, ref.K))
		e.failRepair(items, err, res)
		res.Unrecoverable++
		return
	}
	if len(bad) == 0 {
		for _, it := range items {
			_ = e.store.RepairDone(it.Chunk, it.Index) // healthy after all
		}
		return
	}

	// Try to rebuild just the bad shards, each in a free failure domain.
	used := map[string]bool{}
	for i, sh := range ref.Shards {
		if !bad[i] {
			used[e.domainOf(sh.Provider)] = true
		}
	}
	codec, err := erasure.NewCodec(ref.K, ref.M)
	if err != nil {
		e.failRepair(items, err, res)
		return
	}
	shards, err := codec.Encode(sealed)
	if err != nil {
		e.failRepair(items, err, res)
		return
	}
	idxs := make([]int, 0, len(bad))
	for i := range bad {
		idxs = append(idxs, i)
	}
	slices.Sort(idxs)
	targets := map[int]providers.Provider{}
	e.mu.RLock()
	greedy := e.greedy
	e.mu.RUnlock()
	for _, i := range idxs {
		cur := ref.Shards[i].Provider
		if t, ok := e.provider(cur); ok && e.canHold(cur) && !used[t.FailureDomain()] {
			targets[i] = t
		} else if c := greedy.CandidatesExcluding(id, 1, int64(len(shards[i].Blob)), used); len(c) > 0 {
			targets[i] = c[0]
		} else {
			break
		}
		used[targets[i].FailureDomain()] = true
	}

	if len(targets) == len(idxs) {
		for _, i := range idxs {
			t := targets[i]
			if err := pool.PutShard(ctx, t, ref.Shards[i].Name, shards[i].Blob); err != nil {
				_ = e.store.RepairFailed(id, i, err, e.retryAt(0))
				res.Failed++
				continue
			}
			sh := ref.Shards[i]
			sh.Provider, sh.Size, sh.Checksum = t.ID(), int64(len(shards[i].Blob)), shards[i].Header.DataChecksum
			if err := e.store.MoveShard(id, i, sh); err != nil {
				res.Failed++
				continue
			}
			_ = e.store.RepairDone(id, i)
			res.Repaired++
		}
		return
	}

	// Not enough free failure domains for the old layout: re-encode the
	// chunk with the current layout under a new shard-name generation.
	newCodec, err := erasure.NewCodec(pool.Config().K, pool.Config().M)
	if err != nil {
		e.failRepair(items, err, res)
		return
	}
	nref, err := pool.UploadLayout(ctx, id, sealed, newCodec, ref.Gen+1, nil)
	if err != nil {
		e.failRepair(items, fmt.Errorf("re-encoding: %w", err), res)
		return
	}
	nref.PlainSize, nref.Compressed, nref.Packed = ref.PlainSize, ref.Compressed, ref.Packed
	if err := e.store.ReplaceLayout(nref); err != nil {
		e.failRepair(items, err, res)
		return
	}
	res.Reencoded++
}

func (e *Engine) known(id string) bool {
	_, ok := e.provider(id)
	return ok
}

// GCResult summarizes a garbage collection.
type GCResult struct {
	Chunks  int // unreferenced chunks removed from metadata
	Deleted int // shard objects deleted from providers
	Orphans int // unrecorded shard objects deleted (left by crashes)
}

var shardName = regexp.MustCompile(`^[0-9a-f]{40}$`)

// GC removes data no file references any more, deletes queued shard
// objects, and cleans up shards left behind by interrupted writes. Anything
// newer than the grace period is left alone.
func (e *Engine) GC(ctx context.Context) (GCResult, error) {
	var res GCResult
	cutoff := e.opts.Clock().Add(-e.opts.GCGrace)
	n, err := e.store.CollectUnreferenced(cutoff)
	if err != nil {
		return res, err
	}
	res.Chunks = n

	for ctx.Err() == nil {
		pend, err := e.store.PendingDeletes(500)
		if err != nil {
			return res, err
		}
		progressed := false
		for _, pd := range pend {
			live, err := e.store.IsLiveShard(pd.Provider, pd.Name)
			if err != nil {
				return res, err
			}
			if live {
				_ = e.store.DeleteDone(pd.Provider, pd.Name)
				progressed = true
				continue
			}
			t, ok := e.provider(pd.Provider)
			if !ok {
				if _, known, _ := e.store.Provider(pd.Provider); !known {
					_ = e.store.DeleteDone(pd.Provider, pd.Name) // provider gone for good
					progressed = true
				}
				continue
			}
			if !e.state(pd.Provider).Readable() {
				continue
			}
			if err := t.Delete(ctx, pd.Name); err != nil {
				continue
			}
			_ = e.store.DeleteDone(pd.Provider, pd.Name)
			res.Deleted++
			progressed = true
		}
		if !progressed {
			break
		}
	}

	for _, t := range e.providerList() {
		if ctx.Err() != nil || !e.state(t.ID()).Readable() {
			continue
		}
		live, err := e.store.ShardNames(t.ID())
		if err != nil {
			return res, err
		}
		var orphans []string
		listOK := true
		for info, err := range t.List(ctx) {
			if err != nil {
				listOK = false
				break
			}
			if shardName.MatchString(info.Name) && !live[info.Name] && info.ModTime.Before(cutoff) {
				orphans = append(orphans, info.Name)
			}
		}
		if !listOK {
			continue
		}
		for _, name := range orphans {
			// Re-check: a repair may have recorded it since the listing.
			if l, _ := e.store.IsLiveShard(t.ID(), name); l {
				continue
			}
			if err := t.Delete(ctx, name); err == nil {
				res.Orphans++
			}
		}
	}
	return res, ctx.Err()
}

// Snapshot encrypts a copy of the metadata database and uploads it to every
// reachable provider, keeping the newest few. It fails only if no provider
// accepted it.
func (e *Engine) Snapshot(ctx context.Context) (uint64, error) {
	seq, err := e.store.NextSnapshotSeq()
	if err != nil {
		return 0, err
	}
	dir, err := os.MkdirTemp("", "waha-snapshot-*")
	if err != nil {
		return 0, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "meta.db")
	if err := e.store.SnapshotTo(path); err != nil {
		return 0, err
	}
	db, err := os.ReadFile(path) //nolint:gosec // our own temp file
	if err != nil {
		return 0, err
	}
	blob, err := snapshot.Seal(e.keys.MetadataKey(), e.poolID, seq, e.opts.Clock(), db)
	if err != nil {
		return 0, err
	}
	pool, err := e.currentPool()
	if err != nil {
		return 0, err
	}
	stored := 0
	var errs []error
	for _, t := range e.providerList() {
		if !e.state(t.ID()).Readable() {
			continue
		}
		if err := pool.PutShard(ctx, t, snapshot.Name(seq), blob); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", t.ID(), err))
			continue
		}
		stored++
		e.pruneSnapshots(ctx, t)
	}
	if stored == 0 {
		return 0, fmt.Errorf("no provider accepted the metadata snapshot: %w", errors.Join(errs...))
	}
	_ = e.store.SetMeta("last_snapshot_at", e.opts.Clock().Format(time.RFC3339))
	return seq, nil
}

func (e *Engine) pruneSnapshots(ctx context.Context, t *tracked) {
	var seqs []uint64
	for info, err := range t.List(ctx) {
		if err != nil {
			return
		}
		if s, ok := snapshot.ParseName(info.Name); ok {
			seqs = append(seqs, s)
		}
	}
	slices.Sort(seqs)
	for len(seqs) > e.opts.SnapshotKeep {
		_ = t.Delete(ctx, snapshot.Name(seqs[0]))
		seqs = seqs[1:]
	}
}

// RemoveProvider starts emptying a provider: every shard on it is queued to
// be rebuilt elsewhere and no new data goes there. Run Repair to move the
// data, then FinishRemoval. It also works for a provider whose account is
// already gone.
func (e *Engine) RemoveProvider(id string) (int, error) {
	if _, ok, err := e.store.Provider(id); err != nil {
		return 0, err
	} else if !ok {
		return 0, fmt.Errorf("unknown provider %q", id)
	}
	if err := e.store.SetDraining(id, true); err != nil {
		return 0, err
	}
	n, err := e.store.EnqueueProvider(id, "drain")
	e.markDirty()
	return n, err
}

// FinishRemoval forgets a drained provider. It fails while shards remain.
// If the account is still reachable, Waha Pool's leftover objects on it
// (old shard copies, key envelope, identity, snapshots) are deleted first.
func (e *Engine) FinishRemoval(ctx context.Context, id string) error {
	names, err := e.store.ShardNames(id)
	if err != nil {
		return err
	}
	if len(names) > 0 {
		return fmt.Errorf("provider %s still holds %d shards; run repair first", id, len(names))
	}
	if t, ok := e.provider(id); ok && e.state(id).Readable() {
		pending, err := e.store.PendingDeletesFor(id)
		if err != nil {
			return err
		}
		var control []string
		for info, err := range t.List(ctx) {
			if err != nil {
				break
			}
			if snapshot.IsControlObject(info.Name) {
				control = append(control, info.Name)
			}
		}
		for _, name := range slices.Concat(pending, control) {
			if err := t.Delete(ctx, name); err == nil {
				_ = e.store.DeleteDone(id, name)
			}
		}
	}
	if err := e.store.DeleteProvider(id); err != nil {
		return err
	}
	e.mu.Lock()
	delete(e.provs, id)
	e.dirty = true
	e.mu.Unlock()
	return nil
}

// SetProfile changes the redundancy profile for new data. Existing chunks
// keep their layout until they are re-encoded.
func (e *Engine) SetProfile(p placement.Profile) error {
	if _, err := placement.ParseProfile(string(p)); err != nil {
		return err
	}
	if err := e.store.SetMeta("profile", string(p)); err != nil {
		return err
	}
	e.mu.Lock()
	e.opts.Profile = p
	e.dirty = true
	e.mu.Unlock()
	return nil
}

// Scrub downloads and fully verifies a sample of chunks (fraction 0–1, at
// least minChunks), queuing any damage for repair. It returns how many
// chunks were checked and how many had damage.
func (e *Engine) Scrub(ctx context.Context, fraction float64, minChunks int) (checked, damaged int, err error) {
	pool, err := e.currentPool()
	if err != nil {
		return 0, 0, err
	}
	ids, err := e.store.ChunkIDs()
	if err != nil {
		return 0, 0, err
	}
	n := min(len(ids), max(minChunks, int(float64(len(ids))*fraction+0.999)))
	start := 0
	if len(ids) > 0 {
		start = int(e.opts.Clock().UnixNano() % int64(len(ids)))
	}
	for i := 0; i < n && ctx.Err() == nil; i++ {
		id := ids[(start+i)%len(ids)]
		ref, ok, err := e.store.Chunk(id)
		if err != nil || !ok {
			continue
		}
		rep, verr := pool.VerifyChunk(ctx, ref)
		checked++
		if rep.Damaged() || verr != nil {
			damaged++
		}
		for idx, sh := range ref.Shards {
			if !slices.Contains(rep.Missing, idx) && !slices.Contains(rep.Corrupt, idx) && !slices.Contains(rep.Unreachable, idx) {
				_ = e.store.MarkVerified(id, sh.Index)
			}
		}
	}
	return checked, damaged, ctx.Err()
}
