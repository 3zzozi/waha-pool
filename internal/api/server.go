// Package api is the local HTTP API. The daemon serves it on 127.0.0.1; the
// CLI talks to it with a bearer token from the runtime file, and the web
// dashboard uses it with a session cookie plus a CSRF token. Every request
// goes to the same service methods.
//
// Security: loopback only, Host header validated (DNS rebinding), random
// tokens per start, CSRF for cookie sessions, a strict Content Security
// Policy, no third-party assets, and secrets are never returned.
package api

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/redact"
	"github.com/3zzozi/waha-pool/internal/service"
	"github.com/3zzozi/waha-pool/internal/version"
)

// Runtime is written (mode 0600) while the daemon runs so the CLI can find
// it.
type Runtime struct {
	Addr   string       `json:"addr"`
	Token  string       `json:"token"`
	PID    int          `json:"pid"`
	WebDAV *WebDAVLogin `json:"webdav,omitempty"`
}

// WebDAVLogin is how to mount the daemon's WebDAV server. It lives only in
// the private runtime file, never in logs.
type WebDAVLogin struct {
	URL      string `json:"url"`
	User     string `json:"user"`
	Password string `json:"password"`
}

// Server is the local API (and dashboard) server.
type Server struct {
	svc   *service.Service
	log   *slog.Logger
	token string // bearer token for the CLI
	// WebDAV, if set before WriteRuntime, is recorded in the runtime file.
	WebDAV *WebDAVLogin
	addr   string

	mu       sync.Mutex
	codes    map[string]time.Time // one-time dashboard login codes
	sessions map[string]session
	jobs     map[string]*connectJob

	httpSrv *http.Server
	ln      net.Listener
	// UI serves the dashboard pages (set by the ui package).
	UI http.Handler
}

type session struct {
	csrf    string
	expires time.Time
}

type connectJob struct {
	Status   string          `json:"status"` // pending, done, error, confirm
	AuthURL  string          `json:"auth_url,omitempty"`
	Provider json.RawMessage `json:"provider,omitempty"`
	Error    string          `json:"error,omitempty"`
	Warning  string          `json:"warning,omitempty"`
}

// New creates a server for svc.
func New(svc *service.Service, log *slog.Logger) *Server {
	if log == nil {
		log = slog.Default()
	}
	return &Server{svc: svc, log: log, token: service.RandomToken(32),
		codes: map[string]time.Time{}, sessions: map[string]session{}, jobs: map[string]*connectJob{}}
}

// Token returns the CLI bearer token.
func (s *Server) Token() string { return s.token }

// Addr returns the listening address (after Listen).
func (s *Server) Addr() string { return s.addr }

// Listen binds to a loopback address. A non-loopback host is refused.
func (s *Server) Listen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing to listen on %q: the API and dashboard are only served on 127.0.0.1", addr)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return err
	}
	s.ln, s.addr = ln, ln.Addr().String()
	return nil
}

