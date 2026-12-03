package resilient_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/faulty"
	"github.com/3zzozi/waha-pool/internal/providers/mem"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
	"github.com/3zzozi/waha-pool/internal/providers/resilient"
)

// recordSleep collects waits instead of sleeping.
type recordSleep struct{ waits []time.Duration }

func (r *recordSleep) sleep(_ context.Context, d time.Duration) error {
	r.waits = append(r.waits, d)
	return nil
}

func TestRetriesTransientFailures(t *testing.T) {
	f := faulty.Wrap(mem.New("m", mem.Options{}), 1)
	f.Set(faulty.Faults{UnavailableRate: 0.5, TimeoutRate: 0.2})
	rs := &recordSleep{}
	p := resilient.Wrap(f, resilient.Policy{MaxAttempts: 20, Sleep: rs.sleep})
	ctx := context.Background()
	for i := range 50 {
		name := "obj" + string(rune('a'+i%26)) + string(rune('a'+i/26))
		data := bytes.Repeat([]byte{byte(i)}, 1000)
		if err := p.Put(ctx, name, bytes.NewReader(data), int64(len(data))); err != nil {
			t.Fatalf("put %d: %v", i, err)
		}
		got, err := providers.ReadAll(ctx, p, name)
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("get %d: %v", i, err)
		}
	}
	if len(rs.waits) == 0 || f.InjectedErrors()["put"] == 0 {
		t.Fatal("expected injected failures and backoff")
	}
}

func TestHonorsRetryAfter(t *testing.T) {
	f := faulty.Wrap(mem.New("m", mem.Options{}), 2)
	f.Set(faulty.Faults{RateLimitRate: 1, RetryAfter: 7 * time.Second})
	rs := &recordSleep{}
	p := resilient.Wrap(f, resilient.Policy{MaxAttempts: 3, Sleep: rs.sleep})
	err := p.Put(context.Background(), "x", strings.NewReader("x"), 1)
	var rl *providers.RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("expected rate-limit error after retries, got %v", err)
	}
	if len(rs.waits) != 2 || rs.waits[0] != 7*time.Second || rs.waits[1] != 7*time.Second {
		t.Fatalf("waits %v, want Retry-After twice", rs.waits)
	}

	// A Retry-After longer than the cap fails immediately.
	f.Set(faulty.Faults{RateLimitRate: 1, RetryAfter: time.Hour})
	rs.waits = nil
	if err := p.Put(context.Background(), "x", strings.NewReader("x"), 1); err == nil || len(rs.waits) != 0 {
		t.Fatalf("hour-long Retry-After should not be waited out: err=%v waits=%v", err, rs.waits)
	}
}

func TestPermanentErrorsNotRetried(t *testing.T) {
	for name, faults := range map[string]faulty.Faults{
		"quota": {QuotaFull: true},
		"auth":  {Unauthorized: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := faulty.Wrap(mem.New("m", mem.Options{}), 3)
			f.Set(faults)
			rs := &recordSleep{}
			p := resilient.Wrap(f, resilient.Policy{Sleep: rs.sleep})
			if err := p.Put(context.Background(), "x", strings.NewReader("x"), 1); err == nil {
				t.Fatal("expected error")
			}
			if f.Calls()["put"] != 1 || len(rs.waits) != 0 {
				t.Fatalf("permanent error retried: calls=%d", f.Calls()["put"])
			}
		})
	}
	p := resilient.Wrap(mem.New("m", mem.Options{}), resilient.Policy{})
	if _, err := p.Get(context.Background(), "missing", 0, -1); !errors.Is(err, providers.ErrNotFound) {
		t.Fatal(err)
	}
}

type onceReader struct{ io.Reader }

func TestUnrewindableBodyNotResent(t *testing.T) {
	f := faulty.Wrap(mem.New("m", mem.Options{}), 4)
	f.Set(faulty.Faults{UnavailableRate: 1})
	p := resilient.Wrap(f, resilient.Policy{Sleep: (&recordSleep{}).sleep})
	err := p.Put(context.Background(), "x", onceReader{strings.NewReader("abc")}, 3)
	if err == nil || f.Calls()["put"] != 1 {
		t.Fatalf("non-seekable body must not be retried: err=%v calls=%d", err, f.Calls()["put"])
	}
}

type slowCaps struct {
	*mem.Provider
	inflight, peak atomic.Int32
}

func (s *slowCaps) Capabilities() providers.Capabilities {
	return providers.Capabilities{RequestsPerSecond: 1000, Burst: 1, MaxConcurrency: 2}
}

func (s *slowCaps) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	n := s.inflight.Add(1)
	defer s.inflight.Add(-1)
	for {
		old := s.peak.Load()
		if n <= old || s.peak.CompareAndSwap(old, n) {
			break
		}
	}
	time.Sleep(5 * time.Millisecond)
	return s.Provider.Stat(ctx, name)
}

func TestConcurrencyCap(t *testing.T) {
	inner := &slowCaps{Provider: mem.New("m", mem.Options{})}
	p := resilient.Wrap(inner, resilient.Policy{})
	done := make(chan struct{})
	for range 10 {
		go func() {
			_, _ = p.Stat(context.Background(), "nothing")
			done <- struct{}{}
		}()
	}
	for range 10 {
		<-done
	}
	if inner.peak.Load() > 2 {
		t.Fatalf("peak concurrency %d exceeds cap 2", inner.peak.Load())
	}
}

func TestConformanceUnderFaults(t *testing.T) {
	providertest.Run(t, func(*testing.T) providers.Provider {
		f := faulty.Wrap(mem.New("m", mem.Options{Capacity: 1 << 20}), 5)
		f.Set(faulty.Faults{UnavailableRate: 0.3, RateLimitRate: 0.1})
		return resilient.Wrap(f, resilient.Policy{MaxAttempts: 30, Sleep: func(context.Context, time.Duration) error { return nil }})
	}, providertest.Options{Capacity: 1 << 20})
}
