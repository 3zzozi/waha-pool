// Package dropbox stores shards in the Dropbox "App folder" of the user's own
// app (scoped access, App folder type) through the Dropbox HTTP API v2, with
// OAuth PKCE (no secret) and offline refresh tokens.
//
// Facts used here were checked against Dropbox's docs on 2026-12-03.
package dropbox

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/httpx"
)

const (
	AuthURL           = "https://www.dropbox.com/oauth2/authorize"
	TokenURL          = "https://api.dropboxapi.com/oauth2/token" //nolint:gosec // endpoint URL
	DefaultAPIURL     = "https://api.dropboxapi.com"
	DefaultContentURL = "https://content.dropboxapi.com"
	// RedirectPort is fixed because Dropbox requires the exact redirect URI
	// (http://localhost:53682) to be registered in the app settings.
	RedirectPort = 53682
	maxUpload    = 150 << 20 // files/upload limit
)

// OAuthConfig returns the configuration for the user's own app (the app key
// is the client id; PKCE replaces the secret).
func OAuthConfig(appKey string) *oauth2.Config {
	return &oauth2.Config{
		ClientID: appKey,
		Endpoint: oauth2.Endpoint{AuthURL: AuthURL, TokenURL: TokenURL, AuthStyle: oauth2.AuthStyleInParams},
	}
}

// AuthParams requests a refresh token.
var AuthParams = map[string]string{"token_access_type": "offline"}

// Config configures the adapter.
type Config struct {
	ID         string
	HTTPClient *http.Client // must attach OAuth credentials
	APIURL     string
	ContentURL string
}

// Provider is a Dropbox adapter.
type Provider struct{ cfg Config }

var _ providers.Provider = (*Provider)(nil)

// New returns an adapter.
func New(cfg Config) (*Provider, error) {
	if cfg.ID == "" || cfg.HTTPClient == nil {
		return nil, errors.New("dropbox: ID and an authorized HTTPClient are required")
	}
	if cfg.APIURL == "" {
		cfg.APIURL = DefaultAPIURL
	}
	if cfg.ContentURL == "" {
		cfg.ContentURL = DefaultContentURL
	}
	return &Provider{cfg: cfg}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "dropbox" }
func (p *Provider) FailureDomain() string { return "dropbox" }

// Capabilities: Dropbox publishes no numeric rate limits and returns
// too_many_write_operations for parallel writes, so concurrency is low.
// Basic accounts not accessed for 12 months (6 months from 2027-01-01 under
// the 2026 terms) may be closed.
func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		MaxObjectSize:     maxUpload,
		RangeReads:        true,
		RequestsPerSecond: 5,
		Burst:             5,
		MaxConcurrency:    2,
		Activity:          providers.ActivityUnknown,
		InactivityWindow:  182 * 24 * time.Hour,
	}
}

func path(name string) string { return "/" + name }

