// Package b2 stores shards in a Backblaze B2 bucket through the B2 Native
// API (v4), authenticated with an application key the user creates and
// restricts to one bucket. Objects live under a prefix ("waha-pool/").
//
// B2 keeps file versions: replacing an object uploads a new version and
// deletes the old ones, and Delete removes every version, so space is
// really freed. B2 has no API to read an account's storage cap, so the
// capacity is what the user declares (see docs/providers.md).
//
// Facts used here were checked against the official docs on 2026-12-03.
package b2

import (
	"bytes"
	"context"
	"crypto/sha1" //nolint:gosec // B2 requires SHA-1 content checksums; not used for security
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/httpx"
)

// DefaultAuthURL is the B2 authorization host.
const DefaultAuthURL = "https://api.backblazeb2.com"

// Config configures the adapter.
type Config struct {
	ID             string
	KeyID          string
	ApplicationKey string
	// Bucket is the bucket name. It may be empty if the key is restricted
	// to exactly one bucket.
	Bucket string
	Prefix string // default "waha-pool/"
	// Capacity is how many bytes Waha Pool may use here. B2 bills beyond
	// the free allowance, and there is no API to read caps, so the user
	// sets this explicitly.
	Capacity   int64
	AuthURL    string
	HTTPClient *http.Client
}

// Provider is a Backblaze B2 adapter.
type Provider struct {
	cfg    Config
	client *http.Client

	mu         sync.Mutex
	auth       *authInfo
	bucketID   string
	bucketName string
	uploadURLs chan uploadURL
}

type authInfo struct {
	AccountID string `json:"accountId"`
	Token     string `json:"authorizationToken"`
	APIInfo   struct {
		StorageAPI struct {
			APIURL      string `json:"apiUrl"`
			DownloadURL string `json:"downloadUrl"`
			Allowed     struct {
				Buckets []struct {
					ID   string  `json:"id"`
					Name *string `json:"name"`
				} `json:"buckets"`
				Capabilities []string `json:"capabilities"`
				NamePrefix   *string  `json:"namePrefix"`
			} `json:"allowed"`
		} `json:"storageApi"`
	} `json:"apiInfo"`
}

type uploadURL struct {
	URL   string `json:"uploadUrl"`
	Token string `json:"authorizationToken"`
}

var _ providers.Provider = (*Provider)(nil)

// New returns an adapter. No network calls are made until first use.
func New(cfg Config) (*Provider, error) {
	switch {
	case cfg.ID == "" || cfg.KeyID == "" || cfg.ApplicationKey == "":
		return nil, errors.New("b2: ID, key ID and application key are required")
	case cfg.Capacity <= 0:
		return nil, errors.New("b2: set the capacity Waha Pool may use in this bucket (B2 has no API to read your cap)")
	}
	if cfg.Prefix == "" {
		cfg.Prefix = "waha-pool/"
	}
	if !strings.HasSuffix(cfg.Prefix, "/") {
		cfg.Prefix += "/"
	}
	if cfg.AuthURL == "" {
		cfg.AuthURL = DefaultAuthURL
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = httpx.NewClient()
	}
	return &Provider{cfg: cfg, client: cfg.HTTPClient, uploadURLs: make(chan uploadURL, 8)}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "b2" }
func (p *Provider) FailureDomain() string { return "b2" }

// Capabilities: B2 documents no inactivity deletion for B2 Cloud Storage and
// no request-rate numbers; conservative limits are used.
func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		RangeReads:        true,
		RequestsPerSecond: 10,
		Burst:             10,
		MaxConcurrency:    4,
		Activity:          providers.ActivityAPICounts,
	}
}

type apiError struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// errExpired signals that the account token must be refreshed.
var errExpired = errors.New("b2: authorization expired")

func classify(op string, resp *http.Response, body []byte) error {
	var ae apiError
	_ = json.Unmarshal(body, &ae)
	switch ae.Code {
	case "expired_auth_token", "bad_auth_token":
		return errExpired
	case "storage_cap_exceeded", "cap_exceeded":
		return fmt.Errorf("%w: %s (raise your B2 storage cap or lower Waha Pool's capacity)", providers.ErrQuotaExceeded, ae.Message)
	case "download_cap_exceeded", "transaction_cap_exceeded":
		// Caps reset daily at 00:00 GMT.
		now := time.Now().UTC()
		reset := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
		return &providers.RateLimitError{RetryAfter: reset.Sub(now), Err: fmt.Errorf("%s: %s", op, ae.Message)}
	case "not_found", "file_not_present", "no_such_file":
		return fmt.Errorf("%w: %s", providers.ErrNotFound, ae.Message)
	case "unauthorized", "access_denied":
		return fmt.Errorf("%w: %s (the key lacks a capability or bucket access)", providers.ErrUnauthorized, ae.Message)
	}
	return httpx.StatusError(op, resp, ae.Message)
}

