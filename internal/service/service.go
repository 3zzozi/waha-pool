// Package service is the single code path for every user action. The CLI
// (in-process or through the daemon's API), the daemon and the web
// dashboard all call these methods.
package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/3zzozi/waha-pool/internal/alert"
	"github.com/3zzozi/waha-pool/internal/compress"
	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/daemon"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/pipeline"
	"github.com/3zzozi/waha-pool/internal/placement"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/filen"
	"github.com/3zzozi/waha-pool/internal/redact"
	"github.com/3zzozi/waha-pool/internal/registry"
	"github.com/3zzozi/waha-pool/internal/secrets"
	"github.com/3zzozi/waha-pool/internal/store"
	"github.com/3zzozi/waha-pool/internal/svcinstall"
)

// Typed confirmation the user must enter for risky choices.
const Confirmation = "I UNDERSTAND"

// MultiAccountWarning is shown before a second account at the same provider.
const MultiAccountWarning = `You are adding a SECOND account at the same provider.
Many providers' terms prohibit multiple (free) accounts per person, and they
may suspend accounts that break this rule. Data on a suspended account may be
lost. Two accounts at one provider also count as ONE failure domain: Waha Pool
never relies on them to protect each other. One account per provider is the
recommended setup. Type "I UNDERSTAND" to continue anyway.`

// MinPassphrase is the minimum passphrase length (characters).
const MinPassphrase = 12

// State of the service.
type State string

const (
	Uninitialized State = "uninitialized"
	SettingUp     State = "setup"
	Locked        State = "locked"
	Ready         State = "ready"
)

// Options configure a Service.
type Options struct {
	// Secrets overrides the credential store (tests). Default: OS keyring
	// with an encrypted-file fallback.
	Secrets secrets.Store
	// OpenURL shows OAuth authorization URLs (browser and/or terminal).
	OpenURL func(string) error
	// KDF overrides the passphrase KDF parameters (tests).
	KDF *keys.KDFParams
	// Engine adjusts engine options (tests: small chunks, fake clock).
	Engine func(*engine.Options)
	// Notifiers add alert channels beyond those in the config (tests).
	Notifiers []alert.Notifier
	Log       *slog.Logger
}

// Service runs one pool for one user.
type Service struct {
	Paths config.Paths
	opts  Options

	mu     sync.Mutex
	cfg    *config.Config
	sec    *lateStore
	eng    *engine.Engine
	dmn    *daemon.Daemon
	alerts *alert.Manager
	setup  *pendingSetup
	built  map[string]error // provider build errors
}

type pendingSetup struct {
	env      *keys.Envelope
	master   keys.MasterKey
	recovery bool // recovering an existing pool on a new machine
	cfg      *config.Config
}

// New loads the config (if any). It does not unlock the pool.
func New(paths config.Paths, opts Options) (*Service, error) {
	if opts.Log == nil {
		opts.Log = slog.Default()
	}
	s := &Service{Paths: paths, opts: opts, built: map[string]error{}}
	var primary secrets.Store = secrets.Keyring{}
	if opts.Secrets != nil {
		primary = opts.Secrets
	}
	s.sec = &lateStore{primary: primary, path: paths.Secrets, explicit: opts.Secrets != nil}
	cfg, err := config.Load(paths.Config)
	switch {
	case errors.Is(err, config.ErrNotFound):
	case err != nil:
		return nil, err
	default:
		s.cfg = cfg
	}
	return s, nil
}

// State reports where the service is.
func (s *Service) State() State {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.eng != nil:
		return Ready
	case s.setup != nil:
		return SettingUp
	case s.cfg != nil && s.cfg.PoolID != "":
		return Locked
	}
	return Uninitialized
}

// Config returns a copy of the current config.
func (s *Service) Config() config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return *config.Default()
	}
	c := *s.cfg
	c.Providers = slices.Clone(s.cfg.Providers)
	return c
}

func (s *Service) kdf() (keys.KDFParams, error) {
	if s.opts.KDF != nil {
		p := *s.opts.KDF
		p.Salt = make([]byte, 16)
		_, err := rand.Read(p.Salt)
		return p, err
	}
	return keys.DefaultKDFParams()
}

// ValidatePassphrase enforces the minimum length.
func ValidatePassphrase(p string) error {
	if utf8.RuneCountInString(p) < MinPassphrase {
		return fmt.Errorf("the passphrase must have at least %d characters (a few unrelated words work well)", MinPassphrase)
	}
	return nil
}

// --- setup -------------------------------------------------------------------------

// BeginSetup creates the pool's keys from the passphrase and returns the
// recovery key, which must be shown to the user exactly once.
func (s *Service) BeginSetup(passphrase string) (string, error) {
	if st := s.State(); st == Ready || st == Locked {
		return "", errors.New("a pool already exists; use `waha add` to connect more providers")
	}
	if err := ValidatePassphrase(passphrase); err != nil {
		return "", err
	}
	kdf, err := s.kdf()
	if err != nil {
		return "", err
	}
	env, master, rk, err := keys.NewEnvelope([]byte(passphrase), kdf)
	if err != nil {
		return "", err
	}
	cfg := config.Default()
	cfg.PoolID = env.PoolID
	s.mu.Lock()
	s.setup = &pendingSetup{env: env, master: master, cfg: cfg}
	s.mu.Unlock()
	if err := s.sec.setKey(master); err != nil {
		return "", err
	}
	return rk.Encode(), nil
}

