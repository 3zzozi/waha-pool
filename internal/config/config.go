// Package config holds Waha Pool's settings file and local paths. The
// config contains no secrets: credentials live in the OS keyring (or the
// encrypted fallback file), referenced by provider id.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"go.yaml.in/yaml/v3"
)

// Paths are the local files Waha Pool uses. They are outside any repository.
type Paths struct {
	Dir     string // config directory (0700)
	Config  string // config.yaml
	DB      string // metadata database
	Secrets string // encrypted credentials fallback
	Runtime string // daemon.json: address and token of the running daemon (0600)
	Cache   string // temporary files
	LogDir  string
}

// DefaultPaths uses $WAHA_HOME if set, otherwise the OS config dir
// (macOS: ~/Library/Application Support/waha-pool).
func DefaultPaths() (Paths, error) {
	dir := os.Getenv("WAHA_HOME")
	cache := ""
	if dir == "" {
		base, err := os.UserConfigDir()
		if err != nil {
			return Paths{}, err
		}
		dir = filepath.Join(base, "waha-pool")
		if c, err := os.UserCacheDir(); err == nil {
			cache = filepath.Join(c, "waha-pool")
		}
	}
	if cache == "" {
		cache = filepath.Join(dir, "cache")
	}
	return PathsIn(dir, cache), nil
}

// PathsIn returns the paths for a config dir and a cache dir.
func PathsIn(dir, cache string) Paths {
	return Paths{
		Dir: dir, Config: filepath.Join(dir, "config.yaml"), DB: filepath.Join(dir, "meta.db"),
		Secrets: filepath.Join(dir, "secrets.enc"), Runtime: filepath.Join(dir, "daemon.json"),
		Cache: cache, LogDir: filepath.Join(dir, "logs"),
	}
}

// Provider is one connected account. Settings hold non-secret values only.
type Provider struct {
	ID       string            `yaml:"id" json:"id"`
	Type     string            `yaml:"type" json:"type"`
	Settings map[string]string `yaml:"settings,omitempty" json:"settings,omitempty"`
}

// Ack records the user's typed acknowledgment of a risk.
type Ack struct {
	Kind           string    `yaml:"kind"` // "multi-account" or "filen-terms"
	Provider       string    `yaml:"provider"`
	AcknowledgedAt time.Time `yaml:"acknowledged_at"`
	Statement      string    `yaml:"statement"`
}

// SMTP settings (the password is in the keyring).
type SMTP struct {
	Enabled  bool     `yaml:"enabled"`
	Host     string   `yaml:"host,omitempty"`
	Port     int      `yaml:"port,omitempty"`
	Username string   `yaml:"username,omitempty"`
	From     string   `yaml:"from,omitempty"`
	To       []string `yaml:"to,omitempty"`
}

// Config is config.yaml.
type Config struct {
	Version int    `yaml:"version"`
	PoolID  string `yaml:"pool_id,omitempty"`
	Pool    struct {
		Profile     string `yaml:"profile"`
		Compression struct {
			Level int    `yaml:"level"`
			Mode  string `yaml:"mode"`
		} `yaml:"compression"`
	} `yaml:"pool"`
	Providers []Provider `yaml:"providers"`
	Schedule  struct {
		LightCheckHours    int     `yaml:"light_check_hours"`
		ScrubDays          int     `yaml:"scrub_days"`
		ScrubSamplePercent float64 `yaml:"scrub_sample_percent"`
		ScrubMinShards     int     `yaml:"scrub_min_shards"`
	} `yaml:"schedule"`
	Alerts struct {
		Desktop    bool   `yaml:"desktop"`
		WebhookURL string `yaml:"webhook_url,omitempty"`
		SMTP       SMTP   `yaml:"smtp"`
	} `yaml:"alerts"`
	UI struct {
		Listen      string `yaml:"listen"`
		OpenBrowser bool   `yaml:"open_browser"`
		Language    string `yaml:"language"`
	} `yaml:"ui"`
	Acks []Ack `yaml:"acknowledgments,omitempty"`
}

// Default returns a config with sensible defaults.
func Default() *Config {
	c := &Config{Version: 1}
	c.Pool.Profile = "balanced"
	c.Pool.Compression.Level = 3
	c.Pool.Compression.Mode = "adaptive"
	c.Schedule.LightCheckHours = 24
	c.Schedule.ScrubDays = 30
	c.Schedule.ScrubSamplePercent = 2
	c.Schedule.ScrubMinShards = 20
	c.Alerts.Desktop = true
	c.UI.Listen = "127.0.0.1:8737"
	c.UI.OpenBrowser = true
	c.UI.Language = "en"
	return c
}

// ErrNotFound means no config file exists yet.
var ErrNotFound = errors.New("no Waha Pool configuration yet; run `waha init`")

// Load reads a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // our own config path
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	c := Default()
	if err := yaml.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("config %s: %w", path, err)
	}
	return c, c.Validate()
}

// Save writes the config atomically with mode 0600.
func (c *Config) Save(path string) error {
	if err := c.Validate(); err != nil {
		return err
	}
	b, err := yaml.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	header := []byte("# Waha Pool configuration. No secrets are stored here (they are in your OS keyring).\n")
	if err := os.WriteFile(tmp, append(header, b...), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var idRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Validate checks the config.
func (c *Config) Validate() error {
	seen := map[string]bool{}
	for _, p := range c.Providers {
		if !idRe.MatchString(p.ID) {
			return fmt.Errorf("config: invalid provider id %q", p.ID)
		}
		if seen[p.ID] {
			return fmt.Errorf("config: duplicate provider id %q", p.ID)
		}
		seen[p.ID] = true
	}
	switch c.Pool.Profile {
	case "max-capacity", "balanced", "safe":
	default:
		return fmt.Errorf("config: unknown profile %q", c.Pool.Profile)
	}
	switch c.UI.Language {
	case "en", "ar":
	default:
		return fmt.Errorf("config: unsupported language %q (en or ar)", c.UI.Language)
	}
	return nil
}

// Provider returns a provider entry by id.
func (c *Config) Provider(id string) (*Provider, bool) {
	for i := range c.Providers {
		if c.Providers[i].ID == id {
			return &c.Providers[i], true
		}
	}
	return nil, false
}

// NextID returns a free id like "gdrive-1".
func (c *Config) NextID(kind string) string {
	for i := 1; ; i++ {
		id := fmt.Sprintf("%s-%d", kind, i)
		if _, ok := c.Provider(id); !ok {
			return id
		}
	}
}

// CountType returns how many providers of a type are configured.
func (c *Config) CountType(kind string) int {
	n := 0
	for _, p := range c.Providers {
		if p.Type == kind {
			n++
		}
	}
	return n
}
