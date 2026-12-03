package health

import (
	"context"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
)

func TestHysteresis(t *testing.T) {
	p := DefaultPolicy()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	s := Status{}
	fail := providers.ErrUnavailable

	s, changed := p.Observe(s, fail, t0)
	if s.State != Healthy || changed {
		t.Fatalf("one failure must not degrade: %+v", s)
	}
	s, changed = p.Observe(s, fail, t0.Add(time.Minute))
	if s.State != Degraded || !changed {
		t.Fatalf("two failures should degrade: %+v", s)
	}
	// Many failures in a short time do not kill it.
	for i := range 20 {
		s, _ = p.Observe(s, fail, t0.Add(time.Duration(i)*time.Hour))
	}
	if s.State != Degraded {
		t.Fatalf("20 hours of failures must not be dead yet: %s", s.State)
	}
	s, changed = p.Observe(s, fail, t0.Add(73*time.Hour))
	if s.State != Dead || !changed {
		t.Fatalf("73h of continuous failure should be dead: %s", s.State)
	}
	// One success does not resurrect it; two do.
	s, _ = p.Observe(s, nil, t0.Add(74*time.Hour))
	if s.State != Dead {
		t.Fatal("one success must not recover")
	}
	s, changed = p.Observe(s, nil, t0.Add(75*time.Hour))
	if s.State != Healthy || !changed {
		t.Fatalf("two successes should recover: %s", s.State)
	}
}

func TestFailureStreakResetBySuccess(t *testing.T) {
	p := DefaultPolicy()
	t0 := time.Now()
	s := Status{}
	for i := range 10 {
		s, _ = p.Observe(s, providers.ErrUnavailable, t0.Add(time.Duration(i)*10*time.Hour))
		if i == 5 {
			s, _ = p.Observe(s, nil, t0.Add(55*time.Hour)) // a success breaks the streak
		}
	}
	if s.State == Dead {
		t.Fatal("a success in between must reset the dead timer")
	}
}

func TestClassify(t *testing.T) {
	cases := map[error]Outcome{
		nil:                         Success,
		providers.ErrNotFound:       Success,
		providers.ErrQuotaExceeded:  Full,
		providers.ErrUnauthorized:   Failure,
		providers.ErrUnavailable:    Failure,
		&providers.RateLimitError{}: Ignore,
		context.Canceled:            Ignore,
		context.DeadlineExceeded:    Failure,
		providers.ErrReadOnly:       Full,
	}
	for err, want := range cases {
		if got := Classify(err); got != want {
			t.Errorf("%v: got %v want %v", err, got, want)
		}
	}
}

func TestReadOnlyAndQuota(t *testing.T) {
	p := DefaultPolicy()
	s, _ := p.Observe(Status{}, providers.ErrQuotaExceeded, time.Now())
	if s.State != ReadOnly || s.State.Writable() || !s.State.Readable() {
		t.Fatalf("%+v", s)
	}
	s, changed := QuotaRefreshed(s, 100)
	if s.State != Healthy || !changed {
		t.Fatal("free space should clear read-only")
	}
	s, changed = QuotaRefreshed(s, 0)
	if s.State != ReadOnly || !changed {
		t.Fatal("no space should set read-only")
	}
}
