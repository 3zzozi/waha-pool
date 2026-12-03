package keys

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
)

// fastKDF keeps tests quick; production uses DefaultKDFParams.
func fastKDF(t *testing.T) KDFParams {
	t.Helper()
	p, err := DefaultKDFParams()
	if err != nil {
		t.Fatal(err)
	}
	p.Time, p.MemoryKiB, p.Threads = 1, 64, 1
	return p
}

func TestEnvelopeRoundTrip(t *testing.T) {
	env, master, rk, err := NewEnvelope([]byte("correct horse battery staple"), fastKDF(t))
	if err != nil {
		t.Fatal(err)
	}

	// The envelope survives JSON (it is stored on providers that way).
	raw, err := json.Marshal(env)
	if err != nil {
		t.Fatal(err)
	}
	var loaded Envelope
	if err := json.Unmarshal(raw, &loaded); err != nil {
		t.Fatal(err)
	}

	got, err := loaded.UnlockWithPassphrase([]byte("correct horse battery staple"))
	if err != nil || got != master {
		t.Fatalf("passphrase unlock: err=%v match=%v", err, got == master)
	}
	got, err = loaded.UnlockWithRecoveryKey(rk)
	if err != nil || got != master {
		t.Fatalf("recovery unlock: err=%v match=%v", err, got == master)
	}
	if _, err := loaded.UnlockWithPassphrase([]byte("wrong")); !errors.Is(err, ErrWrongSecret) {
		t.Fatalf("wrong passphrase: got %v", err)
	}
	other, _ := NewRecoveryKey()
	if _, err := loaded.UnlockWithRecoveryKey(other); !errors.Is(err, ErrWrongSecret) {
		t.Fatalf("wrong recovery key: got %v", err)
	}
}

func TestEnvelopeHasNoPlaintextSecrets(t *testing.T) {
	env, master, rk, err := NewEnvelope([]byte("pass phrase"), fastKDF(t))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(env)
	if bytes.Contains(raw, master[:]) || bytes.Contains(raw, rk[:]) || bytes.Contains(raw, []byte("pass phrase")) {
		t.Fatal("envelope leaks a secret")
	}
}

func TestPassphraseUnicodeNormalization(t *testing.T) {
	// "é" precomposed (NFC) vs "e" + combining acute (NFD).
	nfc, nfd := "café-واحة", "café-واحة"
	env, master, _, err := NewEnvelope([]byte(nfc), fastKDF(t))
	if err != nil {
		t.Fatal(err)
	}
	got, err := env.UnlockWithPassphrase([]byte(nfd))
	if err != nil || got != master {
		t.Fatalf("NFD form should unlock an NFC passphrase: %v", err)
	}
}

