package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/secrets"
	"github.com/3zzozi/waha-pool/internal/service"
)

func newServer(t *testing.T) (*Server, *service.Service, string) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "api test")
	paths := config.PathsIn(filepath.Join(root, "cfg"), filepath.Join(root, "cache"))
	kdf, _ := keys.DefaultKDFParams()
	kdf.Time, kdf.MemoryKiB, kdf.Threads = 1, 64, 1
	svc, err := service.New(paths, service.Options{Secrets: &secrets.Mem{}, KDF: &kdf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	srv := New(svc, nil)
	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.Serve(ctx) }()
	return srv, svc, root
}

func TestListenRefusesNonLoopback(t *testing.T) {
	s := New(nil, nil)
	if err := s.Listen("0.0.0.0:0"); err == nil {
		t.Fatal("must refuse to listen on all interfaces")
	}
}

func TestHostHeaderAndAuth(t *testing.T) {
	srv, _, _ := newServer(t)
	base := "http://" + srv.Addr()
	// DNS rebinding: a request for another Host is refused.
	req, _ := http.NewRequest(http.MethodGet, base+"/api/v1/state", nil)
	req.Host = "evil.example.com:" + strings.Split(srv.Addr(), ":")[1]
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("foreign Host: %d", resp.StatusCode)
	}
	// No credentials.
	resp, _ = http.Get(base + "/api/v1/state") //nolint:noctx // test
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("anonymous: %d", resp.StatusCode)
	}
	if csp := resp.Header.Get("Content-Security-Policy"); !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("CSP missing: %q", csp)
	}
}

func TestBrowserSessionCSRFAndCLIOnly(t *testing.T) {
	srv, _, root := newServer(t)
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	link := srv.LoginURL()
	resp, err := browser.Get(link) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	// The one-time link can't be reused.
	resp, _ = http.Get(link) //nolint:noctx // test
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused login link: %d", resp.StatusCode)
	}
	base := "http://" + srv.Addr()
	resp, _ = browser.Get(base + "/api/v1/state") //nolint:noctx // test
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("session GET: %d", resp.StatusCode)
	}
	// A state-changing request without the CSRF token is refused.
	body := strings.NewReader(`{"Passphrase":"correct horse battery staple"}`)
	resp, _ = browser.Post(base+"/api/v1/setup/begin", "application/json", body) //nolint:noctx // test
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("missing CSRF: %d", resp.StatusCode)
	}
	// Browser sessions can never touch local files.
	u, _ := url.Parse(base)
	csrf := ""
	for _, c := range jar.Cookies(u) {
		if c.Name == "waha_session" {
			srv.mu.Lock()
			csrf = srv.sessions[c.Value].csrf
			srv.mu.Unlock()
		}
	}
	req, _ := http.NewRequest(http.MethodPost, base+"/api/v1/local/get", strings.NewReader(`{"Path":"/x","Dest":"`+root+`"}`))
	req.Header.Set("X-CSRF-Token", csrf)
	resp, _ = browser.Do(req)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("browser reached a CLI-only endpoint: %d", resp.StatusCode)
	}
	// With the CSRF token, setup works.
	req, _ = http.NewRequest(http.MethodPost, base+"/api/v1/setup/begin", strings.NewReader(`{"Passphrase":"correct horse battery staple"}`))
	req.Header.Set("X-CSRF-Token", csrf)
	resp, _ = browser.Do(req)
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(b), "WAHA-RK1-") {
		t.Fatalf("setup with CSRF: %d %s", resp.StatusCode, b)
	}
}

func TestCLIClientEndToEnd(t *testing.T) {
	srv, svc, root := newServer(t)
	rt := filepath.Join(root, "cfg", "daemon.json")
	if err := srv.WriteRuntime(rt); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(rt); os.PathSeparator == '/' && fi.Mode().Perm() != 0o600 {
		t.Fatal("runtime file must be private")
	}
	ctx := context.Background()
	if _, err := svc.BeginSetup("correct horse battery staple"); err != nil {
		t.Fatal(err)
	}
	c, err := Dial(ctx, rt)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		_, err := c.AddProvider(ctx, service.ConnectRequest{Kind: "local", Fields: map[string]string{
			"path": filepath.Join(root, fmt.Sprintf("disk %d", i)), "capacity_gb": "1"}}, nil)
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.FinishSetup(ctx, "balanced", false); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(root, "src file.txt")
	_ = os.WriteFile(src, []byte("hello from the CLI"), 0o600)
	if res, err := c.PutLocal(ctx, []string{src}, "/docs"); err != nil || res.Files != 1 {
		t.Fatalf("put %+v %v", res, err)
	}
	if ls, err := c.List(ctx, "/docs"); err != nil || len(ls) != 1 {
		t.Fatalf("list %+v %v", ls, err)
	}
	out := filepath.Join(root, "out")
	if n, err := c.GetLocal(ctx, "/docs/src file.txt", out+"/"); err != nil || n != 1 {
		t.Fatalf("get %d %v", n, err)
	}
	if b, _ := os.ReadFile(filepath.Join(out, "src file.txt")); string(b) != "hello from the CLI" {
		t.Fatalf("content %q", b)
	}
	ov, err := c.Overview(ctx, true)
	if err != nil || ov.Status == nil || ov.Status.Files != 1 {
		t.Fatalf("overview %+v %v", ov, err)
	}
	b, _ := json.Marshal(ov)
	if strings.Contains(string(b), "client_secret") || strings.Contains(string(b), "token\":\"") {
		t.Fatal("overview leaks secrets")
	}
	// Key changes need the current secret, and take effect at once.
	const pass2 = "a brand new passphrase"
	if _, err := c.ChangePassphrase(ctx, "not the passphrase at all", pass2); err == nil {
		t.Fatal("a wrong current passphrase must be refused")
	}
	if res, err := c.ChangePassphrase(ctx, "correct horse battery staple", pass2); err != nil || len(res.Updated) != 3 || len(res.Pending) != 0 {
		t.Fatalf("change passphrase: %+v %v", res, err)
	}
	if _, _, err := c.NewRecoveryKey(ctx, "correct horse battery staple"); err == nil {
		t.Fatal("the old passphrase must stop working")
	}
	rk, _, err := c.NewRecoveryKey(ctx, pass2)
	if err != nil || !strings.HasPrefix(rk, "WAHA-RK1-") {
		t.Fatalf("new recovery key: %v", err)
	}
	if _, err := c.ChangePassphrase(ctx, rk, "and one more passphrase"); err != nil {
		t.Fatalf("the new recovery key must authorize changes: %v", err)
	}
	if _, err := c.Remove(ctx, "/docs", true); err != nil {
		t.Fatal(err)
	}
	if url, err := c.UILink(ctx); err != nil || !strings.Contains(url, "/auth?code=") {
		t.Fatalf("ui link %q %v", url, err)
	}
}
