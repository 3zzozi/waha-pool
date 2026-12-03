// Package httpx holds HTTP helpers shared by the provider adapters: a client
// with sane timeouts, error classification into providers' sentinel errors,
// Retry-After parsing and secret redaction for error messages.
package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/version"
)

// UserAgent identifies Waha Pool to providers.
func UserAgent() string {
	return "waha-pool/" + version.Get().Version + " (+https://github.com/3zzozi/waha-pool)"
}

// NewClient returns an HTTP client with connection and header timeouts but
// no overall timeout (uploads can take a while; callers pass contexts).
func NewClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 90 * time.Second
	t.TLSHandshakeTimeout = 15 * time.Second
	t.MaxIdleConnsPerHost = 8
	return &http.Client{Transport: t}
}

// RetryAfter parses a Retry-After header (seconds or HTTP date).
func RetryAfter(h http.Header, now time.Time) time.Duration {
	v := h.Get("Retry-After")
	if v == "" {
		return 0
	}
	if s, err := strconv.Atoi(v); err == nil && s >= 0 {
		return time.Duration(s) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// StatusError maps an HTTP status to a providers sentinel error. msg is the
// provider's message (already redacted).
func StatusError(op string, resp *http.Response, msg string) error {
	detail := fmt.Sprintf("%s: HTTP %d", op, resp.StatusCode)
	if msg != "" {
		detail += ": " + Redact(msg)
	}
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return fmt.Errorf("%w (%s)", providers.ErrNotFound, detail)
	case resp.StatusCode == http.StatusUnauthorized:
		return fmt.Errorf("%w (%s)", providers.ErrUnauthorized, detail)
	case resp.StatusCode == http.StatusTooManyRequests:
		return &providers.RateLimitError{RetryAfter: RetryAfter(resp.Header, time.Now()), Err: errors.New(detail)}
	case resp.StatusCode == http.StatusInsufficientStorage, resp.StatusCode == http.StatusRequestEntityTooLarge:
		return fmt.Errorf("%w (%s)", providers.ErrQuotaExceeded, detail)
	case resp.StatusCode == http.StatusRequestTimeout, resp.StatusCode >= 500:
		return fmt.Errorf("%w (%s)", providers.ErrUnavailable, detail)
	}
	return errors.New(detail)
}

// TransportError wraps a failed round trip (network trouble) as
// ErrUnavailable so it is retried and counted against provider health; a
// canceled context stays a context error.
func TransportError(op string, err error) error {
	if errors.Is(err, context.Canceled) {
		return err
	}
	var ne net.Error
	if errors.As(err, &ne) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %s: %s", providers.ErrUnavailable, op, Redact(err.Error()))
	}
	return fmt.Errorf("%s: %s: %w", op, Redact(err.Error()), err)
}

// ReadSmall reads at most limit bytes of a (JSON or error) response body.
func ReadSmall(r io.Reader, limit int64) []byte {
	b, _ := io.ReadAll(io.LimitReader(r, limit))
	return b
}

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(bearer|token|basic)[ =:]+[A-Za-z0-9._~+/=-]{8,}`),
	regexp.MustCompile(`(?i)(access_token|refresh_token|client_secret|password|authorization|applicationKey)("?\s*[:=]\s*"?)[^"&\s,}]+`),
	regexp.MustCompile(`ya29\.[A-Za-z0-9._-]+`),
	regexp.MustCompile(`1//0[A-Za-z0-9_-]{20,}`),
}

// Redact removes things that look like credentials from a message.
func Redact(s string) string {
	for i, re := range secretPatterns {
		if i == 1 {
			s = re.ReplaceAllString(s, "${1}${2}[redacted]")
			continue
		}
		s = re.ReplaceAllString(s, "[redacted]")
	}
	return s
}

// ReadExact reads exactly size bytes from r into memory, failing if r has
// more or fewer. Shards are at most a few MiB, so buffering is fine and
// lets uploads be retried and checksummed.
func ReadExact(r io.Reader, size int64) ([]byte, error) {
	if size < 0 {
		return nil, errors.New("negative size")
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) != size {
		return nil, fmt.Errorf("got %d bytes, declared %d", len(data), size)
	}
	return data, nil
}

// RangeHeader returns a Range header value for offset/length (length < 0
// means to the end), or "" for the whole object.
func RangeHeader(offset, length int64) string {
	switch {
	case offset == 0 && length < 0:
		return ""
	case length < 0:
		return fmt.Sprintf("bytes=%d-", offset)
	case length == 0:
		return "" // caller handles empty reads
	default:
		return fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
	}
}

// RangeBody adapts a download response to the requested range: if the
// server ignored the Range header and sent the whole object (200), the
// prefix is skipped and the length enforced locally.
func RangeBody(resp *http.Response, offset, length int64) io.ReadCloser {
	if resp.StatusCode == http.StatusPartialContent || (offset == 0 && length < 0) {
		return resp.Body
	}
	if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
		_ = resp.Body.Close()
		return io.NopCloser(errReader{err})
	}
	if length < 0 {
		return resp.Body
	}
	return readCloser{io.LimitReader(resp.Body, length), resp.Body}
}

type readCloser struct {
	io.Reader
	io.Closer
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

// NoRedirect returns a copy of c that does not follow redirects, so a
// pre-authenticated download URL can be fetched without sending the
// provider's bearer token to another host.
func NoRedirect(c *http.Client) *http.Client {
	cp := *c
	cp.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &cp
}