func (p *Provider) authorize(ctx context.Context) (*authInfo, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.auth != nil {
		return p.auth, nil
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, p.cfg.AuthURL+"/b2api/v4/b2_authorize_account", nil)
	req.SetBasicAuth(p.cfg.KeyID, p.cfg.ApplicationKey)
	req.Header.Set("User-Agent", httpx.UserAgent())
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, httpx.TransportError("authorize", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := httpx.ReadSmall(resp.Body, 1<<20)
	if resp.StatusCode != http.StatusOK {
		err := classify("authorize", resp, body)
		if errors.Is(err, errExpired) || resp.StatusCode == http.StatusUnauthorized {
			return nil, fmt.Errorf("%w: B2 rejected the application key", providers.ErrUnauthorized)
		}
		return nil, err
	}
	var a authInfo
	if err := json.Unmarshal(body, &a); err != nil {
		return nil, fmt.Errorf("b2: bad authorize response: %w", err)
	}
	if err := p.pickBucket(ctx, &a); err != nil {
		return nil, err
	}
	p.auth = &a
	return &a, nil
}

func (p *Provider) pickBucket(ctx context.Context, a *authInfo) error {
	allowed := a.APIInfo.StorageAPI.Allowed.Buckets
	if np := a.APIInfo.StorageAPI.Allowed.NamePrefix; np != nil && *np != "" && !strings.HasPrefix(p.cfg.Prefix, *np) {
		return fmt.Errorf("b2: the key only allows names under %q; set the prefix accordingly", *np)
	}
	for _, b := range allowed {
		if b.Name != nil && (p.cfg.Bucket == "" || *b.Name == p.cfg.Bucket) {
			p.bucketID, p.bucketName = b.ID, *b.Name
			return nil
		}
	}
	if len(allowed) > 0 {
		return fmt.Errorf("%w: the key is not allowed to use bucket %q", providers.ErrUnauthorized, p.cfg.Bucket)
	}
	if p.cfg.Bucket == "" {
		return errors.New("b2: the key is not restricted to a bucket; set the bucket name")
	}
	// Unrestricted key: look the bucket up by name.
	body, _ := json.Marshal(map[string]any{"accountId": a.AccountID, "bucketName": p.cfg.Bucket})
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, a.APIInfo.StorageAPI.APIURL+"/b2api/v4/b2_list_buckets", bytes.NewReader(body))
	req.Header.Set("Authorization", a.Token)
	resp, err := p.client.Do(req)
	if err != nil {
		return httpx.TransportError("list buckets", err)
	}
	defer func() { _ = resp.Body.Close() }()
	rb := httpx.ReadSmall(resp.Body, 1<<20)
	if resp.StatusCode != http.StatusOK {
		return classify("list buckets", resp, rb)
	}
	var lb struct {
		Buckets []struct {
			ID   string `json:"bucketId"`
			Name string `json:"bucketName"`
		} `json:"buckets"`
	}
	if err := json.Unmarshal(rb, &lb); err != nil || len(lb.Buckets) == 0 {
		return fmt.Errorf("%w: bucket %q not found", providers.ErrNotFound, p.cfg.Bucket)
	}
	p.bucketID, p.bucketName = lb.Buckets[0].ID, lb.Buckets[0].Name
	return nil
}

func (p *Provider) dropAuth() {
	p.mu.Lock()
	p.auth = nil
	p.mu.Unlock()
	for {
		select {
		case <-p.uploadURLs:
		default:
			return
		}
	}
}

// api calls a JSON API operation, re-authorizing once if the token expired.
func (p *Provider) api(ctx context.Context, op string, params url.Values, out any) error {
	for attempt := 0; ; attempt++ {
		a, err := p.authorize(ctx)
		if err != nil {
			return err
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, a.APIInfo.StorageAPI.APIURL+"/b2api/v4/"+op+"?"+params.Encode(), nil)
		req.Header.Set("Authorization", a.Token)
		req.Header.Set("User-Agent", httpx.UserAgent())
		resp, err := p.client.Do(req)
		if err != nil {
			return httpx.TransportError(op, err)
		}
		body := httpx.ReadSmall(resp.Body, 32<<20)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			if out == nil {
				return nil
			}
			return json.Unmarshal(body, out)
		}
		err = classify(op, resp, body)
		if errors.Is(err, errExpired) && attempt == 0 {
			p.dropAuth()
			continue
		}
		if errors.Is(err, errExpired) {
			return fmt.Errorf("%w: B2 authorization keeps expiring", providers.ErrUnauthorized)
		}
		return err
	}
}

