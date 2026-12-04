// Package engine runs a Waha Pool: it ties the data pipeline, the metadata
// store, placement, provider health, repair, garbage collection, encrypted
// metadata snapshots and recovery together. The CLI, daemon and dashboard
// all drive a pool through this package.
package engine

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"sync"
	"time"

	"github.com/3zzozi/waha-pool/internal/flock"
	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/pipeline"
	"github.com/3zzozi/waha-pool/internal/placement"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/resilient"
	"github.com/3zzozi/waha-pool/internal/snapshot"
	"github.com/3zzozi/waha-pool/internal/store"
)

// Options configure an Engine.
type Options struct {
	// DBPath is the metadata database (in the user's config directory).
	DBPath string
	// Providers are the configured provider adapters. The engine adds
	// retries, rate limiting and health tracking around them.
	Providers []providers.Provider
	Profile   placement.Profile
	Retry     resilient.Policy
	Health    health.Policy
	// GCGrace protects recent uploads from garbage collection (default 6h).
	GCGrace time.Duration
	// SnapshotKeep is how many metadata snapshots to keep per provider.
	SnapshotKeep int
	// WriteBlock is how long a provider is skipped for new shards after an
	// upload to it fails (default 10 minutes).
	WriteBlock time.Duration
	Clock      func() time.Time
	// PipelineConfig overrides pipeline settings (chunk and pack sizes);
	// the engine sets K and M. Nil means pipeline.DefaultConfig.
	PipelineConfig func(k, m int) pipeline.Config
}

func (o *Options) defaults() {
	if o.Profile == "" {
		o.Profile = placement.Balanced
	}
	if o.Health == (health.Policy{}) {
		o.Health = health.DefaultPolicy()
	}
	if o.GCGrace <= 0 {
		o.GCGrace = 6 * time.Hour
	}
	if o.SnapshotKeep <= 0 {
		o.SnapshotKeep = 3
	}
	if o.WriteBlock <= 0 {
		o.WriteBlock = 10 * time.Minute
	}
	if o.Clock == nil {
		o.Clock = time.Now
	}
	if o.PipelineConfig == nil {
		o.PipelineConfig = pipeline.DefaultConfig
	}
}

// Unlocker turns the key envelope into the master key.
type Unlocker func(*keys.Envelope) (keys.MasterKey, error)

// WithPassphrase unlocks with the passphrase.
func WithPassphrase(p []byte) Unlocker {
	return func(e *keys.Envelope) (keys.MasterKey, error) { return e.UnlockWithPassphrase(p) }
}

// WithRecoveryKey unlocks with the recovery key.
func WithRecoveryKey(rk keys.RecoveryKey) Unlocker {
	return func(e *keys.Envelope) (keys.MasterKey, error) { return e.UnlockWithRecoveryKey(rk) }
}

// ErrNoPool means there is no pool at the configured location.
var ErrNoPool = errors.New("no pool found here; run `waha init` (or `waha recover` on a new machine)")

// Engine is an open pool.
type Engine struct {
	opts   Options
	store  *store.Store
	lock   *flock.Lock
	keys   *keys.Keys
	master keys.MasterKey // to rewrap the envelope (RewrapKeys)
	env    *keys.Envelope // guarded by mu
	poolID string

	mu     sync.RWMutex
	provs  map[string]*tracked
	pool   *pipeline.Pool
	greedy *placement.Greedy
	choice placement.Choice
	dirty  bool // providers changed state; rebuild before the next operation

	hmu         sync.Mutex
	status      map[string]health.Status
	persistedAt map[string]time.Time
	blocked     map[string]time.Time
	authFailed  map[string]bool // last failure was an authorization error
}

type identity struct {
	PoolID     string `json:"pool_id"`
	ProviderID string `json:"provider_id"`
}

// Init creates a new pool. It returns the recovery key, which must be shown
// to the user exactly once.
func Init(ctx context.Context, opts Options, passphrase []byte, kdf keys.KDFParams) (*Engine, keys.RecoveryKey, error) {
	opts.defaults()
	if _, err := os.Stat(opts.DBPath); err == nil {
		return nil, keys.RecoveryKey{}, fmt.Errorf("a pool already exists at %s", opts.DBPath)
	}
	if len(opts.Providers) == 0 {
		return nil, keys.RecoveryKey{}, errors.New("add at least one provider before creating a pool")
	}
	env, master, rk, err := keys.NewEnvelope(passphrase, kdf)
	if err != nil {
		return nil, keys.RecoveryKey{}, err
	}
	e, err := InitWithEnvelope(ctx, opts, env, master)
	return e, rk, err
}

