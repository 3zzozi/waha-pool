// Package webdav exposes the pool as a WebDAV drive on 127.0.0.1, so it can
// be mounted in Finder, Explorer or a Linux file manager. Access needs a
// random per-start password, the Host header is validated, and reads and
// writes go through the same service methods as the CLI and dashboard.
package webdav

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	xwebdav "golang.org/x/net/webdav"

	"github.com/3zzozi/waha-pool/internal/service"
)

// User is the WebDAV user name.
const User = "waha"

// Server serves the pool over WebDAV.
type Server struct {
	svc      *service.Service
	password string
	addr     string
	tmpDir   string
	ln       net.Listener
}

// New returns a WebDAV server with a fresh random password.
func New(svc *service.Service, tmpDir string) *Server {
	return &Server{svc: svc, password: service.RandomToken(16), tmpDir: tmpDir}
}

// Password returns the per-start password.
func (s *Server) Password() string { return s.password }

// Addr returns the listening address.
func (s *Server) Addr() string { return s.addr }

// URL returns the address to mount.
func (s *Server) URL() string { return "http://" + s.addr + "/" }

// Listen binds to a loopback address only.
func (s *Server) Listen(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing to serve WebDAV on %q: only 127.0.0.1 is allowed", addr)
	}
	ln, err := (&net.ListenConfig{}).Listen(context.Background(), "tcp", addr)
	if err != nil {
		return err
	}
	s.ln, s.addr = ln, ln.Addr().String()
	return nil
}

// Handler returns the authenticated WebDAV handler.
func (s *Server) Handler() http.Handler {
	h := &xwebdav.Handler{FileSystem: &FS{svc: s.svc, tmp: s.tmpDir}, LockSystem: xwebdav.NewMemLS()}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, port, _ := net.SplitHostPort(s.addr)
		if r.Host != "127.0.0.1:"+port && r.Host != "localhost:"+port && r.Host != "[::1]:"+port {
			http.Error(w, "invalid Host header", http.StatusMisdirectedRequest)
			return
		}
		u, p, ok := r.BasicAuth()
		if !ok || subtle.ConstantTimeCompare([]byte(u), []byte(User)) != 1 || subtle.ConstantTimeCompare([]byte(p), []byte(s.password)) != 1 {
			w.Header().Set("WWW-Authenticate", `Basic realm="Waha Pool"`)
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		h.ServeHTTP(w, r)
	})
}

