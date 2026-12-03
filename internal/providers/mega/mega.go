// Package mega stores shards in a MEGA account by driving MEGA's official
// MEGAcmd tool (https://github.com/meganz/MEGAcmd, BSD license), which the
// user installs separately. MEGA has no public REST API and its official C++
// SDK would break Waha Pool's static, pure-Go binary.
//
// Waha Pool never handles the MEGA password: the user logs in once with
// MEGAcmd ("mega-login"), and Waha Pool stores only the session ID that
// "mega-session" prints, to resume the session later.
//
// MEGAcmd's documentation does not specify every output format (notably
// `df` and `ls -l` rows), so parsing here is deliberately tolerant and marked
// "verify with a live test" in docs/providers.md.
package mega

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
)

// Runner executes a MEGAcmd command ("put", "ls", ...) and returns its
// combined output.
type Runner interface {
	Run(ctx context.Context, command string, args ...string) ([]byte, error)
}

// ExecRunner runs the mega-* scripts from a MEGAcmd installation.
type ExecRunner struct{ Dir string }

// Run executes mega-<command>. Arguments are passed directly, never through
// a shell.
func (r ExecRunner) Run(ctx context.Context, command string, args ...string) ([]byte, error) {
	name := "mega-" + command
	if runtime.GOOS == "windows" {
		name += ".bat"
	}
	cmd := exec.CommandContext(ctx, filepath.Join(r.Dir, name), args...) //nolint:gosec // fixed command names
	out, err := cmd.CombinedOutput()
	return out, err
}

// FindMEGAcmd locates the MEGAcmd scripts: $PATH first, then the standard
// install locations.
func FindMEGAcmd() (string, error) {
	probe := "mega-whoami"
	if runtime.GOOS == "windows" {
		probe += ".bat"
	}
	if p, err := exec.LookPath(probe); err == nil {
		return filepath.Dir(p), nil
	}
	var candidates []string
	switch runtime.GOOS {
	case "darwin":
		candidates = []string{"/Applications/MEGAcmd.app/Contents/MacOS"}
	case "windows":
		candidates = []string{filepath.Join(os.Getenv("LOCALAPPDATA"), "MEGAcmd")}
	default:
		candidates = []string{"/usr/bin", "/usr/local/bin"}
	}
	for _, d := range candidates {
		if _, err := os.Stat(filepath.Join(d, probe)); err == nil { //nolint:gosec // fixed install locations
			return d, nil
		}
	}
	return "", errors.New("MEGAcmd is not installed: get it from https://mega.io/cmd (or https://github.com/meganz/MEGAcmd), then run `mega-login` once")
}

// CurrentSession returns the session ID of the account the user logged into
// with MEGAcmd, to be stored in the keyring.
func CurrentSession(ctx context.Context, r Runner) (string, error) {
	out, err := r.Run(ctx, "session")
	if err != nil {
		return "", classify("session", out, err)
	}
	s := strings.TrimSpace(string(out))
	// Accept either the bare ID or a line ending in the ID.
	if i := strings.LastIndexAny(s, " :\n"); i >= 0 {
		s = strings.TrimSpace(s[i+1:])
	}
	if s == "" || strings.ContainsAny(s, " \t") {
		return "", fmt.Errorf("%w: not logged in to MEGAcmd; run `mega-login your@email` first", providers.ErrUnauthorized)
	}
	return s, nil
}

// Config configures the adapter.
type Config struct {
	ID      string
	Email   string // the account the session must belong to
	Session string // from CurrentSession (secret)
	Folder  string // default "/waha-pool"
	Runner  Runner
	// TempDir holds files briefly during transfers (default: the user cache
	// dir). It must not be inside the repository.
	TempDir string
	// Capacity is used if MEGAcmd's storage figures can't be parsed.
	Capacity int64
}

// Provider is a MEGA adapter.
type Provider struct {
	cfg Config

	mu    sync.Mutex
	ready bool
}

var _ providers.Provider = (*Provider)(nil)

// New returns an adapter.
func New(cfg Config) (*Provider, error) {
	if cfg.ID == "" || cfg.Runner == nil || cfg.Session == "" || cfg.Email == "" {
		return nil, errors.New("mega: ID, MEGAcmd runner, account email and session are required")
	}
	if cfg.Folder == "" {
		cfg.Folder = "/waha-pool"
	}
	if cfg.TempDir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		cfg.TempDir = filepath.Join(base, "waha-pool", "mega-tmp")
	}
	return &Provider{cfg: cfg}, nil
}

func (p *Provider) ID() string            { return p.cfg.ID }
func (p *Provider) Kind() string          { return "mega" }
func (p *Provider) FailureDomain() string { return "mega" }

// Capabilities: MEGAcmd serializes work in one background server, and free
// accounts have a download "transfer quota", so concurrency is 1.
func (p *Provider) Capabilities() providers.Capabilities {
	return providers.Capabilities{
		RangeReads:        false,
		RequestsPerSecond: 2,
		Burst:             2,
		MaxConcurrency:    1,
		Activity:          providers.ActivityUnknown,
	}
}

