//go:build live

package onedrive

import (
	"context"
	"testing"

	"github.com/3zzozi/waha-pool/internal/oauth"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive uses your real OneDrive app folder. Objects are deleted afterwards.
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_ONEDRIVE_CLIENT_ID")
	client, _ := providertest.LiveOAuthClient(t, &oauth.Flow{Config: OAuthConfig(env[0]), RedirectHost: "localhost"}, "onedrive")
	providertest.Run(t, func(t *testing.T) providers.Provider {
		p, err := New(Config{ID: "onedrive-live", HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		cleanAll(t, p)
		t.Cleanup(func() { cleanAll(t, p) })
		return p
	}, providertest.Options{QuotaGranularity: 1 << 40})
}

func cleanAll(t *testing.T, p providers.Provider) {
	ctx := context.Background()
	for info, err := range p.List(ctx) {
		if err != nil {
			return
		}
		_ = p.Delete(ctx, info.Name)
	}
}
