package store

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/pipeline"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "dir with space", "meta.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func cid(b byte) keys.ChunkID { return keys.ChunkID{b} }

func ref(id keys.ChunkID, provs ...string) pipeline.ChunkRef {
	r := pipeline.ChunkRef{ID: id, PlainSize: 100, SealedSize: 80, Digest: [32]byte{id[0], 1}, K: len(provs) - 1, M: 1}
	for i, p := range provs {
		r.Shards = append(r.Shards, pipeline.ShardRef{Index: i, Provider: p, Name: "s" + string(rune('a'+i)) + p, Size: 50, Checksum: [32]byte{byte(i)}})
	}
	return r
}

func TestChunkRoundTrip(t *testing.T) {
	s := openTest(t)
	want := ref(cid(1), "p0", "p1", "p2")
	want.Compressed = true
	if err := s.AddChunk(want); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.Chunk(cid(1))
	if err != nil || !ok {
		t.Fatalf("chunk missing: %v", err)
	}
	if got.Digest != want.Digest || got.K != 2 || got.M != 1 || !got.Compressed || len(got.Shards) != 3 || got.Shards[2] != want.Shards[2] {
		t.Fatalf("got %+v", got)
	}
	if _, ok, _ := s.Chunk(cid(9)); ok {
		t.Fatal("unexpected chunk")
	}
}

func TestFilesCommitReplaceDelete(t *testing.T) {
	s := openTest(t)
	_ = s.AddChunk(ref(cid(1), "p0", "p1"))
	_ = s.AddChunk(ref(cid(2), "p0", "p1"))
	mt := time.Unix(1700000000, 0)
	f := FileRecord{Path: "/docs/a.txt", Size: 150, Mode: 0o644, ModTime: mt, Extents: []pipeline.Extent{
		{Chunk: cid(1), Length: 100}, {Chunk: cid(2), Offset: 10, Length: 50},
	}}
	if err := s.CommitFiles([]FileRecord{f}); err != nil {
		t.Fatal(err)
	}
	got, ok, err := s.File("/docs/a.txt")
	if err != nil || !ok || len(got.Extents) != 2 || got.Extents[1] != f.Extents[1] || !got.ModTime.Equal(mt) {
		t.Fatalf("file: %+v %v", got, err)
	}
	// Replace with a single extent.
	f.Extents = f.Extents[:1]
	f.Size = 100
	if err := s.CommitFiles([]FileRecord{f}); err != nil {
		t.Fatal(err)
	}
	got, _, _ = s.File("/docs/a.txt")
	if len(got.Extents) != 1 || got.Size != 100 {
		t.Fatalf("replace failed: %+v", got)
	}
	list, _ := s.ListFiles("/docs/")
	if len(list) != 1 {
		t.Fatalf("list: %v", list)
	}
	if ok, _ := s.DeleteFile("/docs/a.txt"); !ok {
		t.Fatal("delete failed")
	}
	if _, ok, _ := s.File("/docs/a.txt"); ok {
		t.Fatal("file still present")
	}
}

func TestExtentsRequireExistingChunk(t *testing.T) {
	s := openTest(t)
	err := s.CommitFiles([]FileRecord{{Path: "/x", Size: 1, Extents: []pipeline.Extent{{Chunk: cid(7), Length: 1}}}})
	if err == nil {
		t.Fatal("a file must not reference a chunk that was never stored")
	}
	if _, ok, _ := s.File("/x"); ok {
		t.Fatal("failed commit left a file behind")
	}
}

func TestGCOnlyCollectsOldUnreferencedChunks(t *testing.T) {
	s := openTest(t)
	now := time.Now()
	s.SetClock(func() time.Time { return now.Add(-2 * time.Hour) })
	_ = s.AddChunk(ref(cid(1), "p0", "p1")) // old, referenced
	_ = s.AddChunk(ref(cid(2), "p0", "p1")) // old, unreferenced
	s.SetClock(func() time.Time { return now })
	_ = s.AddChunk(ref(cid(3), "p0", "p1")) // new, unreferenced (write in progress)
	_ = s.AddSmallFile(cid(50), pipeline.Extent{Chunk: cid(2), Length: 5})
	_ = s.CommitFiles([]FileRecord{{Path: "/keep", Size: 100, Extents: []pipeline.Extent{{Chunk: cid(1), Length: 100}}}})

	n, err := s.CollectUnreferenced(now.Add(-time.Hour))
	if err != nil || n != 1 {
		t.Fatalf("collected %d, err %v", n, err)
	}
	for id, want := range map[byte]bool{1: true, 2: false, 3: true} {
		if _, ok, _ := s.Chunk(cid(id)); ok != want {
			t.Fatalf("chunk %d present=%v want %v", id, ok, want)
		}
	}
	if _, ok, _ := s.SmallFile(cid(50)); ok {
		t.Fatal("small-file entry of a collected chunk must go too")
	}
	pd, _ := s.PendingDeletes(10)
	if len(pd) != 2 {
		t.Fatalf("expected 2 shard objects queued for deletion, got %v", pd)
	}
}

