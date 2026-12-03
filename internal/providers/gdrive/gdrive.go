// Package gdrive stores shards in Google Drive through the Drive REST API v3,
// using the user's own OAuth client and the least-privilege drive.file scope
// (the app can only see files it created).
//
// Everything lives in one folder ("waha-pool" in My Drive). Drive allows
// duplicate names, so the adapter keeps a name → file-id index of the folder,
// updates existing files in place, and removes stray duplicates.
//
// Facts used here were checked against the official docs on 2026-12-03
// (see docs/providers.md).
package gdrive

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
	// Scope is the only OAuth scope requested.
	Scope = "https://www.googleapis.com/auth/drive.file"
	// AuthURL and TokenURL are Google's OAuth endpoints for installed apps.
	AuthURL  = "https://accounts.google.com/o/oauth2/v2/auth"
	TokenURL = "https://oauth2.googleapis.com/token" //nolint:gosec // endpoint URL, not a credential
	// DefaultBaseURL is the Drive API host.
	DefaultBaseURL = "https://www.googleapis.com"
	// Uploads up to this size use a single multipart request; larger ones
	// use a resumable session (Google's guidance: multipart for ≤ 5 MB).
	multipartLimit = 5 << 20

	folderMime = "application/vnd.google-apps.folder"
)

// OAuthConfig returns the OAuth configuration for the user's own Desktop-app
// client.
func OAuthConfig(clientID, clientSecret string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret, // not confidential for desktop apps, per Google
		Endpoint:     oauth2.Endpoint{AuthURL: AuthURL, TokenURL: TokenURL, AuthStyle: oauth2.AuthStyleInParams},
		Scopes:       []string{Scope},
	}
}

// AuthParams are extra authorization parameters: prompt=consent makes
// Google return a refresh token even when access was granted before.
var AuthParams = map[string]string{"prompt": "consent"}

// Config configures the adapter.
type Config struct {
	ID string // instance id, e.g. "gdrive-1"
	// HTTPClient must attach OAuth credentials (oauth2.NewClient).
	HTTPClient *http.Client
	FolderName string // default "waha-pool"
	// FolderID, if known, skips the folder lookup. OnFolderID is called when
	// the folder is found or created so callers can remember it.
	FolderID   string
	OnFolderID func(id string)
	BaseURL    string // tests point this at a fake server
}

// Provider is a Google Drive adapter.
type Provider struct {
	cfg    Config
	client *http.Client

	// initMu serializes folder creation and index loading: concurrent first
	// uploads must not each create a folder (Drive allows duplicates).
	initMu   sync.Mutex
	mu       sync.Mutex
	folderID string
	index    map[string]fileMeta // name -> file
	loaded   bool
}

type fileMeta struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Size     string `json:"size"`
	Modified string `json:"modifiedTime"`
	Created  string `json:"createdTime"`
	Mime     string `json:"mimeType"`
}

func (f fileMeta) info() providers.ObjectInfo {
	size, _ := strconv.ParseInt(f.Size, 10, 64)
	mod, _ := time.Parse(time.RFC3339Nano, f.Modified)
	return providers.ObjectInfo{Name: f.Name, Size: size, ModTime: mod, ProviderID: f.ID}
}

var _ providers.Provider = (*Provider)(nil)

// New returns an adapter. No network calls are made until first use.
func New(cfg Config) (*Provider, error) {
	if cfg.ID == "" || cfg.HTTPClient == nil {
		return nil, errors.New("gdrive: ID and an authorized HTTPClient are required")
	}
	if cfg.FolderName == "" {
		cfg.FolderName = "waha-pool"
	}
	if strings.ContainsAny(cfg.FolderName, `'\/`) {
		return nil, errors.New("gdrive: folder name must not contain quotes, slashes or backslashes")
	}
	if cfg.BaseURL == "" {
		cfg.BaseURL = DefaultBaseURL
	}
	return &Provider{cfg: cfg, client: cfg.HTTPClient, folderID: cfg.FolderID}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "gdrive" }
