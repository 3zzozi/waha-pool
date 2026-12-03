package box

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

type fakeBox struct {
	srv     *httptest.Server
	mu      sync.Mutex
	items   map[string]*fitem // id -> item
	trash   map[string]*fitem
	seq     int
	space   int64
	leaked  bool
	folders int
}

type fitem struct {
	id, name, parent, typ string
	data                  []byte
	mod                   time.Time
}

func newFake(t *testing.T) *fakeBox {
	f := &fakeBox{items: map[string]*fitem{}, trash: map[string]*fitem{}, space: 10 << 30}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func berr(w http.ResponseWriter, status int, code string) {
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"type": "error", "status": status, "code": code, "message": code})
}

func (f *fakeBox) used() int64 {
	var n int64
	for _, it := range f.items {
		n += int64(len(it.data))
	}
	for _, it := range f.trash {
		n += int64(len(it.data)) // trash still uses space
	}
	return n
}

func (f *fakeBox) meta(it *fitem) map[string]any {
	return map[string]any{"type": it.typ, "id": it.id, "name": it.name, "size": len(it.data), "modified_at": it.mod.UTC().Format(time.RFC3339)}
}

func (f *fakeBox) find(parent, name string) *fitem {
	for _, it := range f.items {
		if it.parent == parent && strings.EqualFold(it.name, name) {
			return it
		}
	}
	return nil
}

func (f *fakeBox) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	if strings.HasPrefix(p, "/dl/") {
		if r.Header.Get("Authorization") != "" {
			f.leaked = true
		}
		it := f.items[strings.TrimPrefix(p, "/dl/")]
		d := it.data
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
		berr(w, 401, "unauthorized")
		return
	}
	switch {
	case p == "/2.0/users/me":
		_ = json.NewEncoder(w).Encode(map[string]any{"space_amount": f.space, "space_used": f.used(), "max_upload_size": 250 << 20})
	case p == "/2.0/folders" && r.Method == http.MethodPost:
		var b struct {
			Name   string            `json:"name"`
			Parent map[string]string `json:"parent"`
		}
		_ = json.NewDecoder(r.Body).Decode(&b)
		if f.find(b.Parent["id"], b.Name) != nil {
			berr(w, 409, "item_name_in_use")
			return
		}
		f.seq++
		f.folders++
		it := &fitem{id: fmt.Sprint(f.seq), name: b.Name, parent: b.Parent["id"], typ: "folder", mod: time.Now()}
		f.items[it.id] = it
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(f.meta(it))
	case strings.HasPrefix(p, "/2.0/folders/") && strings.HasSuffix(p, "/items"):
		parent := strings.TrimSuffix(strings.TrimPrefix(p, "/2.0/folders/"), "/items")
		var list []*fitem
		for _, it := range f.items {
			if it.parent == parent {
				list = append(list, it)
			}
		}
		sort.Slice(list, func(i, j int) bool { return list[i].id < list[j].id })
		start, _ := strconv.Atoi(r.URL.Query().Get("marker"))
		end := min(start+2, len(list))
		var entries []any
		for _, it := range list[start:end] {
			entries = append(entries, f.meta(it))
		}
		next := ""
		if end < len(list) {
			next = strconv.Itoa(end)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": entries, "next_marker": next})
	case p == "/upload/files/content" || (strings.HasPrefix(p, "/upload/files/") && strings.HasSuffix(p, "/content")):
		mr, err := r.MultipartReader()
		if err != nil {
			berr(w, 400, "bad_request")
			return
		}
		part, _ := mr.NextPart()
		if part.FormName() != "attributes" {
			berr(w, 400, "metadata_after_file_contents")
			return
		}
		var attrs struct {
			Name   string            `json:"name"`
			Parent map[string]string `json:"parent"`
		}
		_ = json.NewDecoder(part).Decode(&attrs)
		part, _ = mr.NextPart()
		data, _ := io.ReadAll(part)
		var it *fitem
		if p == "/upload/files/content" {
			if f.find(attrs.Parent["id"], attrs.Name) != nil {
				berr(w, 409, "item_name_in_use")
				return
			}
			f.seq++
			it = &fitem{id: fmt.Sprint(f.seq), name: attrs.Name, parent: attrs.Parent["id"], typ: "file"}
		} else {
			it = f.items[strings.TrimSuffix(strings.TrimPrefix(p, "/upload/files/"), "/content")]
			if it == nil {
				berr(w, 404, "not_found")
				return
			}
		}
		old := 0
		if f.items[it.id] != nil {
			old = len(it.data)
		}
		if f.used()-int64(old)+int64(len(data)) > f.space {
			berr(w, 507, "storage_limit_exceeded")
			return
		}
		it.data, it.mod = data, time.Now()
		f.items[it.id] = it
		w.WriteHeader(201)
		_ = json.NewEncoder(w).Encode(map[string]any{"entries": []any{f.meta(it)}})
	case strings.HasPrefix(p, "/2.0/files/") && strings.HasSuffix(p, "/content"):
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/2.0/files/"), "/content")
		if f.items[id] == nil {
			berr(w, 404, "not_found")
			return
		}
		w.Header().Set("Location", f.srv.URL+"/dl/"+id)
		w.WriteHeader(http.StatusFound)
	case strings.HasPrefix(p, "/2.0/files/") && strings.HasSuffix(p, "/trash") && r.Method == http.MethodDelete:
		id := strings.TrimSuffix(strings.TrimPrefix(p, "/2.0/files/"), "/trash")
		if f.trash[id] == nil {
			berr(w, 404, "not_trashed")
			return
		}
		delete(f.trash, id)
		w.WriteHeader(204)
	case strings.HasPrefix(p, "/2.0/files/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(p, "/2.0/files/")
		it := f.items[id]
		if it == nil {
			berr(w, 404, "not_found")
			return
		}
		delete(f.items, id)
		f.trash[id] = it
		w.WriteHeader(204)
	default:
		berr(w, 404, "not_found")
	}
}

type bearer struct{}

func (bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer test")
	return http.DefaultTransport.RoundTrip(r)
}

func newProvider(t *testing.T, f *fakeBox) *Provider {
	p, err := New(Config{ID: "box-1", HTTPClient: &http.Client{Transport: bearer{}}, APIURL: f.srv.URL + "/2.0", UploadURL: f.srv.URL + "/upload"})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		f := newFake(t)
		f.space = 1 << 20
		t.Cleanup(func() {
			if f.leaked {
				t.Error("bearer token sent to the download URL")
			}
		})
		return newProvider(t, f)
	}, providertest.Options{Capacity: 1 << 20})
}

