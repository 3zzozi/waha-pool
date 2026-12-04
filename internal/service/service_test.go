package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3zzozi/waha-pool/internal/chunker"
	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/pipeline"
	"github.com/3zzozi/waha-pool/internal/secrets"
)

type env struct {
	t       *testing.T
	root    string
	paths   config.Paths
	secrets *secrets.Mem
	disks   []string
}

func newEnv(t *testing.T, disks int) *env {
	root := filepath.Join(t.TempDir(), "waha test")
	e := &env{t: t, root: root, paths: config.PathsIn(filepath.Join(root, "config dir"), filepath.Join(root, "cache dir")), secrets: &secrets.Mem{}}
	for i := range disks {
		e.disks = append(e.disks, filepath.Join(root, fmt.Sprintf("disk %d", i)))
	}
	return e
}

func (e *env) options() Options {
	kdf, _ := keys.DefaultKDFParams()
	kdf.Time, kdf.MemoryKiB, kdf.Threads = 1, 64, 1
	return Options{
		Secrets: e.secrets, KDF: &kdf,
		Engine: func(o *engine.Options) {
			cfg := o.PipelineConfig
			o.PipelineConfig = func(k, m int) pipeline.Config {
				p := cfg(k, m)
				p.Chunking = chunker.Config{MinSize: 2 << 10, MaxSize: 16 << 10, AverageBits: 12}
				p.PackThreshold, p.PackTarget = 4<<10, 16<<10
				return p
			}
		},
	}
}

func (e *env) service() *Service {
	s, err := New(e.paths, e.options())
	if err != nil {
		e.t.Fatal(err)
	}
	e.t.Cleanup(func() { _ = s.Close() })
	return s
}

const pass = "correct horse battery staple"

func (e *env) setup(s *Service) string {
	e.t.Helper()
	if _, err := s.BeginSetup("short"); err == nil {
		e.t.Fatal("short passphrase accepted")
	}
	rk, err := s.BeginSetup(pass)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, d := range e.disks {
		if _, err := s.SetupConnect(context.Background(), ConnectRequest{Kind: "local", Fields: map[string]string{"path": d, "capacity_gb": "1"}}); err != nil {
			e.t.Fatal(err)
		}
	}
	prev, err := s.Preview(context.Background())
	if err != nil || len(prev) != 3 || prev[1].M != 2 {
		e.t.Fatalf("preview %+v %v", prev, err)
	}
	if _, err := s.FinishSetup(context.Background(), "balanced", false); err != nil {
		e.t.Fatal(err)
	}
	return rk
}

func writeTree(t *testing.T, dir string) map[string][]byte {
	files := map[string][]byte{
		"notes/meeting 1.txt": bytes.Repeat([]byte("waha oasis notes "), 500),
		"notes/ملاحظات.md":    []byte("# واحة\n"),
		"photos/a.jpg":        bytes.Repeat([]byte{1, 2, 3, 4}, 20_000),
		"empty.txt":           nil,
	}
	for rel, data := range files {
		p := filepath.Join(dir, filepath.FromSlash(rel))
		_ = os.MkdirAll(filepath.Dir(p), 0o700)
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return files
}

func TestFullLifecycle(t *testing.T) {
	e := newEnv(t, 5)
	s := e.service()
	if s.State() != Uninitialized {
		t.Fatal(s.State())
	}
	rk := e.setup(s)
	if s.State() != Ready || !strings.HasPrefix(rk, "WAHA-RK1-") {
		t.Fatal("setup did not finish")
	}
	ctx := context.Background()
	src := filepath.Join(e.root, "my files")
	files := writeTree(t, src)
	res, err := s.PutLocal(ctx, []string{src}, "/backup")
	if err != nil || res.Files != len(files) {
		t.Fatalf("put %+v %v", res, err)
	}
	ls, err := s.List("/backup/my files")
	if err != nil || len(ls) != 3 || !ls[0].IsDir || ls[2].Name != "empty.txt" {
		t.Fatalf("list %+v %v", ls, err)
	}
	if found, _ := s.Search("ملاحظات", 10); len(found) != 1 {
		t.Fatal("search")
	}
	out := filepath.Join(e.root, "restore")
	n, err := s.GetLocal(ctx, "/backup/my files", out)
	if err != nil || n != len(files) {
		t.Fatalf("get %d %v", n, err)
	}
	for rel, data := range files {
		got, err := os.ReadFile(filepath.Join(out, "my files", filepath.FromSlash(rel)))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("%s: %v", rel, err)
		}
	}
	if err := s.Mkdir(ctx, "/empty folder"); err != nil {
		t.Fatal(err)
	}
	if ls, _ := s.List("/"); len(ls) != 2 {
		t.Fatalf("root %+v", ls)
	}
	if _, err := s.Rename(ctx, "/backup/my files/notes", "/backup/notes2"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Remove(ctx, "/backup", false); err == nil {
		t.Fatal("non-recursive folder delete must fail")
	}
	if n, err := s.Remove(ctx, "/backup", true); err != nil || n != len(files) {
		t.Fatalf("remove %d %v", n, err)
	}
	ov, err := s.Overview(ctx, true)
	if err != nil || ov.Status == nil || len(ov.Health) != 5 {
		t.Fatalf("overview %+v %v", ov, err)
	}
	_ = s.Close()

	// The daemon unlocks unattended from the keyring.
	s2 := e.service()
	if s2.State() != Locked {
		t.Fatal(s2.State())
	}
	if err := s2.UnlockUnattended(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Daemon(); err != nil {
		t.Fatal(err)
	}
	_ = s2.Close()

	// A new machine: recover with the recovery key and the same disks.
	fresh := newEnv(t, 0)
	fresh.secrets = &secrets.Mem{}
	s3, err := New(fresh.paths, fresh.options())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s3.Close() }()
	_ = s3.BeginRecovery()
	for _, d := range e.disks[1:] { // one disk was lost
		if _, err := s3.SetupConnect(ctx, ConnectRequest{Kind: "local", Fields: map[string]string{"path": d, "capacity_gb": "1"}}); err != nil {
			t.Fatal(err)
		}
	}
	rep, err := s3.FinishRecovery(ctx, rk)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.MissingProviders) != 1 || s3.State() != Ready {
		t.Fatalf("report %+v state %s", rep, s3.State())
	}
	if ls, err := s3.List("/"); err != nil || len(ls) != 1 || ls[0].Name != "empty folder" {
		t.Fatalf("recovered listing %+v %v", ls, err)
	}
}

