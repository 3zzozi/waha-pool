package dropbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

type fakeDropbox struct {
	srv       *httptest.Server
	mu        sync.Mutex
	files     map[string][]byte // "/name"
	mods      map[string]time.Time
	allocated int64
	ignoreRng bool // emulate a server that ignores Range
	throttle  int
}

func newFake(t *testing.T) *fakeDropbox {
	f := &fakeDropbox{files: map[string][]byte{}, mods: map[string]time.Time{}, allocated: 2 << 30}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func dberr(w http.ResponseWriter, status int, summary string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error_summary": summary, "error": map[string]any{}})
}

func (f *fakeDropbox) used() int64 {
	var n int64
	for _, d := range f.files {
		n += int64(len(d))
	}
	return n
}

func (f *fakeDropbox) meta(p string) map[string]any {
	return map[string]any{".tag": "file", "name": strings.TrimPrefix(p, "/"), "id": "id:" + p, "size": len(f.files[p]),
		"server_modified": f.mods[p].UTC().Format(time.RFC3339)}
}

func (f *fakeDropbox) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer test" {
		dberr(w, 401, "invalid_access_token/")
		return
	}
	if f.throttle > 0 {
		f.throttle--
		w.Header().Set("Retry-After", "3")
		dberr(w, 429, "too_many_requests/")
		return
	}
	var arg map[string]any
	if h := r.Header.Get("Dropbox-API-Arg"); h != "" {
		_ = json.Unmarshal([]byte(h), &arg)
	} else if r.Header.Get("Content-Type") == "application/json" {
		_ = json.NewDecoder(r.Body).Decode(&arg)
	}
	p, _ := arg["path"].(string)
	switch r.URL.Path {
	case "/2/files/upload":
		if arg["mode"] != "overwrite" || arg["autorename"] != false {
			dberr(w, 400, "bad mode")
			return
		}
		data, _ := io.ReadAll(r.Body)
		if f.used()-int64(len(f.files[p]))+int64(len(data)) > f.allocated {
			dberr(w, 409, "path/insufficient_space/..")
			return
		}
		f.files[p], f.mods[p] = data, time.Now()
		_ = json.NewEncoder(w).Encode(f.meta(p))
	case "/2/files/download":
		d, ok := f.files[p]
		if !ok {
			dberr(w, 409, "path/not_found/..")
			return
		}
		if rh := r.Header.Get("Range"); rh != "" && !f.ignoreRng {
			s, e, _ := strings.Cut(strings.TrimPrefix(rh, "bytes="), "-")
			a, _ := strconv.Atoi(s)
			b := len(d) - 1
			if e != "" {
				b, _ = strconv.Atoi(e)
			}
			w.WriteHeader(206)
			_, _ = w.Write(d[a:min(b+1, len(d))])
			return
		}
		_, _ = w.Write(d)
	case "/2/files/get_metadata":
		if _, ok := f.files[p]; !ok {
			dberr(w, 409, "path/not_found/.")
			return
		}
		_ = json.NewEncoder(w).Encode(f.meta(p))
	case "/2/files/delete_v2":
		if _, ok := f.files[p]; !ok {
			dberr(w, 409, "path_lookup/not_found/.")
			return
		}
		delete(f.files, p)
		_ = json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{}})
	case "/2/files/list_folder", "/2/files/list_folder/continue":
		names := make([]string, 0, len(f.files))
		for n := range f.files {
			names = append(names, n)
		}
		sort.Strings(names)
		start := 0
		if c, ok := arg["cursor"].(string); ok {
			start, _ = strconv.Atoi(c)
		}
		end := min(start+3, len(names))
		var entries []map[string]any
		for _, n := range names[start:end] {
			entries = append(entries, f.meta(n))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": entries, "cursor": strconv.Itoa(end), "has_more": end < len(names)})
	case "/2/users/get_space_usage":
		_ = json.NewEncoder(w).Encode(map[string]any{"used": f.used(), "allocation": map[string]any{".tag": "individual", "allocated": f.allocated}})
	default:
		dberr(w, 404, "no route")
	}
}

type bearer struct{}

func (bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer test")
	return http.DefaultTransport.RoundTrip(r)
}

func newProvider(t *testing.T, f *fakeDropbox) *Provider {
	p, err := New(Config{ID: "dropbox-1", HTTPClient: &http.Client{Transport: bearer{}}, APIURL: f.srv.URL, ContentURL: f.srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		f := newFake(t)
		f.allocated = 1 << 20
		return newProvider(t, f)
	}, providertest.Options{Capacity: 1 << 20})
}

func TestRangeEmulatedWhenServerIgnoresIt(t *testing.T) {
	f := newFake(t)
	f.ignoreRng = true
	p := newProvider(t, f)
	ctx := context.Background()
	_ = p.Put(ctx, "r", strings.NewReader("0123456789"), 10)
	rc, err := p.Get(ctx, "r", 3, 4)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(rc)
	if string(b) != "3456" {
		t.Fatalf("got %q", b)
	}
}

func TestRateLimitAndAuth(t *testing.T) {
	f := newFake(t)
	f.throttle = 1
	p := newProvider(t, f)
	_, err := p.Quota(context.Background())
	var rl *providers.RateLimitError
	if !errors.As(err, &rl) || rl.RetryAfter != 3*time.Second {
		t.Fatalf("429: %v", err)
	}
	bad, _ := New(Config{ID: "d", HTTPClient: &http.Client{}, APIURL: f.srv.URL, ContentURL: f.srv.URL})
	if _, err := bad.Quota(context.Background()); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("401: %v", err)
	}
}
