package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/chunker"
	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/pipeline"
	"github.com/3zzozi/waha-pool/internal/placement"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/faulty"
	"github.com/3zzozi/waha-pool/internal/providers/mem"
	"github.com/3zzozi/waha-pool/internal/providers/resilient"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

type rig struct {
	t      *testing.T
	dir    string
	clock  *clock
	mems   []*mem.Provider
	faulty []*faulty.Provider
	opts   Options
}

const capacity = 10 << 30 // reported quota per provider; no real allocation

func newRig(t *testing.T, n int) *rig {
	t.Helper()
	r := &rig{t: t, dir: filepath.Join(t.TempDir(), "config dir"), clock: &clock{t: time.Now()}}
	var provs []providers.Provider
	for i := range n {
		m := mem.New(fmt.Sprintf("p%d", i), mem.Options{Capacity: capacity})
		f := faulty.Wrap(m, uint64(i+1))
		r.mems = append(r.mems, m)
		r.faulty = append(r.faulty, f)
		provs = append(provs, f)
	}
	r.opts = Options{
		DBPath:    filepath.Join(r.dir, "meta.db"),
		Providers: provs,
		Profile:   placement.Balanced,
		Retry:     resilient.Policy{MaxAttempts: 3, Sleep: func(context.Context, time.Duration) error { return nil }},
		Health:    health.Policy{FailuresToDegrade: 2, SuccessesToRecover: 2, DeadAfter: time.Hour, FailuresToDie: 3},
		Clock:     r.clock.Now,
		PipelineConfig: func(k, m int) pipeline.Config {
			c := pipeline.DefaultConfig(k, m)
			c.Chunking = chunker.Config{MinSize: 2 << 10, MaxSize: 16 << 10, AverageBits: 12}
			c.PackThreshold, c.PackTarget = 4<<10, 16<<10
			return c
		},
	}
	return r
}

func fastKDF(t *testing.T) keys.KDFParams {
	t.Helper()
	p, err := keys.DefaultKDFParams()
	if err != nil {
		t.Fatal(err)
	}
	p.Time, p.MemoryKiB, p.Threads = 1, 64, 1
	return p
}

var passphrase = []byte("correct horse battery staple")

func (r *rig) init() (*Engine, keys.RecoveryKey) {
	r.t.Helper()
	e, rk, err := Init(context.Background(), r.opts, passphrase, fastKDF(r.t))
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = e.Close() })
	return e, rk
}

type file struct {
	path string
	data []byte
}

func genFiles(seed uint64, n int, prefix string) []file {
	rng := rand.New(rand.NewPCG(seed, 99)) //nolint:gosec // test data
	sizes := []int{0, 10, 900, 3000, 5000, 20_000, 70_000}
	var out []file
	for i := range n {
		size := sizes[rng.IntN(len(sizes))]
		data := make([]byte, size)
		if rng.IntN(2) == 0 {
			for j := range data {
				data[j] = byte(rng.Uint32())
			}
		} else {
			copy(data, strings.Repeat(fmt.Sprintf("line %d of the oasis\n", i), size/20+1))
		}
		out = append(out, file{fmt.Sprintf("/%s/file-%02d.bin", prefix, i), data})
	}
	return out
}

func items(files []file) []PutItem {
	out := make([]PutItem, len(files))
	for i, f := range files {
		out[i] = PutItem{Path: f.path, Open: func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(f.data)), nil }}
	}
	return out
}

func mustPut(t *testing.T, e *Engine, files []file) {
	t.Helper()
	if _, err := e.PutBatch(context.Background(), items(files)); err != nil {
		t.Fatal(err)
	}
}

func checkAll(t *testing.T, e *Engine, files []file) {
	t.Helper()
	for _, f := range files {
		var buf bytes.Buffer
		if err := e.Get(context.Background(), f.path, &buf); err != nil {
			t.Fatalf("get %s: %v", f.path, err)
		}
		if !bytes.Equal(buf.Bytes(), f.data) {
			t.Fatalf("get %s: content mismatch", f.path)
		}
	}
}

