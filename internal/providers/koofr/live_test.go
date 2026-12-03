//go:build live

package koofr

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive runs the conformance suite against your real Koofr account in
// throwaway folders that are removed afterwards.
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_KOOFR_EMAIL", "WAHA_LIVE_KOOFR_APP_PASSWORD")
	base := "/waha-pool-livetest-" + providertest.RandomSuffix()
	var n atomic.Int32
	providertest.Run(t, func(t *testing.T) providers.Provider {
		p, err := New(Config{ID: "koofr-live", Email: env[0], AppPassword: env[1], Folder: fmt.Sprintf("%s-%d", base, n.Add(1))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx := context.Background()
			if id, err := p.mount(ctx); err == nil {
				if resp, err := p.do(ctx, "cleanup", func() (*http.Request, error) {
					return http.NewRequest(http.MethodDelete, p.apiURL(id, "remove", p.cfg.Folder, nil), nil)
				}); err == nil {
					_ = resp.Body.Close()
				}
			}
		})
		return p
	}, providertest.Options{QuotaGranularity: 1 << 20, SkipQuotaEnforcement: true})
}