func (s *Service) registryEnv(poolID string) registry.Env {
	return registry.Env{
		Secrets: s.sec, PoolID: poolID, OpenURL: s.opts.OpenURL, TempDir: filepath.Join(s.Paths.Cache, "tmp"),
		SetSetting: func(id, key, value string) {
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, c := range []*config.Config{s.cfg, s.setupCfg()} {
				if c == nil {
					continue
				}
				if p, ok := c.Provider(id); ok {
					if p.Settings == nil {
						p.Settings = map[string]string{}
					}
					p.Settings[key] = value
				}
			}
			if s.cfg != nil && s.cfg.PoolID != "" {
				_ = s.cfg.Save(s.Paths.Config)
			}
		},
	}
}

func (s *Service) setupCfg() *config.Config {
	if s.setup == nil {
		return nil
	}
	return s.setup.cfg
}

// ConnectRequest connects one provider account.
type ConnectRequest struct {
	Kind   string            `json:"kind"`
	Fields map[string]string `json:"fields"`
	// Confirm must be "I UNDERSTAND" for a second account at the same
	// provider and for experimental Filen.
	Confirm string `json:"confirm"`
}

// checkRisk enforces the typed confirmations and returns acks to record.
func checkRisk(cfg *config.Config, id string, req ConnectRequest) ([]config.Ack, error) {
	var acks []config.Ack
	now := time.Now().UTC()
	if req.Kind != "local" && cfg.CountType(req.Kind) > 0 {
		if strings.TrimSpace(req.Confirm) != Confirmation {
			return nil, &ConfirmationError{Warning: MultiAccountWarning}
		}
		acks = append(acks, config.Ack{Kind: "multi-account", Provider: id, AcknowledgedAt: now, Statement: MultiAccountWarning})
	}
	if req.Kind == "filen" {
		if strings.TrimSpace(req.Confirm) != Confirmation {
			return nil, &ConfirmationError{Warning: filen.TermsWarning}
		}
		acks = append(acks, config.Ack{Kind: "filen-terms", Provider: id, AcknowledgedAt: now, Statement: filen.TermsWarning})
	}
	return acks, nil
}

// ConfirmationError asks the user to type the confirmation phrase.
type ConfirmationError struct{ Warning string }

func (e *ConfirmationError) Error() string {
	return "this needs your explicit confirmation:\n" + e.Warning
}

// SetupConnect connects a provider during setup (or recovery).
func (s *Service) SetupConnect(ctx context.Context, req ConnectRequest) (config.Provider, error) {
	return s.SetupConnectWith(ctx, req, nil)
}

// URLHandler receives an OAuth authorization URL to show the user.
type URLHandler func(url string)

func (s *Service) envWith(poolID string, onURL URLHandler) registry.Env {
	env := s.registryEnv(poolID)
	if onURL != nil {
		env.OpenURL = func(u string) error {
			onURL(u)
			if s.opts.OpenURL != nil {
				return s.opts.OpenURL(u)
			}
			return nil
		}
	}
	return env
}

// SetupConnectWith is SetupConnect with a per-call URL handler (the web
// dashboard shows the sign-in link itself).
func (s *Service) SetupConnectWith(ctx context.Context, req ConnectRequest, onURL URLHandler) (config.Provider, error) {
	s.mu.Lock()
	su := s.setup
	s.mu.Unlock()
	if su == nil {
		return config.Provider{}, errors.New("start setup first")
	}
	id := su.cfg.NextID(req.Kind)
	acks, err := checkRisk(su.cfg, id, req)
	if err != nil {
		return config.Provider{}, err
	}
	p, err := registry.Connect(ctx, s.envWith(su.cfg.PoolID, onURL), req.Kind, id, req.Fields)
	if err != nil {
		return config.Provider{}, err
	}
	s.mu.Lock()
	su.cfg.Providers = append(su.cfg.Providers, p)
	su.cfg.Acks = append(su.cfg.Acks, acks...)
	s.mu.Unlock()
	return p, nil
}

// SetupRemove drops a provider connected during setup.
func (s *Service) SetupRemove(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setup == nil {
		return errors.New("not in setup")
	}
	c := s.setup.cfg
	for i, p := range c.Providers {
		if p.ID == id {
			_ = registry.ForgetSecrets(s.registryEnv(c.PoolID), p)
			c.Providers = append(c.Providers[:i], c.Providers[i+1:]...)
			return nil
		}
	}
	return fmt.Errorf("unknown provider %q", id)
}

// SetupProviders lists providers connected so far.
func (s *Service) SetupProviders() []config.Provider {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.setup == nil {
		return nil
	}
	return slices.Clone(s.setup.cfg.Providers)
}

// CapacityPreview is the honest capacity for a set of providers.
type CapacityPreview struct {
	Profile   placement.Profile `json:"profile"`
	K         int               `json:"data_shards"`
	M         int               `json:"parity_shards"`
	Raw       int64             `json:"raw"`
	Usable    int64             `json:"usable"`
	Warning   string            `json:"warning,omitempty"`
	Providers map[string]int64  `json:"providers"` // free bytes per provider
}

