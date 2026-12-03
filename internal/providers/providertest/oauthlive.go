package providertest

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/oauth2"

	"github.com/3zzozi/waha-pool/internal/browser"
	"github.com/3zzozi/waha-pool/internal/oauth"
)

// LiveOAuthClient returns an authorized HTTP client for live tests. The token
// is cached (mode 0600) in LiveDir under cacheName; the first run opens the
// browser. flow.Config must be set.
func LiveOAuthClient(t *testing.T, flow *oauth.Flow, cacheName string) (*http.Client, map[string]string) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(LiveDir(t), cacheName+"-token.json")
	type cached struct {
		Token    *oauth2.Token     `json:"token"`
		Callback map[string]string `json:"callback"`
	}
	var c cached
	if b, err := os.ReadFile(path); err == nil { //nolint:gosec // developer's own cache file
		_ = json.Unmarshal(b, &c)
	}
	save := func(tok *oauth2.Token) error {
		c.Token = tok
		b, _ := json.Marshal(c)
		return os.WriteFile(path, b, 0o600)
	}
	if c.Token == nil {
		flow.OpenURL = func(u string) error {
			fmt.Println("Opening your browser to authorize Waha Pool live tests. If it doesn't open, visit:\n" + u)
			_ = browser.Open(u)
			return nil
		}
		tok, err := flow.Run(ctx)
		if err != nil {
			t.Fatal(err)
		}
		c.Callback = map[string]string{}
		for k := range flow.Callback {
			if k != "code" && k != "state" {
				c.Callback[k] = flow.Callback.Get(k)
			}
		}
		if err := save(tok); err != nil {
			t.Fatal(err)
		}
	}
	cfg := *flow.Config
	if flow.TokenURL != nil {
		q := map[string][]string{}
		for k, v := range c.Callback {
			q[k] = []string{v}
		}
		cfg.Endpoint.TokenURL = flow.TokenURL(q)
	}
	src := oauth.SavingTokenSource(cfg.TokenSource(ctx, c.Token), c.Token, save)
	return oauth2.NewClient(ctx, src), c.Callback
}
