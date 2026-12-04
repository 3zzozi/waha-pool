// Package redact removes things that look like credentials from text before
// it reaches a log, the database, an alert or the dashboard. It is a safety
// net: code should never put secrets into errors in the first place.
package redact

import (
	"context"
	"log/slog"
	"regexp"
)

var patterns = []struct {
	re   *regexp.Regexp
	repl string
}{
	// Authorization header values.
	{regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]{8,}`), "${1} [redacted]"},
	{regexp.MustCompile(`(?i)\btoken[ =:]+[A-Za-z0-9._~+/=-]{16,}`), "token [redacted]"},
	// key=value (after the header forms above) and "key": "value" forms of well-known secret fields.
	{regexp.MustCompile(`(?i)(access_token|refresh_token|id_token|client_secret|password|passwd|authorization|applicationKey|api_key|apikey|secret|code)("?\s*[:=]\s*"?)[^"&\s,}]+`), "${1}${2}[redacted]"},
	// Google access and refresh tokens.
	{regexp.MustCompile(`ya29\.[A-Za-z0-9._-]+`), "[redacted]"},
	{regexp.MustCompile(`1//0[A-Za-z0-9_-]{20,}`), "[redacted]"},
	// Backblaze application keys (K + 30 base64 characters).
	{regexp.MustCompile(`\bK[0-9A-Za-z+/]{30}\b`), "[redacted]"},
	// Waha Pool recovery keys.
	{regexp.MustCompile(`(?i)WAHA-RK1-[A-Z0-9-]+`), "WAHA-RK1-[redacted]"},
}

// String returns s with credential-like substrings replaced.
func String(s string) string {
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.repl)
	}
	return s
}

// Error returns err's message, redacted ("" for nil).
func Error(err error) string {
	if err == nil {
		return ""
	}
	return String(err.Error())
}

// Handler wraps a slog.Handler so that the message and every string or
// error attribute are redacted.
func Handler(h slog.Handler) slog.Handler { return handler{h} }

type handler struct{ next slog.Handler }

func (h handler) Enabled(ctx context.Context, l slog.Level) bool { return h.next.Enabled(ctx, l) }

func (h handler) Handle(ctx context.Context, r slog.Record) error {
	out := slog.NewRecord(r.Time, r.Level, String(r.Message), r.PC)
	r.Attrs(func(a slog.Attr) bool {
		out.AddAttrs(attr(a))
		return true
	})
	return h.next.Handle(ctx, out)
}

func (h handler) WithAttrs(as []slog.Attr) slog.Handler {
	clean := make([]slog.Attr, len(as))
	for i, a := range as {
		clean[i] = attr(a)
	}
	return handler{h.next.WithAttrs(clean)}
}

func (h handler) WithGroup(name string) slog.Handler { return handler{h.next.WithGroup(name)} }

func attr(a slog.Attr) slog.Attr {
	v := a.Value.Resolve()
	switch v.Kind() {
	case slog.KindString:
		return slog.String(a.Key, String(v.String()))
	case slog.KindGroup:
		g := v.Group()
		clean := make([]any, len(g))
		for i, x := range g {
			clean[i] = attr(x)
		}
		return slog.Group(a.Key, clean...)
	case slog.KindAny:
		if err, ok := v.Any().(error); ok {
			return slog.String(a.Key, Error(err))
		}
		if s, ok := v.Any().(interface{ String() string }); ok {
			return slog.String(a.Key, String(s.String()))
		}
	}
	return slog.Attr{Key: a.Key, Value: v}
}