// Preview computes capacity for each profile from live quotas.
func (s *Service) Preview(ctx context.Context) ([]CapacityPreview, error) {
	s.mu.Lock()
	var cfg *config.Config
	if s.setup != nil {
		cfg = s.setup.cfg
	} else {
		cfg = s.cfg
	}
	s.mu.Unlock()
	if cfg == nil || len(cfg.Providers) == 0 {
		return nil, errors.New("connect at least one provider first")
	}
	env := s.registryEnv(cfg.PoolID)
	caps := map[string]int64{}
	free := map[string]int64{}
	var raw int64
	for _, pc := range cfg.Providers {
		p, err := registry.Build(env, pc)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", pc.ID, err)
		}
		q, err := p.Quota(ctx)
		if err != nil {
			return nil, fmt.Errorf("%s: reading quota: %w", pc.ID, err)
		}
		pl := placement.Placeable(q)
		caps[p.FailureDomain()] += pl
		free[pc.ID] = pl
		if !q.Unlimited {
			raw += q.Total
		}
	}
	var capList []int64
	for _, c := range caps {
		capList = append(capList, c)
	}
	var out []CapacityPreview
	for _, prof := range placement.Profiles {
		ch, err := placement.Choose(capList, prof)
		if err != nil {
			return nil, err
		}
		out = append(out, CapacityPreview{Profile: prof, K: ch.K, M: ch.M, Raw: raw, Usable: ch.Usable, Warning: ch.Warning, Providers: free})
	}
	return out, nil
}

// FinishSetup creates the pool. The master key is stored in the OS
// keyring so the daemon can run unattended; if that is impossible, the
// returned note says how to provide the passphrase instead.
func (s *Service) FinishSetup(ctx context.Context, profile string, installService bool) (note string, err error) {
	s.mu.Lock()
	su := s.setup
	s.mu.Unlock()
	if su == nil {
		return "", errors.New("start setup first")
	}
	if su.recovery {
		return "", errors.New("this is a recovery; finish it with Recover")
	}
	if len(su.cfg.Providers) == 0 {
		return "", errors.New("connect at least one provider")
	}
	if _, err := placement.ParseProfile(profile); err != nil {
		return "", err
	}
	su.cfg.Pool.Profile = profile
	opts, err := s.engineOptions(su.cfg)
	if err != nil {
		return "", err
	}
	eng, err := engine.InitWithEnvelope(ctx, opts, su.env, su.master)
	if err != nil {
		return "", err
	}
	if err := su.cfg.Save(s.Paths.Config); err != nil {
		_ = eng.Close()
		return "", err
	}
	s.mu.Lock()
	s.cfg, s.eng, s.setup = su.cfg, eng, nil
	s.mu.Unlock()
	s.startAlerts()
	note = s.storeMasterKey(su.master)
	if installService {
		if msg, err := s.InstallService(); err != nil {
			note += "\nThe background service could not be installed: " + err.Error() + "\nStart it manually with `waha daemon`."
		} else {
			note += "\n" + msg
		}
	}
	return strings.TrimSpace(note), nil
}

func masterKeyName(poolID string) string { return secrets.Name(poolID, "pool", "master-key") }

// storeMasterKey keeps the master key in the OS keyring for unattended use.
func (s *Service) storeMasterKey(m keys.MasterKey) string {
	s.mu.Lock()
	poolID := s.cfg.PoolID
	s.mu.Unlock()
	if err := s.sec.primary.Set(masterKeyName(poolID), m[:]); err != nil {
		return "Your OS keyring is not available, so the daemon cannot unlock the pool by itself. " +
			"Put your passphrase in a file only you can read and set WAHA_PASSPHRASE_FILE to its path for the service."
	}
	return "The pool key is stored in your OS keyring so the background service can run unattended."
}

// InstallService installs and starts the per-user background service.
func (s *Service) InstallService() (string, error) {
	bin, err := os.Executable()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(bin); err == nil {
		bin = resolved
	}
	in, err := svcinstall.New(runtime.GOOS)
	if err != nil {
		return "", err
	}
	path, err := in.Install(svcinstall.Spec{Binary: bin})
	if err != nil {
		return "", err
	}
	return "Background service installed (" + path + ").", nil
}

// --- unlock ------------------------------------------------------------------------

func (s *Service) engineOptions(cfg *config.Config) (engine.Options, error) {
	env := s.registryEnv(cfg.PoolID)
	var provs []providers.Provider
	built := map[string]error{}
	for _, pc := range cfg.Providers {
		p, err := registry.Build(env, pc)
		if err != nil {
			built[pc.ID] = err
			s.opts.Log.Warn("provider unavailable", "provider", pc.ID, "err", err)
			continue
		}
		provs = append(provs, p)
	}
	s.mu.Lock()
	s.built = built
	s.mu.Unlock()
	prof, err := placement.ParseProfile(cfg.Pool.Profile)
	if err != nil {
		return engine.Options{}, err
	}
	cc := compress.Config{Level: cfg.Pool.Compression.Level, Mode: compress.Mode(cfg.Pool.Compression.Mode)}
	opts := engine.Options{
		DBPath: s.Paths.DB, Providers: provs, Profile: prof,
		PipelineConfig: func(k, m int) pipeline.Config {
			p := pipeline.DefaultConfig(k, m)
			p.Compression.Level, p.Compression.Mode = cc.Level, cc.Mode
			return p
		},
	}
	if s.opts.Engine != nil {
		s.opts.Engine(&opts)
	}
	return opts, nil
}

// Unlock opens the pool with the passphrase or recovery key.
func (s *Service) Unlock(ctx context.Context, secret string) error {
	unlock, err := unlockerFor(secret)
	if err != nil {
		return err
	}
	return s.open(ctx, unlock, true)
}

