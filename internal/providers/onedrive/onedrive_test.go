package onedrive

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

// fakeGraph mimics the Graph endpoints for a OneDrive app folder.
type fakeGraph struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	items    map[string]*fitem // name -> item
	seq      int
	total    int64
	sessions map[string]*session
	noPerm   bool // permanentDelete unsupported
	bin      int  // items in the recycle bin
	leaked   bool // a bearer token reached a pre-authenticated URL
}

type fitem struct {
	id, name string
	data     []byte
	mod      time.Time
}

type session struct {
	name string
	got  []byte
}

func newFake(t *testing.T) *fakeGraph {
	f := &fakeGraph{t: t, items: map[string]*fitem{}, sessions: map[string]*session{}, total: 5 << 30}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func gerr(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": code}})
}

func (f *fakeGraph) used() int64 {
	var n int64
	for _, it := range f.items {
		n += int64(len(it.data))
	}
	return n
}

func (f *fakeGraph) meta(it *fitem) map[string]any {
	return map[string]any{"id": it.id, "name": it.name, "size": len(it.data), "lastModifiedDateTime": it.mod.UTC().Format(time.RFC3339), "file": map[string]any{}}
}

func (f *fakeGraph) store(w http.ResponseWriter, name string, data []byte) {
	old := 0
	if it, ok := f.items[name]; ok {
		old = len(it.data)
	}
	if f.used()-int64(old)+int64(len(data)) > f.total {
		gerr(w, http.StatusInsufficientStorage, "quotaLimitReached")
		return
	}
	it, ok := f.items[name]
	if !ok {
		f.seq++
		it = &fitem{id: fmt.Sprintf("ID%d", f.seq), name: name}
		f.items[name] = it
	}
	it.data, it.mod = data, time.Now()
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(f.meta(it))
}

func (f *fakeGraph) byID(id string) *fitem {
	for _, it := range f.items {
		if it.id == id {
			return it
		}
	}
	return nil
}

func (f *fakeGraph) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.EscapedPath()
	// Pre-authenticated URLs: must NOT carry the bearer token.
	if strings.HasPrefix(p, "/dl/") || strings.HasPrefix(p, "/up/") {
		if r.Header.Get("Authorization") != "" {
			f.leaked = true
		}
		if strings.HasPrefix(p, "/dl/") {
			it := f.items[strings.TrimPrefix(p, "/dl/")]
			if it == nil {
				gerr(w, 404, "itemNotFound")
				return
			}
			data := it.data
			if rh := r.Header.Get("Range"); rh != "" {
				s, e, _ := strings.Cut(strings.TrimPrefix(rh, "bytes="), "-")
				a, _ := strconv.Atoi(s)
				b := len(data) - 1
				if e != "" {
					b, _ = strconv.Atoi(e)
				}
				w.WriteHeader(206)
				_, _ = w.Write(data[a:min(b+1, len(data))])
				return
			}
			_, _ = w.Write(data)
			return
		}
		sid := strings.TrimPrefix(p, "/up/")
		s := f.sessions[sid]
		var a, b, total int
		_, _ = fmt.Sscanf(r.Header.Get("Content-Range"), "bytes %d-%d/%d", &a, &b, &total)
		body, _ := io.ReadAll(r.Body)
		if s == nil || a != len(s.got) || (len(body) != (b - a + 1)) {
			gerr(w, 416, "invalidRange")
			return
		}
		if (b-a+1)%(320<<10) != 0 && b+1 != total {
			gerr(w, 400, "fragmentNotMultipleOf320KiB")
			return
		}
		s.got = append(s.got, body...)
		if len(s.got) < total {
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`{"nextExpectedRanges":["` + strconv.Itoa(len(s.got)) + `-"]}`))
			return
		}
		delete(f.sessions, sid)
		f.store(w, s.name, s.got)
		return
	}
	if r.Header.Get("Authorization") != "Bearer test" {
		gerr(w, 401, "InvalidAuthenticationToken")
		return
	}
	const root = "/v1.0/me/drive/special/approot"
	switch {
	case p == "/v1.0/me/drive" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"quota": map[string]any{"total": f.total, "used": f.used(), "remaining": f.total - f.used()}})
	case p == root+"/children":
		var vals []map[string]any
		names := make([]string, 0, len(f.items))
		for n := range f.items {
			names = append(names, n)
		}
		sort.Strings(names)
		skip, _ := strconv.Atoi(r.URL.Query().Get("$skiptoken"))
		end := min(skip+2, len(names)) // small pages to exercise nextLink
		for _, n := range names[skip:end] {
			vals = append(vals, f.meta(f.items[n]))
		}
		resp := map[string]any{"value": vals}
		if end < len(names) {
			resp["@odata.nextLink"] = f.srv.URL + root + "/children?$skiptoken=" + strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(resp)
	case strings.HasPrefix(p, root+":/"):
		rest := strings.TrimPrefix(p, root+":/")
		esc, suffix, _ := strings.Cut(rest, ":")
		name, _ := url.PathUnescape(esc)
		switch {
		case suffix == "/content" && r.Method == http.MethodPut:
			if r.URL.Query().Get("@microsoft.graph.conflictBehavior") != "replace" {
				gerr(w, 409, "nameAlreadyExists")
				return
			}
			data, _ := io.ReadAll(r.Body)
			f.store(w, name, data)
		case suffix == "/content" && r.Method == http.MethodGet:
			if f.items[name] == nil {
				gerr(w, 404, "itemNotFound")
				return
			}
			w.Header().Set("Location", f.srv.URL+"/dl/"+name)
			w.WriteHeader(http.StatusFound)
		case suffix == "/createUploadSession":
			f.seq++
			sid := strconv.Itoa(f.seq)
			f.sessions[sid] = &session{name: name}
			_ = json.NewEncoder(w).Encode(map[string]any{"uploadUrl": f.srv.URL + "/up/" + sid})
		case suffix == "" && r.Method == http.MethodGet:
			it := f.items[name]
			if it == nil {
				gerr(w, 404, "itemNotFound")
				return
			}
			_ = json.NewEncoder(w).Encode(f.meta(it))
		default:
			gerr(w, 400, "badRoute")
		}
	case strings.HasPrefix(p, "/v1.0/me/drive/items/"):
		id, action, _ := strings.Cut(strings.TrimPrefix(p, "/v1.0/me/drive/items/"), "/")
		it := f.byID(id)
		if it == nil {
			gerr(w, 404, "itemNotFound")
			return
		}
		if action == "permanentDelete" {
			if f.noPerm {
				gerr(w, 400, "invalidRequest")
				return
			}
		} else {
			f.bin++
		}
		delete(f.items, it.name)
		w.WriteHeader(http.StatusNoContent)
	default:
		gerr(w, 404, "itemNotFound")
	}
}