func (p *Provider) FailureDomain() string { return "gdrive" }

// Capabilities are set well below Google's documented limits (325,000 quota
// units per user per minute; downloads cost 200 units, lists 100, writes 50).
func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		RangeReads:        true,
		ResumableUploads:  true,
		RequestsPerSecond: 8,
		Burst:             8,
		MaxConcurrency:    4,
		// Google documents 750 GB/day for Workspace users; used as a
		// conservative cap for everyone.
		DailyUploadBytes: 750 << 30,
		// The inactive-account policy counts "Using Google Drive" but does
		// not say whether third-party API use counts.
		Activity:         providers.ActivityUnknown,
		InactivityWindow: 2 * 365 * 24 * time.Hour,
	}
}

// --- HTTP plumbing ----------------------------------------------------------------

type apiError struct {
	Error struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
		Errors  []struct {
			Reason string `json:"reason"`
		} `json:"errors"`
	} `json:"error"`
}

func (p *Provider) do(ctx context.Context, op string, req *http.Request) (*http.Response, error) {
	req = req.WithContext(ctx)
	req.Header.Set("User-Agent", httpx.UserAgent())
	resp, err := p.client.Do(req)
	if err != nil {
		var re *oauth2.RetrieveError
		if errors.As(err, &re) {
			return nil, fmt.Errorf("%w: Google sign-in expired or was revoked; reconnect this provider (%s)", providers.ErrUnauthorized, re.ErrorCode)
		}
		return nil, httpx.TransportError(op, err)
	}
	if resp.StatusCode < 300 || resp.StatusCode == http.StatusPermanentRedirect {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	return nil, classify(op, resp, httpx.ReadSmall(resp.Body, 64<<10))
}

func classify(op string, resp *http.Response, body []byte) error {
	var ae apiError
	_ = json.Unmarshal(body, &ae)
	reason := ""
	if len(ae.Error.Errors) > 0 {
		reason = ae.Error.Errors[0].Reason
	}
	msg := ae.Error.Message
	switch reason {
	case "userRateLimitExceeded", "rateLimitExceeded":
		return &providers.RateLimitError{RetryAfter: httpx.RetryAfter(resp.Header, time.Now()), Err: fmt.Errorf("%s: %s", op, msg)}
	case "dailyLimitExceeded":
		return &providers.RateLimitError{RetryAfter: time.Hour, Err: fmt.Errorf("%s: %s", op, msg)}
	case "storageQuotaExceeded", "quotaExceeded":
		return fmt.Errorf("%w: %s", providers.ErrQuotaExceeded, msg)
	case "appNotAuthorizedToFile", "insufficientFilePermissions":
		return fmt.Errorf("%w: %s", providers.ErrUnauthorized, msg)
	}
	return httpx.StatusError(op, resp, msg)
}

func (p *Provider) url(path string, q url.Values) string {
	u := p.cfg.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	return u
}

func decode(resp *http.Response, v any) error {
	defer func() { _ = resp.Body.Close() }()
	return json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(v)
}

// --- folder and index -------------------------------------------------------------

func (p *Provider) folder(ctx context.Context) (string, error) {
	p.mu.Lock()
	id := p.folderID
	p.mu.Unlock()
	if id != "" {
		return id, nil
	}
	p.initMu.Lock()
	defer p.initMu.Unlock()
	p.mu.Lock()
	id = p.folderID
	p.mu.Unlock()
	if id != "" {
		return id, nil
	}
	q := fmt.Sprintf("name = '%s' and mimeType = '%s' and 'root' in parents and trashed = false", p.cfg.FolderName, folderMime)
	files, err := p.query(ctx, q, "createdTime")
	if err != nil {
		return "", err
	}
	if len(files) > 0 {
		id = files[0].ID // oldest wins if a race created two
	} else {
		body, _ := json.Marshal(map[string]any{"name": p.cfg.FolderName, "mimeType": folderMime, "parents": []string{"root"}})
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, p.url("/drive/v3/files", url.Values{"fields": {"id"}}), bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json; charset=UTF-8")
		resp, err := p.do(ctx, "create folder", req) //nolint:bodyclose // closed by decode
		if err != nil {
			return "", err
		}
		var f fileMeta
		if err := decode(resp, &f); err != nil {
			return "", err
		}
		id = f.ID
	}
	p.mu.Lock()
	p.folderID = id
	p.mu.Unlock()
	if p.cfg.OnFolderID != nil {
		p.cfg.OnFolderID(id)
	}
	return id, nil
}

// query runs files.list with a q expression and returns every page.
func (p *Provider) query(ctx context.Context, q, orderBy string) ([]fileMeta, error) {
	var out []fileMeta
	token := ""
	for {
		v := url.Values{
			"q":        {q},
			"spaces":   {"drive"},
			"pageSize": {"1000"},
			"fields":   {"nextPageToken,files(id,name,size,modifiedTime,createdTime,mimeType)"},
		}
		if orderBy != "" {
			v.Set("orderBy", orderBy)
		}
		if token != "" {
			v.Set("pageToken", token)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.url("/drive/v3/files", v), nil)
		resp, err := p.do(ctx, "list", req) //nolint:bodyclose // closed by decode
		if err != nil {
			return nil, err
		}
		var page struct {
			Files         []fileMeta `json:"files"`
			NextPageToken string     `json:"nextPageToken"`
		}
		if err := decode(resp, &page); err != nil {
			return nil, err
		}
		out = append(out, page.Files...)
		if page.NextPageToken == "" {
			return out, nil
		}
		token = page.NextPageToken
	}
}

// load builds the name index from the folder listing, removing duplicates
// (newest kept) that eventual consistency or a crash may have left.
func (p *Provider) load(ctx context.Context) error {
	p.mu.Lock()
	loaded := p.loaded
	p.mu.Unlock()
	if loaded {
		return nil
	}
	folder, err := p.folder(ctx)
	if err != nil {
		return err
	}
	p.initMu.Lock()
	defer p.initMu.Unlock()
	p.mu.Lock()
	loaded = p.loaded
	p.mu.Unlock()
	if loaded {
		return nil
	}
	files, err := p.query(ctx, fmt.Sprintf("'%s' in parents and trashed = false", folder), "")
	if err != nil {
		return err
	}
	index := map[string]fileMeta{}
	var dups []fileMeta
	for _, f := range files {
		if f.Mime == folderMime {
			continue
		}
		if old, ok := index[f.Name]; ok {
			if f.Modified > old.Modified {
				dups = append(dups, old)
				index[f.Name] = f
			} else {
				dups = append(dups, f)
			}
			continue
		}
		index[f.Name] = f
	}
	for _, d := range dups {
		_ = p.deleteID(ctx, d.ID)
	}
	p.mu.Lock()
	p.index, p.loaded = index, true
	p.mu.Unlock()
	return nil
}

func (p *Provider) lookup(ctx context.Context, name string) (fileMeta, bool, error) {
	if err := p.load(ctx); err != nil {
		return fileMeta{}, false, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	f, ok := p.index[name]
	return f, ok, nil
}

func (p *Provider) remember(f fileMeta) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.index != nil {
		p.index[f.Name] = f
	}
}

func (p *Provider) forget(name string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.index, name)
}