func classify(op string, out []byte, err error) error {
	msg := strings.TrimSpace(string(out))
	low := strings.ToLower(msg)
	var ee *exec.Error
	switch {
	case errors.As(err, &ee):
		return fmt.Errorf("%w: MEGAcmd not runnable (%w); is it installed?", providers.ErrUnavailable, ee.Err)
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return err
	case strings.Contains(low, "transfer quota") || strings.Contains(low, "bandwidth"):
		return &providers.RateLimitError{RetryAfter: time.Hour, Err: fmt.Errorf("mega %s: %s", op, msg)}
	case strings.Contains(low, "couldn't find") || strings.Contains(low, "not found") || strings.Contains(low, "no such"):
		return fmt.Errorf("%w: mega %s: %s", providers.ErrNotFound, op, msg)
	case strings.Contains(low, "not logged in") || strings.Contains(low, "login required") || strings.Contains(low, "session"):
		return fmt.Errorf("%w: mega %s: %s", providers.ErrUnauthorized, op, msg)
	case strings.Contains(low, "storage quota") || strings.Contains(low, "over quota") || strings.Contains(low, "overquota"):
		return fmt.Errorf("%w: mega %s: %s", providers.ErrQuotaExceeded, op, msg)
	}
	return fmt.Errorf("%w: mega %s failed: %s", providers.ErrUnavailable, op, msg)
}

func (p *Provider) run(ctx context.Context, op string, args ...string) ([]byte, error) {
	out, err := p.cfg.Runner.Run(ctx, op, args...)
	if err != nil {
		return out, classify(op, out, err)
	}
	return out, nil
}

// setup makes sure MEGAcmd is logged into the expected account and the
// folder exists.
func (p *Provider) setup(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.ready {
		return nil
	}
	out, err := p.cfg.Runner.Run(ctx, "whoami")
	if err != nil || !bytes.Contains(bytes.ToLower(out), []byte(strings.ToLower(p.cfg.Email))) {
		if lerr := p.loginSession(ctx); lerr != nil {
			return lerr
		}
		out, err = p.cfg.Runner.Run(ctx, "whoami")
		if err != nil {
			return classify("whoami", out, err)
		}
		if !bytes.Contains(bytes.ToLower(out), []byte(strings.ToLower(p.cfg.Email))) {
			return fmt.Errorf("%w: MEGAcmd is logged into a different MEGA account than %s", providers.ErrUnauthorized, p.cfg.Email)
		}
	}
	if out, err := p.cfg.Runner.Run(ctx, "mkdir", "-p", p.cfg.Folder); err != nil && !strings.Contains(strings.ToLower(string(out)), "exist") {
		return classify("mkdir", out, err)
	}
	p.ready = true
	return nil
}

func (p *Provider) loginSession(ctx context.Context) error {
	out, err := p.cfg.Runner.Run(ctx, "login", p.cfg.Session)
	if err != nil && !strings.Contains(strings.ToLower(string(out)), "already logged in") {
		return fmt.Errorf("%w: resuming the MEGA session failed; log in again with mega-login and reconnect (%s)",
			providers.ErrUnauthorized, strings.TrimSpace(string(out)))
	}
	return nil
}

func (p *Provider) remote(name string) string { return p.cfg.Folder + "/" + name }

func (p *Provider) tempDir() (string, error) {
	if err := os.MkdirAll(p.cfg.TempDir, 0o700); err != nil {
		return "", err
	}
	return os.MkdirTemp(p.cfg.TempDir, "t-")
}

// Put writes the data to a private temp file named like the object and
// uploads it into the folder, after removing any previous copy and then any
// file versions (MEGA keeps versions, which would use space).
func (p *Provider) Put(ctx context.Context, name string, r io.Reader, size int64) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := io.ReadAll(io.LimitReader(r, size+1))
	if err != nil {
		return err
	}
	if int64(len(data)) != size {
		return fmt.Errorf("mega: put %s: got %d bytes, declared %d", name, len(data), size)
	}
	if err := p.setup(ctx); err != nil {
		return err
	}
	dir, err := p.tempDir()
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	local := filepath.Join(dir, name)
	if err := os.WriteFile(local, data, 0o600); err != nil {
		return err
	}
	_, _ = p.cfg.Runner.Run(ctx, "rm", "-f", p.remote(name))
	if _, err := p.run(ctx, "put", "-c", local, p.cfg.Folder+"/"); err != nil {
		return err
	}
	_, _ = p.cfg.Runner.Run(ctx, "deleteversions", "-f", p.remote(name))
	return nil
}