// Serve serves until ctx is canceled.
func (s *Server) Serve(ctx context.Context) error {
	srv := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() { //nolint:gosec // shutdown must outlive the canceled serve context
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.Serve(s.ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// FS adapts the service to webdav.FileSystem.
type FS struct {
	svc *service.Service
	tmp string
}

// junk are OS metadata files that are accepted and discarded rather than
// stored in the pool.
func junk(name string) bool {
	b := path.Base(name)
	return b == ".DS_Store" || strings.HasPrefix(b, "._") || b == "Thumbs.db" || b == "desktop.ini" || b == service.DirMarker
}

func (f *FS) Mkdir(ctx context.Context, name string, _ os.FileMode) error {
	if _, err := f.svc.Stat(name); err == nil {
		return os.ErrExist
	}
	return f.svc.Mkdir(ctx, name)
}

func (f *FS) RemoveAll(ctx context.Context, name string) error {
	if junk(name) {
		return nil
	}
	_, err := f.svc.Remove(ctx, name, true)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func (f *FS) Rename(ctx context.Context, oldName, newName string) error {
	if junk(newName) {
		return f.RemoveAll(ctx, oldName)
	}
	_, err := f.svc.Rename(ctx, oldName, newName)
	return err
}

func (f *FS) Stat(_ context.Context, name string) (os.FileInfo, error) {
	if junk(name) {
		return nil, os.ErrNotExist
	}
	e, err := f.svc.Stat(name)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, os.ErrNotExist
		}
		return nil, err
	}
	return info{e}, nil
}

func (f *FS) OpenFile(ctx context.Context, name string, flag int, _ os.FileMode) (xwebdav.File, error) {
	if flag&(os.O_WRONLY|os.O_RDWR|os.O_CREATE|os.O_TRUNC) != 0 {
		if err := os.MkdirAll(f.tmp, 0o700); err != nil {
			return nil, err
		}
		tmp, err := os.CreateTemp(f.tmp, "dav-")
		if err != nil {
			return nil, err
		}
		return &writeFile{fs: f, name: name, tmp: tmp, ctx: context.WithoutCancel(ctx)}, nil
	}
	e, err := f.svc.Stat(name)
	if err != nil || junk(name) {
		return nil, os.ErrNotExist
	}
	if e.IsDir {
		return &dirFile{fs: f, entry: e}, nil
	}
	return &readFile{fs: f, entry: e, ctx: context.WithoutCancel(ctx)}, nil
}

type info struct{ e service.Entry }

func (i info) Name() string       { return i.e.Name }
func (i info) Size() int64        { return i.e.Size }
func (i info) ModTime() time.Time { return i.e.ModTime }
func (i info) IsDir() bool        { return i.e.IsDir }
func (i info) Sys() any           { return nil }
func (i info) Mode() fs.FileMode {
	if i.e.IsDir {
		return fs.ModeDir | 0o755
	}
	return 0o644
}

type dirFile struct {
	fs    *FS
	entry service.Entry
	read  bool
}

func (d *dirFile) Close() error                   { return nil }
func (d *dirFile) Read([]byte) (int, error)       { return 0, errors.New("is a directory") }
func (d *dirFile) Seek(int64, int) (int64, error) { return 0, errors.New("is a directory") }
func (d *dirFile) Write([]byte) (int, error)      { return 0, errors.New("is a directory") }
func (d *dirFile) Stat() (os.FileInfo, error)     { return info{d.entry}, nil }
func (d *dirFile) Readdir(count int) ([]fs.FileInfo, error) {
	if d.read {
		if count > 0 {
			return nil, io.EOF
		}
		return nil, nil
	}
	d.read = true
	entries, err := d.fs.svc.List(d.entry.Path)
	if err != nil {
		return nil, err
	}
	out := make([]fs.FileInfo, 0, len(entries))
	for _, e := range entries {
		if !junk(e.Name) {
			out = append(out, info{e})
		}
	}
	return out, nil
}

// readFile downloads the file into a private temp file on first access, so
// clients can seek (range requests).
type readFile struct {
	fs    *FS
	entry service.Entry
	ctx   context.Context
	once  sync.Once
	tmp   *os.File
	err   error
}

func (r *readFile) load() error {
	r.once.Do(func() {
		if err := os.MkdirAll(r.fs.tmp, 0o700); err != nil {
			r.err = err
			return
		}
		f, err := os.CreateTemp(r.fs.tmp, "dav-read-")
		if err != nil {
			r.err = err
			return
		}
		_ = os.Remove(f.Name()) // unlinked: gone when closed (on Unix)
		if err := r.fs.svc.Get(r.ctx, r.entry.Path, f); err != nil {
			_ = f.Close()
			r.err = err
			return
		}
		_, r.err = f.Seek(0, io.SeekStart)
		r.tmp = f
	})
	return r.err
}

func (r *readFile) Read(p []byte) (int, error) {
	if err := r.load(); err != nil {
		return 0, err
	}
	return r.tmp.Read(p)
}

func (r *readFile) Seek(off int64, whence int) (int64, error) {
	if whence == io.SeekEnd && off == 0 && r.tmp == nil {
		return r.entry.Size, nil // size probe without downloading
	}
	if err := r.load(); err != nil {
		return 0, err
	}
	return r.tmp.Seek(off, whence)
}

func (r *readFile) Close() error {
	if r.tmp != nil {
		name := r.tmp.Name()
		err := r.tmp.Close()
		_ = os.Remove(filepath.Clean(name))
		return err
	}
	return nil
}

func (r *readFile) Write([]byte) (int, error)          { return 0, errors.New("read-only handle") }
func (r *readFile) Readdir(int) ([]fs.FileInfo, error) { return nil, errors.New("not a directory") }
func (r *readFile) Stat() (os.FileInfo, error)         { return info{r.entry}, nil }

// writeFile spools to a private temp file and stores it on Close.
type writeFile struct {
	fs   *FS
	name string
	tmp  *os.File
	ctx  context.Context
	size int64
}

func (w *writeFile) Write(p []byte) (int, error) {
	n, err := w.tmp.Write(p)
	w.size += int64(n)
	return n, err
}

func (w *writeFile) Seek(off int64, whence int) (int64, error) { return w.tmp.Seek(off, whence) }
func (w *writeFile) Read([]byte) (int, error)                  { return 0, errors.New("write-only handle") }
func (w *writeFile) Readdir(int) ([]fs.FileInfo, error)        { return nil, errors.New("not a directory") }
func (w *writeFile) Stat() (os.FileInfo, error) {
	return info{service.Entry{Name: path.Base(w.name), Path: w.name, Size: w.size, ModTime: time.Now()}}, nil
}

func (w *writeFile) Close() error {
	defer func() { _ = os.Remove(w.tmp.Name()) }()
	if _, err := w.tmp.Seek(0, io.SeekStart); err != nil {
		_ = w.tmp.Close()
		return err
	}
	if junk(w.name) {
		return w.tmp.Close()
	}
	_, err := w.fs.svc.PutStream(w.ctx, w.name, w.tmp, time.Now())
	return errors.Join(err, w.tmp.Close())
}
