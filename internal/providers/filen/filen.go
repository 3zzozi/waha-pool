//go:build filen

// Package filen is an EXPERIMENTAL adapter for Filen (filen.io), built on
// Filen's official Go SDK (github.com/FilenCloudDienste/filen-sdk-go, MIT,
// "work in progress"). It is compiled only with `-tags filen` and must be
// enabled explicitly by the user after reading TermsWarning.
//
// Login uses the account email and password once; afterwards only the SDK's
// serialized session (API key and derived keys) is stored, never the
// password.
package filen

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	sdk "github.com/FilenCloudDienste/filen-sdk-go/filen"
	"github.com/FilenCloudDienste/filen-sdk-go/filen/types"

	"github.com/3zzozi/waha-pool/internal/providers"
)

// Available reports whether this build includes the Filen adapter.
const Available = true

// BuildHintText is empty when Filen is compiled in.
func BuildHintText() string { return "" }

// TermsWarning must be shown, and explicitly accepted, before enabling Filen.
const TermsWarning = `Filen support is EXPERIMENTAL and off by default.
Filen's Terms of Service (last updated 2023-12-03) say you will not access the
service "through automated or non-human means, whether through a bot, script
or otherwise", and prohibit "any automated use of the system". Filen also
publishes an official SDK for building apps, so the intent is unclear.
Using Filen with Waha Pool may violate its terms and could get the account
suspended. Free Filen accounts are deleted after 3 months without a login.
Only continue if you accept that risk; this is not legal advice.`

// Login signs in once and returns a serialized session to store in the
// keyring. The password is not kept.
func Login(ctx context.Context, email, password, twoFactorCode string) ([]byte, error) {
	if twoFactorCode == "" {
		twoFactorCode = "XXXXXX" // the SDK's placeholder when 2FA is off
	}
	c, err := sdk.New(ctx, email, password, twoFactorCode)
	if err != nil {
		return nil, fmt.Errorf("%w: Filen login failed: %w", providers.ErrUnauthorized, err)
	}
	var buf bytes.Buffer
	if err := c.SerializeTo(&buf); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Config configures the adapter.
type Config struct {
	ID      string
	Session []byte // from Login
	Folder  string // default "/waha-pool"
}

// Provider is a Filen adapter.
type Provider struct {
	cfg Config
	c   *sdk.Filen

	mu  sync.Mutex
	dir types.DirectoryInterface
}

var _ providers.Provider = (*Provider)(nil)

// New restores a session.
func New(cfg Config) (*Provider, error) {
	if cfg.ID == "" || len(cfg.Session) == 0 {
		return nil, errors.New("filen: ID and a session from Login are required")
	}
	if cfg.Folder == "" {
		cfg.Folder = "/waha-pool"
	}
	c, err := sdk.DeserializeFrom(bytes.NewReader(cfg.Session))
	if err != nil {
		return nil, fmt.Errorf("%w: stored Filen session is invalid; reconnect: %w", providers.ErrUnauthorized, err)
	}
	return &Provider{cfg: cfg, c: c}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "filen" }
func (p *Provider) FailureDomain() string { return "filen" }

func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		RangeReads:        true,
		RequestsPerSecond: 2,
		Burst:             4,
		MaxConcurrency:    2,
		Activity:          providers.ActivityLoginRequired,
		InactivityWindow:  90 * 24 * time.Hour,
	}
}

func wrap(op string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, context.Canceled) {
		return err
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "not found"):
		return fmt.Errorf("%w: filen %s: %w", providers.ErrNotFound, op, err)
	case strings.Contains(msg, "storage") && strings.Contains(msg, "exceed"), strings.Contains(msg, "quota"):
		return fmt.Errorf("%w: filen %s: %w", providers.ErrQuotaExceeded, op, err)
	case strings.Contains(msg, "unauthorized"), strings.Contains(msg, "api key"), strings.Contains(msg, "invalid_api_key"):
		return fmt.Errorf("%w: filen %s: %w", providers.ErrUnauthorized, op, err)
	case strings.Contains(msg, "429"), strings.Contains(msg, "rate"):
		return &providers.RateLimitError{RetryAfter: 30 * time.Second, Err: err}
	}
	return fmt.Errorf("%w: filen %s: %w", providers.ErrUnavailable, op, err)
}

func (p *Provider) folder(ctx context.Context) (types.DirectoryInterface, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dir != nil {
		return p.dir, nil
	}
	d, err := p.c.FindDirectoryOrCreate(ctx, p.cfg.Folder)
	if err != nil {
		return nil, wrap("folder", err)
	}
	p.dir = d
	return d, nil
}

func (p *Provider) find(ctx context.Context, name string) (*types.File, error) {
	f, err := p.c.FindFile(ctx, path.Join(p.cfg.Folder, name))
	if err != nil {
		return nil, wrap("find", err)
	}
	if f == nil {
		return nil, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	return f, nil
}

func info(f *types.File) providers.ObjectInfo {
	return providers.ObjectInfo{Name: f.Name, Size: f.Size, ModTime: f.LastModified, ProviderID: f.GetUUID()}
}

// Put uploads a new file, then permanently deletes the previous one with the
// same name (so replaced shards don't keep using space).
func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("filen: put %s: got %d bytes, declared %d", name, len(data), size)
	}
	dir, err := p.folder(ctx)
	if err != nil {
		return err
	}
	old, _ := p.find(ctx, name)
	now := time.Now()
	inc, err := types.NewIncompleteFile(p.c.FileEncryptionVersion, name, "application/octet-stream", now, now, dir)
	if err != nil {
		return wrap("upload", err)
	}
	if _, err := p.c.UploadFromReader(ctx, inc, bytes.NewReader(data)); err != nil {
		return wrap("upload", err)
	}
	if old != nil {
		_ = p.c.Client.PostV3FileDeletePermanent(ctx, old.GetUUID())
	}
	return nil
}

func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := providers.ValidateName(name); err != nil {
		return nil, err
	}
	f, err := p.find(ctx, name)
	if err != nil {
		return nil, err
	}
	if offset < 0 || offset > f.Size {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	if length < 0 {
		length = f.Size - offset
	}
	return p.c.GetDownloadReaderWithOffset(ctx, f, offset, offset+length), nil
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	f, err := p.find(ctx, name)
	if err != nil {
		return providers.ObjectInfo{}, err
	}
	return info(f), nil
}

// Delete permanently deletes the file (not just to the trash).
func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	f, err := p.find(ctx, name)
	if errors.Is(err, providers.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return wrap("delete", p.c.Client.PostV3FileDeletePermanent(ctx, f.GetUUID()))
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		dir, err := p.folder(ctx)
		if err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		files, _, err := p.c.ReadDirectory(ctx, dir)
		if err != nil {
			yield(providers.ObjectInfo{}, wrap("list", err))
			return
		}
		slices.SortFunc(files, func(a, b *types.File) int { return strings.Compare(a.Name, b.Name) })
		for _, f := range files {
			if providers.ValidateName(f.Name) != nil {
				continue
			}
			if !yield(info(f), nil) {
				return
			}
		}
	}
}

func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	u, err := p.c.GetUserInfo(ctx)
	if err != nil {
		return providers.Quota{}, wrap("quota", err)
	}
	return providers.Quota{Used: u.UsedStorage, Total: u.MaxStorage}, nil
}

func (p *Provider) HealthCheck(ctx context.Context) error {
	if _, err := p.Quota(ctx); err != nil {
		return err
	}
	_, err := p.folder(ctx)
	return err
}
