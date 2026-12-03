package providertest

import (
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
)

// LiveDir is where live tests keep state such as cached OAuth tokens. It is
// outside the repository: $WAHA_LIVE_DIR, or <user config dir>/waha-pool/live-test.
func LiveDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("WAHA_LIVE_DIR")
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			t.Fatal(err)
		}
		dir = filepath.Join(base, "waha-pool", "live-test")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil { //nolint:gosec // developer-chosen test directory
		t.Fatal(err)
	}
	return dir
}

// RequireEnv returns the values of the named environment variables, or
// skips the test if any is missing. Live tests never run in CI.
func RequireEnv(t *testing.T, names ...string) []string {
	t.Helper()
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = os.Getenv(n)
		if out[i] == "" {
			t.Skipf("live test skipped: %s is not set (see .env.example)", n)
		}
	}
	return out
}

// RandomSuffix returns a short random string for unique test folder names.
func RandomSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// OptionalEnv returns an environment variable's value or "".
func OptionalEnv(name string) string { return os.Getenv(name) }
