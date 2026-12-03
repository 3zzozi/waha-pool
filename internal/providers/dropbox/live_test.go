//go:build live

package dropbox

import (
	"context"
	"testing"

	"github.com/3zzozi/waha-pool/internal/oauth"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive uses your real Dropbox app folder (it must be empty: everything
// in it is deleted). Register http://localhost:53682 as a redirect URI.
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_DROPBOX_APP_KEY")
	flow := &oauth.Flow{Config: OAuthConfig(env[0]), ExtraAuthParams: AuthParams, RedirectHost: "localhost", Port: RedirectPort}
	client, _ := providertest.LiveOAuthClient(t, flow, "dropbox")
	providertest.Run(t, func(t *testing.T) providers.Provider {
		p, err := New(Config{ID: "dropbox-live", HTTPClient: client})
		if err != nil {
			t.Fatal(err)
		}
		clean := func() {
			for info, err := range p.List(context.Background()) {
				if err != nil {
					return
				}
				_ = p.Delete(context.Background(), info.Name)
			}
		}
		clean()
		t.Cleanup(clean)
		return p
	}, providertest.Options{QuotaGranularity: 1 << 40})
}
