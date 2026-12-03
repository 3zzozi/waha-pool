// Package oauth runs the OAuth 2.0 authorization-code flow for a desktop
// app: a one-shot HTTP listener on 127.0.0.1 with a random port, PKCE (S256)
// and a random state parameter, as recommended for installed apps (RFC 8252).
package oauth

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"golang.org/x/oauth2"
)

// Flow configures an authorization.
type Flow struct {
	Config *oauth2.Config // RedirectURL is set by Run
	// ExtraAuthParams are added to the authorization URL (e.g. prompt=consent).
	ExtraAuthParams map[string]string
	// OpenURL shows the authorization URL to the user (opens a browser,
	// prints it, or both).
	OpenURL func(url string) error
	Timeout time.Duration // default 5 minutes

	// RedirectHost is "127.0.0.1" (default) or "localhost" for providers
	// that only accept http://localhost redirects (Microsoft).
	RedirectHost string
	// Port fixes the listener port (for providers that need the exact
	// redirect URI registered, e.g. Dropbox). 0 picks a random free port.
	Port int
	// DisablePKCE for providers that don't document PKCE (pCloud, Box);
	// the state parameter and client secret still protect the flow.
	DisablePKCE bool
	// AllowNoRefreshToken for providers whose access tokens don't expire
	// and that issue no refresh token (pCloud).
	AllowNoRefreshToken bool
	// TokenURL, if set, picks the token endpoint from the callback query
	// (pCloud returns the account's API host there).
	TokenURL func(callback url.Values) string

	// Callback holds the query parameters of the successful redirect (set
	// by Run), e.g. pCloud's "hostname".
	Callback url.Values
}

// ErrDenied means the user declined access in the browser.
var ErrDenied = errors.New("oauth: access was denied in the browser")

// Run performs the flow and returns the token.
func (f *Flow) Run(ctx context.Context) (*oauth2.Token, error) {
	if f.Timeout <= 0 {
		f.Timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, f.Timeout)
	defer cancel()

	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", fmt.Sprintf("127.0.0.1:%d", f.Port))
	if err != nil {
		return nil, fmt.Errorf("oauth: starting local listener on 127.0.0.1:%d: %w", f.Port, err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	host := fmt.Sprintf("127.0.0.1:%d", port)
	listeners := []net.Listener{ln}
	if f.RedirectHost == "localhost" {
		host = fmt.Sprintf("localhost:%d", port)
		// "localhost" may resolve to ::1 first; listen there too if possible.
		if ln6, err := (&net.ListenConfig{}).Listen(ctx, "tcp", fmt.Sprintf("[::1]:%d", port)); err == nil {
			listeners = append(listeners, ln6)
		}
	}
	cfg := *f.Config
	cfg.RedirectURL = "http://" + host

	state, err := randomString(32)
	if err != nil {
		return nil, err
	}
	verifier := oauth2.GenerateVerifier()
	opts := []oauth2.AuthCodeOption{oauth2.AccessTypeOffline}
	if !f.DisablePKCE {
		opts = append(opts, oauth2.S256ChallengeOption(verifier))
	}
	for k, v := range f.ExtraAuthParams {
		opts = append(opts, oauth2.SetAuthURLParam(k, v))
	}
	authURL := cfg.AuthCodeURL(state, opts...)

	type result struct {
		code  string
		query url.Values
		err   error
	}
	done := make(chan result, 1)
	var once sync.Once
	srv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Only accept requests addressed to our exact loopback origin
			// (defends against DNS rebinding) and only the root path.
			if r.Host != host || r.URL.Path != "/" || r.Method != http.MethodGet {
				http.NotFound(w, r)
				return
			}
			q := r.URL.Query()
			if subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(state)) != 1 {
				http.Error(w, "Invalid state. Please start again from Waha Pool.", http.StatusBadRequest)
				return
			}
			res := result{code: q.Get("code"), query: q}
			msg := "Waha Pool is connected. You can close this tab and return to the app."
			if e := q.Get("error"); e != "" {
				res = result{err: fmt.Errorf("%w (%s)", ErrDenied, e)}
				msg = "Access was not granted. You can close this tab and try again in Waha Pool."
			} else if res.code == "" {
				res = result{err: errors.New("oauth: no authorization code in the callback")}
				msg = "Something went wrong. You can close this tab and try again in Waha Pool."
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'")
			w.Header().Set("Referrer-Policy", "no-referrer")
			_, _ = fmt.Fprintf(w, "<!doctype html><meta charset=utf-8><title>Waha Pool</title><p style=\"font:16px system-ui;margin:3em\">%s</p>", html.EscapeString(msg))
			once.Do(func() { done <- res })
		}),
	}
	for _, l := range listeners {
		go func() { _ = srv.Serve(l) }()
	}
	defer func() { _ = srv.Close() }()

	if f.OpenURL != nil {
		if err := f.OpenURL(authURL); err != nil {
			return nil, err
		}
	}
	var res result
	select {
	case res = <-done:
	case <-ctx.Done():
		return nil, fmt.Errorf("oauth: no response from the browser: %w", ctx.Err())
	}
	if res.err != nil {
		return nil, res.err
	}
	f.Callback = res.query
	if f.TokenURL != nil {
		cfg.Endpoint.TokenURL = f.TokenURL(res.query)
	}
	var exOpts []oauth2.AuthCodeOption
	if !f.DisablePKCE {
		exOpts = append(exOpts, oauth2.VerifierOption(verifier))
	}
	tok, err := cfg.Exchange(ctx, res.code, exOpts...)
	if err != nil {
		return nil, fmt.Errorf("oauth: exchanging the authorization code: %w", err)
	}
	if tok.RefreshToken == "" && !f.AllowNoRefreshToken {
		return nil, errors.New("oauth: the provider did not return a refresh token; remove Waha Pool's access in your account settings and connect again")
	}
	return tok, nil
}

// SavingTokenSource calls save whenever the underlying source returns a new
// token (refreshes can rotate refresh tokens).
func SavingTokenSource(src oauth2.TokenSource, initial *oauth2.Token, save func(*oauth2.Token) error) oauth2.TokenSource {
	return &saving{src: src, last: initial, save: save}
}

type saving struct {
	mu   sync.Mutex
	src  oauth2.TokenSource
	last *oauth2.Token
	save func(*oauth2.Token) error
}

func (s *saving) Token() (*oauth2.Token, error) {
	tok, err := s.src.Token()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// Refresh responses often omit the refresh token: keep the old one.
	if tok.RefreshToken == "" && s.last != nil {
		cp := *tok
		cp.RefreshToken = s.last.RefreshToken
		tok = &cp
	}
	if s.last == nil || tok.AccessToken != s.last.AccessToken || tok.RefreshToken != s.last.RefreshToken {
		if err := s.save(tok); err != nil {
			return nil, fmt.Errorf("oauth: saving refreshed token: %w", err)
		}
		s.last = tok
	}
	return tok, nil
}

func randomString(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
