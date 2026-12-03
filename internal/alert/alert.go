// Package alert delivers notifications (desktop, webhook, SMTP) and keeps
// alerts deduplicated in the metadata store, so a lasting problem notifies
// once and then reminds at a sensible interval instead of spamming.
package alert

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/3zzozi/waha-pool/internal/store"
)

// Severity levels.
const (
	Info     = "info"
	Warning  = "warning"
	Critical = "critical"
)

// Condition is something a rule found (Active) or found fixed (!Active).
type Condition struct {
	Key        string
	Severity   string
	Title      string
	Body       string
	ProviderID string
	Active     bool
}

// Message is what notifiers deliver.
type Message struct {
	Key        string    `json:"key"`
	Severity   string    `json:"severity"`
	Title      string    `json:"title"`
	Body       string    `json:"body"`
	ProviderID string    `json:"provider,omitempty"`
	Resolved   bool      `json:"resolved"`
	At         time.Time `json:"at"`
}

// Notifier delivers a message.
type Notifier interface {
	Name() string
	Notify(ctx context.Context, m Message) error
}

// Manager applies conditions to the store and notifies.
type Manager struct {
	Store     *store.Store
	Notifiers []Notifier
	Clock     func() time.Time
	// Renotify is how often an unresolved alert is repeated per severity.
	Renotify map[string]time.Duration
}

// DefaultRenotify: critical daily, warning every 3 days, info weekly.
func DefaultRenotify() map[string]time.Duration {
	return map[string]time.Duration{Critical: 24 * time.Hour, Warning: 72 * time.Hour, Info: 7 * 24 * time.Hour}
}

// Apply records conditions and sends notifications as needed. Conditions
// for keys not mentioned are left as they are.
func (m *Manager) Apply(ctx context.Context, conds []Condition) error {
	now := time.Now
	if m.Clock != nil {
		now = m.Clock
	}
	renotify := m.Renotify
	if renotify == nil {
		renotify = DefaultRenotify()
	}
	var errs []error
	for _, c := range conds {
		if !c.Active {
			was, err := m.resolve(c.Key)
			if err != nil {
				errs = append(errs, err)
				continue
			}
			if was.Severity == Critical {
				errs = append(errs, m.send(ctx, Message{Key: c.Key, Severity: Info, Title: "Resolved: " + was.Title,
					Body: "This problem is no longer present.", ProviderID: was.ProviderID, Resolved: true, At: now()}))
			}
			continue
		}
		a, err := m.Store.RaiseAlert(store.Alert{Key: c.Key, Severity: c.Severity, Title: c.Title, Message: c.Body, ProviderID: c.ProviderID})
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !a.NotifiedAt.IsZero() && now().Sub(a.NotifiedAt) < renotify[c.Severity] {
			continue
		}
		if err := m.send(ctx, Message{Key: c.Key, Severity: c.Severity, Title: c.Title, Body: c.Body, ProviderID: c.ProviderID, At: now()}); err != nil {
			errs = append(errs, err)
			continue
		}
		errs = append(errs, m.Store.MarkNotified(c.Key))
	}
	return errors.Join(errs...)
}

func (m *Manager) resolve(key string) (store.Alert, error) {
	active, err := m.Store.Alerts(true, 1000)
	if err != nil {
		return store.Alert{}, err
	}
	for _, a := range active {
		if a.Key == key {
			_, err := m.Store.ResolveAlert(key)
			return a, err
		}
	}
	return store.Alert{}, nil
}

func (m *Manager) send(ctx context.Context, msg Message) error {
	var errs []error
	for _, n := range m.Notifiers {
		if err := n.Notify(ctx, msg); err != nil {
			errs = append(errs, fmt.Errorf("%s notification failed: %w", n.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// clean removes control characters and caps length (defense in depth for
// anything that reaches a desktop notification or e-mail header).
func clean(s string, n int) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' {
			return ' '
		}
		return r
	}, s)
	if len(s) > n {
		s = s[:n]
	}
	return s
}

// Desktop shows an OS notification. Text is passed through environment
// variables, never interpolated into a script.
type Desktop struct{}

func (Desktop) Name() string { return "desktop" }

func (Desktop) Notify(ctx context.Context, m Message) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	title := clean("Waha Pool: "+m.Title, 120)
	body := clean(m.Body, 400)
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.CommandContext(ctx, "osascript", "-e",
			`display notification (system attribute "WAHA_BODY") with title (system attribute "WAHA_TITLE")`)
	case "windows":
		cmd = exec.CommandContext(ctx, "powershell", "-NoProfile", "-NonInteractive", "-Command",
			`Add-Type -AssemblyName System.Windows.Forms; $n = New-Object System.Windows.Forms.NotifyIcon; `+
				`$n.Icon = [System.Drawing.SystemIcons]::Information; $n.Visible = $true; `+
				`$n.ShowBalloonTip(10000, $env:WAHA_TITLE, $env:WAHA_BODY, 'Info'); Start-Sleep -Seconds 10; $n.Dispose()`)
	default:
		cmd = exec.CommandContext(ctx, "notify-send", "--app-name=Waha Pool", title, body) //nolint:gosec // notify-send with title/body as plain arguments, no shell
	}
	cmd.Env = append(os.Environ(), "WAHA_TITLE="+title, "WAHA_BODY="+body) //nolint:gosec // fixed programs; text passed via env
	return cmd.Run()
}