func TestBasicFileOperations(t *testing.T) {
	r := newRig(t, 5)
	e, _ := r.init()
	files := genFiles(1, 12, "docs")
	mustPut(t, e, files)
	checkAll(t, e, files)

	list, err := e.List("/docs")
	if err != nil || len(list) != len(files) {
		t.Fatalf("list: %d %v", len(list), err)
	}
	info, err := e.Stat("docs/file-03.bin")
	if err != nil || info.Size != int64(len(files[3].data)) {
		t.Fatalf("stat: %+v %v", info, err)
	}
	// Replace a file.
	if _, err := e.PutBytes(context.Background(), "/docs/file-03.bin", []byte("new content")); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	_ = e.Get(context.Background(), "/docs/file-03.bin", &buf)
	if buf.String() != "new content" {
		t.Fatalf("replace: %q", buf.String())
	}
	if err := e.Remove(context.Background(), "/docs/file-03.bin"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Stat("/docs/file-03.bin"); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("removed file still there: %v", err)
	}
	for _, bad := range []string{"", "/", "../etc/passwd", "a/../../b", "bad\x00name"} {
		if _, err := e.PutBytes(context.Background(), bad, []byte("x")); err == nil {
			t.Errorf("path %q should be rejected", bad)
		}
	}
}

func TestReopenNeedsCorrectSecret(t *testing.T) {
	r := newRig(t, 4)
	e, rk := r.init()
	files := genFiles(2, 5, "a")
	mustPut(t, e, files)
	_ = e.Close()

	if _, err := Open(context.Background(), r.opts, WithPassphrase([]byte("wrong"))); !errors.Is(err, keys.ErrWrongSecret) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	e2, err := Open(context.Background(), r.opts, WithRecoveryKey(rk))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e2.Close() }()
	checkAll(t, e2, files)
	if _, err := Open(context.Background(), r.opts, WithPassphrase(passphrase)); err == nil {
		t.Fatal("a second process must not open the same pool")
	}
}

// killingReader kills providers once half of it has been read, simulating
// providers dying in the middle of a write.
type killingReader struct {
	r      io.Reader
	n, at  int
	kill   func()
	killed *sync.Once
}

func (k *killingReader) Read(p []byte) (int, error) {
	n, err := k.r.Read(p)
	k.n += n
	if k.n >= k.at {
		k.killed.Do(k.kill)
	}
	return n, err
}

