// Package onedrive stores shards in the OneDrive App Folder
// (Apps/<app name>) of a personal Microsoft account through Microsoft Graph,
// with the least-privilege Files.ReadWrite.AppFolder scope and the user's own
// app registration (public client, PKCE, no secret).
//
// Facts used here were checked against Microsoft's docs on 2026-12-03.
package onedrive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"golang.org/x/oauth2"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/httpx"
)

const (
	AuthURL        = "https://login.microsoftonline.com/consumers/oauth2/v2.0/authorize"
	TokenURL       = "https://login.microsoftonline.com/consumers/oauth2/v2.0/token" //nolint:gosec // endpoint URL
	DefaultBaseURL = "https://graph.microsoft.com/v1.0"
	// Microsoft recommends upload sessions above 10 MiB; fragments must be
	// multiples of 320 KiB.
	simpleLimit  = 10 << 20
	fragmentSize = 32 * 320 << 10 // 10 MiB
)

// Scopes are the only permissions requested.
var Scopes = []string{"Files.ReadWrite.AppFolder", "offline_access"}

// OAuthConfig returns the configuration for the user's own app registration
// ("Personal accounts only", platform "Mobile and desktop applications",
// redirect URI http://localhost). Public clients use no secret.
func OAuthConfig(clientID string) *oauth2.Config {
	return &oauth2.Config{
		ClientID: clientID,
		Endpoint: oauth2.Endpoint{AuthURL: AuthURL, TokenURL: TokenURL, AuthStyle: oauth2.AuthStyleInParams},
		Scopes:   Scopes,
	}
}

// Config configures the adapter.
type Config struct {
	ID         string
	HTTPClient *http.Client // must attach OAuth credentials
	// Plain is used for pre-authenticated download and upload-session URLs,
	// which must not receive the bearer token.
	Plain   *http.Client
	BaseURL string
}

// Provider is a OneDrive adapter.
type Provider struct {
	cfg    Config
	authed *http.Client
}

var _ providers.Provider = (*Provider)(nil)

// New returns an adapter.
func New(cfg Config) (*Provider, error) {
	if cfg.ID == "" || cfg.HTTPClient == nil {
		return nil, errors.New("onedrive: ID and an authorized HTTPClient are required")
	}
	if cfg.Plain == nil {
		cfg.Plain = httpx.NewClient()
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	return &Provider{cfg: cfg, authed: httpx.NoRedirect(cfg.HTTPClient)}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "onedrive" }
func (p *Provider) FailureDomain() string { return "onedrive" }

// Capabilities: Microsoft's Services Agreement requires signing in to
// OneDrive at least once a year; API use is not documented to count.
func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		RangeReads:        true,
		ResumableUploads:  true,
		RequestsPerSecond: 8,
		Burst:             8,
		MaxConcurrency:    4,
		Activity:          providers.ActivityLoginRequired,
		InactivityWindow:  365 * 24 * time.Hour,
	}
}

type graphError struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

func classify(op string, resp *http.Response, body []byte) error {
	var ge graphError
	_ = json.Unmarshal(body, &ge)
	switch ge.Error.Code {
	case "quotaLimitReached", "insufficientStorage":
		return fmt.Errorf("%w: %s", providers.ErrQuotaExceeded, ge.Error.Message)
	case "activityLimitReached":
		return &providers.RateLimitError{RetryAfter: httpx.RetryAfter(resp.Header, time.Now()), Err: errors.New(ge.Error.Message)}
	case "itemNotFound":
		return fmt.Errorf("%w: %s", providers.ErrNotFound, ge.Error.Message)
	case "accessDenied", "unauthenticated", "InvalidAuthenticationToken":
		return fmt.Errorf("%w: %s", providers.ErrUnauthorized, ge.Error.Message)
	}
	if resp.StatusCode == http.StatusServiceUnavailable && resp.Header.Get("Retry-After") != "" {
		return &providers.RateLimitError{RetryAfter: httpx.RetryAfter(resp.Header, time.Now()), Err: errors.New(op + ": throttled")}
	}
	return httpx.StatusError(op, resp, ge.Error.Message)
}

func (p *Provider) do(ctx context.Context, op string, c *http.Client, req *http.Request, ok ...int) (*http.Response, error) {
	req = req.WithContext(ctx)
	req.Header.Set("User-Agent", httpx.UserAgent())
	resp, err := c.Do(req)
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			return nil, fmt.Errorf("%w: Microsoft sign-in expired or was revoked; reconnect this provider", providers.ErrUnauthorized)
		}
		return nil, httpx.TransportError(op, err)
	}
	if slices.Contains(ok, resp.StatusCode) || (len(ok) == 0 && resp.StatusCode < 300) {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	return nil, classify(op, resp, httpx.ReadSmall(resp.Body, 64<<10))
}

func (p *Provider) itemURL(name, suffix string) string {
	return p.cfg.BaseURL + "/me/drive/special/approot:/" + url.PathEscape(name) + ":" + suffix
}

