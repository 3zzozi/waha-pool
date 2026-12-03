//go:build live

package box

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/3zzozi/waha-pool/internal/oauth"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive uses your real Box account in throwaway folders.
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_BOX_CLIENT_ID", "WAHA_LIVE_BOX_CLIENT_SECRET")
	client, _ := providertest.LiveOAuthClient(t, &oauth.Flow{Config: OAuthConfig(env[0], env[1]), DisablePKCE: true}, "box")
	base := "waha-pool-livetest-" + providertest.RandomSuffix()
	var n atomic.Int32
	providertest.Run(t, func(t *testing.T) providers.Provider {
		p, err := New(Config{ID: "box-live", HTTPClient: client, FolderName: fmt.Sprintf("%s-%d", base, n.Add(1))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx := context.Background()
			if id, err := p.folder(ctx); err == nil {
				req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, p.cfg.APIURL+"/folders/"+url.PathEscape(id)+"?recursive=true", nil)
				if resp, err := p.do(ctx, "cleanup", p.authed, req, http.StatusNoContent); err == nil {
					_ = resp.Body.Close()
				}
			}
		})
		return p
	}, providertest.Options{QuotaGranularity: 1 << 40})
}
