// Package faulty wraps a provider and injects failures: latency, 429s with
// Retry-After, timeouts, outages, corrupted reads, objects that vanish after
// upload, a full quota, revoked auth or a dead account. Faults can be changed
// while operations are running, which the chaos tests use to kill providers
// mid-write. Randomness is seeded so failures are reproducible.
package faulty

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"iter"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
)

// Faults describes what goes wrong. Rates are probabilities per call (0–1).
type Faults struct {
	Latency         time.Duration
	RateLimitRate   float64
	RetryAfter      time.Duration
	TimeoutRate     float64
	UnavailableRate float64
	CorruptReadRate float64 // flip a byte in the data returned by Get
	VanishRate      float64 // an uploaded object silently disappears
	QuotaFull       bool
	Unauthorized    bool
	Dead            bool // every call fails as if the service were gone
}

// Provider injects faults into another provider.
type Provider struct {
	inner  providers.Provider
	mu     sync.Mutex
	faults Faults
	rng    *rand.Rand
	calls  map[string]int
	errs   map[string]int
}

var _ providers.Provider = (*Provider)(nil)

// Wrap returns a fault-injecting wrapper; seed makes failures reproducible.
func Wrap(inner providers.Provider, seed uint64) *Provider {
	return &Provider{inner: inner, rng: rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15)), //nolint:gosec // test randomness
		calls: map[string]int{}, errs: map[string]int{}}
}

// Set replaces the active faults.
func (p *Provider) Set(f Faults) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.faults = f
}

// Faults returns the active faults.
func (p *Provider) Faults() Faults {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.faults
}

// Kill makes every call fail from now on.
func (p *Provider) Kill() { p.update(func(f *Faults) { f.Dead = true }) }

// Revive clears all faults.
func (p *Provider) Revive() { p.Set(Faults{}) }

func (p *Provider) update(fn func(*Faults)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(&p.faults)
}

// Calls returns per-operation call counts.
func (p *Provider) Calls() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int, len(p.calls))
	for k, v := range p.calls {
		out[k] = v
	}
	return out
}

// InjectedErrors returns how many errors were injected per operation.
func (p *Provider) InjectedErrors() map[string]int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make(map[string]int, len(p.errs))
	for k, v := range p.errs {
		out[k] = v
	}
	return out
}

// Inner returns the wrapped provider.
func (p *Provider) Inner() providers.Provider { return p.inner }

func (p *Provider) roll(rate float64) bool { return rate > 0 && p.rng.Float64() < rate }

// before applies latency and call-level faults.
func (p *Provider) before(ctx context.Context, op string) error {
	p.mu.Lock()
	f := p.faults
	p.calls[op]++
	var err error
	switch {
	case f.Dead:
		err = fmt.Errorf("%w: injected: provider is dead", providers.ErrUnavailable)
	case f.Unauthorized:
		err = fmt.Errorf("%w: injected: token revoked", providers.ErrUnauthorized)
	case p.roll(f.RateLimitRate):
		err = &providers.RateLimitError{RetryAfter: f.RetryAfter}
	case p.roll(f.TimeoutRate):
		err = fmt.Errorf("%w: injected timeout: %w", providers.ErrUnavailable, context.DeadlineExceeded)
	case p.roll(f.UnavailableRate):
		err = fmt.Errorf("%w: injected 503", providers.ErrUnavailable)
	}
	if err != nil {
		p.errs[op]++
	}
	p.mu.Unlock()

	if f.Latency > 0 {
		t := time.NewTimer(f.Latency)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return err
}

func (p *Provider) ID() string                           { return p.inner.ID() }
func (p *Provider) Kind() string                         { return p.inner.Kind() }
func (p *Provider) FailureDomain() string                { return p.inner.FailureDomain() }
func (p *Provider) Capabilities() providers.Capabilities { return p.inner.Capabilities() }

func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := p.before(ctx, "put"); err != nil {
		return err
	}
	p.mu.Lock()
	full := p.faults.QuotaFull
	vanish := p.roll(p.faults.VanishRate)
	p.mu.Unlock()
	if full {
		return providers.ErrQuotaExceeded
	}
	if err := p.inner.Put(ctx, name, r, size); err != nil {
		return err
	}
	if vanish {
		_ = p.inner.Delete(context.WithoutCancel(ctx), name)
	}
	return nil
}

func (p *Provider) Get(ctx context.Context, name string, off, n int64) (io.ReadCloser, error) {
	if err := p.before(ctx, "get"); err != nil {
		return nil, err
	}
	rc, err := p.inner.Get(ctx, name, off, n)
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	corrupt := p.roll(p.faults.CorruptReadRate)
	p.mu.Unlock()
	if !corrupt {
		return rc, nil
	}
	data, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		return nil, err
	}
	if len(data) > 0 {
		p.mu.Lock()
		data[p.rng.IntN(len(data))] ^= 0x20
		p.mu.Unlock()
	}
	return io.NopCloser(bytes.NewReader(data)), nil
}

func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := p.before(ctx, "delete"); err != nil {
		return err
	}
	return p.inner.Delete(ctx, name)
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		if err := p.before(ctx, "list"); err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		for info, err := range p.inner.List(ctx) {
			if !yield(info, err) {
				return
			}
		}
	}
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := p.before(ctx, "stat"); err != nil {
		return providers.ObjectInfo{}, err
	}
	return p.inner.Stat(ctx, name)
}

func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	if err := p.before(ctx, "quota"); err != nil {
		return providers.Quota{}, err
	}
	q, err := p.inner.Quota(ctx)
	p.mu.Lock()
	full := p.faults.QuotaFull
	p.mu.Unlock()
	if err == nil && full {
		if q.Unlimited {
			q.Unlimited, q.Total = false, q.Used
		}
		q.Used = q.Total
	}
	return q, err
}

func (p *Provider) HealthCheck(ctx context.Context) error {
	if err := p.before(ctx, "health"); err != nil {
		return err
	}
	return p.inner.HealthCheck(ctx)
}
