// Package chunker splits files into content-defined chunks using restic's
// Rabin-fingerprint chunker. Boundaries depend on content, so inserting or
// deleting bytes near the start of a file only changes nearby chunks and the
// rest still deduplicate.
//
// The chunker's polynomial is derived from a secret pool key, so chunk
// boundaries (and therefore chunk sizes visible to providers) can't be used to
// fingerprint known files.
package chunker

import (
	"errors"
	"fmt"
	"io"

	rchunker "github.com/restic/chunker"
	"golang.org/x/crypto/chacha20"
)

// Config sets chunk size boundaries. With min 2 MiB, average bits 22 (4 MiB
// expected beyond the minimum) and max 8 MiB, chunks are mostly 4–8 MiB.
type Config struct {
	MinSize     uint
	MaxSize     uint
	AverageBits int
}

// DefaultConfig returns the production chunk sizes.
func DefaultConfig() Config {
	return Config{MinSize: 2 << 20, MaxSize: 8 << 20, AverageBits: 22}
}

// Validate checks the configuration.
func (c Config) Validate() error {
	switch {
	case c.MinSize < 64:
		return errors.New("chunker: min size must be at least 64 bytes")
	case c.MaxSize < c.MinSize:
		return errors.New("chunker: max size must be >= min size")
	case c.AverageBits < 6 || c.AverageBits > 30:
		return fmt.Errorf("chunker: average bits %d out of range 6–30", c.AverageBits)
	}
	return nil
}

// Polynomial derives the chunker's irreducible polynomial deterministically
// from a secret seed (keys.Keys.ChunkerSeed).
func Polynomial(seed [32]byte) (rchunker.Pol, error) {
	var nonce [chacha20.NonceSize]byte
	stream, err := chacha20.NewUnauthenticatedCipher(seed[:], nonce[:])
	if err != nil {
		return 0, err
	}
	return rchunker.DerivePolynomial(&keystream{c: stream})
}

// keystream is an endless deterministic byte source.
type keystream struct{ c *chacha20.Cipher }

func (k *keystream) Read(p []byte) (int, error) {
	clear(p)
	k.c.XORKeyStream(p, p)
	return len(p), nil
}

// Splitter yields the chunks of one stream.
type Splitter struct {
	c   *rchunker.Chunker
	buf []byte
}

// NewSplitter returns a Splitter reading from r.
func NewSplitter(r io.Reader, pol rchunker.Pol, cfg Config) (*Splitter, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	c := rchunker.New(r, pol,
		rchunker.WithBoundaries(cfg.MinSize, cfg.MaxSize),
		rchunker.WithAverageBits(cfg.AverageBits),
	)
	return &Splitter{c: c, buf: make([]byte, cfg.MaxSize)}, nil
}

// Next returns the next chunk, or io.EOF at the end. The returned slice is
// only valid until the next call; copy it to keep it.
func (s *Splitter) Next() ([]byte, error) {
	ch, err := s.c.Next(s.buf)
	if err != nil {
		return nil, err
	}
	return ch.Data, nil
}
