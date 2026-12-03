// Package koofr stores shards in a Koofr account through Koofr's REST API,
// authenticated with an application-specific password (never the account
// password). Objects live in one folder ("/waha-pool") of the primary mount.
//
// Endpoints follow Koofr's official Go client (github.com/koofr/go-koofrclient,
// MIT), checked on 2026-12-03: POST /token, GET /api/v2/mounts,
// /api/v2/mounts/{id}/files/{info,list,folder,remove} and
// /content/api/v2/mounts/{id}/files/{put,get}.
package koofr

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
	"net/url"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/httpx"
)

// DefaultBaseURL is Koofr's API host.
const DefaultBaseURL = "https://app.koofr.net"

// Config configures the adapter.
type Config struct {
	ID          string
	Email       string
	AppPassword string // application-specific password, revocable in Koofr
	Folder      string // default "/waha-pool"
	BaseURL     string
	HTTPClient  *http.Client
}

// Provider is a Koofr adapter.
type Provider struct {
	cfg    Config
	client *http.Client

	mu      sync.Mutex
	token   string
	mountID string
	ready   bool // folder exists
}

var _ providers.Provider = (*Provider)(nil)

// New returns an adapter. No network calls are made until first use.
func New(cfg Config) (*Provider, error) {
	if cfg.ID == "" || cfg.Email == "" || cfg.AppPassword == "" {
		return nil, errors.New("koofr: ID, email and app password are required")
	}
	if cfg.Folder == "" {
		cfg.Folder = "/waha-pool"
	}
	cfg.Folder = path.Clean("/" + cfg.Folder)
	if cfg.Folder == "/" {
		return nil, errors.New("koofr: use a folder, not the root")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = httpx.NewClient()
	}
	return &Provider{cfg: cfg, client: cfg.HTTPClient}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "koofr" }
func (p *Provider) FailureDomain() string { return "koofr" }

// Capabilities: Koofr documents no API rate limits, so conservative values
// are used. Its terms say Koofr contacts users who haven't logged in for 2
// years; whether API access counts as logging in is not documented.
func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		RangeReads:        true,
		RequestsPerSecond: 5,
		Burst:             5,
		MaxConcurrency:    3,
		Activity:          providers.ActivityUnknown,
		InactivityWindow:  2 * 365 * 24 * time.Hour,
	}
}

func (p *Provider) login(ctx context.Context) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.token != "" {
		return p.token, nil
	}
	body, _ := json.Marshal(map[string]string{"email": p.cfg.Email, "password": p.cfg.AppPassword})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.cfg.BaseURL+"/token", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", httpx.UserAgent())
	resp, err := p.client.Do(req)
	if err != nil {
		return "", httpx.TransportError("login", err)
	}
	defer func() { _ = resp.Body.Close() }()
	rb := httpx.ReadSmall(resp.Body, 1<<20)
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusBadRequest {
		return "", fmt.Errorf("%w: Koofr rejected the email or app password", providers.ErrUnauthorized)
	}
	if resp.StatusCode != http.StatusOK {
		return "", httpx.StatusError("login", resp, "")
	}
	var t struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(rb, &t); err != nil || t.Token == "" {
		return "", errors.New("koofr: login returned no token")
	}
	p.token = t.Token
	return t.Token, nil
}

// do sends a request with the session token, logging in again once if the
// token expired. body is re-created per attempt by mk.
func (p *Provider) do(ctx context.Context, op string, mk func() (*http.Request, error), okStatus ...int) (*http.Response, error) {
	for attempt := 0; attempt < 2; attempt++ {
		tok, err := p.login(ctx)
		if err != nil {
			return nil, err
		}
		req, err := mk()
		if err != nil {
			return nil, err
		}
		req = req.WithContext(ctx)
		req.Header.Set("Authorization", "Token token="+tok)
		req.Header.Set("User-Agent", httpx.UserAgent())
		resp, err := p.client.Do(req)
		if err != nil {
			return nil, httpx.TransportError(op, err)
		}
		if slices.Contains(okStatus, resp.StatusCode) || (len(okStatus) == 0 && resp.StatusCode < 300) {
			return resp, nil
		}
		body := httpx.ReadSmall(resp.Body, 64<<10)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized && attempt == 0 {
			p.mu.Lock()
			p.token = ""
			p.mu.Unlock()
			continue
		}
		return nil, classify(op, resp, body)
	}
	return nil, fmt.Errorf("%w: Koofr session keeps expiring", providers.ErrUnauthorized)
}