// unlockerFor accepts either the passphrase or the recovery key.
func unlockerFor(secret string) (engine.Unlocker, error) {
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(secret)), "WAHA-RK1") {
		rk, err := keys.ParseRecoveryKey(secret)
		if err != nil {
			return nil, err
		}
		return engine.WithRecoveryKey(rk), nil
	}
	return engine.WithPassphrase([]byte(secret)), nil
}

// UnlockUnattended opens the pool with the master key from the OS keyring,
// or with the passphrase in $WAHA_PASSPHRASE_FILE.
func (s *Service) UnlockUnattended(ctx context.Context) error {
	if s.State() != Locked {
		if s.State() == Ready {
			return nil
		}
		return config.ErrNotFound
	}
	s.mu.Lock()
	poolID := s.cfg.PoolID
	s.mu.Unlock()
	if b, err := s.sec.primary.Get(masterKeyName(poolID)); err == nil && len(b) == keys.Size {
		var m keys.MasterKey
		copy(m[:], b)
		return s.open(ctx, engine.UnlockWithMasterKey(m), false)
	}
	if f := os.Getenv("WAHA_PASSPHRASE_FILE"); f != "" {
		b, err := os.ReadFile(f) //nolint:gosec // path chosen by the user
		if err != nil {
			return err
		}
		return s.Unlock(ctx, strings.TrimRight(string(b), "\r\n"))
	}
	return errors.New("the pool is locked: no key in the OS keyring and WAHA_PASSPHRASE_FILE is not set; run `waha unlock` or set it up again")
}

func (s *Service) open(ctx context.Context, unlock engine.Unlocker, remember bool) error {
	s.mu.Lock()
	cfg := s.cfg
	s.mu.Unlock()
	if cfg == nil || cfg.PoolID == "" {
		return config.ErrNotFound
	}
	var master keys.MasterKey
	capture := func(env *keys.Envelope) (keys.MasterKey, error) {
		m, err := unlock(env)
		master = m
		return m, err
	}
	// The fallback secrets file needs the master key; open in two steps:
	// first unlock the envelope from the database, then build providers.
	probe, err := engine.Open(ctx, engine.Options{DBPath: s.Paths.DB, Providers: nil}, capture)
	if err != nil {
		return err
	}
	_ = probe.Close()
	if err := s.sec.setKey(master); err != nil {
		return err
	}
	opts, err := s.engineOptions(cfg)
	if err != nil {
		return err
	}
	eng, err := engine.Open(ctx, opts, engine.UnlockWithMasterKey(master))
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.eng = eng
	s.mu.Unlock()
	s.startAlerts()
	if remember {
		_ = s.storeMasterKey(master)
	}
	return nil
}

// Close releases the pool.
func (s *Service) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.eng == nil {
		return nil
	}
	err := s.eng.Close()
	s.eng = nil
	return err
}

// Engine returns the open engine (nil if locked).
func (s *Service) Engine() *engine.Engine {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.eng
}

func (s *Service) ready() (*engine.Engine, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.eng == nil {
		if s.cfg == nil || s.cfg.PoolID == "" {
			return nil, config.ErrNotFound
		}
		return nil, errors.New("the pool is locked; unlock it first")
	}
	return s.eng, nil
}

// --- alerts and daemon --------------------------------------------------------------

func (s *Service) startAlerts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ns []alert.Notifier
	if s.cfg.Alerts.Desktop {
		ns = append(ns, alert.Desktop{})
	}
	if s.cfg.Alerts.WebhookURL != "" {
		ns = append(ns, alert.Webhook{URL: s.cfg.Alerts.WebhookURL})
	}
	if sm := s.cfg.Alerts.SMTP; sm.Enabled {
		pw, _ := s.sec.Get(secrets.Name(s.cfg.PoolID, "alerts", "smtp-password"))
		ns = append(ns, alert.SMTP{Host: sm.Host, Port: sm.Port, Username: sm.Username, Password: string(pw), From: sm.From, To: sm.To})
	}
	ns = append(ns, s.opts.Notifiers...)
	s.alerts = &alert.Manager{Store: s.eng.Store(), Notifiers: ns}
}

// Daemon returns (creating if needed) the maintenance scheduler.
func (s *Service) Daemon() (*daemon.Daemon, error) {
	eng, err := s.ready()
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dmn == nil {
		c := s.cfg.Schedule
		s.dmn = daemon.New(eng, s.alerts, daemon.Config{
			LightCheckEvery: time.Duration(c.LightCheckHours) * time.Hour,
			ScrubEvery:      time.Duration(c.ScrubDays) * 24 * time.Hour,
			ScrubFraction:   c.ScrubSamplePercent / 100,
			ScrubMinShards:  c.ScrubMinShards,
			Log:             s.opts.Log,
		})
	}
	return s.dmn, nil
}

// --- files --------------------------------------------------------------------------

// Entry is one item in a directory listing.
type Entry struct {
	Name    string    `json:"name"`
	Path    string    `json:"path"`
	IsDir   bool      `json:"is_dir"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"mod_time"`
}

// DirMarker is a hidden empty file that keeps an otherwise empty folder.
const DirMarker = ".waha-folder"

