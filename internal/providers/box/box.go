// Package box stores shards in a folder of the user's own Box account through
// the Box REST API, with the user's own "User Authentication (OAuth 2.0)" app.
// Box offers no app-folder scope; the app is limited to read/write files,
// and Waha Pool only ever touches its own "waha-pool" folder.
//
// Box refresh tokens are single-use and rotate on every refresh (60-day
// lifetime), so refreshed tokens are saved immediately.
//
// Facts used here were checked against Box's developer docs on 2026-12-03.
package box

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/httpx"
)

const (
	AuthURL           = "https://account.box.com/api/oauth2/authorize"
	TokenURL          = "https://api.box.com/oauth2/token" //nolint:gosec // endpoint URL
	DefaultAPIURL     = "https://api.box.com/2.0"
	DefaultUploadURL  = "https://upload.box.com/api/2.0"
	directUploadLimit = 50 << 20
)

// OAuthConfig returns the configuration for the user's own Box app.
func OAuthConfig(clientID, clientSecret string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     oauth2.Endpoint{AuthURL: AuthURL, TokenURL: TokenURL, AuthStyle: oauth2.AuthStyleInParams},
	}
}

// Config configures the adapter.
type Config struct {
	ID         string
	HTTPClient *http.Client // must attach OAuth credentials
	Plain      *http.Client // for pre-authenticated download URLs
	FolderName string       // default "waha-pool"
	FolderID   string
	OnFolderID func(string)
	APIURL     string
	UploadURL  string
}

// Provider is a Box adapter.
type Provider struct {
	cfg    Config
	authed *http.Client

	initMu   sync.Mutex
	mu       sync.Mutex
	folderID string
	index    map[string]entry
	loaded   bool
	maxSize  int64
}

type entry struct {
	Type     string    `json:"type"`
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified_at"`
}

func (e entry) info() providers.ObjectInfo {
	return providers.ObjectInfo{Name: e.Name, Size: e.Size, ModTime: e.Modified, ProviderID: e.ID}
}

var _ providers.Provider = (*Provider)(nil)

// New returns an adapter.
func New(cfg Config) (*Provider, error) {
	if cfg.ID == "" || cfg.HTTPClient == nil {
		return nil, errors.New("box: ID and an authorized HTTPClient are required")
	}
	if cfg.FolderName == "" {
		cfg.FolderName = "waha-pool"
	}
	if cfg.APIURL == "" {
		cfg.APIURL = DefaultAPIURL
	}
	if cfg.UploadURL == "" {
		cfg.UploadURL = DefaultUploadURL
	}
	if cfg.Plain == nil {
		cfg.Plain = httpx.NewClient()
	}
	return &Provider{cfg: cfg, authed: httpx.NoRedirect(cfg.HTTPClient), folderID: cfg.FolderID}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "box" }
func (p *Provider) FailureDomain() string { return "box" }

// Capabilities: Box allows 1000 requests and 240 uploads per minute per
// user; the free plan caps single files at 250 MB (shards are far smaller).
func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		MaxObjectSize:     directUploadLimit,
		RangeReads:        true,
		RequestsPerSecond: 3,
		Burst:             6,
		MaxConcurrency:    4,
		Activity:          providers.ActivityUnknown,
	}
}

type boxError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Context struct {
		Conflicts json.RawMessage `json:"conflicts"`
	} `json:"context_info"`
}

func classify(op string, resp *http.Response, body []byte) error {
	var e boxError
	_ = json.Unmarshal(body, &e)
	switch e.Code {
	case "storage_limit_exceeded", "insufficient_storage":
		return fmt.Errorf("%w: %s", providers.ErrQuotaExceeded, e.Message)
	case "file_size_limit_exceeded":
		return fmt.Errorf("%w: %s", providers.ErrTooLarge, e.Message)
	case "rate_limit_exceeded":
		return &providers.RateLimitError{RetryAfter: httpx.RetryAfter(resp.Header, time.Now()), Err: errors.New(e.Message)}
	case "item_name_in_use":
		return &conflictError{msg: e.Message}
	}
	return httpx.StatusError(op, resp, e.Message)
}

type conflictError struct{ msg string }

func (c *conflictError) Error() string { return "box: name already in use: " + c.msg }

func (p *Provider) do(ctx context.Context, op string, c *http.Client, req *http.Request, ok ...int) (*http.Response, error) {
	req = req.WithContext(ctx)
	req.Header.Set("User-Agent", httpx.UserAgent())
	resp, err := c.Do(req)
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			return nil, fmt.Errorf("%w: Box sign-in expired (refresh tokens last 60 days unused) or was revoked; reconnect this provider", providers.ErrUnauthorized)
		}
		return nil, httpx.TransportError(op, err)
	}
	if slices.Contains(ok, resp.StatusCode) || (len(ok) == 0 && resp.StatusCode < 300) {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	return nil, classify(op, resp, httpx.ReadSmall(resp.Body, 64<<10))
}

