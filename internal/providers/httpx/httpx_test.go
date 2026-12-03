package httpx

import (
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
)

func TestRedact(t *testing.T) {
	for _, s := range []string{
		"Authorization: Bearer ya29.a0AfH6SMBxxxxxxxxxxxxxxx",
		`{"refresh_token":"1//0abcdefghijklmnopqrstuvwxyz"}`,
		"Token token=example0123456789abcdef",
		"client_secret=GOCSPX-abcdefghijk",
		`password: "hunter2hunter2"`,
	} {
		r := Redact(s)
		for _, secret := range []string{"ya29.a0", "1//0abc", "example0123456789abcdef", "GOCSPX-abc", "hunter2"} {
			if strings.Contains(r, secret) {
				t.Errorf("Redact(%q) = %q still contains %q", s, r, secret)
			}
		}
	}
	if Redact("file not found: 0123abcd") != "file not found: 0123abcd" {
		t.Error("ordinary messages must be unchanged")
	}
}

func TestStatusError(t *testing.T) {
	resp := func(code int, h http.Header) *http.Response { return &http.Response{StatusCode: code, Header: h} }
	cases := []struct {
		code int
		want error
	}{
		{404, providers.ErrNotFound}, {401, providers.ErrUnauthorized}, {503, providers.ErrUnavailable},
		{500, providers.ErrUnavailable}, {408, providers.ErrUnavailable}, {507, providers.ErrQuotaExceeded},
	}
	for _, c := range cases {
		if err := StatusError("op", resp(c.code, http.Header{}), ""); !errors.Is(err, c.want) {
			t.Errorf("%d: %v", c.code, err)
		}
	}
	err := StatusError("op", resp(429, http.Header{"Retry-After": {"12"}}), "")
	var rl *providers.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 12*time.Second {
		t.Fatalf("429: %v", err)
	}
}

func TestRetryAfterDate(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	h := http.Header{"Retry-After": {now.Add(30 * time.Second).Format(http.TimeFormat)}}
	if d := RetryAfter(h, now); d != 30*time.Second {
		t.Fatal(d)
	}
}

func TestRangeHeader(t *testing.T) {
	for _, c := range []struct {
		off, n int64
		want   string
	}{{0, -1, ""}, {5, -1, "bytes=5-"}, {5, 3, "bytes=5-7"}} {
		if got := RangeHeader(c.off, c.n); got != c.want {
			t.Errorf("%d+%d: %q", c.off, c.n, got)
		}
	}
}
