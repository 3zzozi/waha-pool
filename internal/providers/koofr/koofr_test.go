package koofr

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// fakeKoofr mimics the Koofr REST endpoints the adapter uses.
type fakeKoofr struct {
	srv       *httptest.Server
	mu        sync.Mutex
	files     map[string][]byte // full path -> data
	folders   map[string]bool
	mods      map[string]time.Time
	totalMiB  int64
	tokens    int
	expireNow bool
}

func newFake(t *testing.T) *fakeKoofr {
	f := &fakeKoofr{files: map[string][]byte{}, folders: map[string]bool{"/": true}, mods: map[string]time.Time{}, totalMiB: 10 * 1024}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func kerr(w http.ResponseWriter, code int, msg string) {
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "Err", "message": msg}})
}

func (f *fakeKoofr) usedBytes() int64 {
	var n int64
	for _, d := range f.files {
		n += int64(len(d))
	}
	return n
}

func (f *fakeKoofr) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/token" {
		var c map[string]string
		_ = json.NewDecoder(r.Body).Decode(&c)
		if c["email"] != "me@example.com" || c["password"] != "app-pass" {
			kerr(w, 401, "bad credentials")
			return
		}
		f.tokens++
		_ = json.NewEncoder(w).Encode(map[string]any{"token": "t" + strconv.Itoa(f.tokens)})
		return
	}
	if r.Header.Get("Authorization") != "Token token=t"+strconv.Itoa(f.tokens) || f.expireNow {
		f.expireNow = false
		kerr(w, 401, "unauthorized")
		return
	}
	p := r.URL.Path
	q := r.URL.Query()
	switch {
	case p == "/api/v2/mounts":
		_ = json.NewEncoder(w).Encode(map[string]any{"mounts": []any{
			map[string]any{"id": "shared", "isPrimary": false},
			map[string]any{"id": "m1", "isPrimary": true, "spaceTotal": f.totalMiB, "spaceUsed": f.usedBytes() >> 20},
		}})
	case p == "/api/v2/mounts/m1":
		_ = json.NewEncoder(w).Encode(map[string]any{"id": "m1", "isPrimary": true, "spaceTotal": f.totalMiB, "spaceUsed": f.usedBytes() >> 20})
	case p == "/api/v2/mounts/m1/files/info":
		fp := q.Get("path")
		if f.folders[fp] {
			_ = json.NewEncoder(w).Encode(map[string]any{"name": path.Base(fp), "type": "dir"})
			return
		}
		d, ok := f.files[fp]
		if !ok {
			kerr(w, 404, "not found")
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"name": path.Base(fp), "type": "file", "size": len(d), "modified": f.mods[fp].UnixMilli()})
	case p == "/api/v2/mounts/m1/files/folder" && r.Method == http.MethodPost:
		var b map[string]string
		_ = json.NewDecoder(r.Body).Decode(&b)
		fp := path.Join(q.Get("path"), b["name"])
		if f.folders[fp] {
			kerr(w, 409, "exists")
			return
		}
		f.folders[fp] = true
		w.WriteHeader(http.StatusCreated)
	case p == "/api/v2/mounts/m1/files/list":
		dir := q.Get("path")
		if !f.folders[dir] {
			kerr(w, 404, "not found")
			return
		}
		var out []map[string]any
		for fp, d := range f.files {
			if path.Dir(fp) == dir {
				out = append(out, map[string]any{"name": path.Base(fp), "type": "file", "size": len(d), "modified": f.mods[fp].UnixMilli()})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
	case p == "/api/v2/mounts/m1/files/remove" && r.Method == http.MethodDelete:
		if _, ok := f.files[q.Get("path")]; !ok {
			kerr(w, 404, "not found")
			return
		}
		delete(f.files, q.Get("path"))
	case p == "/content/api/v2/mounts/m1/files/put" && r.Method == http.MethodPost:
		if q.Get("overwrite") != "true" || q.Get("autorename") != "false" {
			kerr(w, 400, "test fake requires overwrite=true&autorename=false")
			return
		}
		if !f.folders[q.Get("path")] {
			kerr(w, 404, "folder not found")
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			kerr(w, 400, "no file")
			return
		}
		d, _ := io.ReadAll(file)
		fp := path.Join(q.Get("path"), q.Get("filename"))
		if f.usedBytes()-int64(len(f.files[fp]))+int64(len(d)) > f.totalMiB<<20 {
			kerr(w, 413, "Quota exceeded")
			return
		}
		f.files[fp] = d
		f.mods[fp] = time.Now()
		_ = json.NewEncoder(w).Encode(map[string]any{"name": q.Get("filename"), "type": "file", "size": len(d)})
	case p == "/content/api/v2/mounts/m1/files/get":
		d, ok := f.files[q.Get("path")]
		if !ok {
			kerr(w, 404, "not found")
			return
		}
		status := 200
		if rh := r.Header.Get("Range"); rh != "" {
			s, e, _ := strings.Cut(strings.TrimPrefix(rh, "bytes="), "-")
			a, _ := strconv.Atoi(s)
			b := len(d) - 1
			if e != "" {
				b, _ = strconv.Atoi(e)
			}
			d, status = d[a:min(b+1, len(d))], 206
		}
		w.WriteHeader(status)
		_, _ = w.Write(d)
	default:
		kerr(w, 404, "no route "+p)
	}
}

func newProvider(t *testing.T, f *fakeKoofr) *Provider {
	t.Helper()
	p, err := New(Config{ID: "koofr-1", Email: "me@example.com", AppPassword: "app-pass", BaseURL: f.srv.URL, HTTPClient: f.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		f := newFake(t)
		f.totalMiB = 1
		return newProvider(t, f)
	}, providertest.Options{Capacity: 1 << 20, QuotaGranularity: 1 << 20})
}

func TestReloginOnExpiredToken(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	ctx := context.Background()
	if err := p.Put(ctx, "a", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.expireNow = true
	f.mu.Unlock()
	if _, err := p.Stat(ctx, "a"); err != nil {
		t.Fatalf("should log in again transparently: %v", err)
	}
	if f.tokens != 2 {
		t.Fatalf("tokens issued %d", f.tokens)
	}
}

func TestBadPasswordAndQuota(t *testing.T) {
	f := newFake(t)
	bad, _ := New(Config{ID: "k", Email: "me@example.com", AppPassword: "wrong", BaseURL: f.srv.URL, HTTPClient: f.srv.Client()})
	if err := bad.HealthCheck(context.Background()); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("bad password: %v", err)
	}
	p := newProvider(t, f)
	q, err := p.Quota(context.Background())
	if err != nil || q.Total != 10<<30 {
		t.Fatalf("quota %+v %v", q, err)
	}
	if _, err := New(Config{ID: "k", Email: "e", AppPassword: "p", Folder: "/"}); err == nil {
		t.Fatal("root folder must be rejected")
	}
}
