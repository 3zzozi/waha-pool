//go:build live

package b2

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive runs the conformance suite against your real B2 bucket under
// throwaway prefixes that are emptied afterwards.
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_B2_KEY_ID", "WAHA_LIVE_B2_APPLICATION_KEY")
	bucketName := providertest.OptionalEnv("WAHA_LIVE_B2_BUCKET")
	base := "waha-pool-livetest-" + providertest.RandomSuffix()
	var n atomic.Int32
	providertest.Run(t, func(t *testing.T) providers.Provider {
		p, err := New(Config{ID: "b2-live", KeyID: env[0], ApplicationKey: env[1], Bucket: bucketName,
			Prefix: fmt.Sprintf("%s-%d/", base, n.Add(1)), Capacity: 1 << 30})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx := context.Background()
			for info, err := range p.List(ctx) {
				if err != nil {
					return
				}
				_ = p.Delete(ctx, info.Name)
			}
		})
		return p
	}, providertest.Options{SkipQuotaEnforcement: true})
}