type item struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"lastModifiedDateTime"`
	File     *struct{} `json:"file"`
}

func (it item) info() providers.ObjectInfo {
	return providers.ObjectInfo{Name: it.Name, Size: it.Size, ModTime: it.Modified, ProviderID: it.ID}
}

// Put uploads with conflictBehavior=replace.
func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := httpx.ReadExact(r, size)
	if err != nil {
		return fmt.Errorf("onedrive: put %s: %w", name, err)
	}
	if len(data) <= simpleLimit {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, p.itemURL(name, "/content")+"?@microsoft.graph.conflictBehavior=replace", bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/octet-stream")
		resp, err := p.do(ctx, "upload", p.authed, req)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		return nil
	}
	return p.uploadSession(ctx, name, data)
}

func (p *Provider) uploadSession(ctx context.Context, name string, data []byte) error {
	body, _ := json.Marshal(map[string]any{"item": map[string]any{"@microsoft.graph.conflictBehavior": "replace"}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.itemURL(name, "/createUploadSession"), bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.do(ctx, "create upload session", p.authed, req)
	if err != nil {
		return err
	}
	var s struct {
		UploadURL string `json:"uploadUrl"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&s)
	_ = resp.Body.Close()
	if err != nil || s.UploadURL == "" {
		return fmt.Errorf("%w: no upload URL", providers.ErrUnavailable)
	}
	total := int64(len(data))
	for off := int64(0); off < total; {
		end := min(off+fragmentSize, total)
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, s.UploadURL, bytes.NewReader(data[off:end]))
		req.ContentLength = end - off
		req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", off, end-1, total))
		// No Authorization header: the session URL is pre-authenticated.
		resp, err := p.do(ctx, "upload fragment", p.cfg.Plain, req, http.StatusOK, http.StatusCreated, http.StatusAccepted)
		if err != nil {
			return err
		}
		_ = resp.Body.Close()
		off = end
	}
	return nil
}

// Get follows the 302 to the pre-authenticated URL itself, sending the
// Range header there and no bearer token.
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
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.itemURL(name, "/content"), nil)
	resp, err := p.do(ctx, "download", p.authed, req, http.StatusFound, http.StatusOK)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK {
		return httpx.RangeBody(resp, offset, length), nil
	}
	_ = resp.Body.Close()
	loc := resp.Header.Get("Location")
	if loc == "" {
		return nil, fmt.Errorf("%w: download redirect without Location", providers.ErrUnavailable)
	}
	dl, _ := http.NewRequestWithContext(ctx, http.MethodGet, loc, nil)
	if rh := httpx.RangeHeader(offset, length); rh != "" {
		dl.Header.Set("Range", rh)
	}
	resp, err = p.do(ctx, "download", p.cfg.Plain, dl) //nolint:bodyclose // returned to the caller
	if err != nil {
		return nil, err
	}
	return httpx.RangeBody(resp, offset, length), nil
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.itemURL(name, "")+"?$select=id,name,size,lastModifiedDateTime,file", nil)
	resp, err := p.do(ctx, "stat", p.authed, req)
	if err != nil {
		return providers.ObjectInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var it item
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&it); err != nil {
		return providers.ObjectInfo{}, err
	}
	if it.File == nil {
		return providers.ObjectInfo{}, fmt.Errorf("%w: %s is a folder", providers.ErrNotFound, name)
	}
	return it.info(), nil
}

// Delete removes an item permanently where the API allows it, otherwise it
// goes to the recycle bin (which may still count against the quota).
func (p *Provider) Delete(ctx context.Context, name string) error {
	info, err := p.Stat(ctx, name)
	if errors.Is(err, providers.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.BaseURL+"/me/drive/items/"+url.PathEscape(info.ProviderID)+"/permanentDelete", nil)
	resp, err := p.do(ctx, "permanent delete", p.authed, req, http.StatusNoContent, http.StatusOK)
	if err == nil {
		_ = resp.Body.Close()
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// permanentDelete isn't available on every account type: fall back to
	// a normal delete (recycle bin).
	req, _ = http.NewRequestWithContext(ctx, http.MethodDelete, p.cfg.BaseURL+"/me/drive/items/"+url.PathEscape(info.ProviderID), nil)
	resp, err = p.do(ctx, "delete", p.authed, req, http.StatusNoContent, http.StatusOK)
	if errors.Is(err, providers.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		next := p.cfg.BaseURL + "/me/drive/special/approot/children?$top=1000&$select=id,name,size,lastModifiedDateTime,file"
		var all []providers.ObjectInfo
		for next != "" {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, next, nil)
			resp, err := p.do(ctx, "list", p.authed, req)
			if err != nil {
				yield(providers.ObjectInfo{}, err)
				return
			}
			var page struct {
				Value []item `json:"value"`
				Next  string `json:"@odata.nextLink"`
			}
			err = json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&page)
			_ = resp.Body.Close()
			if err != nil {
				yield(providers.ObjectInfo{}, err)
				return
			}
			for _, it := range page.Value {
				if it.File != nil && providers.ValidateName(it.Name) == nil {
					all = append(all, it.info())
				}
			}
			next = page.Next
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
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/me/drive?$select=quota", nil)
	resp, err := p.do(ctx, "quota", p.authed, req)
	if err != nil {
		return providers.Quota{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var d struct {
		Quota struct {
			Total     int64 `json:"total"`
			Used      int64 `json:"used"`
			Remaining int64 `json:"remaining"`
		} `json:"quota"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&d); err != nil {
		return providers.Quota{}, err
	}
	used := d.Quota.Used
	if used == 0 && d.Quota.Remaining > 0 {
		used = max(d.Quota.Total-d.Quota.Remaining, 0)
	}
	return providers.Quota{Used: used, Total: d.Quota.Total}, nil
}

func (p *Provider) HealthCheck(ctx context.Context) error {
	if _, err := p.Quota(ctx); err != nil {
		return err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/me/drive/special/approot/children?$top=1&$select=id", nil)
	resp, err := p.do(ctx, "health list", p.authed, req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}
