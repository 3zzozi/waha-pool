package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/service"
)

// setupPool creates a pool on three local "disks" with a mocked OS keyring,
// as `waha init` would, without the interactive prompts.
func setupPool(t *testing.T) (home, root string) {
	t.Helper()
	keyring.MockInit() // never touch the developer's real keyring
	root = filepath.Join(t.TempDir(), "cli test")
	home = filepath.Join(root, "waha home")
	kdf, _ := keys.DefaultKDFParams()
	kdf.Time, kdf.MemoryKiB, kdf.Threads = 1, 64, 1
	s, err := service.New(config.PathsIn(home, home+"/cache"), service.Options{KDF: &kdf})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.BeginSetup("correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if _, err := s.SetupConnect(context.Background(), service.ConnectRequest{Kind: "local",
			Fields: map[string]string{"path": filepath.Join(root, fmt.Sprintf("disk %d", i)), "capacity_gb": "1"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.FinishSetup(context.Background(), "balanced", false); err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	return home, root
}

func run(t *testing.T, home string, args ...string) string {
	t.Helper()
	cmd := newRootCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(append(args, "--home", home))
	// Commands print with fmt.Print*: capture stdout too.
	r, w, _ := os.Pipe()
	old := os.Stdout
	os.Stdout = w
	err := cmd.ExecuteContext(context.Background())
	_ = w.Close()
	os.Stdout = old
	var captured bytes.Buffer
	_, _ = captured.ReadFrom(r)
	if err != nil {
		t.Fatalf("waha %s: %v\n%s%s", strings.Join(args, " "), err, out.String(), captured.String())
	}
	return out.String() + captured.String()
}

func TestCLIEndToEnd(t *testing.T) {
	home, root := setupPool(t)
	src := filepath.Join(root, "My Documents")
	_ = os.MkdirAll(filepath.Join(src, "sub folder"), 0o700)
	_ = os.WriteFile(filepath.Join(src, "a.txt"), []byte("alpha"), 0o600)
	_ = os.WriteFile(filepath.Join(src, "sub folder", "b.txt"), bytes.Repeat([]byte("beta "), 1000), 0o600)

	if out := run(t, home, "put", src, "--to", "/backup"); !strings.Contains(out, "Stored 2 file(s)") {
		t.Fatalf("put: %s", out)
	}
	if out := run(t, home, "ls", "/backup/My Documents"); !strings.Contains(out, "a.txt") || !strings.Contains(out, "sub folder/") {
		t.Fatalf("ls: %s", out)
	}
	var entries []service.Entry
	if err := json.Unmarshal([]byte(run(t, home, "ls", "/backup/My Documents", "--json")), &entries); err != nil || len(entries) != 2 {
		t.Fatalf("ls --json: %v %v", entries, err)
	}
	dest := filepath.Join(root, "restore") + "/"
	run(t, home, "get", "/backup/My Documents", dest)
	if b, _ := os.ReadFile(filepath.Join(root, "restore", "My Documents", "sub folder", "b.txt")); len(b) != 5000 {
		t.Fatalf("restored %d bytes", len(b))
	}
	run(t, home, "mv", "/backup/My Documents/a.txt", "/a-moved.txt")
	var ov service.Overview
	if err := json.Unmarshal([]byte(run(t, home, "status", "--json")), &ov); err != nil || ov.Status == nil || ov.Status.Files != 2 {
		t.Fatalf("status --json: %+v %v", ov, err)
	}
	if out := run(t, home, "status"); !strings.Contains(out, "Usable with balanced") || !strings.Contains(out, "Raw") {
		t.Fatalf("status: %s", out)
	}
	if out := run(t, home, "doctor"); !strings.Contains(out, "pool: ready") {
		t.Fatalf("doctor: %s", out)
	}
	if out := run(t, home, "scrub"); !strings.Contains(out, "heartbeat true") {
		t.Fatalf("scrub: %s", out)
	}
	if out := run(t, home, "rm", "-r", "/backup"); !strings.Contains(out, "Deleted 1 file(s)") {
		t.Fatalf("rm: %s", out)
	}
}

func TestCLIErrorsAreHelpful(t *testing.T) {
	keyring.MockInit()
	home := filepath.Join(t.TempDir(), "empty home")
	cmd := newRootCmd()
	cmd.SetArgs([]string{"status", "--home", home})
	cmd.SetOut(&bytes.Buffer{})
	err := cmd.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "waha init") {
		t.Fatalf("expected a hint to run waha init, got %v", err)
	}
}
