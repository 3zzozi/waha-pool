package chunk

import (
	"bytes"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"github.com/3zzozi/waha-pool/internal/compress"
	"github.com/3zzozi/waha-pool/internal/keys"
)

func setup(t testing.TB) (*keys.Keys, *compress.Compressor) {
	t.Helper()
	m, err := keys.NewMasterKey()
	if err != nil {
		t.Fatal(err)
	}
	k, err := keys.Derive(m)
	if err != nil {
		t.Fatal(err)
	}
	c, err := compress.New(compress.DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	return k, c
}

func seal(t testing.TB, k *keys.Keys, c *compress.Compressor, data []byte, opt SealOptions) *Sealed {
	t.Helper()
	s, err := Seal(k, c, k.ChunkID(data), data, opt)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestSealOpenRoundTrip(t *testing.T) {
	k, c := setup(t)
	random := make([]byte, 300<<10)
	_, _ = rand.Read(random)
	cases := map[string][]byte{
		"empty":        {},
		"tiny":         []byte("hi"),
		"compressible": []byte(strings.Repeat("oasis ", 100000)),
		"random":       random,
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			s := seal(t, k, c, data, SealOptions{})
			got, h, err := Open(k, c, s.Blob, &s.Header.ID)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, data) {
				t.Fatal("plaintext mismatch")
			}
			if h != s.Header {
				t.Fatal("header mismatch")
			}
		})
	}
}

func TestFlagsAndCompressionRecorded(t *testing.T) {
	k, c := setup(t)
	text := seal(t, k, c, []byte(strings.Repeat("abc", 50000)), SealOptions{Packed: true})
	if text.Header.Compression != CompressionZstd || text.Header.Flags&FlagPacked == 0 {
		t.Fatalf("compressible packed chunk: %+v", text.Header)
	}
	random := make([]byte, 1<<20)
	_, _ = rand.Read(random)
	raw := seal(t, k, c, random, SealOptions{})
	if raw.Header.Compression != CompressionNone || raw.Header.Flags&FlagIncompressible == 0 {
		t.Fatalf("random chunk should be raw and flagged: %+v", raw.Header)
	}
}

func TestEveryByteIsProtected(t *testing.T) {
	k, c := setup(t)
	s := seal(t, k, c, []byte(strings.Repeat("protect me ", 100)), SealOptions{})
	for i := range s.Blob {
		blob := bytes.Clone(s.Blob)
		blob[i] ^= 0x01
		if _, _, err := Open(k, c, blob, nil); err == nil {
			t.Fatalf("flipping byte %d went undetected", i)
		}
	}
	if _, _, err := Open(k, c, s.Blob[:len(s.Blob)-1], nil); err == nil {
		t.Fatal("truncation went undetected")
	}
	if _, _, err := Open(k, c, append(bytes.Clone(s.Blob), 0), nil); err == nil {
		t.Fatal("extension went undetected")
	}
}

func TestWrongKeyAndWrongChunk(t *testing.T) {
	k, c := setup(t)
	other, _ := setup(t)
	s := seal(t, k, c, []byte("secret data"), SealOptions{})
	if _, _, err := Open(other, c, s.Blob, nil); !errors.Is(err, ErrTampered) {
		t.Fatalf("wrong pool key: %v", err)
	}
	wrongID := k.ChunkID([]byte("something else"))
	if _, _, err := Open(k, c, s.Blob, &wrongID); !errors.Is(err, ErrFormat) {
		t.Fatalf("wrong expected id: %v", err)
	}
}

func TestNoncesAreUnique(t *testing.T) {
	k, c := setup(t)
	data := []byte("same data")
	a := seal(t, k, c, data, SealOptions{})
	b := seal(t, k, c, data, SealOptions{})
	if a.Header.Nonce == b.Header.Nonce {
		t.Fatal("nonce reused")
	}
	if bytes.Equal(a.Blob, b.Blob) {
		t.Fatal("two seals of the same data must differ")
	}
}

func TestHeaderRejectsInconsistentSizes(t *testing.T) {
	h := Header{Version: Version1, Cipher: CipherXChaCha20Poly1305, PlainSize: 10, StoredSize: 100}
	if _, err := ParseHeader(h.Marshal()); err == nil {
		t.Fatal("stored > plain+tag must be rejected")
	}
	h = Header{Version: Version1, Cipher: CipherXChaCha20Poly1305, PlainSize: MaxPlainSize + 1, StoredSize: 16}
	if _, err := ParseHeader(h.Marshal()); err == nil {
		t.Fatal("oversized plaintext must be rejected")
	}
	h = Header{Version: 2, Cipher: CipherXChaCha20Poly1305, PlainSize: 0, StoredSize: 16}
	if _, err := ParseHeader(h.Marshal()); err == nil {
		t.Fatal("future version must be rejected")
	}
}

func FuzzParseHeader(f *testing.F) {
	k, c := setup(f)
	s, _ := Seal(k, c, k.ChunkID([]byte("seed")), []byte("seed"), SealOptions{})
	f.Add(s.Blob[:HeaderSize])
	f.Add([]byte{})
	f.Add([]byte(Magic))
	f.Add(bytes.Repeat([]byte{0xff}, HeaderSize))
	f.Fuzz(func(t *testing.T, b []byte) {
		h, err := ParseHeader(b)
		if err != nil {
			return
		}
		// Anything accepted must re-encode to the same bytes.
		if !bytes.Equal(h.Marshal(), b[:HeaderSize]) {
			t.Fatal("accepted header does not round-trip")
		}
	})
}

func FuzzOpen(f *testing.F) {
	k, c := setup(f)
	s, _ := Seal(k, c, k.ChunkID([]byte("seed data")), []byte("seed data"), SealOptions{})
	f.Add(s.Blob)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		// Must never panic; any modification of a valid blob must fail.
		got, _, err := Open(k, c, b, nil)
		if err == nil && !bytes.Equal(b, s.Blob) {
			t.Fatalf("forged blob accepted: %q", got)
		}
	})
}