func TestChangePassphraseAndRotateRecovery(t *testing.T) {
	env, master, oldRK, err := NewEnvelope([]byte("old"), fastKDF(t))
	if err != nil {
		t.Fatal(err)
	}
	if err := env.ChangePassphrase(master, []byte("new"), fastKDF(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.UnlockWithPassphrase([]byte("old")); !errors.Is(err, ErrWrongSecret) {
		t.Fatal("old passphrase still works")
	}
	if got, err := env.UnlockWithPassphrase([]byte("new")); err != nil || got != master {
		t.Fatal("new passphrase does not unlock")
	}
	newRK, err := env.RotateRecoveryKey(master)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.UnlockWithRecoveryKey(oldRK); !errors.Is(err, ErrWrongSecret) {
		t.Fatal("old recovery key still works")
	}
	if got, err := env.UnlockWithRecoveryKey(newRK); err != nil || got != master {
		t.Fatal("new recovery key does not unlock")
	}
}

func TestEnvelopeRejectsTamperedKDF(t *testing.T) {
	env, _, _, err := NewEnvelope([]byte("p"), fastKDF(t))
	if err != nil {
		t.Fatal(err)
	}
	env.KDF.MemoryKiB = 1 << 31 // would allocate 2 TiB
	if _, err := env.UnlockWithPassphrase([]byte("p")); err == nil {
		t.Fatal("expected out-of-range KDF params to be rejected")
	}
}

func TestEnvelopeBoundToPoolID(t *testing.T) {
	a, _, _, _ := NewEnvelope([]byte("p"), fastKDF(t))
	b, _, _, _ := NewEnvelope([]byte("p"), fastKDF(t))
	// Swapping a wrapped key between pools must not unlock.
	a.Passphrase = b.Passphrase
	a.KDF = b.KDF
	if _, err := a.UnlockWithPassphrase([]byte("p")); !errors.Is(err, ErrWrongSecret) {
		t.Fatal("wrapped key from another pool was accepted")
	}
}

func TestRecoveryKeyEncoding(t *testing.T) {
	rk, err := NewRecoveryKey()
	if err != nil {
		t.Fatal(err)
	}
	s := rk.Encode()
	if !strings.HasPrefix(s, "WAHA-RK1-") || strings.Count(s, "-") != 15 {
		t.Fatalf("unexpected format %q", s)
	}
	for _, variant := range []string{
		s,
		strings.ToLower(s),
		strings.ReplaceAll(s, "-", " "),
		strings.TrimPrefix(s, "WAHA-RK1-"),
		"  " + s + "\n",
	} {
		got, err := ParseRecoveryKey(variant)
		if err != nil || got != rk {
			t.Fatalf("parse %q: %v", variant, err)
		}
	}
	// A single-character typo is caught by the checksum.
	body := []byte(strings.TrimPrefix(s, "WAHA-RK1-"))
	if body[5] == 'A' {
		body[5] = 'B'
	} else {
		body[5] = 'A'
	}
	if _, err := ParseRecoveryKey(string(body)); !errors.Is(err, ErrInvalidRecoveryKey) {
		t.Fatalf("typo not detected: %v", err)
	}
}

func TestSecretsAreRedactedInFormatting(t *testing.T) {
	m, _ := NewMasterKey()
	rk, _ := NewRecoveryKey()
	k, _ := Derive(m)
	for _, s := range []string{
		fmt.Sprint(m), fmt.Sprintf("%v %s %x %+v %#v", m, m, m, m, m),
		fmt.Sprint(rk), fmt.Sprintf("%x %#v", rk, rk),
		fmt.Sprint(k), fmt.Sprintf("%+v %#v", k, k),
	} {
		if !strings.Contains(strings.ToLower(s), "redacted") && !strings.Contains(s, "7265646163746564") {
			t.Fatalf("formatting leaked a key: %q", s)
		}
	}
}

func TestDerivedKeysAreDistinctAndDeterministic(t *testing.T) {
	m, _ := NewMasterKey()
	a, _ := Derive(m)
	b, _ := Derive(m)
	if *a != *b {
		t.Fatal("derivation is not deterministic")
	}
	seen := map[[Size]byte]string{}
	for name, v := range map[string][Size]byte{
		"dedup": a.dedup, "chunkEnc": a.chunkEnc, "shardName": a.shardName,
		"metadata": a.metadata, "chunkerSeed": a.chunkerSeed, "smallFile": a.smallFileKey, "secrets": a.secrets,
	} {
		if prev, ok := seen[v]; ok {
			t.Fatalf("%s and %s are equal", name, prev)
		}
		seen[v] = name
	}

	data := []byte("hello")
	if a.ChunkID(data) == a.SmallFileID(data) {
		t.Fatal("chunk and small-file id namespaces collide")
	}
	m2, _ := NewMasterKey()
	c, _ := Derive(m2)
	if a.ChunkID(data) == c.ChunkID(data) {
		t.Fatal("chunk ids must depend on the pool key")
	}
	id := a.ChunkID(data)
	k1, _ := a.ChunkKey(id)
	k2, _ := a.ChunkKey(a.ChunkID([]byte("other")))
	if k1 == k2 {
		t.Fatal("chunk keys must be unique per chunk")
	}
	if a.ShardName(id, 0) == a.ShardName(id, 1) {
		t.Fatal("shard names must differ per index")
	}
	if a.ShardName(id, 0) != b.ShardName(id, 0) {
		t.Fatal("shard names must be deterministic")
	}
}

func TestParseChunkID(t *testing.T) {
	m, _ := NewMasterKey()
	k, _ := Derive(m)
	id := k.ChunkID([]byte("x"))
	got, err := ParseChunkID(id.String())
	if err != nil || got != id {
		t.Fatal("chunk id round trip failed")
	}
	if _, err := ParseChunkID("zz"); err == nil {
		t.Fatal("expected error")
	}
}

func FuzzParseRecoveryKey(f *testing.F) {
	rk, _ := NewRecoveryKey()
	f.Add(rk.Encode())
	f.Add("WAHA-RK1-")
	f.Add("")
	f.Add(strings.Repeat("A", 56))
	f.Fuzz(func(t *testing.T, s string) {
		k, err := ParseRecoveryKey(s)
		if err != nil {
			return
		}
		// Anything accepted must re-encode to a key that parses identically.
		again, err := ParseRecoveryKey(k.Encode())
		if err != nil || again != k {
			t.Fatalf("accepted key does not round-trip: %v", err)
		}
	})
}
