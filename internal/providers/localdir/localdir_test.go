package localdir_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/localdir"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

func newProvider(t *testing.T, opt localdir.Options) *localdir.Provider {
	t.Helper()
	// A space in the path on purpose: the project lives under such a path.
	p, err := localdir.New("local-1", filepath.Join(t.TempDir(), "with space", "pool"), opt)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		return newProvider(t, localdir.Options{Capacity: 1 << 20})
	}, providertest.Options{Capacity: 1 << 20})
}

func TestConformanceDiskQuota(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		return newProvider(t, localdir.Options{})
	}, providertest.Options{})
}

func TestLeftoverTempFilesCleanedAndHidden(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "pool")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Simulate a crash mid-upload and a foreign file.
	_ = os.WriteFile(filepath.Join(dir, ".tmp-deadbeef"), []byte("partial"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "README.TXT"), []byte("not ours"), 0o600)
	p, err := localdir.New("l", dir, localdir.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, ".tmp-deadbeef")); !os.IsNotExist(err) {
		t.Fatal("leftover temp file not removed")
	}
	for info, err := range p.List(context.Background()) {
		if err != nil {
			t.Fatal(err)
		}
		t.Fatalf("List returned a foreign file: %s", info.Name)
	}
}

func TestFilesArePrivate(t *testing.T) {
	p := newProvider(t, localdir.Options{})
	if err := p.Put(context.Background(), "secret-shard", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(filepath.Join(p.Dir(), "secret-shard"))
	if err != nil {
		t.Fatal(err)
	}
	if os.PathSeparator == '/' && fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("shard file mode %v is readable by others", fi.Mode().Perm())
	}
}