func TestDeleteEmptiesTrashAndFolderReused(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f)
	ctx := context.Background()
	_ = p.Put(ctx, "a", strings.NewReader("abc"), 3)
	if err := p.Delete(ctx, "a"); err != nil {
		t.Fatal(err)
	}
	if len(f.trash) != 0 || f.used() != 0 {
		t.Fatal("deleted file still uses space in the trash")
	}
	// Another adapter (after restart) reuses the existing folder.
	p2 := newProvider(t, f)
	if err := p2.Put(ctx, "b", strings.NewReader("b"), 1); err != nil {
		t.Fatal(err)
	}
	if f.folders != 1 {
		t.Fatalf("%d folders created", f.folders)
	}
}

func TestStaleIndexConflictRecovers(t *testing.T) {
	f := newFake(t)
	p1 := newProvider(t, f)
	p2 := newProvider(t, f)
	ctx := context.Background()
	_, _ = p2.Stat(ctx, "zzz") // p2 loads an empty index
	_ = p1.Put(ctx, "same", strings.NewReader("one"), 3)
	if err := p2.Put(ctx, "same", strings.NewReader("two"), 3); err != nil {
		t.Fatalf("conflict should be resolved by re-reading the folder: %v", err)
	}
	got, _ := providers.ReadAll(ctx, p1, "same")
	if string(got) != "two" {
		t.Fatalf("got %q", got)
	}
}

func TestUnauthorized(t *testing.T) {
	f := newFake(t)
	bad, _ := New(Config{ID: "b", HTTPClient: &http.Client{}, APIURL: f.srv.URL + "/2.0", UploadURL: f.srv.URL + "/upload"})
	if _, err := bad.Quota(context.Background()); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("%v", err)
	}
}
