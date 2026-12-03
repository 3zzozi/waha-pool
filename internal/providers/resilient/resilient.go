// Package resilient wraps a provider with the behavior every adapter needs:
// a token-bucket rate limiter set below the provider's documented limits, a
// concurrency cap, and retries with exponential backoff and full jitter that
// honor Retry-After. Permanent errors (not found, quota, auth, ...) are never
// retried.
package resilient

import (
	"context"
	"errors"
	"io"
	"iter"
	"math/rand/v2"
	"net"
	"time"

	"golang.org/x/time/rate"

	"github.com/3zzozi/waha-pool/internal/providers"
)

// Policy configures retries.
type Policy struct {
	MaxAttempts int           // total attempts including the first (default 5)
	BaseDelay   time.Duration // first backoff step (default 500ms)
	MaxDelay    time.Duration // backoff cap (default 60s)
	// MaxRetryAfter caps how long a Retry-After header may make us wait
	// (default 15 minutes); longer waits fail the call instead.
	MaxRetryAfter time.Duration
	// Sleep is replaceable in tests.
	Sleep func(ctx context.Context, d time.Duration) error
}

func (p Policy) withDefaults() Policy {
	if p.MaxAttempts <= 0 {
		p.MaxAttempts = 5
	}
	if p.BaseDelay <= 0 {
		p.BaseDelay = 500 * time.Millisecond
	}
	if p.MaxDelay <= 0 {
		p.MaxDelay = 60 * time.Second
	}
	if p.MaxRetryAfter <= 0 {
		p.MaxRetryAfter = 15 * time.Minute
	}
	if p.Sleep == nil {
		p.Sleep = sleep
	}
	return p
}

// Provider is a resilient wrapper around another provider.
type Provider struct {
	providers.Provider
	pol     Policy
	limiter *rate.Limiter
	sem     chan struct{}
}

// Wrap applies the provider's Capabilities (rate and concurrency limits) and
// the retry policy.
func Wrap(p providers.Provider, pol Policy) *Provider {
	r := &Provider{Provider: p, pol: pol.withDefaults()}
	caps := p.Capabilities()
	if caps.RequestsPerSecond > 0 {
		r.limiter = rate.NewLimiter(rate.Limit(caps.RequestsPerSecond), max(caps.Burst, 1))
	}
	if caps.MaxConcurrency > 0 {
		r.sem = make(chan struct{}, caps.MaxConcurrency)
	}
	return r
}

// Unwrap returns the underlying provider.
func (r *Provider) Unwrap() providers.Provider { return r.Provider }

// Retryable reports whether an error is worth retrying.
func Retryable(err error) bool {
	if err == nil {
		return false
	}
	var rl *providers.RateLimitError
	if errors.As(err, &rl) {
		return true
	}
	switch {
	case errors.Is(err, context.Canceled),
		errors.Is(err, providers.ErrNotFound),
		errors.Is(err, providers.ErrQuotaExceeded),
		errors.Is(err, providers.ErrTooLarge),
		errors.Is(err, providers.ErrUnauthorized),
		errors.Is(err, providers.ErrInvalidName),
		errors.Is(err, providers.ErrReadOnly):
		return false
	case errors.Is(err, providers.ErrUnavailable),
		errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, io.ErrUnexpectedEOF):
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// do runs op with limits and retries.
func (r *Provider) do(ctx context.Context, op func() error) error {
	var err error
	for attempt := 0; attempt < r.pol.MaxAttempts; attempt++ {
		if err = r.acquire(ctx); err != nil {
			return err
		}
		err = op()
		r.release()
		if err == nil || !Retryable(err) || ctx.Err() != nil {
			return err
		}
		if attempt == r.pol.MaxAttempts-1 {
			break
		}
		wait := r.backoff(attempt)
		var rl *providers.RateLimitError
		if errors.As(err, &rl) && rl.RetryAfter > 0 {
			if rl.RetryAfter > r.pol.MaxRetryAfter {
				return err
			}
			wait = rl.RetryAfter
		}
		if serr := r.pol.Sleep(ctx, wait); serr != nil {
			return err
		}
	}
	return err
}

func (r *Provider) backoff(attempt int) time.Duration {
	d := r.pol.BaseDelay << min(attempt, 20)
	if d <= 0 || d > r.pol.MaxDelay {
		d = r.pol.MaxDelay
	}
	return time.Duration(rand.Int64N(int64(d)) + 1) //nolint:gosec // jitter, not security
}

func (r *Provider) acquire(ctx context.Context) error {
	if r.sem != nil {
		select {
		case r.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if r.limiter != nil {
		if err := r.limiter.Wait(ctx); err != nil {
			r.release()
			return err
		}
	}
	return nil
}

func (r *Provider) release() {
	if r.sem != nil {
		<-r.sem
	}
}

// Put retries only when the body can be rewound.
func (r *Provider) Put(ctx context.Context, name string, body io.Reader, size int64) error {
	seeker, canRewind := body.(io.Seeker)
	var start int64
	if canRewind {
		var err error
		if start, err = seeker.Seek(0, io.SeekCurrent); err != nil {
			canRewind = false
		}
	}
	first := true
	return r.do(ctx, func() error {
		if !first {
			if !canRewind {
				return errors.New("resilient: upload failed and the body cannot be re-read")
			}
			if _, err := seeker.Seek(start, io.SeekStart); err != nil {
				return err
			}
		}
		first = false
		return r.Provider.Put(ctx, name, body, size)
	})
}

func (r *Provider) Get(ctx context.Context, name string, off, n int64) (io.ReadCloser, error) {
	var rc io.ReadCloser
	err := r.do(ctx, func() error {
		var err error
		rc, err = r.Provider.Get(ctx, name, off, n)
		return err
	})
	return rc, err
}

func (r *Provider) Delete(ctx context.Context, name string) error {
	return r.do(ctx, func() error { return r.Provider.Delete(ctx, name) })
}

func (r *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	var info providers.ObjectInfo
	err := r.do(ctx, func() error {
		var err error
		info, err = r.Provider.Stat(ctx, name)
		return err
	})
	return info, err
}

func (r *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	var q providers.Quota
	err := r.do(ctx, func() error {
		var err error
		q, err = r.Provider.Quota(ctx)
		return err
	})
	return q, err
}

func (r *Provider) HealthCheck(ctx context.Context) error {
	return r.do(ctx, func() error { return r.Provider.HealthCheck(ctx) })
}

// List buffers the listing so a failure part-way can be retried from the
// start without yielding duplicates.
func (r *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		var items []providers.ObjectInfo
		err := r.do(ctx, func() error {
			items = items[:0]
			for info, err := range r.Provider.List(ctx) {
				if err != nil {
					return err
				}
				items = append(items, info)
			}
			return nil
		})
		if err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		for _, it := range items {
			if !yield(it, nil) {
				return
			}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