// Webhook POSTs the message as JSON. Only https URLs (or http to a loopback
// address) are accepted.
type Webhook struct {
	URL    string
	Client *http.Client
}

// ValidateWebhookURL checks a webhook URL.
func ValidateWebhookURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return errors.New("invalid webhook URL")
	}
	if u.Scheme == "https" {
		return nil
	}
	if u.Scheme == "http" {
		if ip := net.ParseIP(u.Hostname()); (ip != nil && ip.IsLoopback()) || u.Hostname() == "localhost" {
			return nil
		}
	}
	return errors.New("webhook URL must use https (http is allowed only for localhost)")
}

func (Webhook) Name() string { return "webhook" }

func (w Webhook) Notify(ctx context.Context, m Message) error {
	if err := ValidateWebhookURL(w.URL); err != nil {
		return err
	}
	c := w.Client
	if c == nil {
		c = &http.Client{Timeout: 15 * time.Second}
	}
	body, _ := json.Marshal(m)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "waha-pool-alerts")
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
	}
	return nil
}

// SMTP sends e-mail. Port 465 uses implicit TLS; other ports require
// STARTTLS. Plaintext is only allowed to localhost.
type SMTP struct {
	Host     string
	Port     int
	Username string
	Password string // from the keyring
	From     string
	To       []string
	// TLSConfig overrides certificate checks (tests only).
	TLSConfig *tls.Config
}

func (SMTP) Name() string { return "email" }

func (s SMTP) Notify(ctx context.Context, m Message) error {
	if s.Host == "" || s.From == "" || len(s.To) == 0 {
		return errors.New("smtp: host, from and to are required")
	}
	for _, a := range append([]string{s.From}, s.To...) {
		if strings.ContainsAny(a, "\r\n") {
			return errors.New("smtp: invalid address")
		}
	}
	addr := net.JoinHostPort(s.Host, fmt.Sprint(s.Port))
	tlsCfg := s.TLSConfig
	if tlsCfg == nil {
		tlsCfg = &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12}
	}
	dialer := &net.Dialer{Timeout: 15 * time.Second}
	var conn net.Conn
	var err error
	if s.Port == 465 {
		conn, err = (&tls.Dialer{NetDialer: dialer, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = dialer.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		_ = conn.Close()
		return err
	}
	defer func() { _ = c.Close() }()
	if s.Port != 465 {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsCfg); err != nil {
				return err
			}
		} else if s.Host != "localhost" && s.Host != "127.0.0.1" {
			return errors.New("smtp: server does not offer STARTTLS; refusing to send the password in plaintext")
		}
	}
	if s.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", s.Username, s.Password, s.Host)); err != nil {
			return err
		}
	}
	if err := c.Mail(s.From); err != nil {
		return err
	}
	for _, to := range s.To {
		if err := c.Rcpt(to); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	subject := clean("[Waha Pool] "+m.Title, 150)
	subject = strings.ReplaceAll(subject, "\n", " ")
	msg := "From: " + s.From + "\r\nTo: " + strings.Join(s.To, ", ") + "\r\nSubject: " + subject +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=UTF-8\r\n\r\n" +
		strings.ReplaceAll(clean(m.Body, 4000), "\n", "\r\n") + "\r\n\r\n-- \r\nWaha Pool (" + m.Severity + ", " + m.At.Format(time.RFC1123) + ")\r\n"
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// Recorder collects messages (tests and the dashboard's "last notifications").
type Recorder struct{ Messages []Message }

func (*Recorder) Name() string { return "recorder" }

func (r *Recorder) Notify(_ context.Context, m Message) error {
	r.Messages = append(r.Messages, m)
	return nil
}