func TestRiskConfirmations(t *testing.T) {
	cfg := config.Default()
	cfg.Providers = []config.Provider{{ID: "gdrive-1", Type: "gdrive"}}
	_, err := checkRisk(cfg, "gdrive-2", ConnectRequest{Kind: "gdrive"})
	var ce *ConfirmationError
	if !errors.As(err, &ce) || !strings.Contains(ce.Warning, "suspend") {
		t.Fatalf("second account without confirmation: %v", err)
	}
	acks, err := checkRisk(cfg, "gdrive-2", ConnectRequest{Kind: "gdrive", Confirm: "I UNDERSTAND"})
	if err != nil || len(acks) != 1 || acks[0].Kind != "multi-account" {
		t.Fatalf("%v %v", acks, err)
	}
	if _, err := checkRisk(cfg, "b2-1", ConnectRequest{Kind: "b2"}); err != nil {
		t.Fatal("first account needs no confirmation")
	}
	if _, err := checkRisk(cfg, "filen-1", ConnectRequest{Kind: "filen"}); !errors.As(err, &ce) {
		t.Fatal("filen needs confirmation")
	}
}

func TestLockedAndWrongSecret(t *testing.T) {
	e := newEnv(t, 3)
	s := e.service()
	e.setup(s)
	_ = s.Close()
	s2 := e.service()
	if _, err := s2.List("/"); err == nil {
		t.Fatal("locked pool must refuse")
	}
	if err := s2.Unlock(context.Background(), "wrong passphrase!!"); !errors.Is(err, keys.ErrWrongSecret) {
		t.Fatalf("%v", err)
	}
	if err := s2.Unlock(context.Background(), pass); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.List("/"); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.GetLocal(context.Background(), "/nope", e.root); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("%v", err)
	}
	set := s2.GetSettings()
	set.WebhookURL = "http://evil.example.com"
	if s2.UpdateSettings(set) == nil {
		t.Fatal("non-https webhook accepted")
	}
	set.WebhookURL, set.SMTPPassword, set.Language = "", "smtp-pass", "ar"
	if err := s2.UpdateSettings(set); err != nil {
		t.Fatal(err)
	}
	if got := s2.GetSettings(); !got.SMTPPasswordSet || got.SMTPPassword != "" || got.Language != "ar" {
		t.Fatalf("settings must never return secrets: %+v", got)
	}
}

func TestWithin(t *testing.T) {
	base := filepath.Join(t.TempDir(), "dest")
	for target, want := range map[string]bool{
		base:                                    true,
		filepath.Join(base, "a", "b.txt"):       true,
		filepath.Join(base, "..", "escape"):     false,
		filepath.Join(base, "..", "dest2", "x"): false,
		filepath.Join(base, "..dotdot", "file"): true, // a folder whose name starts with ".." is fine
	} {
		if got := within(base, target); got != want {
			t.Errorf("within(%q, %q) = %v, want %v", base, target, got, want)
		}
	}
}
