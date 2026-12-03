// Package providertest is a conformance suite every provider adapter must
// pass. Real adapters run it against httptest fakes in CI and, with the `live`
// build tag, against the real service.
package providertest

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/3zzozi/waha-pool/internal/providers"
)

// Options tune the suite for a provider.
type Options struct {
	// Capacity, if > 0, means the provider was created with this capacity
	// and the quota tests check enforcement.
	Capacity int64
	// SkipQuotaEnforcement for providers where the test can't fill the quota.
	SkipQuotaEnforcement bool
	// QuotaGranularity is the precision of the provider's usage figure
	// (e.g. 1 MiB for providers that report whole MiB); 0 means exact.
	QuotaGranularity int64
}

// Run runs the suite. newProvider must return a fresh, empty provider.
func Run(t *testing.T, newProvider func(t *testing.T) providers.Provider, opt Options) {
	ctx := context.Background()

	t.Run("PutGetRoundTrip", func(t *testing.T) {
		p := newProvider(t)
		for _, size := range []int{0, 1, 1000, 300_000} {
			name := fmt.Sprintf("obj-%d", size)
			data := random(size)
			must(t, p.Put(ctx, name, bytes.NewReader(data), int64(size)))
			got, err := providers.ReadAll(ctx, p, name)
			must(t, err)
			if !bytes.Equal(got, data) {
				t.Fatalf("size %d: data mismatch", size)
			}
		}
	})

	t.Run("OverwriteReplaces", func(t *testing.T) {
		p := newProvider(t)
		must(t, p.Put(ctx, "same", strings.NewReader("first version"), 13))
		must(t, p.Put(ctx, "same", strings.NewReader("second"), 6))
		got, err := providers.ReadAll(ctx, p, "same")
		must(t, err)
		if string(got) != "second" {
			t.Fatalf("got %q", got)
		}
		n := 0
		for _, err := range p.List(ctx) {
			must(t, err)
			n++
		}
		if n != 1 {
			t.Fatalf("overwrite left %d objects", n)
		}
	})

	t.Run("RangeReads", func(t *testing.T) {
		p := newProvider(t)
		if !p.Capabilities().RangeReads {
			t.Skip("provider has no range reads")
		}
		data := []byte("0123456789abcdef")
		must(t, p.Put(ctx, "ranged", bytes.NewReader(data), int64(len(data))))
		for _, c := range []struct{ off, n int64 }{{0, 4}, {5, 3}, {10, -1}, {15, 100}, {16, -1}} {
			rc, err := p.Get(ctx, "ranged", c.off, c.n)
			must(t, err)
			got, err := io.ReadAll(rc)
			_ = rc.Close()
			must(t, err)
			end := int64(len(data))
			if c.n >= 0 && c.off+c.n < end {
				end = c.off + c.n
			}
			if !bytes.Equal(got, data[c.off:end]) {
				t.Fatalf("range %d+%d: got %q", c.off, c.n, got)
			}
		}
	})

	t.Run("NotFound", func(t *testing.T) {
		p := newProvider(t)
		if _, err := p.Get(ctx, "missing", 0, -1); !errors.Is(err, providers.ErrNotFound) {
			t.Fatalf("Get: %v", err)
		}
		if _, err := p.Stat(ctx, "missing"); !errors.Is(err, providers.ErrNotFound) {
			t.Fatalf("Stat: %v", err)
		}
	})

	t.Run("DeleteIsIdempotent", func(t *testing.T) {
		p := newProvider(t)
		must(t, p.Put(ctx, "gone", strings.NewReader("x"), 1))
		must(t, p.Delete(ctx, "gone"))
		must(t, p.Delete(ctx, "gone"))
		must(t, p.Delete(ctx, "never-existed"))
		if _, err := p.Stat(ctx, "gone"); !errors.Is(err, providers.ErrNotFound) {
			t.Fatalf("Stat after delete: %v", err)
		}
	})

	t.Run("ListAndStat", func(t *testing.T) {
		p := newProvider(t)
		want := map[string]int64{"a1": 1, "b22": 22, "c333": 333}
		for name, size := range want {
			must(t, p.Put(ctx, name, bytes.NewReader(random(int(size))), size))
		}
		got := map[string]int64{}
		for info, err := range p.List(ctx) {
			must(t, err)
			got[info.Name] = info.Size
		}
		if len(got) != len(want) {
			t.Fatalf("List: got %v want %v", got, want)
		}
		for name, size := range want {
			if got[name] != size {
				t.Fatalf("List %s: size %d want %d", name, got[name], size)
			}
			info, err := p.Stat(ctx, name)
			must(t, err)
			if info.Size != size || info.Name != name {
				t.Fatalf("Stat %s: %+v", name, info)
			}
		}
	})

	t.Run("InvalidNamesRejected", func(t *testing.T) {
		p := newProvider(t)
		for _, name := range []string{"", "../escape", "a/b", `a\b`, "UPPER", ".hidden", "..", strings.Repeat("a", 200)} {
			if err := p.Put(ctx, name, strings.NewReader("x"), 1); !errors.Is(err, providers.ErrInvalidName) {
				t.Errorf("Put(%q): %v", name, err)
			}
			if _, err := p.Get(ctx, name, 0, -1); !errors.Is(err, providers.ErrInvalidName) {
				t.Errorf("Get(%q): %v", name, err)
			}
		}
	})

	t.Run("ShortReaderRejected", func(t *testing.T) {
		p := newProvider(t)
		if err := p.Put(ctx, "short", strings.NewReader("abc"), 10); err == nil {
			t.Fatal("declared size larger than data must fail")
		}
		if _, err := p.Stat(ctx, "short"); !errors.Is(err, providers.ErrNotFound) {
			t.Fatalf("failed put left an object behind: %v", err)
		}
	})

	t.Run("QuotaAccounting", func(t *testing.T) {
		p := newProvider(t)
		before, err := p.Quota(ctx)
		must(t, err)
		must(t, p.Put(ctx, "q1", bytes.NewReader(random(5000)), 5000))
		after, err := p.Quota(ctx)
		must(t, err)
		if grew := after.Used - before.Used; grew < 5000-opt.QuotaGranularity || grew > 5000+opt.QuotaGranularity {
			t.Fatalf("used grew by %d, want 5000 (±%d)", grew, opt.QuotaGranularity)
		}
		if opt.Capacity <= 0 || opt.SkipQuotaEnforcement {
			return
		}
		if after.Total != opt.Capacity {
			t.Fatalf("total %d, want %d", after.Total, opt.Capacity)
		}
		big := opt.Capacity - after.Used + 1
		if err := p.Put(ctx, "too-big", bytes.NewReader(random(int(big))), big); !errors.Is(err, providers.ErrQuotaExceeded) {
			t.Fatalf("over-quota put: %v", err)
		}
	})

	t.Run("ConcurrentPuts", func(t *testing.T) {
		p := newProvider(t)
		var wg sync.WaitGroup
		errs := make(chan error, 16)
		for i := range 16 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				data := random(10_000)
				errs <- p.Put(ctx, fmt.Sprintf("c%02d", i), bytes.NewReader(data), int64(len(data)))
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			must(t, err)
		}
		var names []string
		for info, err := range p.List(ctx) {
			must(t, err)
			names = append(names, info.Name)
		}
		slices.Sort(names)
		if len(slices.Compact(names)) != 16 {
			t.Fatalf("got %d distinct objects, want 16", len(names))
		}
	})

	t.Run("CanceledContext", func(t *testing.T) {
		p := newProvider(t)
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if err := p.Put(cctx, "canceled", strings.NewReader("x"), 1); err == nil {
			t.Fatal("put with canceled context succeeded")
		}
	})

	t.Run("HealthCheck", func(t *testing.T) {
		must(t, newProvider(t).HealthCheck(ctx))
	})
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
