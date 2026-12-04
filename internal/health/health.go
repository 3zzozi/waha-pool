// Package health tracks provider states with hysteresis, so one failed call
// doesn't flip a provider to "dead" and trigger a costly rebuild, and one
// lucky call doesn't mark a failing provider healthy.
//
//	healthy ──2 consecutive failures──▶ degraded ──failing ≥ DeadAfter and ≥ 6 failures──▶ dead
//	   ▲                                   │                                               │
//	   └──────────2 consecutive successes──┴───────────────────────────────────────────────┘
//
// read-only is set when the provider is full or refuses writes; it is
// cleared by a quota reading that shows free space again.
package health

import (
	"context"
	"errors"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/redact"
)

// State is a provider's health state.
type State string

const (
	Healthy  State = "healthy"
	Degraded State = "degraded"
	ReadOnly State = "read-only"
	Dead     State = "dead"
)

// Readable reports whether reads should be attempted.
func (s State) Readable() bool { return s != Dead }

// Writable reports whether new shards may be placed.
func (s State) Writable() bool { return s == Healthy || s == Degraded }

// Policy holds the hysteresis thresholds.
type Policy struct {
	FailuresToDegrade  int
	SuccessesToRecover int
	// A provider becomes dead only after failing without a single success
	// for DeadAfter and at least FailuresToDie times. Short outages must not
	// trigger a full rebuild.
	DeadAfter     time.Duration
	FailuresToDie int
}

// DefaultPolicy: degraded after 2 failures in a row; dead after 72 hours of
// continuous failure (at least 6 failed checks); healthy after 2 successes.
func DefaultPolicy() Policy {
	return Policy{FailuresToDegrade: 2, SuccessesToRecover: 2, DeadAfter: 72 * time.Hour, FailuresToDie: 6}
}

// Status is the tracked state of one provider.
type Status struct {
	State                State
	ConsecutiveFailures  int
	ConsecutiveSuccesses int
	FirstFailureAt       time.Time // start of the current failure streak
	LastSuccessAt        time.Time
	LastError            string
}

// Outcome classifies a call result for health purposes.
type Outcome int

const (
	Success Outcome = iota // the provider answered correctly
	Failure                // the provider is unreachable, erroring or rejecting auth
	Full                   // the provider answered but refuses writes
	Ignore                 // says nothing about health (rate limit, our own cancellation)
)

// Classify maps an error from a provider call to an Outcome.
func Classify(err error) Outcome {
	var rl *providers.RateLimitError
	switch {
	case err == nil, errors.Is(err, providers.ErrNotFound), errors.Is(err, providers.ErrInvalidName),
		errors.Is(err, providers.ErrTooLarge):
		return Success
	case errors.Is(err, context.Canceled), errors.As(err, &rl):
		return Ignore
	case errors.Is(err, providers.ErrQuotaExceeded), errors.Is(err, providers.ErrReadOnly):
		return Full
	}
	return Failure
}

// Observe applies one outcome and returns the new status and whether the
// state changed.
func (p Policy) Observe(s Status, err error, now time.Time) (Status, bool) {
	if s.State == "" {
		s.State = Healthy
	}
	before := s.State
	switch Classify(err) {
	case Ignore:
		return s, false
	case Full:
		s.ConsecutiveFailures, s.FirstFailureAt = 0, time.Time{}
		s.LastSuccessAt = now
		s.State = ReadOnly
		s.LastError = redact.Error(err)
	case Success:
		s.ConsecutiveFailures, s.FirstFailureAt = 0, time.Time{}
		s.ConsecutiveSuccesses++
		s.LastSuccessAt = now
		if (s.State == Degraded || s.State == Dead) && s.ConsecutiveSuccesses >= p.SuccessesToRecover {
			s.State = Healthy
			s.LastError = ""
		}
	case Failure:
		s.ConsecutiveSuccesses = 0
		if s.ConsecutiveFailures == 0 {
			s.FirstFailureAt = now
		}
		s.ConsecutiveFailures++
		s.LastError = redact.Error(err)
		if s.State == Healthy && s.ConsecutiveFailures >= p.FailuresToDegrade {
			s.State = Degraded
		}
		if s.State != Dead && s.ConsecutiveFailures >= p.FailuresToDie && now.Sub(s.FirstFailureAt) >= p.DeadAfter {
			s.State = Dead
		}
	}
	return s, s.State != before
}

// QuotaRefreshed clears read-only when there is room for writes again.
func QuotaRefreshed(s Status, placeable int64) (Status, bool) {
	if s.State == ReadOnly && placeable > 0 {
		s.State = Healthy
		s.LastError = ""
		return s, true
	}
	if s.State.Writable() && placeable <= 0 {
		s.State = ReadOnly
		s.LastError = "storage full"
		return s, true
	}
	return s, false
}
