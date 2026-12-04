package redact

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// Every value here is a made-up example in the shape of a real secret.
func TestString(t *testing.T) {
	cases := map[string]string{
		`{"access_token": "exampleAccessValue123", "expires_in": 3600}`: "exampleAccessValue123",
		"refresh_token=example-refresh-0123456789&grant_type=x":         "example-refresh-0123456789",
		"Authorization: Bearer exampleBearerValue0123456789":            "exampleBearerValue0123456789",
		"GET /cb?state=abc&code=4/0Aexample-auth-code-0123":             "4/0Aexample-auth-code-0123",
		"token ya29.example-google-access-token":                        "ya29.example",
		"key 1//0example-google-refresh-token-0123456789":               "1//0example",
		"b2 key K001exampleexampleexampleexampl rejected":               "K001exampleexampleexampleexampl",
		"recovered with WAHA-RK1-ABCD-EFGH-IJKL":                        "ABCD-EFGH",
		`password="example-pass-123"`:                                   "example-pass-123",
	}
	for in, secret := range cases {
		out := String(in)
		if strings.Contains(out, secret) || !strings.Contains(out, "[redacted]") {
			t.Errorf("String(%q) = %q", in, out)
		}
	}
	// Ordinary messages pass through unchanged.
	for _, s := range []string{
		"gdrive-1: not authorized (token expired or revoked); reconnect it",
		"provider b2-1 is degraded after 2 failures",
		"quota: 9.1 GiB of 10 GiB used",
	} {
		if got := String(s); got != s {
			t.Errorf("changed an ordinary message: %q -> %q", s, got)
		}
	}
}

func TestHandler(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(Handler(slog.NewTextHandler(&buf, nil))).With("ctx", "refresh_token=exampleRefresh0123")
	err := fmt.Errorf("upload: %w", errors.New(`client_secret: "exampleClientSecret"`))
	log.Warn("failed with password=examplePassword1", "err", err, "url", "https://x/cb?code=exampleCode0123",
		slog.Group("g", "auth", "Bearer exampleBearer0123456789"))
	out := buf.String()
	for _, s := range []string{"exampleRefresh0123", "exampleClientSecret", "examplePassword1", "exampleCode0123", "exampleBearer0123456789"} {
		if strings.Contains(out, s) {
			t.Errorf("log leaked %q: %s", s, out)
		}
	}
}
