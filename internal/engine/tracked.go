package engine

import (
	"context"
	"io"
	"iter"

	"github.com/3zzozi/waha-pool/internal/providers"
)

// tracked reports the outcome of every call to the engine's health tracker.
type tracked struct {
	providers.Provider
	e *Engine
}

func (t *tracked) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	err := t.Provider.Put(ctx, name, r, size)
	t.e.observe(t.ID(), err)
	return err
}

func (t *tracked) Get(ctx context.Context, name string, off, n int64) (io.ReadCloser, error) {
	rc, err := t.Provider.Get(ctx, name, off, n)
	t.e.observe(t.ID(), err)
	return rc, err
}

func (t *tracked) Delete(ctx context.Context, name string) error {
	err := t.Provider.Delete(ctx, name)
	t.e.observe(t.ID(), err)
	return err
}

func (t *tracked) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	info, err := t.Provider.Stat(ctx, name)
	t.e.observe(t.ID(), err)
	return info, err
}

func (t *tracked) Quota(ctx context.Context) (providers.Quota, error) {
	q, err := t.Provider.Quota(ctx)
	t.e.observe(t.ID(), err)
	return q, err
}

func (t *tracked) HealthCheck(ctx context.Context) error {
	err := t.Provider.HealthCheck(ctx)
	t.e.observe(t.ID(), err)
	return err
}

func (t *tracked) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		var failed error
		for info, err := range t.Provider.List(ctx) {
			if err != nil {
				failed = err
			}
			if !yield(info, err) {
				break
			}
		}
		t.e.observe(t.ID(), failed)
	}
}

// renamed gives a provider the id it had in the pool before recovery.
type renamed struct {
	providers.Provider
	id string
}

func (r renamed) ID() string { return r.id }