// Serve serves until ctx is canceled.
func (s *Server) Serve(ctx context.Context) error {
	s.httpSrv = &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	go func() { //nolint:gosec // shutdown must outlive the canceled serve context
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.httpSrv.Shutdown(sctx)
	}()
	err := s.httpSrv.Serve(s.ln)
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// WriteRuntime records the address and token for the CLI.
func (s *Server) WriteRuntime(path string) error {
	b, _ := json.Marshal(Runtime{Addr: s.addr, Token: s.token, PID: os.Getpid(), WebDAV: s.WebDAV})
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// LoginURL returns a one-time URL that opens a dashboard session.
func (s *Server) LoginURL() string {
	code := service.RandomToken(24)
	s.mu.Lock()
	s.codes[code] = time.Now().Add(2 * time.Minute)
	s.mu.Unlock()
	return "http://" + s.addr + "/auth?code=" + code
}

// Handler builds the routes with security middleware.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	api := func(pattern string, cliOnly bool, h func(w http.ResponseWriter, r *http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			if !s.authorize(w, r, cliOnly) {
				return
			}
			v, err := h(w, r)
			if err != nil {
				writeErr(w, err)
				return
			}
			if v != nil {
				writeJSON(w, http.StatusOK, v)
			}
		})
	}
	mux.HandleFunc("GET /auth", s.handleAuth)
	api("GET /api/v1/state", false, s.state)
	api("GET /api/v1/provider-types", false, func(http.ResponseWriter, *http.Request) (any, error) { return s.svc.ProviderTypes(), nil })
	api("POST /api/v1/setup/begin", false, s.setupBegin)
	api("POST /api/v1/setup/recovery/begin", false, func(http.ResponseWriter, *http.Request) (any, error) { return ok(), s.svc.BeginRecovery() })
	api("GET /api/v1/setup/providers", false, func(http.ResponseWriter, *http.Request) (any, error) { return s.svc.SetupProviders(), nil })
	api("DELETE /api/v1/setup/providers/{id}", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return ok(), s.svc.SetupRemove(r.PathValue("id"))
	})
	api("POST /api/v1/connect", false, s.startConnect)
	api("GET /api/v1/connect/{job}", false, s.connectStatus)
	api("GET /api/v1/preview", false, func(_ http.ResponseWriter, r *http.Request) (any, error) { return s.svc.Preview(r.Context()) })
	api("POST /api/v1/setup/finish", false, s.setupFinish)
	api("POST /api/v1/setup/recovery/finish", false, s.recoveryFinish)
	api("POST /api/v1/unlock", false, s.unlock)
	api("GET /api/v1/overview", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return s.svc.Overview(r.Context(), r.URL.Query().Get("refresh") == "1")
	})
	api("GET /api/v1/files", false, func(_ http.ResponseWriter, r *http.Request) (any, error) { return s.svc.List(r.URL.Query().Get("dir")) })
	api("GET /api/v1/files/search", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return s.svc.Search(r.URL.Query().Get("q"), 200)
	})
	api("POST /api/v1/files/upload", false, s.upload)
	api("GET /api/v1/files/download", false, s.download)
	api("DELETE /api/v1/files", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		n, err := s.svc.Remove(r.Context(), r.URL.Query().Get("path"), r.URL.Query().Get("recursive") == "1")
		return map[string]int{"removed": n}, err
	})
	api("POST /api/v1/files/mkdir", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ Path string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok(), s.svc.Mkdir(r.Context(), in.Path)
	})
	api("POST /api/v1/files/rename", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ From, To string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		n, err := s.svc.Rename(r.Context(), in.From, in.To)
		return map[string]int{"moved": n}, err
	})
	// Local filesystem access is for the CLI only (bearer token), never for
	// browser sessions.
	api("POST /api/v1/local/put", true, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var in struct {
			Paths []string
			Dest  string
		}
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return s.svc.PutLocal(r.Context(), in.Paths, in.Dest)
	})
	api("POST /api/v1/local/get", true, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ Path, Dest string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		n, err := s.svc.GetLocal(r.Context(), in.Path, in.Dest)
		return map[string]int{"files": n}, err
	})
	api("POST /api/v1/ui-link", true, func(http.ResponseWriter, *http.Request) (any, error) {
		return map[string]string{"url": s.LoginURL()}, nil
	})
	api("DELETE /api/v1/providers/{id}", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return ok(), s.svc.RemoveProvider(r.Context(), r.PathValue("id"))
	})
	api("POST /api/v1/providers/{id}/reconnect", false, s.startReconnect)
	api("POST /api/v1/providers/{id}/confirm-login", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return ok(), s.svc.ConfirmLogin(r.PathValue("id"))
	})
	api("POST /api/v1/scrub", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		res, rep, err := s.svc.ScrubAll(r.Context(), 0.05)
		return map[string]any{"providers": res, "repair": rep}, err
	})
	api("POST /api/v1/repair", false, func(_ http.ResponseWriter, r *http.Request) (any, error) { return s.svc.Repair(r.Context()) })
	api("GET /api/v1/settings", false, func(http.ResponseWriter, *http.Request) (any, error) { return s.svc.GetSettings(), nil })
	api("PUT /api/v1/settings", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var in service.Settings
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return ok(), s.svc.UpdateSettings(in)
	})
	api("GET /api/v1/history", false, func(http.ResponseWriter, *http.Request) (any, error) {
		a, ev, err := s.svc.History(200)
		return map[string]any{"alerts": a, "events": ev}, err
	})
	api("POST /api/v1/keys/passphrase", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ Current, New string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		return s.svc.ChangePassphrase(r.Context(), in.Current, in.New)
	})
	api("POST /api/v1/keys/recovery", false, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		var in struct{ Current string }
		if err := decode(r, &in); err != nil {
			return nil, err
		}
		rk, res, err := s.svc.NewRecoveryKey(r.Context(), in.Current)
		return KeyResult{RecoveryKey: rk, RewrapResult: res}, err
	})
	api("GET /api/v1/doctor", false, func(_ http.ResponseWriter, r *http.Request) (any, error) { return s.svc.Doctor(r.Context()), nil })

	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if s.UI == nil || strings.HasPrefix(r.URL.Path, "/api/") {
			http.NotFound(w, r)
			return
		}
		if _, okSess := s.session(r); !okSess && !strings.HasPrefix(r.URL.Path, "/static/") {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, "<!doctype html><meta charset=utf-8><title>Waha Pool</title><p style=\"font:16px system-ui;margin:3em\">"+
				"Open the dashboard with <code>waha ui</code> (it signs you in with a one-time link).</p>")
			return
		}
		s.UI.ServeHTTP(w, r)
	})
	return s.secure(mux)
}

