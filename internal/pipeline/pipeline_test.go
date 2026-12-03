package pipeline

import (
	"bytes"
	"context"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/3zzozi/waha-pool/internal/chunker"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/localdir"
	"github.com/3zzozi/waha-pool/internal/providers/mem"
)

// testConfig uses tiny chunks and packs so tests exercise many chunks fast.
func testConfig(k, m int) Config {
	c := DefaultConfig(k, m)
	c.Chunking = chunker.Config{MinSize: 2 << 10, MaxSize: 16 << 10, AverageBits: 12}
	c.PackThreshold = 4 << 10
	c.PackTarget = 16 << 10
	return c
}

type rig struct {
	pool  *Pool
	idx   *MemIndex
	mems  []*mem.Provider
	provs []providers.Provider
	keys  *keys.Keys
}

func newRig(t testing.TB, k, m, nProviders int) *rig {
	t.Helper()
	master, err := keys.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	ks, err := keys.Derive(master)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{idx: NewMemIndex(), keys: ks}
	for i := range nProviders {
		p := mem.New(fmt.Sprintf("p%d", i), mem.Options{})
		r.mems = append(r.mems, p)
		r.provs = append(r.provs, p)
	}
	r.pool, err = New(ks, r.provs, r.idx, testConfig(k, m))
	if err != nil {
		t.Fatal(err)
	}
	return r
}

type testFile struct {
	name string
	data []byte
}

func genData(rng *rand.Rand, kind, size int) []byte {
	b := make([]byte, size)
	switch kind {
	case 0: // random (incompressible)
		for i := range b {
			b[i] = byte(rng.Uint32())
		}
	case 1: // text-like (compressible)
		words := []string{"waha ", "pool ", "oasis ", "واحة ", "data ", "\n"}
		var sb strings.Builder
		for sb.Len() < size {
			sb.WriteString(words[rng.IntN(len(words))])
		}
		copy(b, sb.String())
	case 2: // zeros
	}
	return b
}

func writeAll(t testing.TB, p *Pool, files []testFile) ([]*File, Stats) {
	t.Helper()
	w := p.NewWriter(context.Background())
	out := make([]*File, len(files))
	for i, f := range files {
		res, err := w.Add(f.name, bytes.NewReader(f.data))
		if err != nil {
			t.Fatalf("add %s: %v", f.name, err)
		}
		out[i] = res
	}
	if err := w.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	return out, w.Stats()
}

func readBack(t testing.TB, p *Pool, files []testFile, results []*File) ReadReport {
	t.Helper()
	var all ReadReport
	for i, f := range files {
		var buf bytes.Buffer
		rep, err := p.ReadFile(context.Background(), results[i], &buf)
		all.Missing = append(all.Missing, rep.Missing...)
		all.Corrupt = append(all.Corrupt, rep.Corrupt...)
		if err != nil {
			t.Fatalf("read %s: %v", f.name, err)
		}
		if !bytes.Equal(buf.Bytes(), f.data) {
			t.Fatalf("read %s: content mismatch (%d vs %d bytes)", f.name, buf.Len(), len(f.data))
		}
	}
	return all
}

