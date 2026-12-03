package erasure

import (
	"bytes"
	"crypto/rand"
	"errors"
	"testing"

	"pgregory.net/rapid"
)

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func blobsOf(shards []Shard) [][]byte {
	out := make([][]byte, len(shards))
	for i, s := range shards {
		out[i] = bytes.Clone(s.Blob)
	}
	return out
}

func TestEncodeDecodeLosingAnyM(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		k := rapid.IntRange(1, 8).Draw(t, "k")
		m := rapid.IntRange(0, 4).Draw(t, "m")
		size := rapid.IntRange(1, 200_000).Draw(t, "size")
		data := randomBytes(size)

		c, err := NewCodec(k, m)
		if err != nil {
			t.Fatal(err)
		}
		shards, err := c.Encode(data)
		if err != nil {
			t.Fatal(err)
		}
		if len(shards) != k+m {
			t.Fatalf("got %d shards", len(shards))
		}
		blobs := blobsOf(shards)
		// Lose up to m shards (deleted or corrupted).
		lost := rapid.SliceOfNDistinct(rapid.IntRange(0, k+m-1), 0, m, rapid.ID[int]).Draw(t, "lost")
		for _, i := range lost {
			if rapid.Bool().Draw(t, "corrupt") {
				blobs[i][len(blobs[i])-1] ^= 0xff
			} else {
				blobs[i] = nil
			}
		}
		got, _, err := c.Decode(blobs, &shards[0].Header.ChunkDigest)
		if err != nil {
			t.Fatalf("decode after losing %v: %v", lost, err)
		}
		if !bytes.Equal(got, data) {
			t.Fatal("data mismatch")
		}
	})
}

func TestTooManyLosses(t *testing.T) {
	c, _ := NewCodec(4, 2)
	shards, _ := c.Encode(randomBytes(10_000))
	blobs := blobsOf(shards)
	blobs[0], blobs[2], blobs[5] = nil, nil, nil
	if _, _, err := c.Decode(blobs, nil); !errors.Is(err, ErrTooFewShards) {
		t.Fatalf("expected ErrTooFewShards, got %v", err)
	}
}

func TestCorruptionDetectedAndReported(t *testing.T) {
	c, _ := NewCodec(3, 2)
	data := randomBytes(50_000)
	shards, _ := c.Encode(data)
	blobs := blobsOf(shards)
	blobs[1][ShardHeaderSize+10] ^= 1 // payload corruption
	blobs[4][5] ^= 1                  // header corruption
	got, rep, err := c.Decode(blobs, nil)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("decode: %v", err)
	}
	if len(rep.Invalid) != 2 {
		t.Fatalf("expected 2 invalid shards, got %v", rep.Invalid)
	}
	if _, err := VerifyShard(blobs[1]); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("VerifyShard: %v", err)
	}
}

func TestShardsFromDifferentSealsAreNotMixed(t *testing.T) {
	c, _ := NewCodec(2, 1)
	a, _ := c.Encode(randomBytes(1000))
	b, _ := c.Encode(randomBytes(1000))
	mixed := [][]byte{a[0].Blob, b[1].Blob, nil}
	if _, _, err := c.Decode(mixed, nil); !errors.Is(err, ErrTooFewShards) {
		t.Fatalf("mixing seals must fail, got %v", err)
	}
	// With the expected digest, the right seal wins even if outnumbered.
	mixed = [][]byte{a[0].Blob, b[1].Blob, b[2].Blob}
	if _, _, err := c.Decode(mixed, &a[0].Header.ChunkDigest); !errors.Is(err, ErrTooFewShards) {
		t.Fatalf("wrong-seal shards must be rejected: %v", err)
	}
}

func TestShardInWrongSlotRejected(t *testing.T) {
	c, _ := NewCodec(2, 1)
	s, _ := c.Encode(randomBytes(1000))
	swapped := [][]byte{s[1].Blob, s[0].Blob, s[2].Blob}
	_, rep, err := c.Decode(swapped, nil)
	if !errors.Is(err, ErrTooFewShards) || len(rep.Invalid) != 2 {
		t.Fatalf("swapped shards: err=%v invalid=%v", err, rep.Invalid)
	}
}

func TestRebuild(t *testing.T) {
	c, _ := NewCodec(4, 2)
	data := randomBytes(123_456)
	shards, _ := c.Encode(data)
	blobs := blobsOf(shards)
	blobs[1], blobs[4] = nil, nil
	rebuilt, err := c.Rebuild(blobs, &shards[0].Header.ChunkDigest, []int{1, 4})
	if err != nil {
		t.Fatal(err)
	}
	// Rebuilt shards are byte-identical to the originals.
	for _, i := range []int{1, 4} {
		if !bytes.Equal(rebuilt[i].Blob, shards[i].Blob) {
			t.Fatalf("rebuilt shard %d differs", i)
		}
	}
}

func TestInvalidProfiles(t *testing.T) {
	for _, km := range [][2]int{{0, 1}, {1, -1}, {60, 10}} {
		if _, err := NewCodec(km[0], km[1]); err == nil {
			t.Errorf("k=%d m=%d should be rejected", km[0], km[1])
		}
	}
}

func FuzzParseShardHeader(f *testing.F) {
	c, _ := NewCodec(2, 1)
	s, _ := c.Encode([]byte("seed shard data"))
	f.Add(s[0].Blob)
	f.Add([]byte{})
	f.Add([]byte(ShardMagic))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, err := ParseShardHeader(b)
		if err != nil {
			return
		}
		if !bytes.Equal(h.Marshal(), b[:ShardHeaderSize]) {
			t.Fatal("accepted header does not round-trip")
		}
		_, _ = VerifyShard(b)
	})
}
