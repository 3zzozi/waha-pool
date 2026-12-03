//go:build live

package mega

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive uses your real MEGA account through MEGAcmd. Log in first with
// `mega-login your@email`; only the session id is used here.
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_MEGA_EMAIL")
	dir, err := FindMEGAcmd()
	if err != nil {
		t.Skip(err)
	}
	r := ExecRunner{Dir: dir}
	session, err := CurrentSession(context.Background(), r)
	if err != nil {
		t.Skip(err)
	}
	base := "/waha-pool-livetest-" + providertest.RandomSuffix()
	var n atomic.Int32
	providertest.Run(t, func(t *testing.T) providers.Provider {
		folder := fmt.Sprintf("%s-%d", base, n.Add(1))
		p, err := New(Config{ID: "mega-live", Email: env[0], Session: session, Folder: folder, Runner: r, Capacity: 1 << 30})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = r.Run(context.Background(), "rm", "-r", "-f", folder) })
		return p
	}, providertest.Options{QuotaGranularity: 1 << 40, SkipQuotaEnforcement: true})
}
