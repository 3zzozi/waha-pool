// Package pcloud stores shards in a pCloud account through pCloud's HTTP
// JSON API, using the user's own app and OAuth 2.0 (pCloud documents no
// PKCE; its access tokens don't expire and there is no refresh token).
//
// Accounts live in the US (api.pcloud.com) or the EU (eapi.pcloud.com); the
// OAuth redirect reports which ("hostname"), and every call must go there.
//
// Facts used here were checked against docs.pcloud.com on 2026-12-03.
package pcloud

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
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/httpx"
)

// AuthURL is pCloud's authorization page.
const AuthURL = "https://my.pcloud.com/oauth2/authorize"

// OAuthConfig returns the configuration for the user's own pCloud app. The
// token URL depends on the account's region: use TokenURL with the
// "hostname" from the callback.
func OAuthConfig(clientID, clientSecret string) *oauth2.Config {
	return &oauth2.Config{
		ClientID:     clientID,
		ClientSecret: clientSecret,
		Endpoint:     oauth2.Endpoint{AuthURL: AuthURL, TokenURL: TokenURL("api.pcloud.com"), AuthStyle: oauth2.AuthStyleInParams},
	}
}

// TokenURL returns the token endpoint on an account's API host. Only the
// two official hosts are accepted.
func TokenURL(hostname string) string {
	if hostname != "eapi.pcloud.com" {
		hostname = "api.pcloud.com"
	}
	return "https://" + hostname + "/oauth2_token"
}

// Config configures the adapter.
type Config struct {
	ID         string
	HTTPClient *http.Client // must attach the bearer token
	// APIHost is "api.pcloud.com" (US) or "eapi.pcloud.com" (EU).
	APIHost string
	Folder  string // default "/waha-pool"
	Plain   *http.Client
	// BaseURL overrides "https://"+APIHost (tests).
	BaseURL string
}

// Provider is a pCloud adapter.
type Provider struct {
	cfg Config

	mu       sync.Mutex
	folderID int64
}

var _ providers.Provider = (*Provider)(nil)

// New returns an adapter.
func New(cfg Config) (*Provider, error) {
	if cfg.ID == "" || cfg.HTTPClient == nil {
		return nil, errors.New("pcloud: ID and an authorized HTTPClient are required")
	}
	if cfg.BaseURL == "" {
		switch cfg.APIHost {
		case "api.pcloud.com", "eapi.pcloud.com":
			cfg.BaseURL = "https://" + cfg.APIHost
		default:
			return nil, fmt.Errorf("pcloud: unknown API host %q (want api.pcloud.com or eapi.pcloud.com)", cfg.APIHost)
		}
	}
	if cfg.Folder == "" {
		cfg.Folder = "/waha-pool"
	}
	if cfg.Plain == nil {
		cfg.Plain = httpx.NewClient()
	}
	return &Provider{cfg: cfg, folderID: -1}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "pcloud" }
func (p *Provider) FailureDomain() string { return "pcloud" }

// Capabilities: pCloud's terms forbid automated use beyond what a person
// could produce in a browser, so request rates are kept very low. Free
// accounts inactive for 12 months are deleted.
func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		RangeReads:        true,
		RequestsPerSecond: 2,
		Burst:             4,
		MaxConcurrency:    2,
		Activity:          providers.ActivityUnknown,
		InactivityWindow:  365 * 24 * time.Hour,
	}
}

type result struct {
	Result int    `json:"result"`
	Error  string `json:"error"`
}

func classify(op string, code int, msg string) error {
	detail := fmt.Sprintf("%s: pCloud error %d: %s", op, code, msg)
	switch {
	case code == 2002 || code == 2005 || code == 2009:
		return fmt.Errorf("%w (%s)", providers.ErrNotFound, detail)
	case code == 2008:
		return fmt.Errorf("%w (%s)", providers.ErrQuotaExceeded, detail)
	case code == 1000 || code == 2000 || code == 2003 || code == 2094:
		return fmt.Errorf("%w (%s)", providers.ErrUnauthorized, detail)
	case code >= 4000 && code < 5000:
		return &providers.RateLimitError{RetryAfter: time.Minute, Err: errors.New(detail)}
	case code >= 5000 && code < 6000, code >= 1900 && code < 2000:
		return fmt.Errorf("%w (%s)", providers.ErrUnavailable, detail)
	}
	return errors.New(detail)
}

