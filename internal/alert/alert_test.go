package alert

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/store"
)

func newManager(t *testing.T) (*Manager, *Recorder, *time.Time) {
	t.Helper()
	s, err := store.Open(filepath.Join(t.TempDir(), "m.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	now := time.Now()
	s.SetClock(func() time.Time { return now })
	rec := &Recorder{}
	return &Manager{Store: s, Notifiers: []Notifier{rec}, Clock: func() time.Time { return now }}, rec, &now
}

func TestDedupAndRenotify(t *testing.T) {
	m, rec, now := newManager(t)
	ctx := context.Background()
	c := Condition{Key: "auth:g", Severity: Critical, Title: "Reconnect Google Drive", Body: "b", ProviderID: "g", Active: true}
	for range 5 {
		if err := m.Apply(ctx, []Condition{c}); err != nil {
			t.Fatal(err)
		}
	}
	if len(rec.Messages) != 1 {
		t.Fatalf("expected one notification, got %d", len(rec.Messages))
	}
	*now = now.Add(25 * time.Hour)
	_ = m.Apply(ctx, []Condition{c})
	if len(rec.Messages) != 2 {
		t.Fatal("critical alert should be repeated after a day")
	}
	c.Active = false
	_ = m.Apply(ctx, []Condition{c})
	if len(rec.Messages) != 3 || !rec.Messages[2].Resolved {
		t.Fatalf("resolution of a critical alert should notify: %+v", rec.Messages)
	}
	_ = m.Apply(ctx, []Condition{c}) // already resolved: nothing
	if len(rec.Messages) != 3 {
		t.Fatal("resolving twice notified twice")
	}
}

func TestWebhook(t *testing.T) {
	var got Message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
	}))
	defer srv.Close()
	w := Webhook{URL: srv.URL, Client: srv.Client()}
	if err := w.Notify(context.Background(), Message{Title: "t", Severity: Warning}); err != nil {
		t.Fatal(err)
	}
	if got.Title != "t" {
		t.Fatal("payload")
	}
	for _, bad := range []string{"http://example.com/hook", "ftp://x", "notaurl"} {
		if ValidateWebhookURL(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if ValidateWebhookURL("https://hooks.example.com/x") != nil || ValidateWebhookURL("http://127.0.0.1:9/x") != nil {
		t.Fatal("valid URL rejected")
	}
}

// fakeSMTP is a minimal SMTP server without STARTTLS on localhost.
func fakeSMTP(t *testing.T) (string, <-chan string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	out := make(chan string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		r := bufio.NewReader(c)
		write := func(s string) { _, _ = io.WriteString(c, s+"\r\n") }
		write("220 fake")
		var data strings.Builder
		inData := false
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if inData {
				if line == ".\r\n" {
					inData = false
					write("250 ok")
					out <- data.String()
					continue
				}
				data.WriteString(line)
				continue
			}
			switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
			case strings.HasPrefix(cmd, "EHLO"), strings.HasPrefix(cmd, "HELO"):
				write("250 fake")
			case cmd == "DATA":
				inData = true
				write("354 go")
			case cmd == "QUIT":
				write("221 bye")
				return
			default:
				write("250 ok")
			}
		}
	}()
	return ln.Addr().String(), out
}

func TestSMTPLocalhostAndHeaderInjection(t *testing.T) {
	addr, out := fakeSMTP(t)
	host, port, _ := net.SplitHostPort(addr)
	var p int
	_, _ = fmt.Sscan(port, &p)
	s := SMTP{Host: host, Port: p, From: "waha@example.com", To: []string{"me@example.com"}}
	err := s.Notify(context.Background(), Message{Title: "Disk\r\nBcc: evil@example.com", Body: "body", Severity: Critical, At: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	msg := <-out
	if strings.Contains(msg, "\r\nBcc:") || !strings.Contains(msg, "Subject: [Waha Pool] Disk") {
		t.Fatalf("header injection possible:\n%s", msg)
	}
	bad := SMTP{Host: "127.0.0.1", Port: 25, From: "a@b\r\nX: y", To: []string{"c@d"}}
	if bad.Notify(context.Background(), Message{}) == nil {
		t.Fatal("CRLF in address accepted")
	}
}
