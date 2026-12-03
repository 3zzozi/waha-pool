package secrets

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestFileStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "with space", "secrets.enc")
	s := NewFile(path, [32]byte{1})
	if _, err := s.Get("x"); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	if err := s.Set("pool/gdrive-1/token", []byte("refresh-abc")); err != nil {
		t.Fatal(err)
	}
	v, err := s.Get("pool/gdrive-1/token")
	if err != nil || string(v) != "refresh-abc" {
		t.Fatalf("%q %v", v, err)
	}
	raw, _ := os.ReadFile(path)
	if bytes.Contains(raw, []byte("refresh-abc")) {
		t.Fatal("secret stored in plaintext")
	}
	if fi, _ := os.Stat(path); os.PathSeparator == '/' && fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode().Perm())
	}
	if _, err := NewFile(path, [32]byte{2}).Get("pool/gdrive-1/token"); err == nil {
		t.Fatal("wrong key must not decrypt")
	}
	_ = s.Delete("pool/gdrive-1/token")
	if _, err := s.Get("pool/gdrive-1/token"); !errors.Is(err, ErrNotFound) {
		t.Fatal("not deleted")
	}
}

func TestAutoUsesKeyring(t *testing.T) {
	keyring.MockInit() // never touch the developer's real keyring
	file := NewFile(filepath.Join(t.TempDir(), "s.enc"), [32]byte{3})
	a := &Auto{Primary: Keyring{}, Fallback: file}
	if err := a.Set("n", []byte{0, 1, 2}); err != nil {
		t.Fatal(err)
	}
	if v, err := a.Get("n"); err != nil || !bytes.Equal(v, []byte{0, 1, 2}) {
		t.Fatalf("%v %v", v, err)
	}
	if _, err := file.Get("n"); !errors.Is(err, ErrNotFound) {
		t.Fatal("keyring available: the file must not be used")
	}
	_ = a.Delete("n")
	if _, err := a.Get("n"); !errors.Is(err, ErrNotFound) {
		t.Fatal("delete")
	}
}

func TestAutoFallsBackWhenKeyringUnavailable(t *testing.T) {
	keyring.MockInitWithError(errors.New("no secret service"))
	file := NewFile(filepath.Join(t.TempDir(), "s.enc"), [32]byte{4})
	a := &Auto{Primary: Keyring{}, Fallback: file}
	if err := a.Set("n", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if v, err := file.Get("n"); err != nil || string(v) != "v" {
		t.Fatal("fallback file not used")
	}
	if v, err := a.Get("n"); err != nil || string(v) != "v" {
		t.Fatal("read through fallback")
	}
}