// List returns the direct children of a directory, folders first.
func (s *Service) List(dir string) ([]Entry, error) {
	eng, err := s.ready()
	if err != nil {
		return nil, err
	}
	if dir == "" {
		dir = "/"
	}
	clean := "/"
	if dir != "/" {
		if clean, err = engine.CleanPath(dir); err != nil {
			return nil, err
		}
	}
	files, err := eng.List(clean)
	if err != nil {
		return nil, err
	}
	prefix := strings.TrimSuffix(clean, "/") + "/"
	dirs := map[string]*Entry{}
	out := []Entry{}
	for _, f := range files {
		rest := strings.TrimPrefix(f.Path, prefix)
		if i := strings.IndexByte(rest, '/'); i >= 0 {
			name := rest[:i]
			d, ok := dirs[name]
			if !ok {
				d = &Entry{Name: name, Path: prefix + name, IsDir: true}
				dirs[name] = d
			}
			d.Size += f.Size
			if f.ModTime.After(d.ModTime) {
				d.ModTime = f.ModTime
			}
			continue
		}
		if rest == DirMarker {
			continue
		}
		out = append(out, Entry{Name: rest, Path: f.Path, Size: f.Size, ModTime: f.ModTime})
	}
	for _, d := range dirs {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].IsDir != out[j].IsDir {
			return out[i].IsDir
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// Search finds files whose name contains q (case-insensitive).
func (s *Service) Search(q string, limit int) ([]Entry, error) {
	eng, err := s.ready()
	if err != nil {
		return nil, err
	}
	files, err := eng.List("/")
	if err != nil {
		return nil, err
	}
	q = strings.ToLower(q)
	out := []Entry{}
	for _, f := range files {
		name := path.Base(f.Path)
		if name != DirMarker && strings.Contains(strings.ToLower(name), q) {
			out = append(out, Entry{Name: name, Path: f.Path, Size: f.Size, ModTime: f.ModTime})
			if len(out) == limit {
				break
			}
		}
	}
	return out, nil
}

// PutResult summarizes an upload.
type PutResult struct {
	Files int            `json:"files"`
	Bytes int64          `json:"bytes"`
	Stats pipeline.Stats `json:"stats"`
}

// PutLocal stores local files or folders under dest. Large trees are
// committed in batches so progress survives interruptions.
func (s *Service) PutLocal(ctx context.Context, localPaths []string, dest string) (PutResult, error) {
	eng, err := s.ready()
	if err != nil {
		return PutResult{}, err
	}
	if dest == "" {
		dest = "/"
	}
	var res PutResult
	var batch []engine.PutItem
	var batchBytes int64
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		st, err := eng.PutBatch(ctx, batch)
		res.Stats.ChunksNew += st.ChunksNew
		res.Stats.ChunksDeduped += st.ChunksDeduped
		res.Stats.BytesIn += st.BytesIn
		res.Stats.BytesSealed += st.BytesSealed
		res.Stats.BytesUploaded += st.BytesUploaded
		res.Stats.SmallFilesDeduped += st.SmallFilesDeduped
		if err == nil {
			res.Files += len(batch)
			res.Bytes += batchBytes
		}
		batch, batchBytes = nil, 0
		return err
	}
	for _, lp := range localPaths {
		abs, err := filepath.Abs(lp)
		if err != nil {
			return res, err
		}
		base := filepath.Dir(abs)
		err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.Type().IsRegular() {
				return nil // skip directories, symlinks and devices
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(base, p)
			if err != nil {
				return err
			}
			p2 := p
			batch = append(batch, engine.PutItem{
				Path: path.Join(dest, filepath.ToSlash(rel)), Mode: info.Mode(), ModTime: info.ModTime(),
				Open: func() (io.ReadCloser, error) { return os.Open(p2) }, //nolint:gosec // user-chosen file
			})
			batchBytes += info.Size()
			if len(batch) >= 500 || batchBytes >= 1<<30 {
				return flush()
			}
			return nil
		})
		if err != nil {
			return res, err
		}
	}
	return res, flush()
}

