// Package svcinstall installs the Waha Pool daemon as a per-user background
// service: a systemd user unit on Linux, a LaunchAgent on macOS, or a
// scheduled task (at logon) on Windows. No administrator rights are needed.
// The reference copies in deploy/ are generated from the same templates.
package svcinstall

import (
	"bytes"
	"context"
	"embed"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"text/template"
	"time"
	"unicode/utf16"
)

//go:embed templates/*
var templates embed.FS

// Label is the macOS LaunchAgent label.
const Label = "io.github.3zzozi.waha"

// TaskName is the Windows scheduled task name.
const TaskName = "Waha Pool"

// Spec describes the service to install.
type Spec struct {
	Binary  string // absolute path to the waha binary
	Label   string
	LogFile string // macOS
	User    string // Windows (DOMAIN\user)
}

// Runner runs a system command (replaceable in tests).
type Runner func(name string, args ...string) error

// Installer installs and removes the service for one OS.
type Installer struct {
	GOOS string
	Home string
	Run  Runner
}

// New returns an installer for the current user and OS.
func New(goos string) (*Installer, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return nil, err
	}
	return &Installer{GOOS: goos, Home: home, Run: func(name string, args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		out, err := exec.CommandContext(ctx, name, args...).CombinedOutput() //nolint:gosec // fixed system tools
		if err != nil {
			return fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
		}
		return nil
	}}, nil
}

func xmlEscape(s string) string {
	var b bytes.Buffer
	_ = xml.EscapeText(&b, []byte(s))
	return b.String()
}

// systemdQuote quotes a path for ExecStart (spaces and quotes are allowed
// inside double quotes; backslashes and quotes are escaped; % is doubled).
func systemdQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`)
	return `"` + r.Replace(s) + `"`
}

// Render returns the service file for goos and where it belongs relative to
// the home directory (Windows files go next to the config).
func Render(goos string, s Spec) (relPath string, content []byte, err error) {
	if s.Label == "" {
		s.Label = Label
	}
	windowsAbs := len(s.Binary) > 2 && s.Binary[1] == ':'
	if !filepath.IsAbs(s.Binary) && !strings.HasPrefix(s.Binary, "/") && !windowsAbs {
		return "", nil, fmt.Errorf("svcinstall: binary path must be absolute: %q", s.Binary)
	}
	var name string
	switch goos {
	case "linux":
		name, relPath = "waha.service", filepath.Join(".config", "systemd", "user", "waha.service")
	case "darwin":
		name, relPath = "waha.plist", filepath.Join("Library", "LaunchAgents", s.Label+".plist")
	case "windows":
		name, relPath = "waha-task.xml", filepath.Join("AppData", "Roaming", "waha-pool", "waha-task.xml")
	default:
		return "", nil, fmt.Errorf("svcinstall: unsupported OS %q; run `waha daemon` from your own service manager", goos)
	}
	t, err := template.New(name).Funcs(template.FuncMap{"xml": xmlEscape, "systemdQuote": systemdQuote}).
		ParseFS(templates, "templates/"+name)
	if err != nil {
		return "", nil, err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, s); err != nil {
		return "", nil, err
	}
	return relPath, buf.Bytes(), nil
}

// Install writes the service file and starts the service.
func (in *Installer) Install(s Spec) (string, error) {
	if in.GOOS == "darwin" && s.LogFile == "" {
		s.LogFile = filepath.Join(in.Home, "Library", "Logs", "waha-pool", "daemon.log")
		if err := os.MkdirAll(filepath.Dir(s.LogFile), 0o700); err != nil {
			return "", err
		}
	}
	if in.GOOS == "windows" && s.User == "" {
		if u, err := user.Current(); err == nil {
			s.User = u.Username
		}
	}
	rel, content, err := Render(in.GOOS, s)
	if err != nil {
		return "", err
	}
	path := filepath.Join(in.Home, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	if in.GOOS == "windows" {
		content = utf16le(bytes.Replace(content, []byte(`encoding="UTF-8"`), []byte(`encoding="UTF-16"`), 1))
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		return "", err
	}
	switch in.GOOS {
	case "linux":
		if err := in.Run("systemctl", "--user", "daemon-reload"); err != nil {
			return path, err
		}
		return path, in.Run("systemctl", "--user", "enable", "--now", "waha.service")
	case "darwin":
		domain := fmt.Sprintf("gui/%d", os.Getuid())
		_ = in.Run("launchctl", "bootout", domain+"/"+labelOr(s.Label))
		return path, in.Run("launchctl", "bootstrap", domain, path)
	case "windows":
		if err := in.Run("schtasks", "/Create", "/TN", TaskName, "/XML", path, "/F"); err != nil {
			return path, err
		}
		return path, in.Run("schtasks", "/Run", "/TN", TaskName)
	}
	return path, errors.New("unsupported OS")
}

// Uninstall stops the service and removes its file.
func (in *Installer) Uninstall() error {
	rel, _, err := Render(in.GOOS, Spec{Binary: "/placeholder"})
	if err != nil {
		return err
	}
	path := filepath.Join(in.Home, rel)
	var errs []error
	switch in.GOOS {
	case "linux":
		errs = append(errs, in.Run("systemctl", "--user", "disable", "--now", "waha.service"))
	case "darwin":
		errs = append(errs, in.Run("launchctl", "bootout", fmt.Sprintf("gui/%d/%s", os.Getuid(), Label)))
	case "windows":
		errs = append(errs, in.Run("schtasks", "/Delete", "/TN", TaskName, "/F"))
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func labelOr(l string) string {
	if l == "" {
		return Label
	}
	return l
}

func utf16le(b []byte) []byte {
	u := utf16.Encode([]rune(string(b)))
	out := make([]byte, 2, 2+2*len(u))
	out[0], out[1] = 0xFF, 0xFE // BOM
	for _, c := range u {
		out = append(out, byte(c&0xff), byte(c>>8)) //nolint:gosec // splitting a uint16 into bytes
	}
	return out
}