// TestRoundTripSurvivesLosingMProviders is the core property: for random
// profiles and random files, everything reads back exactly, both normally
// and after up to m whole providers are wiped or corrupted.
func TestRoundTripSurvivesLosingMProviders(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		k := rapid.IntRange(1, 5).Draw(rt, "k")
		m := rapid.IntRange(0, 3).Draw(rt, "m")
		extra := rapid.IntRange(0, 2).Draw(rt, "extra")
		r := newRig(t, k, m, k+m+extra)
		rng := rand.New(rand.NewPCG(rapid.Uint64().Draw(rt, "seed"), 1)) //nolint:gosec // test data

		n := rapid.IntRange(1, 12).Draw(rt, "files")
		var files []testFile
		for i := range n {
			var data []byte
			if i > 0 && rapid.IntRange(0, 5).Draw(rt, "dupChance") == 0 {
				data = bytes.Clone(files[rapid.IntRange(0, i-1).Draw(rt, "dupOf")].data)
			} else {
				size := rapid.SampledFrom([]int{0, 1, 100, 3000, 4096, 4097, 20_000, 90_000}).Draw(rt, "size")
				data = genData(rng, rapid.IntRange(0, 2).Draw(rt, "kind"), size)
			}
			files = append(files, testFile{name: fmt.Sprintf("f%d.bin", i), data: data})
		}

		results, _ := writeAll(t, r.pool, files)
		readBack(t, r.pool, files, results)

		// Damage up to m providers: wipe some, corrupt every object on others.
		damaged := rapid.SliceOfNDistinct(rapid.IntRange(0, len(r.mems)-1), 0, m, rapid.ID[int]).Draw(rt, "damaged")
		for _, d := range damaged {
			if rapid.Bool().Draw(rt, "wipe") {
				r.mems[d].Wipe()
				continue
			}
			for _, name := range r.mems[d].Names() {
				r.mems[d].Mutate(name, func(b []byte) []byte { b[len(b)/2] ^= 0x40; return b })
			}
		}
		rep := readBack(t, r.pool, files, results)
		if len(damaged) == 0 && rep.Damaged() {
			rt.Fatalf("undamaged pool reported damage: %+v", rep)
		}
	})
}

func TestEachShardOnDistinctProvider(t *testing.T) {
	r := newRig(t, 3, 2, 7)
	files := []testFile{{"big.bin", genData(rand.New(rand.NewPCG(1, 2)), 0, 200_000)}} //nolint:gosec // test data
	writeAll(t, r.pool, files)
	chunks := r.idx.Chunks()
	if len(chunks) < 5 {
		t.Fatalf("expected many chunks, got %d", len(chunks))
	}
	used := map[string]int{}
	for _, c := range chunks {
		seen := map[string]bool{}
		for _, s := range c.Shards {
			if seen[s.Provider] {
				t.Fatalf("chunk %s has two shards on %s", c.ID, s.Provider)
			}
			seen[s.Provider] = true
			used[s.Provider]++
		}
	}
	if len(used) != 7 {
		t.Fatalf("placement should spread over all 7 providers, used %v", used)
	}
}

func TestTooManyLossesFailLoudly(t *testing.T) {
	r := newRig(t, 2, 1, 3)
	files := []testFile{{"a.txt", genData(rand.New(rand.NewPCG(3, 4)), 1, 50_000)}} //nolint:gosec // test data
	results, _ := writeAll(t, r.pool, files)
	r.mems[0].Wipe()
	r.mems[1].Wipe()
	if _, err := r.pool.ReadFile(context.Background(), results[0], &bytes.Buffer{}); err == nil {
		t.Fatal("reading with more than m providers lost must fail, not return wrong data")
	}
}

func TestDedupAcrossSessions(t *testing.T) {
	r := newRig(t, 2, 1, 3)
	rng := rand.New(rand.NewPCG(5, 6)) //nolint:gosec // test data
	big := genData(rng, 0, 120_000)
	small := genData(rng, 1, 1000)
	files := []testFile{{"big", big}, {"small", small}}
	writeAll(t, r.pool, files)
	before := countObjects(r)

	// Same content under new names, in a new session.
	again, stats := writeAll(t, r.pool, []testFile{{"big-copy", big}, {"small-copy", small}})
	if stats.ChunksNew != 0 {
		t.Fatalf("duplicate data stored %d new chunks", stats.ChunksNew)
	}
	if stats.SmallFilesDeduped != 1 {
		t.Fatalf("small file not deduplicated: %+v", stats)
	}
	if countObjects(r) != before {
		t.Fatal("duplicate data created new objects")
	}
	readBack(t, r.pool, []testFile{{"big-copy", big}, {"small-copy", small}}, again)
}