// PutStream stores one file from a stream (dashboard and WebDAV uploads).
// The stream is spooled to a private temp file so the write can be retried.
func (s *Service) PutStream(ctx context.Context, dest string, r io.Reader, modTime time.Time) (PutResult, error) {
	eng, err := s.ready()
	if err != nil {
		return PutResult{}, err
	}
	tmp, err := s.tempFile()
	if err != nil {
		return PutResult{}, err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	n, err := io.Copy(tmp, r)
	_ = tmp.Close()
	if err != nil {
		return PutResult{}, err
	}
	st, err := eng.PutBatch(ctx, []engine.PutItem{{Path: dest, ModTime: modTime,
		Open: func() (io.ReadCloser, error) { return os.Open(tmp.Name()) }}})
	return PutResult{Files: 1, Bytes: n, Stats: st}, err
}

func (s *Service) tempFile() (*os.File, error) {
	dir := filepath.Join(s.Paths.Cache, "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return os.CreateTemp(dir, "up-")
}

// Get writes a file to w.
func (s *Service) Get(ctx context.Context, p string, w io.Writer) error {
	eng, err := s.ready()
	if err != nil {
		return err
	}
	return eng.Get(ctx, p, w)
}

// GetLocal downloads a file or a whole folder to a local path.
func (s *Service) GetLocal(ctx context.Context, p, localDest string) (int, error) {
	eng, err := s.ready()
	if err != nil {
		return 0, err
	}
	clean, err := engine.CleanPath(p)
	if err != nil {
		return 0, err
	}
	var files []engine.FileInfo
	if fi, err := eng.Stat(clean); err == nil {
		files = []engine.FileInfo{fi}
	} else if files, err = eng.List(clean); err != nil {
		return 0, err
	}
	if len(files) == 0 {
		return 0, fmt.Errorf("%s: %w", clean, fs.ErrNotExist)
	}
	single := len(files) == 1 && files[0].Path == clean
	n := 0
	for _, f := range files {
		if path.Base(f.Path) == DirMarker {
			continue
		}
		target := localDest
		intoDir := isDir(localDest) || strings.HasSuffix(localDest, "/") || strings.HasSuffix(localDest, string(filepath.Separator))
		if !single || intoDir {
			rel := strings.TrimPrefix(f.Path, path.Dir(clean))
			target = filepath.Join(localDest, filepath.FromSlash(rel))
			// Pool paths are already cleaned, so this can't happen; check
			// anyway that nothing is ever written outside the chosen folder.
			if !within(localDest, target) {
				return n, fmt.Errorf("refusing to write %s outside %s", f.Path, localDest)
			}
		}
		if err := writeLocal(ctx, eng, f, target); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// within reports whether target is base or inside it.
func within(base, target string) bool {
	rel, err := filepath.Rel(filepath.Clean(base), filepath.Clean(target))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

func isDir(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && fi.IsDir()
}

func writeLocal(ctx context.Context, eng *engine.Engine, f engine.FileInfo, target string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil { //nolint:gosec // user's own download folder
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(target), ".waha-download-")
	if err != nil {
		return err
	}
	if err := eng.Get(ctx, f.Path, tmp); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	_ = os.Chtimes(tmp.Name(), f.ModTime, f.ModTime)
	_ = os.Chmod(tmp.Name(), f.Mode.Perm()|0o600)
	return os.Rename(tmp.Name(), target)
}

// Remove deletes a file, or a folder and everything in it if recursive.
func (s *Service) Remove(ctx context.Context, p string, recursive bool) (int, error) {
	eng, err := s.ready()
	if err != nil {
		return 0, err
	}
	clean, err := engine.CleanPath(p)
	if err != nil {
		return 0, err
	}
	if _, err := eng.Stat(clean); err == nil {
		return 1, eng.Remove(ctx, clean)
	}
	files, err := eng.List(clean)
	if err != nil {
		return 0, err
	}
	if len(files) == 0 {
		return 0, fmt.Errorf("%s: %w", clean, fs.ErrNotExist)
	}
	if !recursive {
		return 0, fmt.Errorf("%s is a folder with %d file(s); use recursive delete", clean, len(files))
	}
	n := 0
	for _, f := range files {
		if err := eng.Remove(ctx, f.Path); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}

// Mkdir creates an empty folder (kept by a hidden marker file).
func (s *Service) Mkdir(ctx context.Context, dir string) error {
	eng, err := s.ready()
	if err != nil {
		return err
	}
	clean, err := engine.CleanPath(dir)
	if err != nil {
		return err
	}
	_, err = eng.PutBytes(ctx, clean+"/"+DirMarker, nil)
	return err
}

// Rename moves a file or folder.
func (s *Service) Rename(ctx context.Context, from, to string) (int, error) {
	eng, err := s.ready()
	if err != nil {
		return 0, err
	}
	return eng.Rename(ctx, from, to)
}

// --- status, maintenance -------------------------------------------------------------

// Overview is everything the status command and dashboard show.
type Overview struct {
	State     State                   `json:"state"`
	Status    *engine.Status          `json:"status,omitempty"`
	Health    []engine.ProviderHealth `json:"health,omitempty"`
	Alerts    []store.Alert           `json:"alerts,omitempty"`
	Jobs      []daemon.JobStatus      `json:"jobs,omitempty"`
	Unbuilt   map[string]string       `json:"unavailable_providers,omitempty"`
	Providers []config.Provider       `json:"providers,omitempty"`
}

// Overview gathers status (call RefreshQuotas first for fresh numbers).
func (s *Service) Overview(ctx context.Context, refresh bool) (Overview, error) {
	ov := Overview{State: s.State()}
	eng, err := s.ready()
	if err != nil {
		return ov, nil //nolint:nilerr // a locked or new pool still has an overview
	}
	if refresh {
		_ = eng.RefreshQuotas(ctx)
	}
	st, err := eng.Status()
	if err != nil {
		return ov, err
	}
	ov.Status = &st
	if ov.Health, err = eng.ProviderHealths(); err != nil {
		return ov, err
	}
	if ov.Alerts, err = eng.Store().Alerts(true, 100); err != nil {
		return ov, err
	}
	if d, err := s.Daemon(); err == nil {
		ov.Jobs, _ = d.Jobs()
	}
	s.mu.Lock()
	ov.Unbuilt = map[string]string{}
	for id, e := range s.built {
		ov.Unbuilt[id] = redact.Error(e)
	}
	ov.Providers = slices.Clone(s.cfg.Providers)
	s.mu.Unlock()
	return ov, nil
}

// History returns recent alerts (resolved too) and health events.
func (s *Service) History(limit int) ([]store.Alert, []store.HealthEvent, error) {
	eng, err := s.ready()
	if err != nil {
		return nil, nil, err
	}
	a, err := eng.Store().Alerts(false, limit)
	if err != nil {
		return nil, nil, err
	}
	ev, err := eng.Store().RecentHealthEvents(limit)
	return a, ev, err
}

// ScrubAll verifies a sample of every provider and repairs damage.
func (s *Service) ScrubAll(ctx context.Context, fraction float64) (map[string]engine.ScrubResult, engine.RepairResult, error) {
	eng, err := s.ready()
	if err != nil {
		return nil, engine.RepairResult{}, err
	}
	out := map[string]engine.ScrubResult{}
	hs, err := eng.ProviderHealths()
	if err != nil {
		return nil, engine.RepairResult{}, err
	}
	for _, h := range hs {
		r, err := eng.ScrubProvider(ctx, h.ID, fraction, 1)
		if err != nil {
			return out, engine.RepairResult{}, err
		}
		out[h.ID] = r
	}
	rr, err := eng.Repair(ctx)
	return out, rr, err
}

// Repair runs the repair queue now.
func (s *Service) Repair(ctx context.Context) (engine.RepairResult, error) {
	eng, err := s.ready()
	if err != nil {
		return engine.RepairResult{}, err
	}
	return eng.Repair(ctx)
}

// ConfirmLogin records a web login for a provider.
func (s *Service) ConfirmLogin(id string) error {
	eng, err := s.ready()
	if err != nil {
		return err
	}
	return eng.ConfirmLogin(id)
}

// AddProvider connects another account to an existing pool and starts
// moving data onto it.
func (s *Service) AddProvider(ctx context.Context, req ConnectRequest) (config.Provider, error) {
	return s.AddProviderWith(ctx, req, nil)
}

// AddProviderWith is AddProvider with a per-call URL handler.
func (s *Service) AddProviderWith(ctx context.Context, req ConnectRequest, onURL URLHandler) (config.Provider, error) {
	eng, err := s.ready()
	if err != nil {
		return config.Provider{}, err
	}
	s.mu.Lock()
	cfg := s.cfg
	id := cfg.NextID(req.Kind)
	s.mu.Unlock()
	acks, err := checkRisk(cfg, id, req)
	if err != nil {
		return config.Provider{}, err
	}
	env := s.envWith(cfg.PoolID, onURL)
	p, err := registry.Connect(ctx, env, req.Kind, id, req.Fields)
	if err != nil {
		return config.Provider{}, err
	}
	prov, err := registry.Build(env, p)
	if err != nil {
		return config.Provider{}, err
	}
	if err := eng.AddProvider(ctx, prov); err != nil {
		return config.Provider{}, err
	}
	s.mu.Lock()
	cfg.Providers = append(cfg.Providers, p)
	cfg.Acks = append(cfg.Acks, acks...)
	err = cfg.Save(s.Paths.Config)
	s.mu.Unlock()
	if err != nil {
		return p, err
	}
	_, _ = eng.Rebalance(ctx, engine.RebalanceOptions{MaxMoves: 200})
	return p, nil
}

// RemoveProvider moves all data off a provider, then disconnects it and
// deletes its stored credentials.
func (s *Service) RemoveProvider(ctx context.Context, id string) error {
	eng, err := s.ready()
	if err != nil {
		return err
	}
	if _, err := eng.RemoveProvider(id); err != nil {
		return err
	}
	if _, err := eng.Repair(ctx); err != nil {
		return err
	}
	if err := eng.FinishRemoval(ctx, id); err != nil {
		return fmt.Errorf("data is still being moved off %s (%w); run `waha repair` and try again", id, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, p := range s.cfg.Providers {
		if p.ID == id {
			_ = registry.ForgetSecrets(s.registryEnv(s.cfg.PoolID), p)
			s.cfg.Providers = append(s.cfg.Providers[:i], s.cfg.Providers[i+1:]...)
			break
		}
	}
	return s.cfg.Save(s.Paths.Config)
}

// Settings that can be changed after setup.
type Settings struct {
	Profile          string   `json:"profile"`
	CompressionLevel int      `json:"compression_level"`
	CompressionMode  string   `json:"compression_mode"`
	LightCheckHours  int      `json:"light_check_hours"`
	ScrubDays        int      `json:"scrub_days"`
	ScrubPercent     float64  `json:"scrub_percent"`
	Desktop          bool     `json:"desktop_notifications"`
	WebhookURL       string   `json:"webhook_url"`
	SMTPEnabled      bool     `json:"smtp_enabled"`
	SMTPHost         string   `json:"smtp_host"`
	SMTPPort         int      `json:"smtp_port"`
	SMTPUsername     string   `json:"smtp_username"`
	SMTPFrom         string   `json:"smtp_from"`
	SMTPTo           []string `json:"smtp_to"`
	// SMTPPassword is write-only: it is stored in the keyring and never
	// returned (the API reports only whether one is set).
	SMTPPassword    string `json:"smtp_password,omitempty"`
	SMTPPasswordSet bool   `json:"smtp_password_set"`
	Language        string `json:"language"`
}

// GetSettings returns the current settings (no secrets).
func (s *Service) GetSettings() Settings {
	c := s.Config()
	_, perr := s.sec.Get(secrets.Name(c.PoolID, "alerts", "smtp-password"))
	return Settings{
		Profile: c.Pool.Profile, CompressionLevel: c.Pool.Compression.Level, CompressionMode: c.Pool.Compression.Mode,
		LightCheckHours: c.Schedule.LightCheckHours, ScrubDays: c.Schedule.ScrubDays, ScrubPercent: c.Schedule.ScrubSamplePercent,
		Desktop: c.Alerts.Desktop, WebhookURL: c.Alerts.WebhookURL,
		SMTPEnabled: c.Alerts.SMTP.Enabled, SMTPHost: c.Alerts.SMTP.Host, SMTPPort: c.Alerts.SMTP.Port,
		SMTPUsername: c.Alerts.SMTP.Username, SMTPFrom: c.Alerts.SMTP.From, SMTPTo: c.Alerts.SMTP.To,
		SMTPPasswordSet: perr == nil, Language: c.UI.Language,
	}
}

// UpdateSettings validates and saves settings. Compression and schedule
// changes apply after the daemon restarts.
func (s *Service) UpdateSettings(in Settings) error {
	if _, err := placement.ParseProfile(in.Profile); err != nil {
		return err
	}
	if _, err := compress.New(compress.Config{Level: in.CompressionLevel, Mode: compress.Mode(in.CompressionMode)}); err != nil {
		return err
	}
	if in.WebhookURL != "" {
		if err := alert.ValidateWebhookURL(in.WebhookURL); err != nil {
			return err
		}
	}
	if in.LightCheckHours < 1 || in.ScrubDays < 1 || in.ScrubPercent <= 0 || in.ScrubPercent > 100 {
		return errors.New("schedule values out of range")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cfg == nil {
		return config.ErrNotFound
	}
	c := s.cfg
	oldProfile := c.Pool.Profile
	c.Pool.Profile, c.Pool.Compression.Level, c.Pool.Compression.Mode = in.Profile, in.CompressionLevel, in.CompressionMode
	c.Schedule.LightCheckHours, c.Schedule.ScrubDays, c.Schedule.ScrubSamplePercent = in.LightCheckHours, in.ScrubDays, in.ScrubPercent
	c.Alerts.Desktop, c.Alerts.WebhookURL = in.Desktop, in.WebhookURL
	c.Alerts.SMTP = config.SMTP{Enabled: in.SMTPEnabled, Host: in.SMTPHost, Port: in.SMTPPort, Username: in.SMTPUsername, From: in.SMTPFrom, To: in.SMTPTo}
	c.UI.Language = in.Language
	if in.SMTPPassword != "" {
		if err := s.sec.Set(secrets.Name(c.PoolID, "alerts", "smtp-password"), []byte(in.SMTPPassword)); err != nil {
			return err
		}
	}
	if err := c.Save(s.Paths.Config); err != nil {
		return err
	}
	if s.eng != nil && oldProfile != in.Profile {
		return s.eng.SetProfile(placement.Profile(in.Profile))
	}
	return nil
}

// RandomToken returns a random hex token.
func RandomToken(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// lateStore uses the OS keyring, with an encrypted-file fallback that
// becomes available once the master key is known.
type lateStore struct {
	mu       sync.Mutex
	primary  secrets.Store
	path     string
	file     *secrets.File
	explicit bool // tests: never fall back to a file
}

func (l *lateStore) setKey(m keys.MasterKey) error {
	k, err := keys.Derive(m)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.explicit {
		l.file = secrets.NewFile(l.path, k.SecretsKey())
	}
	return nil
}

func (l *lateStore) store() secrets.Store {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.file == nil {
		return l.primary
	}
	return &secrets.Auto{Primary: l.primary, Fallback: l.file}
}

func (l *lateStore) Get(n string) ([]byte, error) { return l.store().Get(n) }
func (l *lateStore) Set(n string, v []byte) error { return l.store().Set(n, v) }
func (l *lateStore) Delete(n string) error        { return l.store().Delete(n) }

// Stat describes a file, or a folder if any file lives under the path.
func (s *Service) Stat(p string) (Entry, error) {
	eng, err := s.ready()
	if err != nil {
		return Entry{}, err
	}
	if p == "" || p == "/" {
		return Entry{Name: "/", Path: "/", IsDir: true}, nil
	}
	clean, err := engine.CleanPath(p)
	if err != nil {
		return Entry{}, err
	}
	if fi, err := eng.Stat(clean); err == nil {
		return Entry{Name: path.Base(clean), Path: clean, Size: fi.Size, ModTime: fi.ModTime}, nil
	}
	files, err := eng.List(clean)
	if err != nil {
		return Entry{}, err
	}
	if len(files) == 0 {
		return Entry{}, fmt.Errorf("%s: %w", clean, fs.ErrNotExist)
	}
	e := Entry{Name: path.Base(clean), Path: clean, IsDir: true}
	for _, f := range files {
		if f.ModTime.After(e.ModTime) {
			e.ModTime = f.ModTime
		}
	}
	return e, nil
}

// ReconnectProvider renews a provider's credentials (e.g. after an expired
// or revoked sign-in) without touching its data.
func (s *Service) ReconnectProvider(ctx context.Context, id string, fields map[string]string, onURL URLHandler) error {
	eng, err := s.ready()
	if err != nil {
		return err
	}
	s.mu.Lock()
	cfg := s.cfg
	pc, ok := cfg.Provider(id)
	var kind string
	if ok {
		kind = pc.Type
	}
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("unknown provider %q", id)
	}
	env := s.envWith(cfg.PoolID, onURL)
	p, err := registry.Connect(ctx, env, kind, id, fields)
	if err != nil {
		return err
	}
	prov, err := registry.Build(env, p)
	if err != nil {
		return err
	}
	if err := eng.ReplaceProvider(prov); err != nil {
		// It couldn't be built at startup (e.g. missing credentials), so
		// the engine doesn't know it yet: connect it now.
		if err := eng.AddProvider(ctx, prov); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for k, v := range p.Settings {
		if pc.Settings == nil {
			pc.Settings = map[string]string{}
		}
		pc.Settings[k] = v
	}
	delete(s.built, id)
	return cfg.Save(s.Paths.Config)
}
