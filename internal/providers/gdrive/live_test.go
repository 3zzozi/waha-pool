//go:build live

package gdrive

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"golang.org/x/oauth2"

	"github.com/3zzozi/waha-pool/internal/browser"
	"github.com/3zzozi/waha-pool/internal/oauth"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// TestLive runs the conformance suite against your real Google Drive, in
// throwaway folders that are deleted afterwards. Run with scripts/live-test.sh.
func TestLive(t *testing.T) {
	env := providertest.RequireEnv(t, "WAHA_LIVE_GDRIVE_CLIENT_ID", "WAHA_LIVE_GDRIVE_CLIENT_SECRET")
	ctx := context.Background()
	cfg := OAuthConfig(env[0], env[1])
	tokenPath := filepath.Join(providertest.LiveDir(t), "gdrive-token.json")
	save := func(tok *oauth2.Token) error {
		b, _ := json.Marshal(tok)
		return os.WriteFile(tokenPath, b, 0o600)
	}
	var tok *oauth2.Token
	if b, err := os.ReadFile(tokenPath); err == nil {
		tok = &oauth2.Token{}
		_ = json.Unmarshal(b, tok)
	} else {
		flow := &oauth.Flow{Config: cfg, ExtraAuthParams: AuthParams, OpenURL: func(u string) error {
			fmt.Println("Opening your browser to authorize Waha Pool live tests. If it doesn't open, visit:\n" + u)
			_ = browser.Open(u)
			return nil
		}}
		var err error
		if tok, err = flow.Run(ctx); err != nil {
			t.Fatal(err)
		}
		if err := save(tok); err != nil {
			t.Fatal(err)
		}
	}
	client := oauth2.NewClient(ctx, oauth.SavingTokenSource(cfg.TokenSource(ctx, tok), tok, save))
	base := "waha-pool-livetest-" + providertest.RandomSuffix()
	var n atomic.Int32

	providertest.Run(t, func(t *testing.T) providers.Provider {
		p, err := New(Config{ID: "gdrive-live", HTTPClient: client, FolderName: fmt.Sprintf("%s-%d", base, n.Add(1))})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if id, err := p.folder(context.Background()); err == nil {
				_ = p.deleteID(context.Background(), id) // deletes the folder and its contents
			}
		})
		return p
	}, providertest.Options{QuotaGranularity: 1 << 40}) // Drive's usage figure updates with a delay
}