func (p *Provider) full(name string) string { return p.cfg.Prefix + name }

func (p *Provider) getUploadURL(ctx context.Context) (uploadURL, error) {
	select {
	case u := <-p.uploadURLs:
		return u, nil
	default:
	}
	if _, err := p.authorize(ctx); err != nil {
		return uploadURL{}, err
	}
	var u uploadURL
	err := p.api(ctx, "b2_get_upload_url", url.Values{"bucketId": {p.bucketID}}, &u)
	return u, err
}

func (p *Provider) putUploadURL(u uploadURL) {
	select {
	case p.uploadURLs <- u:
	default:
	}
}

// Put uploads a new version and removes older versions of the same name.
func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := httpx.ReadExact(r, size)
	if err != nil {
		return fmt.Errorf("b2: put %s: %w", name, err)
	}
	sum := sha1.Sum(data) //nolint:gosec // B2 integrity check, not security
	var fileID string
	for attempt := 0; attempt < 4; attempt++ {
		u, err := p.getUploadURL(ctx)
		if err != nil {
			return err
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, u.URL, bytes.NewReader(data))
		req.ContentLength = int64(len(data))
		req.Header.Set("Authorization", u.Token)
		req.Header.Set("X-Bz-File-Name", url.PathEscape(p.full(name)))
		req.Header.Set("Content-Type", "application/octet-stream")
		req.Header.Set("X-Bz-Content-Sha1", hex.EncodeToString(sum[:]))
		req.Header.Set("User-Agent", httpx.UserAgent())
		resp, err := p.client.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			continue // broken connection: use a fresh upload URL
		}
		body := httpx.ReadSmall(resp.Body, 1<<20)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			p.putUploadURL(u)
			var res struct {
				FileID string `json:"fileId"`
			}
			_ = json.Unmarshal(body, &res)
			fileID = res.FileID
			break
		}
		cerr := classify("upload", resp, body)
		var ae apiError
		_ = json.Unmarshal(body, &ae)
		// These mean "get a new upload URL and try again".
		if errors.Is(cerr, errExpired) || ae.Code == "auth_token_limit" || resp.StatusCode == http.StatusServiceUnavailable ||
			resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode >= 500 {
			continue
		}
		return cerr
	}
	if fileID == "" {
		return fmt.Errorf("%w: b2 upload of %s kept failing", providers.ErrUnavailable, name)
	}
	return p.deleteVersions(ctx, name, fileID)
}

type fileVersion struct {
	FileName      string `json:"fileName"`
	FileID        string `json:"fileId"`
	ContentLength int64  `json:"contentLength"`
	Upload        int64  `json:"uploadTimestamp"`
	Action        string `json:"action"`
}

// deleteVersions deletes every version of name except keepID.
func (p *Provider) deleteVersions(ctx context.Context, name, keepID string) error {
	full := p.full(name)
	var res struct {
		Files []fileVersion `json:"files"`
	}
	if err := p.api(ctx, "b2_list_file_versions", url.Values{
		"bucketId": {p.bucketID}, "startFileName": {full}, "prefix": {full}, "maxFileCount": {"100"},
	}, &res); err != nil {
		return err
	}
	for _, v := range res.Files {
		if v.FileName != full || v.FileID == keepID {
			continue
		}
		err := p.api(ctx, "b2_delete_file_version", url.Values{"fileName": {v.FileName}, "fileId": {v.FileID}}, nil)
		if err != nil && !errors.Is(err, providers.ErrNotFound) {
			return err
		}
	}
	return nil
}

func (p *Provider) downloadReq(ctx context.Context, method, name string) (*http.Request, error) {
	a, err := p.authorize(ctx)
	if err != nil {
		return nil, err
	}
	segs := strings.Split(p.full(name), "/")
	for i, s := range segs {
		segs[i] = url.PathEscape(s)
	}
	u := a.APIInfo.StorageAPI.DownloadURL + "/file/" + url.PathEscape(p.bucketName) + "/" + strings.Join(segs, "/")
	req, _ := http.NewRequestWithContext(ctx, method, u, nil)
	req.Header.Set("Authorization", a.Token)
	req.Header.Set("User-Agent", httpx.UserAgent())
	return req, nil
}