// Get downloads the whole object (MEGAcmd has no ranged download) and
// returns the requested range.
func (p *Provider) Get(ctx context.Context, name string, offset, length int64) (io.ReadCloser, error) {
	if err := providers.ValidateName(name); err != nil {
		return nil, err
	}
	if err := p.setup(ctx); err != nil {
		return nil, err
	}
	dir, err := p.tempDir()
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	if _, err := p.run(ctx, "get", p.remote(name), dir+string(filepath.Separator)); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // our own temp dir
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
	}
	if err != nil {
		return nil, err
	}
	if offset < 0 || offset > int64(len(data)) {
		return nil, fmt.Errorf("provider: offset %d out of range", offset)
	}
	end := int64(len(data))
	if length >= 0 && offset+length < end {
		end = offset + length
	}
	return io.NopCloser(bytes.NewReader(data[offset:end])), nil
}

func (p *Provider) Delete(ctx context.Context, name string) error {
	if err := providers.ValidateName(name); err != nil {
		return err
	}
	if err := p.setup(ctx); err != nil {
		return err
	}
	if _, err := p.run(ctx, "rm", "-f", p.remote(name)); err != nil && !errors.Is(err, providers.ErrNotFound) {
		return err
	}
	return nil
}

// ls parses `ls -l` rows: FLAGS VERS SIZE DATE NAME. Our names never contain
// spaces, so fields are taken from the right.
func (p *Provider) ls(ctx context.Context, target string) ([]providers.ObjectInfo, error) {
	if err := p.setup(ctx); err != nil {
		return nil, err
	}
	out, err := p.run(ctx, "ls", "-l", "--time-format=ISO6081_WITH_TIME", target)
	if err != nil {
		return nil, err
	}
	var infos []providers.ObjectInfo
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 5 || f[0] == "FLAGS" || len(f[0]) != 4 || f[0][0] != '-' {
			continue // header, folder or noise
		}
		size, err := strconv.ParseInt(f[len(f)-3], 10, 64)
		if err != nil {
			continue
		}
		mod, _ := time.Parse("2006-01-02T15:04:05", f[len(f)-2])
		infos = append(infos, providers.ObjectInfo{Name: f[len(f)-1], Size: size, ModTime: mod})
	}
	return infos, nil
}

func (p *Provider) Stat(ctx context.Context, name string) (providers.ObjectInfo, error) {
	if err := providers.ValidateName(name); err != nil {
		return providers.ObjectInfo{}, err
	}
	infos, err := p.ls(ctx, p.remote(name))
	if err != nil {
		return providers.ObjectInfo{}, err
	}
	for _, i := range infos {
		if i.Name == name {
			return i, nil
		}
	}
	return providers.ObjectInfo{}, fmt.Errorf("%w: %s", providers.ErrNotFound, name)
}

func (p *Provider) List(ctx context.Context) iter.Seq2[providers.ObjectInfo, error] {
	return func(yield func(providers.ObjectInfo, error) bool) {
		infos, err := p.ls(ctx, p.cfg.Folder)
		if err != nil {
			yield(providers.ObjectInfo{}, err)
			return
		}
		slices.SortFunc(infos, func(a, b providers.ObjectInfo) int { return strings.Compare(a.Name, b.Name) })
		for _, i := range infos {
			if providers.ValidateName(i.Name) != nil {
				continue
			}
			if !yield(i, nil) {
				return
			}
		}
	}
}

// dfLine matches "<used> ... of <total>" byte figures in `df` output.
var dfLine = regexp.MustCompile(`(?i)used storage:?\s*([0-9]+)\b.*?\bof\s+([0-9]+)`)

// Quota reads `df` (bytes). If the format isn't recognized, it falls back to
// the declared capacity and the size of Waha Pool's own folder.
func (p *Provider) Quota(ctx context.Context) (providers.Quota, error) {
	if err := p.setup(ctx); err != nil {
		return providers.Quota{}, err
	}
	out, err := p.run(ctx, "df")
	if err == nil {
		if m := dfLine.FindSubmatch(out); m != nil {
			used, _ := strconv.ParseInt(string(m[1]), 10, 64)
			total, _ := strconv.ParseInt(string(m[2]), 10, 64)
			if total > 0 {
				return providers.Quota{Used: used, Total: total}, nil
			}
		}
	}
	if p.cfg.Capacity <= 0 {
		return providers.Quota{}, errors.New("mega: could not read storage from `mega-df`; set this provider's capacity manually")
	}
	infos, lerr := p.ls(ctx, p.cfg.Folder)
	if lerr != nil {
		return providers.Quota{}, lerr
	}
	var used int64
	for _, i := range infos {
		used += i.Size
	}
	return providers.Quota{Used: used, Total: p.cfg.Capacity}, nil
}

func (p *Provider) HealthCheck(ctx context.Context) error {
	p.mu.Lock()
	p.ready = false // re-verify the login
	p.mu.Unlock()
	if err := p.setup(ctx); err != nil {
		return err
	}
	_, err := p.ls(ctx, p.cfg.Folder)
	return err
}
