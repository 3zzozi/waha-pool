// Package providers defines the storage-provider adapter interface. Each
// provider (Google Drive, B2, ...) implements it, as do the in-memory and
// local-directory test providers.
//
// Adapters store everything flat in a single app folder, under opaque,
// content-addressed names chosen by the pipeline.
package providers

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"regexp"
	"time"
)

// Sentinel errors. Adapters wrap provider-specific errors so callers can use
// errors.Is.
var (
	ErrNotFound      = errors.New("provider: object not found")
	ErrQuotaExceeded = errors.New("provider: storage quota exceeded")
	ErrTooLarge      = errors.New("provider: object larger than the provider allows")
	ErrUnauthorized  = errors.New("provider: not authorized (token revoked or expired?)")
	ErrInvalidName   = errors.New("provider: invalid object name")
	ErrUnavailable   = errors.New("provider: temporarily unavailable")
	ErrReadOnly      = errors.New("provider: read-only")
)

// RateLimitError reports a 429 or equivalent. RetryAfter is zero when the
// provider did not say.
type RateLimitError struct {
	RetryAfter time.Duration
	Err        error
}

func (e *RateLimitError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("provider: rate limited, retry after %s", e.RetryAfter)
	}
	return "provider: rate limited"
}

func (e *RateLimitError) Unwrap() error { return e.Err }

// ObjectInfo describes a stored object.
type ObjectInfo struct {
	Name    string
	Size    int64
	ModTime time.Time
	// ProviderID is the provider's own file id, where it has one (Google
	// Drive and others where names are not unique).
	ProviderID string
}

// Quota is a provider's storage usage. Total is 0 when Unlimited.
type Quota struct {
	Used      int64
	Total     int64
	Unlimited bool
}

// Free returns the remaining space (a large number if unlimited).
func (q Quota) Free() int64 {
	if q.Unlimited {
		return 1 << 62
	}
	return max(q.Total-q.Used, 0)
}

// ActivityPolicy says whether API calls count as account activity for a
// provider's inactivity rules (documented per provider in docs/providers.md).
type ActivityPolicy string

const (
	ActivityUnknown       ActivityPolicy = "unknown"
	ActivityAPICounts     ActivityPolicy = "api-counts"
	ActivityLoginRequired ActivityPolicy = "login-required"
)

// Capabilities describes a provider's limits and features. Zero means "no
// documented limit".
type Capabilities struct {
	MaxObjectSize    int64
	RangeReads       bool
	ResumableUploads bool
	// RequestsPerSecond and Burst configure the token-bucket limiter, set
	// below the provider's documented limits.
	RequestsPerSecond float64
	Burst             int
	MaxConcurrency    int
	// DailyUploadBytes and DownloadQuotaBytes are rolling transfer caps.
	DailyUploadBytes   int64
	DownloadQuotaBytes int64
	Activity           ActivityPolicy
	// InactivityWindow is the documented inactivity period after which an
	// account or its data may be removed (0 = none documented).
	InactivityWindow time.Duration
}

// Provider is one storage account.
//
// All methods must be safe for concurrent use and idempotent: Put of an
// existing name replaces it atomically, Delete of a missing name succeeds.
type Provider interface {
	// ID is the unique instance id in this pool, e.g. "gdrive-1".
	ID() string
	// Kind is the provider type, e.g. "gdrive".
	Kind() string
	// FailureDomain groups providers that can fail together. Two accounts at
	// the same provider share one domain; real adapters return Kind().
	FailureDomain() string

	// Put stores size bytes from r under name.
	Put(ctx context.Context, name string, r io.Reader, size int64) error
	// Get reads length bytes at offset (length < 0: to the end).
	Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error)
	Delete(ctx context.Context, name string) error
	List(ctx context.Context) iter.Seq2[ObjectInfo, error]
	Stat(ctx context.Context, name string) (ObjectInfo, error)
	Quota(ctx context.Context) (Quota, error)
	// HealthCheck makes a cheap authenticated call (e.g. refresh token, read
	// quota, list the app folder).
	HealthCheck(ctx context.Context) error
	Capabilities() Capabilities
}

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,127}$`)

// ValidateName checks an object name: lowercase letters, digits, '.', '_'
// and '-', at most 128 characters, no path separators. Adapters must call it.
func ValidateName(name string) error {
	if !validName.MatchString(name) || name == "." || name == ".." {
		return fmt.Errorf("%w: %q", ErrInvalidName, name)
	}
	return nil
}

// ReadAll is a convenience wrapper for Get of a whole object.
func ReadAll(ctx context.Context, p Provider, name string) ([]byte, error) {
	rc, err := p.Get(ctx, name, 0, -1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()
	return io.ReadAll(rc)
}