// secure adds headers and validates the Host header on every request.
func (s *Server) secure(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self' data:; "+
			"connect-src 'self'; font-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Cache-Control", "no-store")
		if !s.hostAllowed(r.Host) {
			http.Error(w, "invalid Host header", http.StatusMisdirectedRequest)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) hostAllowed(host string) bool {
	_, port, err := net.SplitHostPort(s.addr)
	if err != nil {
		return false
	}
	for _, h := range []string{"127.0.0.1", "localhost", "[::1]"} {
		if host == h+":"+port {
			return true
		}
	}
	return false
}

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	code := r.URL.Query().Get("code")
	s.mu.Lock()
	exp, okCode := s.codes[code]
	delete(s.codes, code) // one-time
	s.mu.Unlock()
	if !okCode || time.Now().After(exp) {
		http.Error(w, "This sign-in link has expired or was already used. Run `waha ui` again.", http.StatusUnauthorized)
		return
	}
	id := service.RandomToken(32)
	s.mu.Lock()
	s.sessions[id] = session{csrf: service.RandomToken(32), expires: time.Now().Add(12 * time.Hour)}
	s.mu.Unlock()
	// Not "Secure": the dashboard is plain HTTP on 127.0.0.1 only (never
	// exposed), and some browsers drop Secure cookies on loopback HTTP.
	http.SetCookie(w, &http.Cookie{Name: "waha_session", Value: id, Path: "/", HttpOnly: true, //nolint:gosec // see above
		SameSite: http.SameSiteStrictMode, MaxAge: 12 * 3600})
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// session returns the CSRF token for a request's session cookie.
func (s *Server) session(r *http.Request) (string, bool) {
	c, err := r.Cookie("waha_session")
	if err != nil {
		return "", false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, okS := s.sessions[c.Value]
	if !okS || time.Now().After(sess.expires) {
		delete(s.sessions, c.Value)
		return "", false
	}
	return sess.csrf, true
}

// CSRFToken returns the CSRF token of the request's session (for pages).
func (s *Server) CSRFToken(r *http.Request) string {
	csrf, _ := s.session(r)
	return csrf
}

func (s *Server) authorize(w http.ResponseWriter, r *http.Request, cliOnly bool) bool {
	if auth := r.Header.Get("Authorization"); strings.HasPrefix(auth, "Bearer ") {
		if subtle.ConstantTimeCompare([]byte(strings.TrimPrefix(auth, "Bearer ")), []byte(s.token)) == 1 {
			return true
		}
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "invalid token"})
		return false
	}
	if cliOnly {
		writeJSON(w, http.StatusForbidden, apiError{Error: "this operation is only available to the waha CLI"})
		return false
	}
	csrf, okS := s.session(r)
	if !okS {
		writeJSON(w, http.StatusUnauthorized, apiError{Error: "not signed in; run `waha ui`"})
		return false
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(csrf)) != 1 {
		writeJSON(w, http.StatusForbidden, apiError{Error: "missing or invalid CSRF token"})
		return false
	}
	return true
}

type apiError struct {
	Error   string `json:"error"`
	Confirm string `json:"confirm,omitempty"` // a warning that needs a typed confirmation
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusBadRequest
	var ce *service.ConfirmationError
	switch {
	case errors.As(err, &ce):
		writeJSON(w, http.StatusConflict, apiError{Error: "confirmation required", Confirm: ce.Warning})
		return
	case errors.Is(err, keys.ErrWrongSecret):
		status = http.StatusUnauthorized
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, config.ErrNotFound):
		status = http.StatusNotFound
	}
	writeJSON(w, status, apiError{Error: redact.Error(err)})
}

