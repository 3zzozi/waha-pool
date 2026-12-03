package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"golang.org/x/term"
)

// Terminal output helpers. Color is only an enhancement: every status also
// has a symbol and words, NO_COLOR is respected, and pipes get plain text.

var useColor = os.Getenv("NO_COLOR") == "" && isTerminal(os.Stdout)

func isTerminal(f *os.File) bool { return term.IsTerminal(int(f.Fd())) } //nolint:gosec // fd fits in int

func paint(code, s string) string {
	if !useColor {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func green(s string) string  { return paint("32", s) }
func yellow(s string) string { return paint("33", s) }
func red(s string) string    { return paint("31", s) }
func bold(s string) string   { return paint("1", s) }
func dim(s string) string    { return paint("2", s) }

func okMark(ok bool) string {
	if ok {
		return green("✓")
	}
	return red("✗")
}

func severityMark(sev string) string {
	switch sev {
	case "critical":
		return red("✗ CRITICAL")
	case "warning":
		return yellow("! WARNING")
	}
	return "i INFO"
}

func printJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func ago(t time.Time) string {
	if t.IsZero() {
		return "never"
	}
	d := time.Since(t).Round(time.Minute)
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%d min ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d h ago", int(d.Hours()))
	}
	return fmt.Sprintf("%d days ago", int(d.Hours()/24))
}

var stdin = bufio.NewReader(os.Stdin)

func prompt(label string) (string, error) {
	fmt.Print(label)
	line, err := stdin.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// promptSecret reads without echo when possible.
func promptSecret(label string) (string, error) {
	if !isTerminal(os.Stdin) {
		return prompt(label)
	}
	fmt.Print(label)
	b, err := term.ReadPassword(int(os.Stdin.Fd())) //nolint:gosec // fd fits in int
	fmt.Println()
	return strings.TrimSpace(string(b)), err
}

func confirm(label string, def bool) bool {
	hint := " [y/N] "
	if def {
		hint = " [Y/n] "
	}
	ans, err := prompt(label + hint)
	if err != nil || ans == "" {
		return def
	}
	return strings.HasPrefix(strings.ToLower(ans), "y")
}