func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := providers.ValidateName(name); err != nil {
		return nil, err
	}
	if offset < 0 {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := p.downloadReq(ctx, http.MethodGet, name)
		if err != nil {
			return nil, err
		}
		if rh := httpx.RangeHeader(offset, length); rh != "" && length != 0 {
			req.Header.Set("Range", rh)
		}
		resp, err := p.client.Do(req)
		if err != nil {
			return nil, httpx.TransportError("download", err)
		}
		if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent {
			if length == 0 {
				_ = resp.Body.Close()
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return resp.Body, nil
		}
		body := httpx.ReadSmall(resp.Body, 1<<20)
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusRequestedRangeNotSatisfiable {
			// Offset == size: an empty read.
			info, serr := p.Stat(ctx, name)
			if serr == nil && offset == info.Size {
				return io.NopCloser(bytes.NewReader(nil)), nil
			}
			return nil, fmt.Errorf("provider: offset %d out of range", offset)
		}
		err = classify("download", resp, body)
		if errors.Is(err, errExpired) && attempt == 0 {
			p.dropAuth()
			continue
		}
		return nil, err
	}
	return nil, fmt.Errorf("%w: B2 authorization keeps expiring", providers.ErrUnauthorized)
}

// Stat uses HEAD on the download URL (no body is transferred).
func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := p.downloadReq(ctx, http.MethodHead, name)
		if err != nil {
			return providers.ObjectInfo{}, err
		}
		resp, err := p.client.Do(req)
		if err != nil {
			return providers.ObjectInfo{}, httpx.TransportError("stat", err)
		}
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusOK:
			size, _ := strconv.ParseInt(resp.Header.Get("Content-Length"), 10, 64)
			ms, _ := strconv.ParseInt(resp.Header.Get("X-Bz-Upload-Timestamp"), 10, 64)
			return providers.ObjectInfo{Name: name, Size: size, ModTime: time.UnixMilli(ms), ProviderID: resp.Header.Get("X-Bz-File-Id")}, nil
		case resp.StatusCode == http.StatusNotFound:
			return providers.ObjectInfo{}, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
		case resp.StatusCode == http.StatusUnauthorized && attempt == 0:
			p.dropAuth()
			continue
		}
		return providers.ObjectInfo{}, httpx.StatusError("stat", resp, "")
	}
	return providers.ObjectInfo{}, fmt.Errorf("%w: B2 authorization keeps expiring", providers.ErrUnauthorized)
}

// Delete removes every version of the object.
func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := p.authorize(ctx); err != nil {
		return err
	}
	return p.deleteVersions(ctx, name, "")
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		if _, err := p.authorize(ctx); err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		start := ""
		for {
			params := url.Values{"bucketId": {p.bucketID}, "prefix": {p.cfg.Prefix}, "maxFileCount": {"1000"}}
			if start != "" {
				params.Set("startFileName", start)
			}
			var res struct {
				Files    []fileVersion `json:"files"`
				NextName *string       `json:"nextFileName"`
			}
			if err := p.api(ctx, "b2_list_file_names", params, &res); err != nil {
				yield(providers.ObjectInfo{}, err)
				return
			}
			for _, f := range res.Files {
				name := strings.TrimPrefix(f.FileName, p.cfg.Prefix)
				if f.Action != "upload" || providers.ValidateName(name) != nil {
					continue
				}
				if !yield(providers.ObjectInfo{Name: name, Size: f.ContentLength, ModTime: time.UnixMilli(f.Upload), ProviderID: f.FileID}, nil) {
					return
				}
			}
			if res.NextName == nil || *res.NextName == "" {
				return
			}
			start = *res.NextName
		}
	}
}

// Quota sums the objects under the prefix against the declared capacity.
func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	var used int64
	for info, err := range p.List(ctx) {
		if err != nil {
			return providers.Quota{}, err
		}
		used += info.Size
	}
	return providers.Quota{Used: used, Total: p.cfg.Capacity}, nil
}

// HealthCheck re-authorizes and lists the prefix.
func (p *Provider) HealthCheck(ctx context.Context) error {
	p.dropAuth()
	if _, err := p.authorize(ctx); err != nil {
		return err
	}
	return p.api(ctx, "b2_list_file_names", url.Values{"bucketId": {p.bucketID}, "prefix": {p.cfg.Prefix}, "maxFileCount": {"1"}}, nil)
}
