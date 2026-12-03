package gdrive

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

func newTestProvider(t *testing.T, f *fakeDrive) *Provider {
	t.Helper()
	p, err := New(Config{ID: "gdrive-1", HTTPClient: f.client(), BaseURL: f.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		f := newFakeDrive(t)
		f.limit = 1 << 20
		return newTestProvider(t, f)
	}, providertest.Options{Capacity: 1 << 20})
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func TestFolderCreatedOnceAndRemembered(t *testing.T) {
	f := newFakeDrive(t)
	var remembered string
	p, _ := New(Config{ID: "g", HTTPClient: f.client(), BaseURL: f.srv.URL, OnFolderID: func(id string) { remembered = id }})
	ctx := context.Background()
	if err := p.Put(ctx, "a", strings.NewReader("1"), 1); err != nil {
		t.Fatal(err)
	}
	// A second adapter (e.g. after restart) finds the same folder.
	p2, _ := New(Config{ID: "g", HTTPClient: f.client(), BaseURL: f.srv.URL})
	if _, err := p2.Stat(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if remembered == "" || f.countNamed("waha-pool") != 1 {
		t.Fatalf("folder id %q, folders %d", remembered, f.countNamed("waha-pool"))
	}
}

func TestResumableUploadSurvivesInterruption(t *testing.T) {
	f := newFakeDrive(t)
	p := newTestProvider(t, f)
	ctx := context.Background()
	data := random(multipartLimit + 123_457)
	f.mu.Lock()
	f.breakNextUpload = true
	f.mu.Unlock()
	if err := p.Put(ctx, "big", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	got, err := providers.ReadAll(ctx, p, "big")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("resumed upload corrupted: %v", err)
	}
	if f.resumableUploads != 1 {
		t.Fatalf("expected one resumable session (resumed, not restarted), got %d", f.resumableUploads)
	}
	// Replacing a large file reuses the same Drive file.
	data2 := random(multipartLimit + 10)
	if err := p.Put(ctx, "big", bytes.NewReader(data2), int64(len(data2))); err != nil {
		t.Fatal(err)
	}
	if f.countNamed("big") != 1 {
		t.Fatal("replace created a duplicate")
	}
}

func TestDuplicateNamesResolved(t *testing.T) {
	f := newFakeDrive(t)
	p := newTestProvider(t, f)
	ctx := context.Background()
	if err := p.Put(ctx, "dup", strings.NewReader("old"), 3); err != nil {
		t.Fatal(err)
	}
	folder, _ := p.folder(ctx)
	f.addDuplicate(folder, "dup", []byte("newest"), true)
	p2 := newTestProvider(t, f) // fresh index
	p2.folderID = folder
	got, err := providers.ReadAll(ctx, p2, "dup")
	if err != nil || string(got) != "newest" {
		t.Fatalf("got %q %v", got, err)
	}
	if f.countNamed("dup") != 1 {
		t.Fatal("stale duplicate not removed")
	}
}

func TestErrorMapping(t *testing.T) {
	f := newFakeDrive(t)
	p := newTestProvider(t, f)
	ctx := context.Background()
	_ = p.Put(ctx, "x", strings.NewReader("x"), 1)

	f.mu.Lock()
	f.rateLimitNext = 1
	f.mu.Unlock()
	_, err := p.Quota(ctx)
	var rl *providers.RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("403 userRateLimitExceeded should be a rate limit, got %v", err)
	}

	f.mu.Lock()
	f.limit = 1
	f.mu.Unlock()
	if err := p.Put(ctx, "y", strings.NewReader("yy"), 2); !errors.Is(err, providers.ErrQuotaExceeded) {
		t.Fatalf("storageQuotaExceeded: %v", err)
	}

	bad, _ := New(Config{ID: "g", HTTPClient: &dummyClient, BaseURL: f.srv.URL})
	if _, err := bad.Quota(ctx); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("401: %v", err)
	}
}

var dummyClient = *http_DefaultClient()

func TestQuotaAndHealth(t *testing.T) {
	f := newFakeDrive(t)
	p := newTestProvider(t, f)
	ctx := context.Background()
	_ = p.Put(ctx, "q", bytes.NewReader(random(1000)), 1000)
	q, err := p.Quota(ctx)
	if err != nil || q.Used != 1000 || q.Total != 15<<30 {
		t.Fatalf("%+v %v", q, err)
	}
	if err := p.HealthCheck(ctx); err != nil {
		t.Fatal(err)
	}
	if p.Capabilities().Activity != providers.ActivityUnknown {
		t.Fatal("API activity is not documented to count for Google")
	}
}

func TestRejectsUnsafeFolderName(t *testing.T) {
	if _, err := New(Config{ID: "g", HTTPClient: http_DefaultClient(), FolderName: "x' or name contains '"}); err == nil {
		t.Fatal("folder name with quotes must be rejected (query injection)")
	}
}
