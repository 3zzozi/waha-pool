package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSaveLoad(t *testing.T) {
	p := PathsIn(filepath.Join(t.TempDir(), "dir with space"), t.TempDir())
	if _, err := Load(p.Config); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	c := Default()
	c.Providers = append(c.Providers, Provider{ID: "gdrive-1", Type: "gdrive", Settings: map[string]string{"client_id": "x.apps.googleusercontent.com"}})
	if err := c.Save(p.Config); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p.Config)
	if err != nil || len(got.Providers) != 1 || got.UI.Listen != "127.0.0.1:8737" {
		t.Fatalf("%+v %v", got, err)
	}
	if fi, _ := os.Stat(p.Config); os.PathSeparator == '/' && fi.Mode().Perm() != 0o600 {
		t.Fatal("config must be 0600")
	}
	if got.NextID("gdrive") != "gdrive-2" || got.CountType("gdrive") != 1 {
		t.Fatal("ids")
	}
	b, _ := os.ReadFile(p.Config)
	if !strings.Contains(string(b), "No secrets") {
		t.Fatal("header")
	}
}

func TestValidate(t *testing.T) {
	c := Default()
	c.Providers = []Provider{{ID: "A B", Type: "x"}}
	if c.Validate() == nil {
		t.Fatal("bad id")
	}
	c = Default()
	c.UI.Language = "fr"
	if c.Validate() == nil {
		t.Fatal("bad language")
	}
}

func TestWahaHome(t *testing.T) {
	t.Setenv("WAHA_HOME", "/tmp/waha test")
	p, err := DefaultPaths()
	if err != nil || p.DB != filepath.Join("/tmp/waha test", "meta.db") {
		t.Fatalf("%+v", p)
	}
}