// --- operations ------------------------------------------------------------------

// Put uploads (or replaces) an object.
func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := httpx.ReadExact(r, size)
	if err != nil {
		return fmt.Errorf("gdrive: put %s: %w", name, err)
	}
	folder, err := p.folder(ctx)
	if err != nil {
		return err
	}
	existing, exists, err := p.lookup(ctx, name)
	if err != nil {
		return err
	}
	meta := map[string]any{}
	path, method := "/upload/drive/v3/files", http.MethodPost
	if exists {
		path, method = "/upload/drive/v3/files/"+url.PathEscape(existing.ID), http.MethodPatch
	} else {
		meta["name"] = name
		meta["parents"] = []string{folder}
	}
	var f fileMeta
	if len(data) <= multipartLimit {
		f, err = p.uploadMultipart(ctx, method, path, meta, data)
	} else {
		f, err = p.uploadResumable(ctx, method, path, meta, data)
	}
	if err != nil {
		return err
	}
	if f.Name == "" {
		f.Name = name
	}
	if f.Size == "" {
		f.Size = strconv.Itoa(len(data))
	}
	p.remember(f)
	return nil
}

const fileFields = "id,name,size,modifiedTime,createdTime,mimeType"

func (p *Provider) uploadMultipart(ctx context.Context, method, path string, meta map[string]any, data []byte) (fileMeta, error) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	mh := textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}}
	part, _ := mw.CreatePart(mh)
	_ = json.NewEncoder(part).Encode(meta)
	part, _ = mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/octet-stream"}})
	_, _ = part.Write(data)
	_ = mw.Close()
	req, _ := http.NewRequestWithContext(ctx, method, p.url(path, url.Values{"uploadType": {"multipart"}, "fields": {fileFields}}), &body)
	req.Header.Set("Content-Type", "multipart/related; boundary="+mw.Boundary())
	resp, err := p.do(ctx, "upload", req) //nolint:bodyclose // closed by decode
	if err != nil {
		return fileMeta{}, err
	}
	var f fileMeta
	return f, decode(resp, &f)
}

