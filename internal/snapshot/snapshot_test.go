package snapshot

import (
	"bytes"
	"errors"
	"testing"
	"time"
)

func TestSealOpen(t *testing.T) {
	key := [32]byte{1, 2, 3}
	db := bytes.Repeat([]byte("SQLite format 3\x00 metadata "), 1000)
	now := time.Unix(1700000000, 123)
	blob, err := Seal(key, "pool-a", 42, now, db)
	if err != nil {
		t.Fatal(err)
	}
	if len(blob) >= len(db) {
		t.Fatal("snapshot should be compressed")
	}
	seq, created, got, err := Open(key, "pool-a", blob)
	if err != nil || seq != 42 || !created.Equal(now) || !bytes.Equal(got, db) {
		t.Fatalf("open: seq=%d err=%v", seq, err)
	}
	if _, _, _, err := Open(key, "pool-b", blob); !errors.Is(err, ErrInvalid) {
		t.Fatal("snapshot must be bound to its pool")
	}
	if _, _, _, err := Open([32]byte{9}, "pool-a", blob); !errors.Is(err, ErrInvalid) {
		t.Fatal("wrong key must fail")
	}
	for i := range []int{0, 8, 20, 30, len(blob) - 1} {
		bad := bytes.Clone(blob)
		bad[i] ^= 1
		if _, _, _, err := Open(key, "pool-a", bad); err == nil {
			t.Fatalf("tampering at %d undetected", i)
		}
	}
}

func TestNames(t *testing.T) {
	n := Name(7)
	if seq, ok := ParseName(n); !ok || seq != 7 {
		t.Fatalf("%s -> %d %v", n, seq, ok)
	}
	if Name(2) >= Name(10) {
		t.Fatal("names must sort by sequence")
	}
	for _, name := range []string{EnvelopeName, IdentityName, n} {
		if !IsControlObject(name) {
			t.Fatal(name)
		}
	}
	if IsControlObject("0123456789abcdef0123456789abcdef01234567") {
		t.Fatal("a shard is not a control object")
	}
	if _, ok := ParseName("waha-snapshot-x.v1"); ok {
		t.Fatal("bad name parsed")
	}
}

func FuzzOpen(f *testing.F) {
	key := [32]byte{7}
	blob, _ := Seal(key, "p", 1, time.Now(), []byte("db"))
	f.Add(blob)
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _, db, err := Open(key, "p", b)
		if err == nil && !bytes.Equal(b, blob) && !bytes.Equal(db, []byte("db")) {
			t.Fatal("forged snapshot accepted")
		}
	})
}