func decode(resp *http.Response, v any) error {
	defer func() { _ = resp.Body.Close() }()
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(v)
}

// items lists a folder with marker pagination.
func (p *Provider) items(ctx context.Context, folderID string) ([]entry, error) {
	var out []entry
	marker := ""
	for {
		q := url.Values{"fields": {"type,id,name,size,modified_at"}, "limit": {"1000"}, "usemarker": {"true"}}
		if marker != "" {
			q.Set("marker", marker)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.APIURL+"/folders/"+url.PathEscape(folderID)+"/items?"+q.Encode(), nil)
		resp, err := p.do(ctx, "list", p.authed, req) //nolint:bodyclose // closed by decode or on error
		if err != nil {
			return nil, err
		}
		var page struct {
			Entries    []entry `json:"entries"`
			NextMarker string  `json:"next_marker"`
		}
		if err := decode(resp, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Entries...)
		if page.NextMarker == "" {
			return out, nil
		}
		marker = page.NextMarker
	}
}

func (p *Provider) folder(ctx context.Context) (string, error) {
	p.mu.Lock()
	id := p.folderID
	p.mu.Unlock()
	if id != "" {
		return id, nil
	}
	p.initMu.Lock()
	defer p.initMu.Unlock()
	if p.folderID != "" {
		return p.folderID, nil
	}
	body, _ := json.Marshal(map[string]any{"name": p.cfg.FolderName, "parent": map[string]string{"id": "0"}})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.APIURL+"/folders", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.do(ctx, "create folder", p.authed, req) //nolint:bodyclose // closed by decode or on error
	var ce *conflictError
	switch {
	case err == nil:
		var e entry
		if err := decode(resp, &e); err != nil {
			return "", err
		}
		id = e.ID
	case errors.As(err, &ce):
		root, err := p.items(ctx, "0")
		if err != nil {
			return "", err
		}
		for _, e := range root {
			if e.Type == "folder" && strings.EqualFold(e.Name, p.cfg.FolderName) {
				id = e.ID
			}
		}
		if id == "" {
			return "", errors.New("box: folder exists but could not be found")
		}
	default:
		return "", err
	}
	p.mu.Lock()
	p.folderID = id
	p.mu.Unlock()
	if p.cfg.OnFolderID != nil {
		p.cfg.OnFolderID(id)
	}
	return id, nil
}

func (p *Provider) load(ctx context.Context, force bool) error {
	folder, err := p.folder(ctx)
	if err != nil {
		return err
	}
	p.initMu.Lock()
	defer p.initMu.Unlock()
	p.mu.Lock()
	loaded := p.loaded
	p.mu.Unlock()
	if loaded && !force {
		return nil
	}
	items, err := p.items(ctx, folder)
	if err != nil {
		return err
	}
	idx := map[string]entry{}
	for _, e := range items {
		if e.Type == "file" {
			idx[e.Name] = e
		}
	}
	p.mu.Lock()
	p.index, p.loaded = idx, true
	p.mu.Unlock()
	return nil
}

func (p *Provider) lookup(ctx context.Context, name string) (entry, bool, error) {
	if err := p.load(ctx, false); err != nil {
		return entry{}, false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	e, ok := p.index[name]
	return e, ok, nil
}

func (p *Provider) remember(e entry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.index != nil {
		p.index[e.Name] = e
	}
}

func (p *Provider) forget(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.index, name)
}