func classify(op string, resp *http.Response, body []byte) error {
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(body, &e)
	msg := e.Error.Message
	if strings.Contains(strings.ToLower(e.Error.Code+msg), "quota") || strings.Contains(strings.ToLower(msg), "space") {
		return fmt.Errorf("%w: %s", providers.ErrQuotaExceeded, msg)
	}
	return httpx.StatusError(op, resp, msg)
}

type mount struct {
	ID         string `json:"id"`
	IsPrimary  bool   `json:"isPrimary"`
	SpaceTotal int64  `json:"spaceTotal"`
	SpaceUsed  int64  `json:"spaceUsed"`
}

func (p *Provider) mount(ctx context.Context) (string, error) {
	p.mu.Lock()
	id := p.mountID
	p.mu.Unlock()
	if id != "" {
		return id, nil
	}
	resp, err := p.do(ctx, "mounts", func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/api/v2/mounts", nil)
	})
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	var ms struct {
		Mounts []mount `json:"mounts"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&ms); err != nil {
		return "", err
	}
	for _, m := range ms.Mounts {
		if m.IsPrimary {
			id = m.ID
		}
	}
	if id == "" {
		return "", errors.New("koofr: no primary storage mount found")
	}
	p.mu.Lock()
	p.mountID = id
	p.mu.Unlock()
	return id, nil
}

func (p *Provider) apiURL(mountID, op, filePath string, extra url.Values) string {
	q := url.Values{"path": {filePath}}
	for k, v := range extra {
		q[k] = v
	}
	prefix := "/api/v2/mounts/"
	if op == "put" || op == "get" {
		prefix = "/content/api/v2/mounts/"
	}
	return p.cfg.BaseURL + prefix + url.PathEscape(mountID) + "/files/" + op + "?" + q.Encode()
}

func (p *Provider) ensureFolder(ctx context.Context, mountID string) error {
	p.mu.Lock()
	ready := p.ready
	p.mu.Unlock()
	if ready {
		return nil
	}
	resp, err := p.do(ctx, "folder info", func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, p.apiURL(mountID, "info", p.cfg.Folder, nil), nil)
	})
	if errors.Is(err, providers.ErrNotFound) {
		parent, name := path.Split(p.cfg.Folder)
		body, _ := json.Marshal(map[string]string{"name": name})
		resp, err = p.do(ctx, "create folder", func() (*http.Request, error) {
			r, err := http.NewRequestWithContext(ctx, http.MethodPost, p.apiURL(mountID, "folder", path.Clean(parent), nil), bytes.NewReader(body))
			if err == nil {
				r.Header.Set("Content-Type", "application/json")
			}
			return r, err
		}, http.StatusOK, http.StatusCreated, http.StatusConflict)
	}
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	p.mu.Lock()
	p.ready = true
	p.mu.Unlock()
	return nil
}

func (p *Provider) setup(ctx context.Context) (string, error) {
	id, err := p.mount(ctx)
	if err != nil {
		return "", err
	}
	return id, p.ensureFolder(ctx, id)
}

func (p *Provider) objPath(name string) string { return p.cfg.Folder + "/" + name }

// Put uploads with overwrite=true and autorename=false so the name is kept.
func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := httpx.ReadExact(r, size)
	if err != nil {
		return fmt.Errorf("koofr: put %s: %w", name, err)
	}
	mountID, err := p.setup(ctx)
	if err != nil {
		return err
	}
	resp, err := p.do(ctx, "upload", func() (*http.Request, error) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		part, err := mw.CreateFormFile("file", name)
		if err != nil {
			return nil, err
		}
		_, _ = part.Write(data)
		_ = mw.Close()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.apiURL(mountID, "put", p.cfg.Folder, url.Values{
			"filename": {name}, "info": {"true"}, "overwrite": {"true"}, "autorename": {"false"},
		}), &body)
		if err == nil {
			req.Header.Set("Content-Type", mw.FormDataContentType())
		}
		return req, err
	})
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var info fileInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&info); err == nil && info.Name != "" && info.Name != name {
		return fmt.Errorf("koofr: upload of %s was stored as %s", name, info.Name)
	}
	return nil
}

type fileInfo struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Modified int64  `json:"modified"` // Unix milliseconds
	Size     int64  `json:"size"`
}

func (f fileInfo) info() providers.ObjectInfo {
	return providers.ObjectInfo{Name: f.Name, Size: f.Size, ModTime: time.UnixMilli(f.Modified)}
}

func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := providers.ValidateName(name); err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	info, err := p.Stat(ctx, name)
	if err != nil {
		return nil, err
	}
	if offset > info.Size {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	if offset == info.Size || length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	mountID, err := p.setup(ctx)
	if err != nil {
		return nil, err
	}
	resp, err := p.do(ctx, "download", func() (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.apiURL(mountID, "get", p.objPath(name), nil), nil)
		if err == nil {
			if rh := httpx.RangeHeader(offset, length); rh != "" {
				req.Header.Set("Range", rh)
			}
		}
		return req, err
	})
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	mountID, err := p.setup(ctx)
	if err != nil {
		return providers.ObjectInfo{}, err
	}
	resp, err := p.do(ctx, "info", func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, p.apiURL(mountID, "info", p.objPath(name), nil), nil)
	})
	if err != nil {
		return providers.ObjectInfo{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var f fileInfo
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&f); err != nil {
		return providers.ObjectInfo{}, err
	}
	if f.Type == "dir" {
		return providers.ObjectInfo{}, fmt.Errorf("%w: %s is a folder", providers.ErrNotFound, name)
	}
	f.Name = name
	return f.info(), nil
}

func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	mountID, err := p.setup(ctx)
	if err != nil {
		return err
	}
	resp, err := p.do(ctx, "delete", func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodDelete, p.apiURL(mountID, "remove", p.objPath(name), nil), nil)
	})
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
		mountID, err := p.setup(ctx)
		if err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		resp, err := p.do(ctx, "list", func() (*http.Request, error) {
			return http.NewRequestWithContext(ctx, http.MethodGet, p.apiURL(mountID, "list", p.cfg.Folder, nil), nil)
		})
		if err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		var res struct {
			Files []fileInfo `json:"files"`
		}
		err = json.NewDecoder(io.LimitReader(resp.Body, 64<<20)).Decode(&res)
		_ = resp.Body.Close()
		if err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		slices.SortFunc(res.Files, func(a, b fileInfo) int { return strings.Compare(a.Name, b.Name) })
		for _, f := range res.Files {
			if f.Type != "file" || providers.ValidateName(f.Name) != nil {
				continue
			}
			if !yield(f.info(), nil) {
				return
			}
		}
	}
}

// Quota reads the primary mount's space. Koofr reports spaceTotal and
// spaceUsed in MiB (as Koofr's clients interpret them); verify with a live
// test before relying on exact numbers.
func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	mountID, err := p.mount(ctx)
	if err != nil {
		return providers.Quota{}, err
	}
	resp, err := p.do(ctx, "mount details", func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.BaseURL+"/api/v2/mounts/"+url.PathEscape(mountID), nil)
	})
	if err != nil {
		return providers.Quota{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	var m mount
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m); err != nil {
		return providers.Quota{}, err
	}
	const mib = 1 << 20
	return providers.Quota{Used: m.SpaceUsed * mib, Total: m.SpaceTotal * mib}, nil
}

// HealthCheck logs in again, reads the quota and lists the folder.
func (p *Provider) HealthCheck(ctx context.Context) error {
	p.mu.Lock()
	p.token = ""
	p.mu.Unlock()
	if _, err := p.Quota(ctx); err != nil {
		return err
	}
	for _, err := range p.List(ctx) {
		if err != nil {
			return err
		}
		break
	}
	return nil
}