type bearer struct{}

func (bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer test")
	return http.DefaultTransport.RoundTrip(r)
}

func newProvider(t *testing.T, f *fakeGraph) *Provider {
	t.Helper()
	p, err := New(Config{ID: "onedrive-1", HTTPClient: &http.Client{Transport: bearer{}}, BaseURL: f.srv.URL + "/v1.0"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		f := newFake(t)
		f.total = 1 << 20
		t.Cleanup(func() {
			if f.leaked {
				t.Error("bearer token was sent to a pre-authenticated URL")
			}
		})
		return newProvider(t, f)
	}, providertest.Options{Capacity: 1 << 20})
}

func TestLargeUploadUsesSessionWithoutToken(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	ctx := context.Background()
	data := make([]byte, simpleLimit+700_000)
	_, _ = rand.Read(data)
	if err := p.Put(ctx, "big", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	got, err := providers.ReadAll(ctx, p, "big")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("round trip: %v", err)
	}
	if f.leaked {
		t.Fatal("bearer token sent to the upload session URL")
	}
}

func TestDeleteFallsBackToRecycleBin(t *testing.T) {
	f := newFake(t)
	f.noPerm = true
	p := newProvider(t, f)
	ctx := context.Background()
	_ = p.Put(ctx, "x", strings.NewReader("x"), 1)
	if err := p.Delete(ctx, "x"); err != nil {
		t.Fatal(err)
	}
	if f.bin != 1 {
		t.Fatal("expected fallback delete")
	}
}

func TestUnauthorized(t *testing.T) {
	f := newFake(t)
	p, _ := New(Config{ID: "o", HTTPClient: &http.Client{}, BaseURL: f.srv.URL + "/v1.0"})
	if _, err := p.Quota(context.Background()); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("got %v", err)
	}
	if p.Capabilities().Activity != providers.ActivityLoginRequired {
		t.Fatal("OneDrive requires a yearly sign-in")
	}
}