func decode(r *http.Request, v any) error {
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("bad request: %w", err)
	}
	return nil
}

// KeyResult is the answer to a key change.
type KeyResult struct {
	RecoveryKey string `json:"recovery_key,omitempty"` // shown once
	engine.RewrapResult
}

func ok() map[string]bool { return map[string]bool{"ok": true} }

func (s *Server) state(http.ResponseWriter, *http.Request) (any, error) {
	c := s.svc.Config()
	return map[string]any{"state": s.svc.State(), "language": c.UI.Language, "version": version.Get().Version}, nil
}

func (s *Server) setupBegin(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Passphrase string }
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	rk, err := s.svc.BeginSetup(in.Passphrase)
	return map[string]string{"recovery_key": rk}, err
}

func (s *Server) setupFinish(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct {
		Profile        string
		InstallService bool `json:"install_service"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	note, err := s.svc.FinishSetup(r.Context(), in.Profile, in.InstallService)
	return map[string]string{"note": note}, err
}

func (s *Server) recoveryFinish(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Secret string }
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return s.svc.FinishRecovery(r.Context(), in.Secret)
}

func (s *Server) unlock(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Secret string }
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	return ok(), s.svc.Unlock(r.Context(), in.Secret)
}

// startConnect connects a provider in the background (OAuth may wait for
// the user in the browser); the client polls the job.
func (s *Server) startConnect(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in service.ConnectRequest
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	id := service.RandomToken(8)
	job := &connectJob{Status: "pending"}
	s.mu.Lock()
	s.jobs[id] = job
	s.mu.Unlock()
	setup := s.svc.State() != service.Ready
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		svc := s.svc
		var res any
		var err error
		if setup {
			res, err = svc.SetupConnectWith(ctx, in, func(u string) {
				s.mu.Lock()
				job.AuthURL = u
				s.mu.Unlock()
			})
		} else {
			res, err = svc.AddProviderWith(ctx, in, func(u string) {
				s.mu.Lock()
				job.AuthURL = u
				s.mu.Unlock()
			})
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		var ce *service.ConfirmationError
		switch {
		case errors.As(err, &ce):
			job.Status, job.Warning = "confirm", ce.Warning
		case err != nil:
			job.Status, job.Error = "error", redact.Error(err)
		default:
			job.Status = "done"
			job.Provider, _ = json.Marshal(res)
		}
	}()
	return map[string]string{"job": id}, nil
}

// startReconnect renews a provider's credentials in the background.
func (s *Server) startReconnect(_ http.ResponseWriter, r *http.Request) (any, error) {
	var in struct{ Fields map[string]string }
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	jobID := service.RandomToken(8)
	job := &connectJob{Status: "pending"}
	s.mu.Lock()
	s.jobs[jobID] = job
	s.mu.Unlock()
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
		defer cancel()
		err := s.svc.ReconnectProvider(ctx, id, in.Fields, func(u string) {
			s.mu.Lock()
			job.AuthURL = u
			s.mu.Unlock()
		})
		s.mu.Lock()
		defer s.mu.Unlock()
		if err != nil {
			job.Status, job.Error = "error", redact.Error(err)
			return
		}
		job.Status = "done"
		job.Provider, _ = json.Marshal(map[string]string{"id": id})
	}()
	return map[string]string{"job": jobID}, nil
}

func (s *Server) connectStatus(_ http.ResponseWriter, r *http.Request) (any, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, okJ := s.jobs[r.PathValue("job")]
	if !okJ {
		return nil, fmt.Errorf("unknown job: %w", fs.ErrNotExist)
	}
	cp := *job
	return cp, nil
}

func (s *Server) upload(_ http.ResponseWriter, r *http.Request) (any, error) {
	dest := r.URL.Query().Get("path")
	mt := time.Now()
	if v, err := strconv.ParseInt(r.URL.Query().Get("mtime"), 10, 64); err == nil && v > 0 {
		mt = time.UnixMilli(v)
	}
	return s.svc.PutStream(r.Context(), dest, r.Body, mt)
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) (any, error) {
	p := r.URL.Query().Get("path")
	name := filepath.Base(p)
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''"+urlPathEscape(name))
	// Errors after the first byte can't change the status; the content is
	// verified per chunk before it is written, so a failure truncates.
	if err := s.svc.Get(r.Context(), p, w); err != nil {
		return nil, err
	}
	return nil, nil
}

func urlPathEscape(s string) string { return url.PathEscape(s) }
