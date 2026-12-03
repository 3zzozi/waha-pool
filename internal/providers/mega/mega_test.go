package mega

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// fakeMEGAcmd emulates the mega-* commands with the output formats in
// MEGAcmd's user guide (formats the docs leave open are guesses that the
// live test must confirm).
type fakeMEGAcmd struct {
	mu       sync.Mutex
	loggedIn string
	session  string
	email    string
	files    map[string][]byte
	versions map[string]int
	total    int64
	calls    []string
	quotaOut bool
}

func newFake() *fakeMEGAcmd {
	return &fakeMEGAcmd{session: "sess-123", email: "me@example.com", files: map[string][]byte{}, versions: map[string]int{}, total: 20 << 30}
}

func (f *fakeMEGAcmd) used() int64 {
	var n int64
	for _, d := range f.files {
		n += int64(len(d))
	}
	return n
}

var errExit = errors.New("exit status 1")

func (f *fakeMEGAcmd) Run(ctx context.Context, cmd string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.calls = append(f.calls, cmd)
	if cmd == "login" {
		if len(args) == 1 && args[0] == f.session {
			f.loggedIn = f.email
			return []byte("Login complete as " + f.email + "\n"), nil
		}
		return []byte("Login failed: invalid session\n"), errExit
	}
	if f.loggedIn == "" {
		return []byte("[err: ] Not logged in.\n"), errExit
	}
	switch cmd {
	case "whoami":
		return []byte("Account e-mail: " + f.loggedIn + "\n"), nil
	case "session":
		return []byte(f.session + "\n"), nil
	case "mkdir":
		return nil, nil
	case "put":
		local, dst := args[len(args)-2], args[len(args)-1]
		data, err := os.ReadFile(local)
		if err != nil {
			return []byte("local file not found"), errExit
		}
		remote := path.Join(dst, filepath.Base(local))
		if f.used()-int64(len(f.files[remote]))+int64(len(data)) > f.total {
			return []byte("Upload failed: Storage quota exceeded\n"), errExit
		}
		if _, ok := f.files[remote]; ok {
			f.versions[remote]++
		}
		f.files[remote] = data
		return []byte("Upload finished: " + local + "\n"), nil
	case "get":
		data, ok := f.files[args[0]]
		if !ok {
			return []byte("[err: ] Couldn't find " + args[0] + "\n"), errExit
		}
		if f.quotaOut {
			return []byte("Transfer quota exceeded\n"), errExit
		}
		dst := filepath.Join(args[1], path.Base(args[0]))
		return []byte("Download finished: " + dst + "\n"), os.WriteFile(dst, data, 0o600)
	case "rm":
		target := args[len(args)-1]
		if _, ok := f.files[target]; !ok {
			return []byte("[err: ] Couldn't find " + target + "\n"), errExit
		}
		delete(f.files, target)
		delete(f.versions, target)
		return nil, nil
	case "deleteversions":
		delete(f.versions, args[len(args)-1])
		return nil, nil
	case "ls":
		target := args[len(args)-1]
		var names []string
		if _, ok := f.files[target]; ok {
			names = []string{target}
		} else {
			for n := range f.files {
				if path.Dir(n) == target {
					names = append(names, n)
				}
			}
		}
		if len(names) == 0 && strings.Count(target, "/") > 1 {
			return []byte("[err: ] Couldn't find " + target + "\n"), errExit
		}
		sort.Strings(names)
		var b strings.Builder
		b.WriteString("FLAGS VERS   SIZE  DATE                NAME\n")
		for _, n := range names {
			fmt.Fprintf(&b, "----    %d %8d  %s %s\n", f.versions[n]+1, len(f.files[n]), time.Now().UTC().Format("2006-01-02T15:04:05"), path.Base(n))
		}
		return []byte(b.String()), nil
	case "df":
		return []byte(fmt.Sprintf("USED STORAGE: %d %.2f%% of %d\n", f.used(), 100*float64(f.used())/float64(f.total), f.total)), nil
	}
	return []byte("unknown command"), errExit
}

func newProvider(t *testing.T, f *fakeMEGAcmd) *Provider {
	t.Helper()
	p, err := New(Config{ID: "mega-1", Email: "me@example.com", Session: "sess-123", Runner: f, TempDir: filepath.Join(t.TempDir(), "mega tmp")})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		f := newFake()
		f.total = 1 << 20
		return newProvider(t, f)
	}, providertest.Options{Capacity: 1 << 20})
}

func TestSessionResumeAndWrongAccount(t *testing.T) {
	f := newFake()
	p := newProvider(t, f)
	if err := p.HealthCheck(context.Background()); err != nil {
		t.Fatal(err)
	}
	if f.calls[0] != "whoami" || f.calls[1] != "login" {
		t.Fatalf("expected resume via session, calls: %v", f.calls)
	}
	other, _ := New(Config{ID: "m", Email: "someone@else.com", Session: "sess-123", Runner: f, TempDir: t.TempDir()})
	if err := other.HealthCheck(context.Background()); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("wrong account must be refused: %v", err)
	}
	bad, _ := New(Config{ID: "m", Email: "me@example.com", Session: "nope", Runner: newFake(), TempDir: t.TempDir()})
	if err := bad.HealthCheck(context.Background()); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("bad session: %v", err)
	}
}

func TestReplaceRemovesVersionsAndTempFiles(t *testing.T) {
	f := newFake()
	p := newProvider(t, f)
	ctx := context.Background()
	for _, s := range []string{"one", "two"} {
		if err := p.Put(ctx, "x", strings.NewReader(s), int64(len(s))); err != nil {
			t.Fatal(err)
		}
	}
	if f.versions["/waha-pool/x"] != 0 {
		t.Fatal("old versions keep using space")
	}
	entries, _ := os.ReadDir(p.cfg.TempDir)
	if len(entries) != 0 {
		t.Fatalf("temp files left behind: %v", entries)
	}
}

func TestTransferQuotaIsRateLimit(t *testing.T) {
	f := newFake()
	p := newProvider(t, f)
	ctx := context.Background()
	_ = p.Put(ctx, "y", strings.NewReader("y"), 1)
	f.quotaOut = true
	_, err := p.Get(ctx, "y", 0, -1)
	var rl *providers.RateLimitError
	if !errors.As(err, &rl) {
		t.Fatalf("transfer quota: %v", err)
	}
}

func TestCurrentSession(t *testing.T) {
	f := newFake()
	f.loggedIn = f.email
	s, err := CurrentSession(context.Background(), f)
	if err != nil || s != "sess-123" {
		t.Fatalf("%q %v", s, err)
	}
	f.loggedIn = ""
	if _, err := CurrentSession(context.Background(), f); err == nil {
		t.Fatal("not logged in must error")
	}
}
