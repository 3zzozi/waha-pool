package ui

import (
	"context"
	"io"
	"io/fs"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/3zzozi/waha-pool/internal/api"
	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/i18n"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/secrets"
	"github.com/3zzozi/waha-pool/internal/service"
)

// newDashboard starts the API with the dashboard and returns its base URL
// and a browser signed in with the one-time link.
func newDashboard(t *testing.T) (string, *http.Client) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "ui test")
	paths := config.PathsIn(filepath.Join(root, "cfg"), filepath.Join(root, "cache"))
	kdf, _ := keys.DefaultKDFParams()
	kdf.Time, kdf.MemoryKiB, kdf.Threads = 1, 64, 1
	svc, err := service.New(paths, service.Options{Secrets: &secrets.Mem{}, KDF: &kdf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	srv := api.New(svc, nil)
	srv.UI = New(srv, svc)
	if err := srv.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() { _ = srv.Serve(ctx) }()
	jar, _ := cookiejar.New(nil)
	browser := &http.Client{Jar: jar}
	resp, err := browser.Get(srv.LoginURL()) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	return "http://" + srv.Addr(), browser
}

func get(t *testing.T, c *http.Client, u string) (*http.Response, string) {
	t.Helper()
	resp, err := c.Get(u) //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp, string(b)
}

func TestShellNeedsSession(t *testing.T) {
	base, _ := newDashboard(t)
	resp, body := get(t, http.DefaultClient, base+"/")
	if resp.StatusCode != http.StatusUnauthorized || strings.Contains(body, "csrf-token") {
		t.Fatalf("anonymous shell: %d", resp.StatusCode)
	}
	// Static assets are public (they hold no data) but still get the headers.
	resp, _ = get(t, http.DefaultClient, base+"/static/app.css")
	if resp.StatusCode != 200 || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "script-src 'self'") {
		t.Fatalf("static: %d %q", resp.StatusCode, resp.Header.Get("Content-Security-Policy"))
	}
}

func TestShellRendersLanguageAndCSRF(t *testing.T) {
	base, browser := newDashboard(t)
	resp, body := get(t, browser, base+"/")
	if resp.StatusCode != 200 {
		t.Fatalf("shell: %d", resp.StatusCode)
	}
	for _, h := range []string{"X-Frame-Options", "X-Content-Type-Options", "Referrer-Policy", "Content-Security-Policy"} {
		if resp.Header.Get(h) == "" {
			t.Errorf("missing header %s", h)
		}
	}
	if !strings.Contains(body, `lang="en" dir="ltr"`) {
		t.Fatal("english shell must be ltr")
	}
	m := regexp.MustCompile(`name="csrf-token" content="([A-Za-z0-9_-]{20,})"`).FindStringSubmatch(body)
	if m == nil {
		t.Fatal("csrf token not rendered")
	}
	// The strict CSP forbids inline scripts; the shell must not need any.
	if regexp.MustCompile(`<script(?:\s[^>]*)?>\s*[^<\s]`).MatchString(body) || strings.Contains(body, " style=") {
		t.Fatal("shell has inline script or style")
	}

	u, _ := url.Parse(base)
	browser.Jar.SetCookies(u, []*http.Cookie{{Name: "waha_lang", Value: "ar", Path: "/"}})
	_, body = get(t, browser, base+"/")
	if !strings.Contains(body, `lang="ar" dir="rtl"`) || !strings.Contains(body, i18n.T("ar", "app.name")) {
		t.Fatal("arabic shell must be rtl and translated")
	}
	// An unknown language falls back to English instead of being reflected.
	browser.Jar.SetCookies(u, []*http.Cookie{{Name: "waha_lang", Value: "zz<script>", Path: "/"}})
	_, body = get(t, browser, base+"/")
	if !strings.Contains(body, `lang="en"`) || strings.Contains(body, "<script>") {
		t.Fatal("language cookie must be validated")
	}

	resp, body = get(t, browser, base+"/i18n.json")
	if resp.StatusCode != 200 || !strings.Contains(body, `"app.name"`) {
		t.Fatalf("i18n.json: %d", resp.StatusCode)
	}
}

func TestAppScriptIsSafe(t *testing.T) {
	b, err := fs.ReadFile(static, "static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	for _, bad := range []string{"innerHTML", "outerHTML", "insertAdjacentHTML", "document.write", "eval(", "new Function", "setAttribute(\"style\""} {
		if strings.Contains(src, bad) {
			t.Errorf("app.js uses %s", bad)
		}
	}
	if !strings.Contains(src, `"X-CSRF-Token"`) {
		t.Error("app.js must send the CSRF token")
	}
	// Every literal translation key the script uses exists in every language.
	used := regexp.MustCompile(`\bt\("([a-z0-9_.-]+)"[,)]`).FindAllStringSubmatch(src, -1)
	if len(used) < 50 {
		t.Fatalf("found only %d keys; regexp broken?", len(used))
	}
	for _, l := range i18n.Languages {
		table := i18n.Table(l)
		for _, m := range used {
			if _, ok := table[m[1]]; !ok {
				t.Errorf("%s: missing key %q", l, m[1])
			}
		}
	}
}

func TestStaticAssetsEmbedded(t *testing.T) {
	for _, f := range []string{"static/app.js", "static/app.css", "static/icon.svg"} {
		if b, err := fs.ReadFile(static, f); err != nil || len(b) == 0 {
			t.Errorf("%s not embedded: %v", f, err)
		}
	}
}