func TestSmallFilesArePacked(t *testing.T) {
	r := newRig(t, 2, 1, 3)
	rng := rand.New(rand.NewPCG(7, 8)) //nolint:gosec // test data
	var files []testFile
	for i := range 500 {
		files = append(files, testFile{fmt.Sprintf("tiny-%d.txt", i), genData(rng, 0, 50+rng.IntN(400))})
	}
	results, stats := writeAll(t, r.pool, files)
	// ~125 KB of tiny files in 16 KiB packs → about 8 chunks, not 500.
	if stats.ChunksNew > 12 {
		t.Fatalf("500 tiny files produced %d chunks; packing is not working", stats.ChunksNew)
	}
	readBack(t, r.pool, files, results)
}

func TestCompressionAndRawChunks(t *testing.T) {
	r := newRig(t, 2, 1, 3)
	rng := rand.New(rand.NewPCG(9, 10)) //nolint:gosec // test data
	text := genData(rng, 1, 100_000)
	_, stats := writeAll(t, r.pool, []testFile{{"notes.txt", text}})
	if stats.BytesSealed >= stats.BytesNew/2 {
		t.Fatalf("text should compress well: %d plain → %d sealed", stats.BytesNew, stats.BytesSealed)
	}
	r2 := newRig(t, 2, 1, 3)
	_, stats = writeAll(t, r2.pool, []testFile{{"photo.jpg", genData(rng, 0, 100_000)}})
	if stats.ChunksRaw != stats.ChunksNew {
		t.Fatalf("random data should be stored raw: %+v", stats)
	}
}

func TestFallbackWhenProviderFull(t *testing.T) {
	master, _ := keys.NewMasterKey()
	ks, _ := keys.Derive(master)
	full := mem.New("full", mem.Options{Capacity: 1}) // can't take any shard
	provs := []providers.Provider{full, mem.New("a", mem.Options{}), mem.New("b", mem.Options{}), mem.New("c", mem.Options{})}
	p, err := New(ks, provs, NewMemIndex(), testConfig(2, 1))
	if err != nil {
		t.Fatal(err)
	}
	files := []testFile{{"x", genData(rand.New(rand.NewPCG(1, 1)), 0, 60_000)}} //nolint:gosec // test data
	results, _ := writeAll(t, p, files)
	readBack(t, p, files, results)
	if len(full.Names()) != 0 {
		t.Fatal("full provider should hold nothing")
	}
}

func TestWriteFailsWhenNotEnoughSpace(t *testing.T) {
	master, _ := keys.NewMasterKey()
	ks, _ := keys.Derive(master)
	var provs []providers.Provider
	for i := range 3 {
		provs = append(provs, mem.New(fmt.Sprintf("p%d", i), mem.Options{Capacity: 20_000}))
	}
	idx := NewMemIndex()
	p, _ := New(ks, provs, idx, testConfig(2, 1))
	w := p.NewWriter(context.Background())
	_, _ = w.Add("big", bytes.NewReader(genData(rand.New(rand.NewPCG(2, 2)), 0, 200_000))) //nolint:gosec // test data
	if err := w.Close(); err == nil {
		t.Fatal("expected an out-of-space error")
	}
}

func TestNeedsEnoughFailureDomains(t *testing.T) {
	master, _ := keys.NewMasterKey()
	ks, _ := keys.Derive(master)
	// Two accounts at the "same provider" are one failure domain.
	provs := []providers.Provider{
		mem.New("gdrive-1", mem.Options{Domain: "gdrive"}),
		mem.New("gdrive-2", mem.Options{Domain: "gdrive"}),
		mem.New("b2-1", mem.Options{Domain: "b2"}),
	}
	if _, err := New(ks, provs, NewMemIndex(), testConfig(2, 1)); err == nil {
		t.Fatal("2+1 needs 3 failure domains; two accounts at one provider count once")
	}
	if _, err := New(ks, provs, NewMemIndex(), testConfig(1, 1)); err != nil {
		t.Fatalf("1+1 over 2 domains should work: %v", err)
	}
}