// uploadResumable starts a session and sends the data in one PUT; if the
// connection breaks, it asks how much arrived and sends the rest.
func (p *Provider) uploadResumable(ctx context.Context, method, path string, meta map[string]any, data []byte) (fileMeta, error) {
	mb, _ := json.Marshal(meta)
	req, _ := http.NewRequestWithContext(ctx, method, p.url(path, url.Values{"uploadType": {"resumable"}, "fields": {fileFields}}), bytes.NewReader(mb))
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("X-Upload-Content-Type", "application/octet-stream")
	req.Header.Set("X-Upload-Content-Length", strconv.Itoa(len(data)))
	resp, err := p.do(ctx, "start upload", req)
	if err != nil {
		return fileMeta{}, err
	}
	_ = resp.Body.Close()
	session := resp.Header.Get("Location")
	if session == "" {
		return fileMeta{}, fmt.Errorf("%w: upload session has no Location", providers.ErrUnavailable)
	}
	total := int64(len(data))
	var offset int64
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPut, session, bytes.NewReader(data[offset:]))
		req.ContentLength = total - offset
		if offset > 0 {
			req.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", offset, total-1, total))
		}
		resp, err := p.do(ctx, "upload", req)
		if err == nil && resp.StatusCode < 300 {
			var f fileMeta
			return f, decode(resp, &f)
		}
		if resp != nil {
			_ = resp.Body.Close()
		}
		if err != nil && !errors.Is(err, providers.ErrUnavailable) {
			return fileMeta{}, err // 4xx: the session is gone; the caller retries from scratch
		}
		lastErr = err
		if ctx.Err() != nil {
			return fileMeta{}, ctx.Err()
		}
		// Ask the server how much it has.
		if offset, err = p.uploadStatus(ctx, session, total); err != nil {
			return fileMeta{}, err
		}
		if offset == total {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("upload did not complete")
	}
	return fileMeta{}, fmt.Errorf("gdrive: resumable upload: %w", lastErr)
}