// InitWithEnvelope creates a pool from keys made earlier with
// keys.NewEnvelope (the setup wizard creates them first, so provider
// credentials can be stored encrypted before the pool exists).
func InitWithEnvelope(ctx context.Context, opts Options, env *keys.Envelope, master keys.MasterKey) (*Engine, error) {
	opts.defaults()
	if _, err := os.Stat(opts.DBPath); err == nil {
		return nil, fmt.Errorf("a pool already exists at %s", opts.DBPath)
	}
	if len(opts.Providers) == 0 {
		return nil, errors.New("add at least one provider before creating a pool")
	}
	lock, st, err := openStore(opts)
	if err != nil {
		return nil, err
	}
	envJSON, err := json.Marshal(env)
	if err != nil {
		return nil, errors.Join(err, closeAll(lock, st))
	}
	for k, v := range map[string]string{"pool_id": env.PoolID, "envelope": string(envJSON), "profile": string(opts.Profile)} {
		if err := st.SetMeta(k, v); err != nil {
			return nil, errors.Join(err, closeAll(lock, st))
		}
	}
	e, err := start(ctx, opts, lock, st, env, master)
	if err != nil {
		_ = os.Remove(opts.DBPath)
		return nil, err
	}
	for _, t := range e.providerList() {
		if err := e.writeControlObjects(ctx, t); err != nil {
			_ = e.Close()
			_ = removeDB(opts.DBPath)
			return nil, fmt.Errorf("writing pool metadata to %s: %w", t.ID(), err)
		}
	}
	if _, err := e.Snapshot(ctx); err != nil {
		_ = e.Close()
		_ = removeDB(opts.DBPath)
		return nil, err
	}
	return e, nil
}

// Open opens an existing pool.
func Open(ctx context.Context, opts Options, unlock Unlocker) (*Engine, error) {
	opts.defaults()
	if _, err := os.Stat(opts.DBPath); errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoPool
	}
	lock, st, err := openStore(opts)
	if err != nil {
		return nil, err
	}
	raw, ok, err := st.Meta("envelope")
	if err != nil || !ok {
		return nil, errors.Join(fmt.Errorf("pool metadata is missing its key envelope: %w", err), closeAll(lock, st))
	}
	var env keys.Envelope
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return nil, errors.Join(err, closeAll(lock, st))
	}
	master, err := unlock(&env)
	if err != nil {
		return nil, errors.Join(err, closeAll(lock, st))
	}
	if p, ok, _ := st.Meta("profile"); ok && opts.Profile == placement.Balanced {
		if prof, err := placement.ParseProfile(p); err == nil {
			opts.Profile = prof
		}
	}
	e, err := start(ctx, opts, lock, st, &env, master)
	if err != nil {
		return nil, err
	}
	for _, t := range e.providerList() {
		if e.state(t.ID()).Readable() {
			_ = e.ensureControlObjects(ctx, t)
		}
	}
	return e, nil
}

func openStore(opts Options) (*flock.Lock, *store.Store, error) {
	lock, err := flock.Acquire(opts.DBPath + ".lock")
	if err != nil {
		return nil, nil, err
	}
	st, err := store.Open(opts.DBPath)
	if err != nil {
		_ = lock.Release()
		return nil, nil, err
	}
	st.SetClock(opts.Clock)
	return lock, st, nil
}

func closeAll(lock *flock.Lock, st *store.Store) error {
	return errors.Join(st.Close(), lock.Release())
}

