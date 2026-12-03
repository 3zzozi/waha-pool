package oauth

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

// fakeProvider is an OAuth server that enforces PKCE.
type fakeProvider struct {
	mu         sync.Mutex
	challenges map[string]string // code -> challenge
	noPKCE     bool
}

func (f *fakeProvider) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		ch := f.challenges[r.Form.Get("code")]
		noPKCE := f.noPKCE
		f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if ch == "" || (!noPKCE && base64.RawURLEncoding.EncodeToString(sum[:]) != ch) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_grant"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at-1", "refresh_token": "rt-1", "token_type": "Bearer", "expires_in": 3600})
	})
	return mux
}

func newFlow(t *testing.T, browser func(authURL string) error) (*Flow, *fakeProvider) {
	fp := &fakeProvider{challenges: map[string]string{}}
	srv := httptest.NewServer(fp.handler())
	t.Cleanup(srv.Close)
	return &Flow{
		Config: &oauth2.Config{ClientID: "id", Endpoint: oauth2.Endpoint{AuthURL: srv.URL + "/auth", TokenURL: srv.URL + "/token"},
			Scopes: []string{"scope-a"}},
		ExtraAuthParams: map[string]string{"prompt": "consent"},
		OpenURL:         browser,
		Timeout:         5 * time.Second,
	}, fp
}

// approve simulates the user approving in the browser.
func approve(fp *fakeProvider, mutate func(redirect *url.URL, q url.Values)) func(string) error {
	return func(authURL string) error {
		u, _ := url.Parse(authURL)
		q := u.Query()
		if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" || q.Get("access_type") != "offline" || q.Get("prompt") != "consent" {
			return errors.New("bad auth URL: " + authURL)
		}
		fp.mu.Lock()
		fp.challenges["the-code"] = q.Get("code_challenge")
		fp.mu.Unlock()
		redirect, _ := url.Parse(q.Get("redirect_uri"))
		cb := url.Values{"code": {"the-code"}, "state": {q.Get("state")}}
		if mutate != nil {
			mutate(redirect, cb)
		}
		redirect.RawQuery = cb.Encode()
		go func() {
			resp, err := http.Get(redirect.String()) //nolint:noctx // test
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	}
}

func TestFlowWithPKCE(t *testing.T) {
	var flow *Flow
	var fp *fakeProvider
	flow, fp = newFlow(t, func(u string) error { return approve(fp, nil)(u) })
	tok, err := flow.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if tok.RefreshToken != "rt-1" || !strings.HasPrefix(flow.Config.RedirectURL, "") {
		t.Fatalf("token %+v", tok)
	}
}

func TestFlowRejectsBadState(t *testing.T) {
	var fp *fakeProvider
	flow, fp2 := newFlow(t, func(u string) error {
		return approve(fp, func(_ *url.URL, q url.Values) { q.Set("state", "forged") })(u)
	})
	fp = fp2
	flow.Timeout = 500 * time.Millisecond
	if _, err := flow.Run(context.Background()); err == nil {
		t.Fatal("forged state must not complete the flow")
	}
}

func TestFlowDenied(t *testing.T) {
	var fp *fakeProvider
	flow, fp2 := newFlow(t, func(u string) error {
		return approve(fp, func(_ *url.URL, q url.Values) { q.Del("code"); q.Set("error", "access_denied") })(u)
	})
	fp = fp2
	if _, err := flow.Run(context.Background()); !errors.Is(err, ErrDenied) {
		t.Fatalf("got %v", err)
	}
}

func TestFlowRejectsOtherHost(t *testing.T) {
	var fp *fakeProvider
	flow, fp2 := newFlow(t, func(u string) error {
		// A DNS-rebinding page would reach the listener with another Host.
		return approve(fp, func(r *url.URL, _ url.Values) { r.Host = strings.Replace(r.Host, "127.0.0.1", "localhost", 1) })(u)
	})
	fp = fp2
	flow.Timeout = 500 * time.Millisecond
	if _, err := flow.Run(context.Background()); err == nil {
		t.Fatal("callback with a different Host must be ignored")
	}
}

type countingSource struct{ n int }

func (c *countingSource) Token() (*oauth2.Token, error) {
	c.n++
	return &oauth2.Token{AccessToken: "at", RefreshToken: ""}, nil
}

func TestSavingTokenSourceKeepsRefreshToken(t *testing.T) {
	var saved []*oauth2.Token
	src := SavingTokenSource(&countingSource{}, &oauth2.Token{AccessToken: "old", RefreshToken: "rt"}, func(t *oauth2.Token) error {
		saved = append(saved, t)
		return nil
	})
	tok, _ := src.Token()
	_, _ = src.Token()
	if len(saved) != 1 || tok.RefreshToken != "rt" {
		t.Fatalf("saved %d, refresh %q", len(saved), tok.RefreshToken)
	}
}

func TestFlowLocalhostFixedPortNoPKCE(t *testing.T) {
	var fp *fakeProvider
	flow, fp2 := newFlow(t, func(authURL string) error {
		u, _ := url.Parse(authURL)
		q := u.Query()
		if q.Get("code_challenge") != "" {
			return errors.New("PKCE should be off")
		}
		if !strings.HasPrefix(q.Get("redirect_uri"), "http://localhost:") {
			return errors.New("want localhost redirect, got " + q.Get("redirect_uri"))
		}
		fp.mu.Lock()
		fp.challenges["the-code"] = "no-pkce"
		fp.mu.Unlock()
		redirect, _ := url.Parse(q.Get("redirect_uri"))
		redirect.RawQuery = url.Values{"code": {"the-code"}, "state": {q.Get("state")}, "hostname": {"eapi.example"}}.Encode()
		go func() {
			resp, err := http.Get(redirect.String()) //nolint:noctx // test
			if err == nil {
				_ = resp.Body.Close()
			}
		}()
		return nil
	})
	fp = fp2
	flow.DisablePKCE, flow.RedirectHost = true, "localhost"
	var sawHost string
	tokenURL := flow.Config.Endpoint.TokenURL
	flow.TokenURL = func(q url.Values) string { sawHost = q.Get("hostname"); return tokenURL }
	// The fake token endpoint enforces PKCE; accept the no-PKCE code here.
	fp.mu.Lock()
	fp.noPKCE = true
	fp.mu.Unlock()
	if _, err := flow.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if sawHost != "eapi.example" || flow.Callback.Get("hostname") != "eapi.example" {
		t.Fatalf("callback params not exposed: %q", sawHost)
	}
}