func TestRepairQueue(t *testing.T) {
	s := openTest(t)
	_ = s.AddChunk(ref(cid(1), "p0", "p1", "p2"))
	_ = s.AddChunk(ref(cid(2), "p1", "p2", "p0"))
	if err := s.EnqueueRepair(cid(1), 0, "corrupt"); err != nil {
		t.Fatal(err)
	}
	_ = s.EnqueueRepair(cid(1), 0, "corrupt") // duplicate is ignored
	n, err := s.EnqueueProvider("p0", "provider-dead")
	if err != nil || n != 1 { // chunk 1 idx 0 was already queued; chunk 2 idx 2 is new
		t.Fatalf("enqueued %d, err %v", n, err)
	}
	items, _ := s.DueRepairs(10)
	if len(items) != 2 {
		t.Fatalf("due: %v", items)
	}
	_ = s.RepairFailed(cid(1), 0, os.ErrDeadlineExceeded, time.Now().Add(time.Hour))
	items, _ = s.DueRepairs(10)
	if len(items) != 1 || items[0].Chunk != cid(2) {
		t.Fatalf("backed-off item should not be due: %v", items)
	}
	_ = s.RepairDone(cid(2), 2)
	if l, _ := s.RepairQueueLen(); l != 1 {
		t.Fatalf("queue len %d", l)
	}
}

func TestMoveShardQueuesOldCopy(t *testing.T) {
	s := openTest(t)
	_ = s.AddChunk(ref(cid(1), "p0", "p1"))
	if err := s.MoveShard(cid(1), 0, pipeline.ShardRef{Index: 0, Provider: "p5", Name: "new", Size: 50}); err != nil {
		t.Fatal(err)
	}
	got, _, _ := s.Chunk(cid(1))
	if got.Shards[0].Provider != "p5" {
		t.Fatal("shard not moved")
	}
	pd, _ := s.PendingDeletes(10)
	if len(pd) != 1 || pd[0].Provider != "p0" {
		t.Fatalf("old copy not queued: %v", pd)
	}
	if err := s.DeleteProvider("p5"); err == nil {
		t.Fatal("deleting a provider that holds shards must fail")
	}
}

func TestProvidersAndHealth(t *testing.T) {
	s := openTest(t)
	p, err := s.EnsureProvider("gdrive-1", "gdrive", "gdrive")
	if err != nil || p.State != "healthy" {
		t.Fatalf("%+v %v", p, err)
	}
	p.State, p.ConsecutiveFailures, p.LastError = "degraded", 2, "timeout"
	_ = s.SaveProviderHealth(p)
	_ = s.SetQuota("gdrive-1", 10, 100, false)
	got, _, _ := s.Provider("gdrive-1")
	if got.State != "degraded" || got.ConsecutiveFailures != 2 || got.QuotaTotal != 100 {
		t.Fatalf("%+v", got)
	}
	_ = s.AddHealthEvent("gdrive-1", "light-check", false, "timeout")
	ev, _ := s.RecentHealthEvents(5)
	if len(ev) != 1 || ev[0].OK {
		t.Fatalf("%+v", ev)
	}
}

func TestSnapshotAndReopen(t *testing.T) {
	s := openTest(t)
	_ = s.AddChunk(ref(cid(1), "p0", "p1"))
	_ = s.SetMeta("pool_id", "abc")
	seq, _ := s.NextSnapshotSeq()
	if seq != 1 {
		t.Fatalf("seq %d", seq)
	}
	snap := filepath.Join(t.TempDir(), "snap with space.db")
	if err := s.SnapshotTo(snap); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(snap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s2.Close() }()
	if _, ok, _ := s2.Chunk(cid(1)); !ok {
		t.Fatal("snapshot lost data")
	}
	if v, _, _ := s2.Meta("snapshot_seq"); v != "1" {
		t.Fatalf("snapshot seq %q", v)
	}
	st, _ := s2.Stats()
	if st.Chunks != 1 || st.ShardBytes != 100 {
		t.Fatalf("stats %+v", st)
	}
}

func TestMigrationsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "m.db")
	for range 3 {
		s, err := Open(path)
		if err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
	}
}