func (p *Provider) uploadStatus(ctx context.Context, session string, total int64) (int64, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, session, nil)
	req.ContentLength = 0
	req.Header.Set("Content-Range", fmt.Sprintf("bytes */%d", total))
	resp, err := p.do(ctx, "upload status", req)
	if err != nil {
		return 0, err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 300 {
		return total, nil
	}
	// 308 Resume Incomplete; "Range: bytes=0-N" means N+1 bytes arrived.
	r := resp.Header.Get("Range")
	if r == "" {
		return 0, nil
	}
	_, end, ok := strings.Cut(strings.TrimPrefix(r, "bytes="), "-")
	n, err := strconv.ParseInt(end, 10, 64)
	if !ok || err != nil || n+1 > total {
		return 0, fmt.Errorf("gdrive: bad Range header %q", r)
	}
	return n + 1, nil
}

func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := providers.ValidateName(name); err != nil {
		return nil, err
	}
	f, ok, err := p.lookup(ctx, name)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	size := f.info().Size
	if offset < 0 || offset > size {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	if offset == size || length == 0 {
		return io.NopCloser(bytes.NewReader(nil)), nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.url("/drive/v3/files/"+url.PathEscape(f.ID), url.Values{"alt": {"media"}}), nil)
	if rh := httpx.RangeHeader(offset, length); rh != "" {
		req.Header.Set("Range", rh)
	}
	resp, err := p.do(ctx, "download", req)
	if errors.Is(err, providers.ErrNotFound) {
		p.forget(name)
	}
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	f, ok, err := p.lookup(ctx, name)
	if err != nil || !ok {
		return err
	}
	if err := p.deleteID(ctx, f.ID); err != nil {
		return err
	}
	p.forget(name)
	return nil
}

// deleteID permanently deletes a file (frees quota; not moved to trash).
func (p *Provider) deleteID(ctx context.Context, id string) error {
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, p.url("/drive/v3/files/"+url.PathEscape(id), nil), nil)
	resp, err := p.do(ctx, "delete", req)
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
		// A listing refreshes the index from the server.
		p.mu.Lock()
		p.loaded = false
		p.mu.Unlock()
		if err := p.load(ctx); err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		p.mu.Lock()
		infos := make([]providers.ObjectInfo, 0, len(p.index))
		for _, f := range p.index {
			if providers.ValidateName(f.Name) == nil {
				infos = append(infos, f.info())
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
	f, ok, err := p.lookup(ctx, name)
	if err != nil {
		return providers.ObjectInfo{}, err
	}
	if !ok {
		return providers.ObjectInfo{}, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	return f.info(), nil
}

// Quota reads storageQuota. Google's quota is shared with Gmail and Photos;
// a missing limit means unlimited storage.
func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.url("/drive/v3/about", url.Values{"fields": {"storageQuota"}}), nil)
	resp, err := p.do(ctx, "about", req) //nolint:bodyclose // closed by decode
	if err != nil {
		return providers.Quota{}, err
	}
	var about struct {
		StorageQuota struct {
			Limit string `json:"limit"`
			Usage string `json:"usage"`
		} `json:"storageQuota"`
	}
	if err := decode(resp, &about); err != nil {
		return providers.Quota{}, err
	}
	used, _ := strconv.ParseInt(about.StorageQuota.Usage, 10, 64)
	if about.StorageQuota.Limit == "" {
		return providers.Quota{Used: used, Unlimited: true}, nil
	}
	limit, err := strconv.ParseInt(about.StorageQuota.Limit, 10, 64)
	if err != nil {
		return providers.Quota{}, fmt.Errorf("gdrive: bad quota limit %q", about.StorageQuota.Limit)
	}
	return providers.Quota{Used: used, Total: limit}, nil
}

// HealthCheck refreshes the token if needed, reads the quota and lists the
// app folder.
func (p *Provider) HealthCheck(ctx context.Context) error {
	if _, err := p.Quota(ctx); err != nil {
		return err
	}
	folder, err := p.folder(ctx)
	if err != nil {
		return err
	}
	v := url.Values{"q": {fmt.Sprintf("'%s' in parents and trashed = false", folder)}, "pageSize": {"1"}, "fields": {"files(id)"}}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.url("/drive/v3/files", v), nil)
	resp, err := p.do(ctx, "health list", req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	return nil
}
