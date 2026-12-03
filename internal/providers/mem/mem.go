// Package mem is an in-memory provider for tests.
package mem

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"iter"
	"slices"
	"sync"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
)

// Options configure a Provider.
type Options struct {
	// Capacity in bytes; 0 means unlimited.
	Capacity int64
	// Domain is the failure domain; defaults to the provider id so each test
	// provider is its own domain.
	Domain string
	// MaxObjectSize; 0 means unlimited.
	MaxObjectSize int64
}

// Provider stores objects in a map.
type Provider struct {
	id   string
	opt  Options
	mu   sync.Mutex
	objs map[string]object
	used int64
}

type object struct {
	data []byte
	mod  time.Time
}

var _ providers.Provider = (*Provider)(nil)

// New returns an empty in-memory provider.
func New(id string, opt Options) *Provider {
	if opt.Domain == "" {
		opt.Domain = id
	}
	return &Provider{id: id, opt: opt, objs: map[string]object{}}
}

func (p *Provider) ID() string            { return p.id }
func (p *Provider) Kind() string          { return "mem" }
func (p *Provider) FailureDomain() string { return p.opt.Domain }

func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if p.opt.MaxObjectSize > 0 && size > p.opt.MaxObjectSize {
		return fmt.Errorf("%w: %d > %d", providers.ErrTooLarge, size, p.opt.MaxObjectSize)
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("mem: put %s: got %d bytes, declared %d", name, len(data), size)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	old := int64(len(p.objs[name].data))
	if p.opt.Capacity > 0 && p.used-old+size > p.opt.Capacity {
		return providers.ErrQuotaExceeded
	}
	p.objs[name] = object{data: data, mod: time.Now()}
	p.used += size - old
	return nil
}

func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := providers.ValidateName(name); err != nil {
		return nil, err
	}
	p.mu.Lock()
	o, ok := p.objs[name]
	p.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	data, err := sliceRange(o.data, offset, length)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(data))), nil
}

func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if o, ok := p.objs[name]; ok {
		p.used -= int64(len(o.data))
		delete(p.objs, name)
	}
	return nil
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		p.mu.Lock()
		infos := make([]providers.ObjectInfo, 0, len(p.objs))
		for name, o := range p.objs {
			infos = append(infos, providers.ObjectInfo{Name: name, Size: int64(len(o.data)), ModTime: o.mod})
		}
		p.mu.Unlock()
		slices.SortFunc(infos, func(a, b providers.ObjectInfo) int { return compare(a.Name, b.Name) })
		for _, info := range infos {
			if err := ctx.Err(); err != nil {
				yield(providers.ObjectInfo{}, err)
				return
			}
			if !yield(info, nil) {
				return
			}
		}
	}
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := ctx.Err(); err != nil {
		return providers.ObjectInfo{}, err
	}
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	o, ok := p.objs[name]
	if !ok {
		return providers.ObjectInfo{}, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	return providers.ObjectInfo{Name: name, Size: int64(len(o.data)), ModTime: o.mod}, nil
}

func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	if err := ctx.Err(); err != nil {
		return providers.Quota{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return providers.Quota{Used: p.used, Total: p.opt.Capacity, Unlimited: p.opt.Capacity == 0}, nil
}

func (p *Provider) HealthCheck(ctx context.Context) error { return ctx.Err() }

func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		MaxObjectSize: p.opt.MaxObjectSize,
		RangeReads:    true,
		Activity:      providers.ActivityAPICounts,
	}
}

// --- Test helpers -----------------------------------------------------------

// Names returns all stored object names, sorted.
func (p *Provider) Names() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	names := make([]string, 0, len(p.objs))
	for n := range p.objs {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// Mutate applies fn to a stored object's bytes in place (to simulate
// corruption). It reports whether the object existed.
func (p *Provider) Mutate(name string, fn func([]byte) []byte) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	o, ok := p.objs[name]
	if !ok {
		return false
	}
	p.used -= int64(len(o.data))
	o.data = fn(o.data)
	p.used += int64(len(o.data))
	p.objs[name] = o
	return true
}

// Wipe deletes every object (simulates losing the account's data).
func (p *Provider) Wipe() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.objs = map[string]object{}
	p.used = 0
}

func sliceRange(data []byte, offset, length int64) ([]byte, error) {
	if offset < 0 || offset > int64(len(data)) {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	end := int64(len(data))
	if length >= 0 && offset+length < end {
		end = offset + length
	}
	return data[offset:end], nil
}

func compare(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}