func classify(op string, resp *http.Response, body []byte) error {
	var e struct {
		Summary string `json:"error_summary"`
		Error   any    `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	s := e.Summary
	if s == "" {
		s = strings.TrimSpace(string(body))
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return &providers.RateLimitError{RetryAfter: httpx.RetryAfter(resp.Header, time.Now()), Err: fmt.Errorf("%s: %s", op, s)}
	case strings.Contains(s, "not_found"):
		return fmt.Errorf("%w: %s", providers.ErrNotFound, s)
	case strings.Contains(s, "insufficient_space"):
		return fmt.Errorf("%w: %s", providers.ErrQuotaExceeded, s)
	case strings.Contains(s, "too_many_write_operations"):
		return &providers.RateLimitError{RetryAfter: time.Second, Err: errors.New(s)}
	case resp.StatusCode == http.StatusUnauthorized || strings.Contains(s, "invalid_access_token") || strings.Contains(s, "expired_access_token"):
		return fmt.Errorf("%w: %s", providers.ErrUnauthorized, s)
	}
	return httpx.StatusError(op, resp, s)
}

func (p *Provider) send(ctx context.Context, op string, req *http.Request) (*http.Response, error) {
	req = req.WithContext(ctx)
	req.Header.Set("User-Agent", httpx.UserAgent())
	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			return nil, fmt.Errorf("%w: Dropbox sign-in expired or was revoked; reconnect this provider", providers.ErrUnauthorized)
		}
		return nil, httpx.TransportError(op, err)
	}
	if resp.StatusCode < 300 {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	return nil, classify(op, resp, httpx.ReadSmall(resp.Body, 64<<10))
}

// rpc calls a JSON endpoint on the API host.
func (p *Provider) rpc(ctx context.Context, endpoint string, arg, out any) error {
	body := []byte("null")
	if arg != nil {
		body, _ = json.Marshal(arg)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.APIURL+"/2/"+endpoint, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.send(ctx, endpoint, req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		return nil
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(out)
}

// apiArg encodes the Dropbox-API-Arg header; non-ASCII must be \u-escaped
// (our names are ASCII, but stay correct regardless).
func apiArg(v any) string {
	b, _ := json.Marshal(v)
	var sb strings.Builder
	for _, r := range string(b) {
		if r > 0x7e {
			fmt.Fprintf(&sb, `\u%04x`, r)
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if size > maxUpload {
		return fmt.Errorf("%w: %d bytes", providers.ErrTooLarge, size)
	}
	data, err := httpx.ReadExact(r, size)
	if err != nil {
		return fmt.Errorf("dropbox: put %s: %w", name, err)
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.ContentURL+"/2/files/upload", bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Dropbox-API-Arg", apiArg(map[string]any{"path": path(name), "mode": "overwrite", "autorename": false, "mute": true}))
	resp, err := p.send(ctx, "upload", req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := providers.ValidateName(name); err != nil {
		return nil, err
	}
	info, err := p.Stat(ctx, name)
	if err != nil {
		return nil, err
	}
	if offset < 0 || offset > info.Size {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	if offset == info.Size || length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.ContentURL+"/2/files/download", nil)
	req.Header.Set("Dropbox-API-Arg", apiArg(map[string]any{"path": path(name)}))
	if rh := httpx.RangeHeader(offset, length); rh != "" {
		req.Header.Set("Range", rh)
	}
	resp, err := p.send(ctx, "download", req) //nolint:bodyclose // returned to the caller or closed by decode
	if err != nil {
		return nil, err
	}
	return httpx.RangeBody(resp, offset, length), nil
}

type entry struct {
	Tag      string    `json:".tag"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"server_modified"`
	ID       string    `json:"id"`
}

func (e entry) info() providers.ObjectInfo {
	return providers.ObjectInfo{Name: e.Name, Size: e.Size, ModTime: e.Modified, ProviderID: e.ID}
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	var e entry
	if err := p.rpc(ctx, "files/get_metadata", map[string]any{"path": path(name)}, &e); err != nil {
		return providers.ObjectInfo{}, err
	}
	if e.Tag != "file" {
		return providers.ObjectInfo{}, fmt.Errorf("%w: %s is not a file", providers.ErrNotFound, name)
	}
	return e.info(), nil
}

func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	err := p.rpc(ctx, "files/delete_v2", map[string]any{"path": path(name)}, nil)
	if errors.Is(err, providers.ErrNotFound) {
		return nil
	}
	return err
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		var page struct {
			Entries []entry `json:"entries"`
			Cursor  string  `json:"cursor"`
			HasMore bool    `json:"has_more"`
		}
		if err := p.rpc(ctx, "files/list_folder", map[string]any{"path": "", "limit": 2000}, &page); err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		var all []providers.ObjectInfo
		for {
			for _, e := range page.Entries {
				if e.Tag == "file" && providers.ValidateName(e.Name) == nil {
					all = append(all, e.info())
				}
			}
			if !page.HasMore {
				break
			}
			cursor := page.Cursor
			page.Entries = nil
			if err := p.rpc(ctx, "files/list_folder/continue", map[string]any{"cursor": cursor}, &page); err != nil {
				yield(providers.ObjectInfo{}, err)
				return
			}
		}
		slices.SortFunc(all, func(a, b providers.ObjectInfo) int { return strings.Compare(a.Name, b.Name) })
		for _, info := range all {
			if !yield(info, nil) {
				return
			}
		}
	}
}

func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	var u struct {
		Used       int64 `json:"used"`
		Allocation struct {
			Allocated int64 `json:"allocated"`
		} `json:"allocation"`
	}
	if err := p.rpc(ctx, "users/get_space_usage", nil, &u); err != nil {
		return providers.Quota{}, err
	}
	return providers.Quota{Used: u.Used, Total: u.Allocation.Allocated}, nil
}

func (p *Provider) HealthCheck(ctx context.Context) error {
	if _, err := p.Quota(ctx); err != nil {
		return err
	}
	return p.rpc(ctx, "files/list_folder", map[string]any{"path": "", "limit": 1}, nil)
}
