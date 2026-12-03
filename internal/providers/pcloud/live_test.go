//go:build live

package pcloud

import (
	"context"
	"fmt"
	"net/url"
	"sync/atomic"
	"testing"

	"github.com/3zzozi/waha-pool/internal/oauth"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive uses your real pCloud account in throwaway folders.
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_PCLOUD_CLIENT_ID", "WAHA_LIVE_PCLOUD_CLIENT_SECRET")
	flow := &oauth.Flow{Config: OAuthConfig(env[0], env[1]), DisablePKCE: true, AllowNoRefreshToken: true,
		TokenURL: func(q url.Values) string { return TokenURL(q.Get("hostname")) }}
	client, cb := providertest.LiveOAuthClient(t, flow, "pcloud")
	host := cb["hostname"]
	if host == "" {
		host = "api.pcloud.com"
	}
	base := "/waha-pool-livetest-" + providertest.RandomSuffix()
	var n atomic.Int32
	providertest.Run(t, func(t *testing.T) providers.Provider {
		p, err := New(Config{ID: "pcloud-live", HTTPClient: client, APIHost: host, Folder: fmt.Sprintf("%s-%d", base, n.Add(1))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = p.call(context.Background(), "deletefolderrecursive", url.Values{"path": {p.cfg.Folder}}, nil, "", nil)
		})
		return p
	}, providertest.Options{QuotaGranularity: 1 << 40})
}