func removeDB(path string) error {
	var errs []error
	for _, suffix := range []string{"", "-wal", "-shm"} {
		if err := os.Remove(path + suffix); err != nil && !errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func start(ctx context.Context, opts Options, lock *flock.Lock, st *store.Store, env *keys.Envelope, master keys.MasterKey) (*Engine, error) {
	k, err := keys.Derive(master)
	if err != nil {
		return nil, errors.Join(err, closeAll(lock, st))
	}
	if id, ok, _ := st.Meta("pool_id"); ok && id != env.PoolID {
		return nil, errors.Join(errors.New("metadata belongs to a different pool"), closeAll(lock, st))
	}
	// A key check catches a wrong master key (e.g. a stale keyring entry)
	// before anything is written with it.
	mk := k.MetadataKey()
	check := hex.EncodeToString(keyCheck(mk[:]))
	if stored, ok, _ := st.Meta("key_check"); ok && stored != check {
		return nil, errors.Join(keys.ErrWrongSecret, closeAll(lock, st))
	} else if !ok {
		if err := st.SetMeta("key_check", check); err != nil {
			return nil, errors.Join(err, closeAll(lock, st))
		}
	}
	e := &Engine{
		opts: opts, store: st, lock: lock, keys: k, master: master, env: env, poolID: env.PoolID,
		provs: map[string]*tracked{}, status: map[string]health.Status{},
		persistedAt: map[string]time.Time{}, blocked: map[string]time.Time{}, authFailed: map[string]bool{},
	}
	for _, p := range opts.Providers {
		if _, dup := e.provs[p.ID()]; dup {
			return nil, errors.Join(fmt.Errorf("duplicate provider id %q", p.ID()), e.Close())
		}
		rec, err := st.EnsureProvider(p.ID(), p.Kind(), p.FailureDomain())
		if err != nil {
			return nil, errors.Join(err, e.Close())
		}
		e.provs[p.ID()] = &tracked{Provider: resilient.Wrap(p, opts.Retry), e: e}
		e.status[p.ID()] = health.Status{
			State: health.State(rec.State), ConsecutiveFailures: rec.ConsecutiveFailures,
			ConsecutiveSuccesses: rec.ConsecutiveSuccesses, FirstFailureAt: rec.FirstFailureAt,
			LastSuccessAt: rec.LastSuccessAt, LastError: rec.LastError,
		}
	}
	if err := e.RefreshQuotas(ctx); err != nil {
		return nil, errors.Join(err, e.Close())
	}
	return e, nil
}

// Close releases the pool.
func (e *Engine) Close() error {
	return errors.Join(e.store.Close(), e.lock.Release())
}

// PoolID returns the pool's id.
func (e *Engine) PoolID() string { return e.poolID }

// Envelope returns the key envelope (safe to show; it holds no plaintext secret).
func (e *Engine) Envelope() *keys.Envelope {
	e.mu.RLock()
	defer e.mu.RUnlock()
	c := *e.env
	return &c
}

// Store exposes the metadata store (read-only use by status and the daemon).
func (e *Engine) Store() *store.Store { return e.store }

func (e *Engine) providerList() []*tracked {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]*tracked, 0, len(e.provs))
	for _, t := range e.provs {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b *tracked) int { return cmpStr(a.ID(), b.ID()) })
	return out
}

func (e *Engine) provider(id string) (*tracked, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	t, ok := e.provs[id]
	return t, ok
}

// currentPool returns the pipeline, rebuilding it first if provider states
// changed.
func (e *Engine) currentPool() (*pipeline.Pool, error) {
	e.mu.RLock()
	p, dirty := e.pool, e.dirty
	e.mu.RUnlock()
	if p != nil && !dirty {
		return p, nil
	}
	if err := e.rebuild(); err != nil {
		return nil, err
	}
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.pool, nil
}

func (e *Engine) markDirty() {
	e.mu.Lock()
	e.dirty = true
	e.mu.Unlock()
}

// rebuild recomputes the k+m layout for new chunks from the current health
// and free space, and creates a fresh pipeline.
func (e *Engine) rebuild() error {
	recs, err := e.store.Providers()
	if err != nil {
		return err
	}
	byID := map[string]store.ProviderRecord{}
	for _, r := range recs {
		byID[r.ID] = r
	}
	list := e.providerList()
	plist := make([]providers.Provider, len(list))
	for i, t := range list {
		plist[i] = t
	}
	greedy := placement.NewGreedy(plist)
	caps := map[string]int64{}
	for _, t := range list {
		rec := byID[t.ID()]
		placeable := placement.Placeable(providers.Quota{Used: rec.QuotaUsed, Total: rec.QuotaTotal, Unlimited: rec.QuotaUnlimited})
		writable := e.writable(t.ID(), rec)
		greedy.Update(t.ID(), placeable, writable)
		if writable {
			caps[t.FailureDomain()] += placeable
		}
	}
	capList := make([]int64, 0, len(caps))
	for _, c := range caps {
		capList = append(capList, c)
	}
	choice, err := placement.Choose(capList, e.opts.Profile)
	if err != nil {
		// Nothing is writable; keep the pool readable.
		choice = placement.Choice{Profile: e.opts.Profile, K: 1, M: 0,
			Warning: "No provider can accept new data right now (all full, failing or removed). Reading still works."}
	}
	cfg := e.opts.PipelineConfig(choice.K, choice.M)
	cfg.K, cfg.M = choice.K, choice.M
	pool, err := pipeline.New(e.keys, plist, e.store, cfg)
	if err != nil {
		return err
	}
	pool.SetPlacer(&placer{Greedy: greedy, e: e})
	pool.SetReadRank(e.rank)
	pool.SetDamageHandler(e.onDamage)

	e.mu.Lock()
	e.pool, e.greedy, e.choice, e.dirty = pool, greedy, choice, false
	e.mu.Unlock()
	return nil
}

func (e *Engine) writable(id string, rec store.ProviderRecord) bool {
	if rec.Draining || !e.state(id).Writable() {
		return false
	}
	e.hmu.Lock()
	defer e.hmu.Unlock()
	return !e.opts.Clock().Before(e.blocked[id])
}

func (e *Engine) state(id string) health.State {
	e.hmu.Lock()
	defer e.hmu.Unlock()
	if s, ok := e.status[id]; ok && s.State != "" {
		return s.State
	}
	return health.Healthy
}

