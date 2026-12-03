package compress

import (
	"bytes"
	"crypto/rand"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func mustNew(t *testing.T, cfg Config) *Compressor {
	t.Helper()
	c, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestCompressibleRoundTrip(t *testing.T) {
	c := mustNew(t, DefaultConfig())
	data := []byte(strings.Repeat("waha pool keeps your files safe. ", 20000))
	out, d := c.Compress(data, "notes.txt")
	if d != Compressed || len(out) >= len(data)/4 {
		t.Fatalf("expected strong compression, got %s (%d -> %d)", d, len(data), len(out))
	}
	back, err := c.Decompress(out, len(data))
	if err != nil || !bytes.Equal(back, data) {
		t.Fatalf("round trip failed: %v", err)
	}
}

func TestIncompressibleDetection(t *testing.T) {
	c := mustNew(t, DefaultConfig())
	random := randomBytes(1 << 20)

	if out, d := c.Compress(random, "data.bin"); d != SkippedBySample || !bytes.Equal(out, random) {
		t.Fatalf("random data: got %s", d)
	}
	text := []byte(strings.Repeat("abc", 100000))
	if _, d := c.Compress(text, "IMG_0001.JPG"); d != SkippedByType {
		t.Fatalf("known type: got %s", d)
	}
	// Small random data is below the sample threshold, so it is tried and
	// then rejected for lack of gain.
	if _, d := c.Compress(randomBytes(10<<10), ""); d != SkippedNoGain {
		t.Fatalf("small random: got %s", d)
	}
	if _, d := c.Compress([]byte("tiny"), ""); d != SkippedTooSmall {
		t.Fatalf("tiny: got %s", d)
	}
}

func TestModes(t *testing.T) {
	text := []byte(strings.Repeat("hello ", 50000))
	never := mustNew(t, Config{Mode: Never})
	if _, d := never.Compress(text, ""); d != SkippedByMode {
		t.Fatalf("never: %s", d)
	}
	always := mustNew(t, Config{Mode: Always})
	if _, d := always.Compress(text, "photo.jpg"); d != Compressed {
		t.Fatalf("always ignores type hints: %s", d)
	}
	fast := mustNew(t, FastConfig())
	if _, d := fast.Compress(text, ""); d != Compressed {
		t.Fatalf("fast: %s", d)
	}
	if _, err := New(Config{Level: 99}); err == nil {
		t.Fatal("expected level error")
	}
	if _, err := New(Config{Mode: "sometimes"}); err == nil {
		t.Fatal("expected mode error")
	}
}

func TestDecompressGuards(t *testing.T) {
	c := mustNew(t, Config{MaxDecodedSize: 1 << 20})
	// A zip bomb: 64 MiB of zeros compresses to a few KiB.
	enc, _ := zstd.NewWriter(nil)
	bomb := enc.EncodeAll(make([]byte, 64<<20), nil)
	if _, err := c.Decompress(bomb, 64<<20); err == nil {
		t.Fatal("declared size above limit must be rejected")
	}
	if _, err := c.Decompress(bomb, 1000); err == nil {
		t.Fatal("output larger than declared size must be rejected")
	}
	small := enc.EncodeAll([]byte("hello world hello world"), nil)
	if _, err := c.Decompress(small, 5); err == nil {
		t.Fatal("size mismatch must be rejected")
	}
	if _, err := c.Decompress([]byte("not zstd at all"), 10); err == nil {
		t.Fatal("garbage must be rejected")
	}
}

func TestIsKnownCompressed(t *testing.T) {
	for name, want := range map[string]bool{
		"a.ZIP": true, "movie.mkv": true, "dir/x.tar.gz": true,
		"notes.txt": false, "db.sqlite": false, "": false, "noext": false,
	} {
		if got := IsKnownCompressed(name); got != want {
			t.Errorf("%q: got %v want %v", name, got, want)
		}
	}
}