// Put uploads a new file or a new version of an existing one. The
// attributes part must come before the file part.
func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if size > directUploadLimit {
		return fmt.Errorf("%w: %d bytes", providers.ErrTooLarge, size)
	}
	data, err := httpx.ReadExact(r, size)
	if err != nil {
		return fmt.Errorf("box: put %s: %w", name, err)
	}
	folder, err := p.folder(ctx)
	if err != nil {
		return err
	}
	for attempt := 0; attempt < 2; attempt++ {
		existing, exists, err := p.lookup(ctx, name)
		if err != nil {
			return err
		}
		target := p.cfg.UploadURL + "/files/content"
		attrs := map[string]any{"name": name, "parent": map[string]string{"id": folder}}
		if exists {
			target = p.cfg.UploadURL + "/files/" + url.PathEscape(existing.ID) + "/content"
			attrs = map[string]any{"name": name}
		}
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		ab, _ := json.Marshal(attrs)
		_ = mw.WriteField("attributes", string(ab))
		h := textproto.MIMEHeader{}
		h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename=%q`, name))
		h.Set("Content-Type", "application/octet-stream")
		part, _ := mw.CreatePart(h)
		_, _ = part.Write(data)
		_ = mw.Close()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, target, &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := p.do(ctx, "upload", p.authed, req) //nolint:bodyclose // closed by decode or on error
		var ce *conflictError
		if errors.As(err, &ce) && attempt == 0 {
			if err := p.load(ctx, true); err != nil { // our index was stale
				return err
			}
			continue
		}
		if err != nil {
			if errors.Is(err, providers.ErrNotFound) && exists {
				p.forget(name)
				continue
			}
			return err
		}
		var res struct {
			Entries []entry `json:"entries"`
		}
		if err := decode(resp, &res); err == nil && len(res.Entries) > 0 {
			p.remember(res.Entries[0])
		}
		return nil
	}
	return fmt.Errorf("%w: box upload of %s kept conflicting", providers.ErrUnavailable, name)
}

func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := providers.ValidateName(name); err != nil {
		return nil, err
	}
	e, ok, err := p.lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	if offset < 0 || offset > e.Size {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	if offset == e.Size || length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.APIURL+"/files/"+url.PathEscape(e.ID)+"/content", nil)
	resp, err := p.do(ctx, "download", p.authed, req, http.StatusFound, http.StatusOK, http.StatusAccepted)
	if errors.Is(err, providers.ErrNotFound) {
		p.forget(name)
	}
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return httpx.RangeBody(resp, offset, length), nil
	case http.StatusAccepted: // not ready yet
		_ = resp.Body.Close()
		return nil, &providers.RateLimitError{RetryAfter: httpx.RetryAfter(resp.Header, time.Now()), Err: errors.New("box: file not ready for download")}
	}
	_ = resp.Body.Close()
	dl, _ := http.NewRequestWithContext(ctx, http.MethodGet, resp.Header.Get("Location"), nil)
	if rh := httpx.RangeHeader(offset, length); rh != "" {
		dl.Header.Set("Range", rh)
	}
	resp, err = p.do(ctx, "download", p.cfg.Plain, dl) //nolint:bodyclose // returned to the caller or closed by decode
	if err != nil {
		return nil, err
	}
	return httpx.RangeBody(resp, offset, length), nil
}

// Delete trashes the file and then removes it from the trash, so the space
// is really freed.
func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	e, ok, err := p.lookup(ctx, name)
	if err != nil || !ok {
		return err
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, p.cfg.APIURL+"/files/"+url.PathEscape(e.ID), nil)
	resp, err := p.do(ctx, "delete", p.authed, req, http.StatusNoContent)
	if err != nil && !errors.Is(err, providers.ErrNotFound) {
		return err
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	req, _ = http.NewRequestWithContext(ctx, http.MethodDelete, p.cfg.APIURL+"/files/"+url.PathEscape(e.ID)+"/trash", nil)
	if resp, err := p.do(ctx, "purge", p.authed, req, http.StatusNoContent); err == nil {
		_ = resp.Body.Close()
	} else if !errors.Is(err, providers.ErrNotFound) {
		return err
	}
	p.forget(name)
	return nil
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		if err := p.load(ctx, true); err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		p.mu.Lock()
		infos := make([]providers.ObjectInfo, 0, len(p.index))
		for _, e := range p.index {
			if providers.ValidateName(e.Name) == nil {
				infos = append(infos, e.info())
			}
		}
		p.mu.Unlock()
		slices.SortFunc(infos, func(a, b providers.ObjectInfo) int { return strings.Compare(a.Name, b.Name) })
		for _, info := range infos {
			if !yield(info, nil) {
				return
			}
		}
	}
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	e, ok, err := p.lookup(ctx, name)
	if err != nil {
		return providers.ObjectInfo{}, err
	}
	if !ok {
		return providers.ObjectInfo{}, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	return e.info(), nil
}

func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.APIURL+"/users/me?fields=space_amount,space_used,max_upload_size", nil)
	resp, err := p.do(ctx, "quota", p.authed, req) //nolint:bodyclose // returned to the caller or closed by decode
	if err != nil {
		return providers.Quota{}, err
	}
	var u struct {
		SpaceAmount   json.Number `json:"space_amount"`
		SpaceUsed     int64       `json:"space_used"`
		MaxUploadSize int64       `json:"max_upload_size"`
	}
	if err := decode(resp, &u); err != nil {
		return providers.Quota{}, err
	}
	p.mu.Lock()
	p.maxSize = u.MaxUploadSize
	p.mu.Unlock()
	total, err := strconv.ParseFloat(u.SpaceAmount.String(), 64)
	if err != nil {
		return providers.Quota{}, fmt.Errorf("box: bad space_amount %q", u.SpaceAmount)
	}
	if total >= 1e15 { // Box reports "unlimited" as a huge number
		return providers.Quota{Used: u.SpaceUsed, Unlimited: true}, nil
	}
	return providers.Quota{Used: u.SpaceUsed, Total: int64(total)}, nil
}

func (p *Provider) HealthCheck(ctx context.Context) error {
	if _, err := p.Quota(ctx); err != nil {
		return err
	}
	_, err := p.folder(ctx)
	return err
}
