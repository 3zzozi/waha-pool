package pcloud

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

type fakePCloud struct {
	srv     *httptest.Server
	mu      sync.Mutex
	files   map[string][]byte // full path
	mods    map[string]time.Time
	folders map[string]int64
	quota   int64
	seq     int64
	limited int
}

func newFake(t *testing.T) *fakePCloud {
	f := &fakePCloud{files: map[string][]byte{}, mods: map[string]time.Time{}, folders: map[string]int64{"/": 0}, quota: 10 << 30}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func pc(w http.ResponseWriter, v map[string]any) {
	if _, ok := v["result"]; !ok {
		v["result"] = 0
	}
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fakePCloud) used() int64 {
	var n int64
	for _, d := range f.files {
		n += int64(len(d))
	}
	return n
}

func (f *fakePCloud) folderPath(id int64) string {
	for p, fid := range f.folders {
		if fid == id {
			return p
		}
	}
	return ""
}

func (f *fakePCloud) fileMeta(p string) map[string]any {
	return map[string]any{"name": path.Base(p), "size": len(f.files[p]), "isfolder": false, "fileid": 7,
		"modified": f.mods[p].Format(time.RFC1123Z)}
}

func (f *fakePCloud) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if strings.HasPrefix(r.URL.Path, "/dl") {
		if r.Header.Get("Authorization") != "" {
			http.Error(w, "token leaked to download host", 400)
			return
		}
		d := f.files[strings.TrimPrefix(r.URL.Path, "/dl")]
		if rh := r.Header.Get("Range"); rh != "" {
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
		return
	}
	if r.Header.Get("Authorization") != "Bearer test" {
		pc(w, map[string]any{"result": 1000, "error": "Log in required."})
		return
	}
	if f.limited > 0 {
		f.limited--
		pc(w, map[string]any{"result": 4000, "error": "Too many login tries from this IP address."})
		return
	}
	q := r.URL.Query()
	switch r.URL.Path {
	case "/userinfo":
		pc(w, map[string]any{"quota": f.quota, "usedquota": f.used()})
	case "/createfolderifnotexists":
		p := q.Get("path")
		if _, ok := f.folders[p]; !ok {
			f.seq++
			f.folders[p] = f.seq
		}
		pc(w, map[string]any{"created": true, "metadata": map[string]any{"name": path.Base(p), "isfolder": true, "folderid": f.folders[p]}})
	case "/uploadfile":
		dir := f.folderPath(mustInt(q.Get("folderid")))
		if dir == "" {
			pc(w, map[string]any{"result": 2005, "error": "Directory does not exist."})
			return
		}
		file, _, err := r.FormFile("file")
		if err != nil {
			pc(w, map[string]any{"result": 2001, "error": "no file"})
			return
		}
		d, _ := io.ReadAll(file)
		p := path.Join(dir, q.Get("filename"))
		if f.used()-int64(len(f.files[p]))+int64(len(d)) > f.quota {
			pc(w, map[string]any{"result": 2008, "error": "User is over quota."})
			return
		}
		f.files[p], f.mods[p] = d, time.Now()
		pc(w, map[string]any{"fileids": []int{7}, "metadata": []any{f.fileMeta(p)}})
	case "/stat":
		if _, ok := f.files[q.Get("path")]; !ok {
			pc(w, map[string]any{"result": 2009, "error": "File not found."})
			return
		}
		pc(w, map[string]any{"metadata": f.fileMeta(q.Get("path"))})
	case "/getfilelink":
		if _, ok := f.files[q.Get("path")]; !ok {
			pc(w, map[string]any{"result": 2009, "error": "File not found."})
			return
		}
		pc(w, map[string]any{"hosts": []string{strings.TrimPrefix(f.srv.URL, "http://")}, "path": "/dl" + q.Get("path"), "expires": "x"})
	case "/deletefile":
		if _, ok := f.files[q.Get("path")]; !ok {
			pc(w, map[string]any{"result": 2009, "error": "File not found."})
			return
		}
		delete(f.files, q.Get("path"))
		pc(w, map[string]any{"metadata": map[string]any{"isdeleted": true}})
	case "/listfolder":
		dir := f.folderPath(mustInt(q.Get("folderid")))
		var contents []any
		for p := range f.files {
			if path.Dir(p) == dir {
				contents = append(contents, f.fileMeta(p))
			}
		}
		pc(w, map[string]any{"metadata": map[string]any{"contents": contents, "isfolder": true}})
	default:
		pc(w, map[string]any{"result": 2000, "error": "unknown method"})
	}
}

func mustInt(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }

type bearer struct{}

func (bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer test")
	return http.DefaultTransport.RoundTrip(r)
}

func newProvider(t *testing.T, f *fakePCloud) *Provider {
	p, err := New(Config{ID: "pcloud-1", HTTPClient: &http.Client{Transport: bearer{}}, BaseURL: f.srv.URL, Plain: f.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		f := newFake(t)
		f.quota = 1 << 20
		return newProvider(t, f)
	}, providertest.Options{Capacity: 1 << 20})
}

func TestErrorCodes(t *testing.T) {
	f := newFake(t)
	f.limited = 1
	p := newProvider(t, f)
	var rl *providers.RateLimitError
	if _, err := p.Quota(context.Background()); !errors.As(err, &rl) {
		t.Fatalf("4000: %v", err)
	}
	bad, _ := New(Config{ID: "x", HTTPClient: &http.Client{}, BaseURL: f.srv.URL})
	if _, err := bad.Quota(context.Background()); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("1000: %v", err)
	}
	if _, err := New(Config{ID: "x", HTTPClient: &http.Client{}, APIHost: "evil.example.com"}); err == nil {
		t.Fatal("unknown API host must be rejected")
	}
	if TokenURL("eapi.pcloud.com") != "https://eapi.pcloud.com/oauth2_token" || TokenURL("attacker.example") != "https://api.pcloud.com/oauth2_token" {
		t.Fatal("token URL must only use official hosts")
	}
}