// rank orders reads: healthy and read-only first, degraded later, dead never.
func (e *Engine) rank(id string) int {
	if _, ok := e.provider(id); !ok {
		return -1
	}
	switch e.state(id) {
	case health.Dead:
		return -1
	case health.Degraded:
		return 1
	}
	return 0
}

// placer adds write-blocking on upload failures to the greedy placer.
type placer struct {
	*placement.Greedy
	e *Engine
}

func (p *placer) UploadFailed(id string, err error) {
	p.Greedy.UploadFailed(id, err)
	if health.Classify(err) == health.Failure {
		p.e.hmu.Lock()
		p.e.blocked[id] = p.e.opts.Clock().Add(p.e.opts.WriteBlock)
		p.e.hmu.Unlock()
		p.Update(id, 0, false)
		p.e.markDirty()
	}
}

func (e *Engine) onDamage(id keys.ChunkID, rep pipeline.ReadReport) {
	for _, i := range rep.Missing {
		_ = e.store.EnqueueRepair(id, i, "missing")
	}
	for _, i := range rep.Corrupt {
		_ = e.store.EnqueueRepair(id, i, "corrupt")
	}
}

// observe updates a provider's health from the result of a call.
func (e *Engine) observe(id string, err error) {
	now := e.opts.Clock()
	e.hmu.Lock()
	old := e.status[id]
	ns, changed := e.opts.Health.Observe(old, err, now)
	e.status[id] = ns
	switch health.Classify(err) {
	case health.Success, health.Full:
		e.authFailed[id] = false
	case health.Failure:
		e.authFailed[id] = errors.Is(err, providers.ErrUnauthorized)
	}
	persist := changed || now.Sub(e.persistedAt[id]) > time.Minute
	if persist {
		e.persistedAt[id] = now
	}
	e.hmu.Unlock()
	if persist {
		e.persistHealth(id, ns)
	}
	if changed {
		e.stateChanged(id, old.State, ns)
	}
}

func (e *Engine) persistHealth(id string, s health.Status) {
	rec, ok, err := e.store.Provider(id)
	if err != nil || !ok {
		return
	}
	rec.State = string(s.State)
	rec.ConsecutiveFailures, rec.ConsecutiveSuccesses = s.ConsecutiveFailures, s.ConsecutiveSuccesses
	rec.FirstFailureAt, rec.LastSuccessAt, rec.LastError = s.FirstFailureAt, s.LastSuccessAt, s.LastError
	if !s.LastSuccessAt.IsZero() {
		rec.LastActivityAt = s.LastSuccessAt
	}
	_ = e.store.SaveProviderHealth(rec)
}

func (e *Engine) stateChanged(id string, from health.State, to health.Status) {
	if from == "" {
		from = health.Healthy
	}
	detail := fmt.Sprintf("%s → %s", from, to.State)
	if to.LastError != "" {
		detail += ": " + to.LastError
	}
	_ = e.store.AddHealthEvent(id, "state-change", to.State == health.Healthy, detail)
	if to.State == health.Dead {
		n, _ := e.store.EnqueueProvider(id, "provider-dead")
		_ = e.store.AddHealthEvent(id, "rebuild-queued", false, fmt.Sprintf("%d shards queued for rebuild on other providers", n))
	}
	e.markDirty()
}

// writeControlObjects stores the key envelope and this provider's identity.
func (e *Engine) writeControlObjects(ctx context.Context, t *tracked) error {
	envJSON, err := e.envelopeJSON()
	if err != nil {
		return err
	}
	idJSON, err := json.Marshal(identity{PoolID: e.poolID, ProviderID: t.ID()})
	if err != nil {
		return err
	}
	pool, err := e.currentPool()
	if err != nil {
		return err
	}
	if err := pool.PutShard(ctx, t, snapshot.EnvelopeName, envJSON); err != nil {
		return err
	}
	return pool.PutShard(ctx, t, snapshot.IdentityName, idJSON)
}

// ensureControlObjects re-writes control objects that went missing, and
// the key envelope if this provider's copy is out of date.
func (e *Engine) ensureControlObjects(ctx context.Context, t *tracked) error {
	if _, err := t.Stat(ctx, snapshot.IdentityName); errors.Is(err, providers.ErrNotFound) {
		return e.writeControlObjects(ctx, t)
	} else if err != nil {
		return err
	}
	return e.refreshEnvelope(ctx, t)
}

func keyCheck(key []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte("waha-pool/v1/key-check"))
	return m.Sum(nil)[:16]
}

// UnlockWithMasterKey returns an Unlocker for a master key kept in the OS
// keyring (unattended daemon). A wrong key is rejected by the key check.
func UnlockWithMasterKey(m keys.MasterKey) Unlocker {
	return func(*keys.Envelope) (keys.MasterKey, error) { return m, nil }
}

func cmpStr(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
