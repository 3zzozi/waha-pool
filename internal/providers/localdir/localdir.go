// Package localdir is a provider that stores objects as files in one local
// directory. It is used for tests and also works for real storage such as a
// mounted external drive or a network share.
package localdir

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/3zzozi/waha-pool/internal/providers"
)

const tmpPrefix = ".tmp-"

// Options configure a Provider.
type Options struct {
	// Capacity in bytes; 0 means use the free space of the filesystem.
	Capacity int64
	// Domain is the failure domain; defaults to the provider id.
	Domain        string
	MaxObjectSize int64
}

// Provider stores objects in a directory.
type Provider struct {
	id  string
	dir string
	opt Options
}

var _ providers.Provider = (*Provider)(nil)

// New returns a provider rooted at dir, creating it (mode 0700) if needed.
// Leftover temporary files from an interrupted upload are removed.
func New(id, dir string, opt Options) (*Provider, error) {
	if opt.Domain == "" {
		opt.Domain = id
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(abs, 0o700); err != nil {
		return nil, fmt.Errorf("localdir: %w", err)
	}
	p := &Provider{id: id, dir: abs, opt: opt}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return nil, fmt.Errorf("localdir: %w", err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), tmpPrefix) {
			_ = os.Remove(filepath.Join(abs, e.Name()))
		}
	}
	return p, nil
}

func (p *Provider) ID() string            { return p.id }
func (p *Provider) Kind() string          { return "localdir" }
func (p *Provider) FailureDomain() string { return p.opt.Domain }

// Dir returns the root directory.
func (p *Provider) Dir() string { return p.dir }

func (p *Provider) path(name string) (string, error) {
	if err := providers.ValidateName(name); err != nil {
		return "", err
	}
	return filepath.Join(p.dir, name), nil
}

// Put writes to a temporary file, syncs it and renames it into place, so a
// crash never leaves a partially written object under its final name.
func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) (err error) {
	if err := ctx.Err(); err != nil {
		return err
	}
	dst, err := p.path(name)
	if err != nil {
		return err
	}
	if p.opt.MaxObjectSize > 0 && size > p.opt.MaxObjectSize {
		return fmt.Errorf("%w: %d > %d", providers.ErrTooLarge, size, p.opt.MaxObjectSize)
	}
	if p.opt.Capacity > 0 {
		used, err := p.used(ctx)
		if err != nil {
			return err
		}
		var old int64
		if fi, err := os.Stat(dst); err == nil {
			old = fi.Size()
		}
		if used-old+size > p.opt.Capacity {
			return providers.ErrQuotaExceeded
		}
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	tmp := filepath.Join(p.dir, tmpPrefix+hex.EncodeToString(rnd[:]))
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) //nolint:gosec // random temp name inside p.dir
	if err != nil {
		return fmt.Errorf("localdir: %w", err)
	}
	defer func() {
		if err != nil {
			_ = f.Close()
			_ = os.Remove(tmp)
		}
	}()
	n, err := io.Copy(f, io.LimitReader(contextReader{ctx, r}, size+1))
	if err != nil {
		return fmt.Errorf("localdir: writing %s: %w", name, err)
	}
	if n != size {
		return fmt.Errorf("localdir: put %s: got %d bytes, declared %d", name, n, size)
	}
	if err = f.Sync(); err != nil {
		return fmt.Errorf("localdir: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("localdir: %w", err)
	}
	if err = os.Rename(tmp, dst); err != nil {
		return fmt.Errorf("localdir: %w", err)
	}
	syncDir(p.dir)
	return nil
}

func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	path, err := p.path(name)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(path) //nolint:gosec // name validated; path is inside p.dir
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	if err != nil {
		return nil, fmt.Errorf("localdir: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if offset < 0 || offset > fi.Size() {
		_ = f.Close()
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	if length < 0 {
		length = fi.Size() - offset
	}
	return readCloser{io.NewSectionReader(f, offset, length), f}, nil
}

func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	path, err := p.path(name)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("localdir: %w", err)
	}
	return nil
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		entries, err := os.ReadDir(p.dir)
		if err != nil {
			yield(providers.ObjectInfo{}, fmt.Errorf("localdir: %w", err))
			return
		}
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
		for _, e := range entries {
			if err := ctx.Err(); err != nil {
				yield(providers.ObjectInfo{}, err)
				return
			}
			if !e.Type().IsRegular() || providers.ValidateName(e.Name()) != nil {
				continue // temp files and anything we didn't write
			}
			fi, err := e.Info()
			if errors.Is(err, fs.ErrNotExist) {
				continue // deleted while listing
			}
			if err != nil {
				if !yield(providers.ObjectInfo{}, err) {
					return
				}
				continue
			}
			if !yield(providers.ObjectInfo{Name: e.Name(), Size: fi.Size(), ModTime: fi.ModTime()}, nil) {
				return
			}
		}
	}
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return providers.ObjectInfo{}, err
	}
	path, err := p.path(name)
	if err != nil {
		return providers.ObjectInfo{}, err
	}
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return providers.ObjectInfo{}, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	if err != nil {
		return providers.ObjectInfo{}, fmt.Errorf("localdir: %w", err)
	}
	return providers.ObjectInfo{Name: name, Size: fi.Size(), ModTime: fi.ModTime()}, nil
}

func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	used, err := p.used(ctx)
	if err != nil {
		return providers.Quota{}, err
	}
	if p.opt.Capacity > 0 {
		return providers.Quota{Used: used, Total: p.opt.Capacity}, nil
	}
	free, err := diskFree(p.dir)
	if err != nil {
		return providers.Quota{}, fmt.Errorf("localdir: reading free space: %w", err)
	}
	return providers.Quota{Used: used, Total: used + free}, nil
}

func (p *Provider) HealthCheck(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	fi, err := os.Stat(p.dir)
	if err != nil {
		return fmt.Errorf("%w: %w", providers.ErrUnavailable, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%w: %s is not a directory", providers.ErrUnavailable, p.dir)
	}
	return nil
}

func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		MaxObjectSize: p.opt.MaxObjectSize,
		RangeReads:    true,
		Activity:      providers.ActivityAPICounts,
	}
}

func (p *Provider) used(ctx context.Context) (int64, error) {
	var total int64
	for info, err := range p.List(ctx) {
		if err != nil {
			return 0, err
		}
		total += info.Size
	}
	return total, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (c contextReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
