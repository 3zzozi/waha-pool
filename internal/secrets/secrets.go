// Package secrets stores provider credentials and tokens. The OS keyring
// (macOS Keychain, Windows Credential Manager, Secret Service on Linux) is
// used when available; otherwise a file encrypted with a key derived from
// the pool's master key, readable only by the user (mode 0600), is used.
//
// Secrets never go into the config file, the metadata database, logs or the
// repository.
package secrets

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"

	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/chacha20poly1305"
)

// ErrNotFound means no secret is stored under that name.
var ErrNotFound = errors.New("secret not found")

// Store keeps named secrets.
type Store interface {
	Get(name string) ([]byte, error)
	Set(name string, value []byte) error
	Delete(name string) error
}

// Service is the keyring service name.
const Service = "waha-pool"

// Keyring stores secrets in the OS keyring.
type Keyring struct{}

func (Keyring) Get(name string) ([]byte, error) {
	v, err := keyring.Get(Service, name)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(v)
}

func (Keyring) Set(name string, value []byte) error {
	return keyring.Set(Service, name, base64.StdEncoding.EncodeToString(value))
}

func (Keyring) Delete(name string) error {
	err := keyring.Delete(Service, name)
	if errors.Is(err, keyring.ErrNotFound) {
		return nil
	}
	return err
}

// File stores secrets in one encrypted JSON file.
type File struct {
	path string
	key  [32]byte
	mu   sync.Mutex
}

// NewFile returns a file-backed store at path, encrypted with key.
func NewFile(path string, key [32]byte) *File { return &File{path: path, key: key} }

type fileEntry struct {
	Nonce []byte `json:"n"`
	Data  []byte `json:"d"`
}

func (f *File) load() (map[string]fileEntry, error) {
	raw, err := os.ReadFile(f.path)
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]fileEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	m := map[string]fileEntry{}
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("secrets: %s is corrupt: %w", f.path, err)
	}
	return m, nil
}

func (f *File) save(m map[string]fileEntry) error {
	raw, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(f.path), 0o700); err != nil {
		return err
	}
	tmp := f.path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, f.path)
}

func (f *File) Get(name string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	if err != nil {
		return nil, err
	}
	e, ok := m[name]
	if !ok {
		return nil, ErrNotFound
	}
	aead, err := chacha20poly1305.NewX(f.key[:])
	if err != nil {
		return nil, err
	}
	v, err := aead.Open(nil, e.Nonce, e.Data, []byte("waha-pool/v1/secret/"+name))
	if err != nil {
		return nil, fmt.Errorf("secrets: cannot decrypt %q (wrong pool key or tampered file)", name)
	}
	return v, nil
}

func (f *File) Set(name string, value []byte) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	if err != nil {
		return err
	}
	aead, err := chacha20poly1305.NewX(f.key[:])
	if err != nil {
		return err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	m[name] = fileEntry{Nonce: nonce, Data: aead.Seal(nil, nonce, value, []byte("waha-pool/v1/secret/"+name))}
	return f.save(m)
}

func (f *File) Delete(name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	m, err := f.load()
	if err != nil {
		return err
	}
	if _, ok := m[name]; !ok {
		return nil
	}
	delete(m, name)
	return f.save(m)
}

// Auto uses the keyring and falls back to the encrypted file when the
// keyring is unavailable (e.g. a headless Linux server without Secret
// Service).
type Auto struct {
	Primary  Store
	Fallback Store
}

// NewAuto returns the default store: OS keyring with an encrypted-file
// fallback at fallbackPath.
func NewAuto(fallbackPath string, key [32]byte) *Auto {
	return &Auto{Primary: Keyring{}, Fallback: NewFile(fallbackPath, key)}
}

func (a *Auto) Get(name string) ([]byte, error) {
	v, err := a.Primary.Get(name)
	if err == nil {
		return v, nil
	}
	return a.Fallback.Get(name)
}

func (a *Auto) Set(name string, value []byte) error {
	if err := a.Primary.Set(name, value); err == nil {
		_ = a.Fallback.Delete(name) // don't leave a stale copy behind
		return nil
	}
	return a.Fallback.Set(name, value)
}

func (a *Auto) Delete(name string) error {
	return errors.Join(a.Primary.Delete(name), a.Fallback.Delete(name))
}

// Mem is an in-memory store for tests.
type Mem struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (s *Mem) Get(name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[name]
	if !ok {
		return nil, ErrNotFound
	}
	return append([]byte(nil), v...), nil
}

func (s *Mem) Set(name string, value []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = map[string][]byte{}
	}
	s.m[name] = append([]byte(nil), value...)
	return nil
}

func (s *Mem) Delete(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, name)
	return nil
}

// Name builds a secret name: "<pool id>/<provider id>/<field>".
func Name(poolID, providerID, field string) string {
	return poolID + "/" + providerID + "/" + field
}