func TestLocalDirEndToEnd(t *testing.T) {
	master, _ := keys.NewMasterKey()
	ks, _ := keys.Derive(master)
	base := filepath.Join(t.TempDir(), "pool with spaces")
	var provs []providers.Provider
	for i := range 4 {
		p, err := localdir.New(fmt.Sprintf("disk%d", i), filepath.Join(base, fmt.Sprintf("disk %d", i)), localdir.Options{})
		if err != nil {
			t.Fatal(err)
		}
		provs = append(provs, p)
	}
	pool, err := New(ks, provs, NewMemIndex(), testConfig(2, 2))
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(11, 12)) //nolint:gosec // test data
	files := []testFile{
		{"report.txt", genData(rng, 1, 70_000)},
		{"image.png", genData(rng, 0, 70_000)},
		{"tiny.md", []byte("# واحة\n")},
		{"empty", nil},
	}
	results, _ := writeAll(t, pool, files)
	readBack(t, pool, files, results)
}

func TestReadReportsDamage(t *testing.T) {
	r := newRig(t, 2, 2, 4)
	files := []testFile{{"a", genData(rand.New(rand.NewPCG(13, 14)), 0, 10_000)}} //nolint:gosec // test data
	results, _ := writeAll(t, r.pool, files)
	// Damage two data shards so parity must be used.
	c := r.idx.Chunks()[0]
	byID := map[string]*mem.Provider{}
	for _, p := range r.mems {
		byID[p.ID()] = p
	}
	_ = byID[c.Shards[0].Provider].Delete(context.Background(), c.Shards[0].Name)
	byID[c.Shards[1].Provider].Mutate(c.Shards[1].Name, func(b []byte) []byte { b[len(b)-1] ^= 1; return b })
	rep := readBack(t, r.pool, files, results)
	if len(rep.Missing) != 1 || rep.Missing[0] != 0 || len(rep.Corrupt) != 1 || rep.Corrupt[0] != 1 {
		t.Fatalf("unexpected report %+v", rep)
	}
}

func TestShardNamesAreOpaque(t *testing.T) {
	r := newRig(t, 2, 1, 3)
	writeAll(t, r.pool, []testFile{{"Secret Plans.docx", genData(rand.New(rand.NewPCG(1, 3)), 1, 30_000)}}) //nolint:gosec // test data
	for _, p := range r.mems {
		for _, name := range p.Names() {
			if strings.Contains(strings.ToLower(name), "secret") || len(name) != 40 {
				t.Fatalf("shard name %q is not opaque", name)
			}
		}
	}
}

func countObjects(r *rig) int {
	n := 0
	for _, p := range r.mems {
		n += len(p.Names())
	}
	return n
}

// BenchmarkWriteRead uses production chunk sizes and a 4+2 profile over
// in-memory providers, so it measures the CPU cost of the pipeline itself.
func BenchmarkWriteRead(b *testing.B) {
	for _, kind := range []struct {
		name string
		kind int
	}{{"random", 0}, {"text", 1}} {
		b.Run(kind.name, func(b *testing.B) {
			data := genData(rand.New(rand.NewPCG(1, 1)), kind.kind, 64<<20) //nolint:gosec // test data
			b.SetBytes(int64(len(data)))
			for b.Loop() {
				master, _ := keys.NewMasterKey()
				ks, _ := keys.Derive(master)
				var provs []providers.Provider
				for i := range 6 {
					provs = append(provs, mem.New(fmt.Sprintf("p%d", i), mem.Options{}))
				}
				p, err := New(ks, provs, NewMemIndex(), DefaultConfig(4, 2))
				if err != nil {
					b.Fatal(err)
				}
				results, _ := writeAll(b, p, []testFile{{"f", data}})
				var buf bytes.Buffer
				if _, err := p.ReadFile(context.Background(), results[0], &buf); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