// TestChaosKillMProvidersMidWrite is the core chaos test: m providers die in
// the middle of a write. The write must still complete (re-planned around
// them), every file must read back, a rebuild must restore full redundancy
// on the survivors, and after that the pool must survive losing m more.
func TestChaosKillMProvidersMidWrite(t *testing.T) {
	r := newRig(t, 8)
	e, _ := r.init()
	st, _ := e.Status()
	if st.K != 6 || st.M != 2 {
		t.Fatalf("8 equal providers, balanced: expected 6+2, got %d+%d", st.K, st.M)
	}
	before := genFiles(3, 15, "before")
	mustPut(t, e, before)

	during := genFiles(4, 15, "during")
	during = append(during, file{"/during/big.bin", bytes.Repeat([]byte("waha"), 60_000)})
	var once sync.Once
	its := items(during)
	big := during[len(during)-1].data
	its[len(its)-1].Open = func() (io.ReadCloser, error) {
		return io.NopCloser(&killingReader{r: bytes.NewReader(big), at: len(big) / 2, killed: &once,
			kill: func() { r.faulty[1].Kill(); r.faulty[5].Kill() }}), nil
	}
	if _, err := e.PutBatch(context.Background(), its); err != nil {
		t.Fatalf("write with 2 providers dying mid-way should succeed after re-planning: %v", err)
	}
	all := append(before, during...)
	checkAll(t, e, all)

	// The failures are noticed; after the dead-after period they're dead.
	r.clock.Advance(2 * time.Hour)
	for range 3 {
		e.CheckHealth(context.Background())
	}
	if s := e.state("p1"); s != health.Dead {
		t.Fatalf("p1 should be dead, is %s", s)
	}
	res, err := e.Repair(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Reencoded == 0 || res.Unrecoverable != 0 {
		t.Fatalf("expected re-encoding onto the 6 survivors, got %+v", res)
	}
	if n, _ := e.store.RepairQueueLen(); n != 0 {
		t.Fatalf("repair queue should be empty, has %d", n)
	}
	// Everything now lives only on survivors, with full redundancy again.
	ids, _ := e.store.ChunkIDs()
	for _, id := range ids {
		ref, _, _ := e.store.Chunk(id)
		for _, sh := range ref.Shards {
			if sh.Provider == "p1" || sh.Provider == "p5" {
				t.Fatalf("chunk %s still has a shard on dead %s", id, sh.Provider)
			}
		}
	}
	r.faulty[2].Kill()
	r.faulty[6].Kill()
	checkAll(t, e, all)
}

func TestRecoverOnFreshMachine(t *testing.T) {
	r := newRig(t, 6)
	e, rk := r.init()
	files := genFiles(5, 20, "photos")
	mustPut(t, e, files)
	_ = e.Close()

	// A new machine: no database, providers configured under new names, and
	// two providers (m=2) unavailable.
	var provs []providers.Provider
	for i, f := range r.faulty {
		if i == 0 || i == 3 {
			continue
		}
		provs = append(provs, renamed{Provider: f, id: fmt.Sprintf("new-%d", i)})
	}
	opts := r.opts
	opts.DBPath = filepath.Join(t.TempDir(), "fresh machine", "meta.db")
	opts.Providers = provs

	if _, _, err := Recover(context.Background(), opts, WithPassphrase([]byte("nope"))); !errors.Is(err, keys.ErrWrongSecret) {
		t.Fatalf("wrong passphrase: %v", err)
	}
	e2, rep, err := Recover(context.Background(), opts, WithRecoveryKey(rk))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e2.Close() }()
	if len(rep.Matched) != 4 || rep.Matched["new-2"] != "p2" || len(rep.MissingProviders) != 2 {
		t.Fatalf("report: %+v", rep)
	}
	checkAll(t, e2, files)

	// The recovered pool keeps working: new writes and a repair of the
	// missing providers after they're removed.
	more := genFiles(6, 5, "after")
	mustPut(t, e2, more)
	for _, id := range rep.MissingProviders {
		if _, err := e2.RemoveProvider(id); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := e2.Repair(context.Background()); err != nil || res.Unrecoverable != 0 {
		t.Fatalf("repair: %+v %v", res, err)
	}
	for _, id := range rep.MissingProviders {
		if err := e2.FinishRemoval(context.Background(), id); err != nil {
			t.Fatal(err)
		}
	}
	checkAll(t, e2, append(files, more...))
}

func TestRepairCorruptAndMissingShards(t *testing.T) {
	r := newRig(t, 5)
	e, _ := r.init()
	files := genFiles(7, 10, "x")
	mustPut(t, e, files)

	// Damage objects directly on two providers.
	damaged := 0
	for _, name := range r.mems[0].Names() {
		if shardName.MatchString(name) {
			r.mems[0].Mutate(name, func(b []byte) []byte { b[len(b)/2] ^= 1; return b })
			damaged++
		}
	}
	for _, name := range r.mems[3].Names() {
		if shardName.MatchString(name) {
			_ = r.mems[3].Delete(context.Background(), name)
			damaged++
		}
	}
	checked, bad, err := e.Scrub(context.Background(), 1, 0)
	if err != nil || bad == 0 || checked == 0 {
		t.Fatalf("scrub: checked=%d bad=%d err=%v", checked, bad, err)
	}
	res, err := e.Repair(context.Background())
	if err != nil || res.Repaired != damaged {
		t.Fatalf("repair: %+v (damaged %d) %v", res, damaged, err)
	}
	_, bad, _ = e.Scrub(context.Background(), 1, 0)
	if bad != 0 {
		t.Fatalf("still %d damaged chunks after repair", bad)
	}
	checkAll(t, e, files)
}

func TestReadQueuesRepairAutomatically(t *testing.T) {
	r := newRig(t, 4)
	e, _ := r.init()
	files := genFiles(8, 4, "y")
	mustPut(t, e, files)
	// Corrupt data shard 0 of every chunk: normal reads fetch data shards
	// first, so they must notice (parity-only damage is the scrub's job).
	byID := map[string]*mem.Provider{}
	for _, m := range r.mems {
		byID[m.ID()] = m
	}
	ids, _ := e.store.ChunkIDs()
	for _, id := range ids {
		ref, _, _ := e.store.Chunk(id)
		sh := ref.Shards[0]
		byID[sh.Provider].Mutate(sh.Name, func(b []byte) []byte { b[len(b)-1] ^= 1; return b })
	}
	checkAll(t, e, files) // reads still work…
	if n, _ := e.store.RepairQueueLen(); n == 0 {
		t.Fatal("…and the damage is queued for repair")
	}
}

func TestGarbageCollection(t *testing.T) {
	r := newRig(t, 4)
	e, _ := r.init()
	keep := genFiles(9, 3, "keep")
	drop := genFiles(10, 6, "drop")
	mustPut(t, e, append(keep, drop...))
	objectsBefore := r.totalShards()

	for _, f := range drop {
		if err := e.Remove(context.Background(), f.path); err != nil {
			t.Fatal(err)
		}
	}
	// An orphan left by a crashed upload.
	_ = r.mems[1].Put(context.Background(), strings.Repeat("ab", 20), strings.NewReader("junk"), 4)

	// Within the grace period nothing is touched.
	if res, _ := e.GC(context.Background()); res.Chunks != 0 || res.Orphans != 0 {
		t.Fatalf("GC during grace period: %+v", res)
	}
	r.clock.Advance(7 * time.Hour)
	res, err := e.GC(context.Background())
	if err != nil || res.Chunks == 0 || res.Deleted == 0 || res.Orphans != 1 {
		t.Fatalf("GC: %+v %v", res, err)
	}
	if r.totalShards() >= objectsBefore {
		t.Fatal("GC freed no space")
	}
	checkAll(t, e, keep)
}

func TestDrainProvider(t *testing.T) {
	r := newRig(t, 6)
	e, _ := r.init()
	files := genFiles(11, 10, "z")
	mustPut(t, e, files)
	n, err := e.RemoveProvider("p0")
	if err != nil || n == 0 {
		t.Fatalf("drain queued %d: %v", n, err)
	}
	if err := e.FinishRemoval(context.Background(), "p0"); err == nil {
		t.Fatal("removal must not finish while shards remain")
	}
	if _, err := e.Repair(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.FinishRemoval(context.Background(), "p0"); err != nil {
		t.Fatal(err)
	}
	if left := r.mems[0].Names(); len(left) != 0 {
		t.Fatalf("removed provider still holds waha objects: %v", left)
	}
	checkAll(t, e, files)
}

func TestSoakUnderRandomFaults(t *testing.T) {
	r := newRig(t, 7)
	r.opts.Retry.MaxAttempts = 8
	e, _ := r.init()
	for _, f := range r.faulty {
		f.Set(faulty.Faults{RateLimitRate: 0.05, UnavailableRate: 0.05, TimeoutRate: 0.02, CorruptReadRate: 0.02, VanishRate: 0.005})
	}
	var all []file
	for round := range 3 {
		files := genFiles(uint64(20+round), 15, fmt.Sprintf("r%d", round))
		mustPut(t, e, files)
		all = append(all, files...)
	}
	checkAll(t, e, all)
	for _, f := range r.faulty {
		f.Revive()
	}
	_, _, _ = e.Scrub(context.Background(), 1, 0)
	if _, err := e.Repair(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, bad, _ := e.Scrub(context.Background(), 1, 0); bad != 0 {
		t.Fatalf("%d chunks still damaged after repair", bad)
	}
	checkAll(t, e, all)
}

// TestCrashMidWriteLeavesConsistentState cancels a write part-way (as a crash
// would) and checks nothing half-written is visible and GC cleans up.
func TestCrashMidWriteLeavesConsistentState(t *testing.T) {
	r := newRig(t, 4)
	e, _ := r.init()
	safe := genFiles(12, 4, "safe")
	mustPut(t, e, safe)

	ctx, cancel := context.WithCancel(context.Background())
	crash := genFiles(13, 8, "crash")
	crash = append(crash, file{"/crash/big", bytes.Repeat([]byte{1, 2, 3}, 50_000)})
	its := items(crash)
	var once sync.Once
	bigData := crash[len(crash)-1].data
	its[len(its)-1].Open = func() (io.ReadCloser, error) {
		return io.NopCloser(&killingReader{r: bytes.NewReader(bigData), at: len(bigData) / 2, killed: &once, kill: cancel}), nil
	}
	if _, err := e.PutBatch(ctx, its); err == nil {
		t.Fatal("canceled write should fail")
	}
	if list, _ := e.List("/crash"); len(list) != 0 {
		t.Fatalf("half-written batch is visible: %v", list)
	}
	_ = e.Close()

	e2, err := Open(context.Background(), r.opts, WithPassphrase(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e2.Close() }()
	checkAll(t, e2, safe)
	r.clock.Advance(7 * time.Hour)
	if _, err := e2.GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Every shard object left on providers is referenced by the metadata.
	for _, m := range r.mems {
		live, _ := e2.store.ShardNames(m.ID())
		for _, name := range m.Names() {
			if shardName.MatchString(name) && !live[name] {
				t.Fatalf("%s: unreferenced shard %s survived GC", m.ID(), name)
			}
		}
	}
	checkAll(t, e2, safe)
}

func TestStatusIsHonest(t *testing.T) {
	r := newRig(t, 6)
	e, _ := r.init()
	text := []file{{"/t.txt", bytes.Repeat([]byte("compressible text "), 20_000)}}
	mustPut(t, e, text)
	mustPut(t, e, []file{{"/t-copy.txt", text[0].data}}) // deduplicated
	st, err := e.Status()
	if err != nil {
		t.Fatal(err)
	}
	if st.K != 4 || st.M != 2 {
		t.Fatalf("6 equal providers: want 4+2, got %d+%d", st.K, st.M)
	}
	if st.RawTotal != 6*capacity {
		t.Fatalf("raw %d", st.RawTotal)
	}
	perProvider := int64(capacity) - placement.Reserve(capacity)
	want := placement.Usable([]int64{perProvider, perProvider, perProvider, perProvider, perProvider, perProvider}, 4, 2)
	if st.UsableTotal < want*99/100 || st.UsableTotal > want*101/100 || st.UsableTotal >= st.RawTotal {
		t.Fatalf("usable %d, want ≈ %d (and below raw %d)", st.UsableTotal, want, st.RawTotal)
	}
	if st.DedupSaved < int64(len(text[0].data)) || st.CompressionSaved <= 0 || st.CompressionRatio >= 0.5 {
		t.Fatalf("savings not reported: %+v", st)
	}
	if st.EstimatedFreeWithCompression <= st.UsableFree {
		t.Fatal("compression estimate should exceed raw usable free space for compressible data")
	}
	if len(st.Providers) != 6 || st.LastSnapshot == "" {
		t.Fatalf("providers %d, snapshot %q", len(st.Providers), st.LastSnapshot)
	}
}

func TestFullProviderBecomesReadOnly(t *testing.T) {
	r := newRig(t, 5)
	e, _ := r.init()
	r.faulty[4].Set(faulty.Faults{QuotaFull: true})
	_ = e.RefreshQuotas(context.Background())
	if s := e.state("p4"); s != health.ReadOnly {
		t.Fatalf("full provider state %s", s)
	}
	files := genFiles(14, 6, "ro")
	mustPut(t, e, files)
	ids, _ := e.store.ChunkIDs()
	for _, id := range ids {
		ref, _, _ := e.store.Chunk(id)
		for _, sh := range ref.Shards {
			if sh.Provider == "p4" {
				t.Fatal("new shard placed on a full provider")
			}
		}
	}
	checkAll(t, e, files)
}

func (r *rig) totalShards() int {
	n := 0
	for _, m := range r.mems {
		for _, name := range m.Names() {
			if shardName.MatchString(name) {
				n++
			}
		}
	}
	return n
}

func TestAddProviderAndRebalance(t *testing.T) {
	r := newRig(t, 3)
	r.opts.Profile = placement.MaxCapacity // 2+1 over three providers
	e, _ := r.init()
	files := genFiles(15, 20, "rb")
	mustPut(t, e, files)

	extra := mem.New("p3", mem.Options{Capacity: capacity})
	if err := e.AddProvider(context.Background(), extra); err != nil {
		t.Fatal(err)
	}
	if err := e.AddProvider(context.Background(), extra); err == nil {
		t.Fatal("adding the same provider twice must fail")
	}
	moved, err := e.Rebalance(context.Background(), RebalanceOptions{Threshold: -1})
	if err != nil || moved == 0 {
		t.Fatalf("rebalance moved %d: %v", moved, err)
	}
	st, _ := e.store.Stats()
	if st.ByProvider["p3"] == 0 {
		t.Fatal("new provider received nothing")
	}
	var lo, hi int64 = 1 << 62, 0
	for _, id := range []string{"p0", "p1", "p2", "p3"} {
		lo, hi = min(lo, st.ByProvider[id]), max(hi, st.ByProvider[id])
	}
	if float64(hi-lo) > 0.25*float64(hi) {
		t.Fatalf("still unbalanced: %v", st.ByProvider)
	}
	// Every chunk still has its shards in distinct domains.
	ids, _ := e.store.ChunkIDs()
	for _, id := range ids {
		ref, _, _ := e.store.Chunk(id)
		seen := map[string]bool{}
		for _, sh := range ref.Shards {
			if seen[sh.Provider] {
				t.Fatalf("chunk %s has two shards on %s after rebalance", id, sh.Provider)
			}
			seen[sh.Provider] = true
		}
	}
	r.clock.Advance(7 * time.Hour)
	if _, err := e.GC(context.Background()); err != nil {
		t.Fatal(err)
	}
	checkAll(t, e, files)
	// Losing one provider (m=1) is still fine, including the new one.
	r.faulty[0].Kill()
	checkAll(t, e, files)
}

func TestMasterKeyUnlockAndKeyCheck(t *testing.T) {
	r := newRig(t, 3)
	env, master, _, err := keys.NewEnvelope(passphrase, fastKDF(t))
	if err != nil {
		t.Fatal(err)
	}
	e, err := InitWithEnvelope(context.Background(), r.opts, env, master)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.Close()
	other, _ := keys.NewMasterKey()
	if _, err := Open(context.Background(), r.opts, UnlockWithMasterKey(other)); !errors.Is(err, keys.ErrWrongSecret) {
		t.Fatalf("wrong master key must be rejected: %v", err)
	}
	e2, err := Open(context.Background(), r.opts, UnlockWithMasterKey(master))
	if err != nil {
		t.Fatal(err)
	}
	_ = e2.Close()
}
