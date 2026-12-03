//go:build filen && live

package filen

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive runs the conformance suite against a real Filen account, in
// throwaway folders. Run: go test -tags 'filen live' ./internal/providers/filen
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_FILEN_EMAIL", "WAHA_LIVE_FILEN_PASSWORD")
	session, err := Login(context.Background(), env[0], env[1], providertest.OptionalEnv("WAHA_LIVE_FILEN_2FA"))
	if err != nil {
		t.Fatal(err)
	}
	base := "/waha-pool-livetest-" + providertest.RandomSuffix()
	var n atomic.Int32
	providertest.Run(t, func(t *testing.T) providers.Provider {
		p, err := New(Config{ID: "filen-live", Session: session, Folder: fmt.Sprintf("%s-%d", base, n.Add(1))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx := context.Background()
			if d, err := p.folder(ctx); err == nil {
				_ = p.c.TrashDirectory(ctx, d)
			}
		})
		return p
	}, providertest.Options{SkipQuotaEnforcement: true, QuotaGranularity: 1 << 40})
}