// call invokes an API method and decodes the JSON result into out.
func (p *Provider) call(ctx context.Context, method string, params url.Values, body io.Reader, contentType string, out any) error {
	verb := http.MethodGet
	if body != nil {
		verb = http.MethodPost
	}
	req, _ := http.NewRequestWithContext(ctx, verb, p.cfg.BaseURL+"/"+method+"?"+params.Encode(), body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("User-Agent", httpx.UserAgent())
	resp, err := p.cfg.HTTPClient.Do(req)
	if err != nil {
		return httpx.TransportError(method, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw := httpx.ReadSmall(resp.Body, 32<<20)
	if resp.StatusCode != http.StatusOK {
		return httpx.StatusError(method, resp, "")
	}
	var r result
	if err := json.Unmarshal(raw, &r); err != nil {
		return fmt.Errorf("pcloud %s: bad response: %w", method, err)
	}
	if r.Result != 0 {
		return classify(method, r.Result, r.Error)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

type meta struct {
	Name     string `json:"name"`
	Size     int64  `json:"size"`
	Modified string `json:"modified"`
	IsFolder bool   `json:"isfolder"`
	FolderID int64  `json:"folderid"`
	FileID   int64  `json:"fileid"`
	Contents []meta `json:"contents"`
}

func (m meta) info() providers.ObjectInfo {
	mod, _ := time.Parse(time.RFC1123Z, m.Modified)
	return providers.ObjectInfo{Name: m.Name, Size: m.Size, ModTime: mod, ProviderID: strconv.FormatInt(m.FileID, 10)}
}

func (p *Provider) folder(ctx context.Context) (int64, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.folderID >= 0 {
		return p.folderID, nil
	}
	var r struct {
		Metadata meta `json:"metadata"`
	}
	if err := p.call(ctx, "createfolderifnotexists", url.Values{"path": {p.cfg.Folder}}, nil, "", &r); err != nil {
		return 0, err
	}
	p.folderID = r.Metadata.FolderID
	return p.folderID, nil
}

func (p *Provider) path(name string) string { return p.cfg.Folder + "/" + name }

func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := httpx.ReadExact(r, size)
	if err != nil {
		return fmt.Errorf("pcloud: put %s: %w", name, err)
	}
	folderID, err := p.folder(ctx)
	if err != nil {
		return err
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, _ := mw.CreateFormFile("file", name)
	_, _ = part.Write(data)
	_ = mw.Close()
	params := url.Values{"folderid": {strconv.FormatInt(folderID, 10)}, "filename": {name}, "nopartial": {"1"}}
	return p.call(ctx, "uploadfile", params, &body, mw.FormDataContentType(), nil)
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
	var link struct {
		Hosts []string `json:"hosts"`
		Path  string   `json:"path"`
	}
	if err := p.call(ctx, "getfilelink", url.Values{"path": {p.path(name)}}, nil, "", &link); err != nil {
		return nil, err
	}
	if len(link.Hosts) == 0 {
		return nil, fmt.Errorf("%w: no download host", providers.ErrUnavailable)
	}
	scheme := "https://"
	if strings.HasPrefix(p.cfg.BaseURL, "http://") {
		scheme = "http://" // tests
	}
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, scheme+link.Hosts[0]+link.Path, nil)
	if rh := httpx.RangeHeader(offset, length); rh != "" {
		req.Header.Set("Range", rh)
	}
	req.Header.Set("User-Agent", httpx.UserAgent())
	resp, err := p.cfg.Plain.Do(req)
	if err != nil {
		return nil, httpx.TransportError("download", err)
	}
	if resp.StatusCode >= 300 {
		defer func() { _ = resp.Body.Close() }()
		return nil, httpx.StatusError("download", resp, "")
	}
	return httpx.RangeBody(resp, offset, length), nil
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	var r struct {
		Metadata meta `json:"metadata"`
	}
	if err := p.call(ctx, "stat", url.Values{"path": {p.path(name)}}, nil, "", &r); err != nil {
		return providers.ObjectInfo{}, err
	}
	if r.Metadata.IsFolder {
		return providers.ObjectInfo{}, fmt.Errorf("%w: %s is a folder", providers.ErrNotFound, name)
	}
	r.Metadata.Name = name
	return r.Metadata.info(), nil
}

func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	err := p.call(ctx, "deletefile", url.Values{"path": {p.path(name)}}, nil, "", nil)
	if errors.Is(err, providers.ErrNotFound) {
		return nil
	}
	return err
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		folderID, err := p.folder(ctx)
		if err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		var r struct {
			Metadata meta `json:"metadata"`
		}
		if err := p.call(ctx, "listfolder", url.Values{"folderid": {strconv.FormatInt(folderID, 10)}}, nil, "", &r); err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		items := r.Metadata.Contents
		slices.SortFunc(items, func(a, b meta) int { return strings.Compare(a.Name, b.Name) })
		for _, m := range items {
			if m.IsFolder || providers.ValidateName(m.Name) != nil {
				continue
			}
			if !yield(m.info(), nil) {
				return
			}
		}
	}
}

func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	var u struct {
		Quota     int64 `json:"quota"`
		UsedQuota int64 `json:"usedquota"`
	}
	if err := p.call(ctx, "userinfo", nil, nil, "", &u); err != nil {
		return providers.Quota{}, err
	}
	return providers.Quota{Used: u.UsedQuota, Total: u.Quota}, nil
}

func (p *Provider) HealthCheck(ctx context.Context) error {
	if _, err := p.Quota(ctx); err != nil {
		return err
	}
	_, err := p.folder(ctx)
	return err
}
