package ui

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"testing"

	"github.com/3zzozi/waha-pool/internal/api"
	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/secrets"
	"github.com/3zzozi/waha-pool/internal/service"
)

// TestPreview runs the dashboard for manual testing, with secrets in memory
// (nothing touches the OS keyring) and a throwaway pool under
// WAHA_UI_PREVIEW_DIR. It prints a one-time sign-in link and runs until
// interrupted. Skipped unless WAHA_UI_PREVIEW_DIR is set:
//
//	WAHA_UI_PREVIEW_DIR=/tmp/waha-preview go test ./internal/ui -run TestPreview -timeout 0 -v
func TestPreview(t *testing.T) {
	dir := os.Getenv("WAHA_UI_PREVIEW_DIR")
	if dir == "" {
		t.Skip("set WAHA_UI_PREVIEW_DIR to run the dashboard preview")
	}
	paths := config.PathsIn(filepath.Join(dir, "config"), filepath.Join(dir, "cache"))
	kdf, _ := keys.DefaultKDFParams()
	kdf.Time, kdf.MemoryKiB, kdf.Threads = 1, 8*1024, 1
	svc, err := service.New(paths, service.Options{Secrets: &secrets.Mem{}, KDF: &kdf})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()
	srv := api.New(svc, nil)
	srv.UI = New(srv, svc)
	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	link := srv.LoginURL()
	fmt.Println("Dashboard:", link)
	_ = os.WriteFile(filepath.Join(dir, "link.txt"), []byte(link+"\n"), 0o600)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	_ = srv.Serve(ctx)
}
