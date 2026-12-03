package chunker

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"io"
	"math/rand/v2"
	"testing"
)

// testConfig uses small chunks so tests run fast: 4–32 KiB, ~8 KiB average.
func testConfig() Config { return Config{MinSize: 4 << 10, MaxSize: 32 << 10, AverageBits: 13} }

func pol(t *testing.T, seed byte) interface{ Irreducible() bool } {
	t.Helper()
	p, err := Polynomial([32]byte{seed})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func split(t *testing.T, data []byte, seed byte, cfg Config) [][]byte {
	t.Helper()
	p, err := Polynomial([32]byte{seed})
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSplitter(bytes.NewReader(data), p, cfg)
	if err != nil {
		t.Fatal(err)
	}
	var out [][]byte
	for {
		c, err := s.Next()
		if errors.Is(err, io.EOF) {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, bytes.Clone(c))
	}
}

func pseudoRandom(n int, seed uint64) []byte {
	r := rand.New(rand.NewPCG(seed, seed)) //nolint:gosec // test data
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

func TestPolynomialDeterministicAndIrreducible(t *testing.T) {
	a, b, c := pol(t, 1), pol(t, 1), pol(t, 2)
	if a != b {
		t.Fatal("polynomial must be deterministic for a seed")
	}
	if a == c {
		t.Fatal("different seeds should give different polynomials")
	}
	if !a.Irreducible() || !c.Irreducible() {
		t.Fatal("polynomial must be irreducible")
	}
}

func TestChunksReassembleAndRespectBounds(t *testing.T) {
	cfg := testConfig()
	data := pseudoRandom(1<<20, 7)
	chunks := split(t, data, 1, cfg)
	if !bytes.Equal(bytes.Join(chunks, nil), data) {
		t.Fatal("chunks do not reassemble")
	}
	for i, c := range chunks {
		last := i == len(chunks)-1
		if len(c) > int(cfg.MaxSize) || (!last && len(c) < int(cfg.MinSize)) {
			t.Fatalf("chunk %d has size %d outside [%d,%d]", i, len(c), cfg.MinSize, cfg.MaxSize)
		}
	}
	avg := len(data) / len(chunks)
	if avg < int(cfg.MinSize) || avg > int(cfg.MaxSize) {
		t.Fatalf("average chunk size %d is off", avg)
	}
}

func TestShiftResistance(t *testing.T) {
	cfg := testConfig()
	data := pseudoRandom(2<<20, 9)
	shifted := append([]byte("a few inserted bytes"), data...)

	set := map[[32]byte]bool{}
	for _, c := range split(t, data, 3, cfg) {
		set[sha256.Sum256(c)] = true
	}
	after := split(t, shifted, 3, cfg)
	shared := 0
	for _, c := range after {
		if set[sha256.Sum256(c)] {
			shared++
		}
	}
	// Only the first chunk or two should change.
	if shared < len(after)-2 {
		t.Fatalf("only %d of %d chunks survived a prefix insertion", shared, len(after))
	}
}

func TestDifferentSeedsGiveDifferentBoundaries(t *testing.T) {
	data := pseudoRandom(1<<20, 11)
	a := split(t, data, 1, testConfig())
	b := split(t, data, 2, testConfig())
	if len(a) == len(b) {
		same := true
		for i := range a {
			if len(a[i]) != len(b[i]) {
				same = false
				break
			}
		}
		if same {
			t.Fatal("boundaries should depend on the secret seed")
		}
	}
}

func TestEmptyInputAndBadConfig(t *testing.T) {
	if got := split(t, nil, 1, testConfig()); len(got) != 0 {
		t.Fatalf("empty input produced %d chunks", len(got))
	}
	for _, c := range []Config{
		{MinSize: 10, MaxSize: 100, AverageBits: 8},
		{MinSize: 100, MaxSize: 10, AverageBits: 8},
		{MinSize: 100, MaxSize: 1000, AverageBits: 40},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("config %+v should be invalid", c)
		}
	}
	if err := DefaultConfig().Validate(); err != nil {
		t.Fatal(err)
	}
}
