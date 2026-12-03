package b2

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // matches B2's checksum
	"encoding/hex"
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

// fakeB2 mimics the B2 Native API v4 operations the adapter uses.
type fakeB2 struct {
	t   *testing.T
	srv *httptest.Server
	mu  sync.Mutex

	versions   []version // all versions, any order
	seq        int
	token      string
	storageCap int64

	expireTokenOnce bool
	failUploadsOnce int // 503 on the next N uploads
	authCalls       int
	restrictBucket  bool
}

type version struct {
	name, id string
	data     []byte
	ts       int64
}

const (
	keyID  = "test-key-id"
	appKey = "test-app-key"
	bucket = "my-bucket"
	bktID  = "bkt123"
)

func newFake(t *testing.T) *fakeB2 {
	f := &fakeB2{t: t, token: "tok-1", restrictBucket: true}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func b2err(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"status": status, "code": code, "message": msg})
}

func (f *fakeB2) used() int64 {
	var n int64
	for _, v := range f.versions {
		n += int64(len(v.data))
	}
	return n
}

func (f *fakeB2) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	if p == "/b2api/v4/b2_authorize_account" {
		f.authCalls++
		user, pass, ok := r.BasicAuth()
		if !ok || user != keyID || pass != appKey {
			b2err(w, 401, "unauthorized", "bad key")
			return
		}
		f.token = fmt.Sprintf("tok-%d", f.authCalls)
		allowed := map[string]any{"capabilities": []string{"listFiles", "readFiles", "writeFiles", "deleteFiles"}, "buckets": []any{}}
		if f.restrictBucket {
			allowed["buckets"] = []any{map[string]any{"id": bktID, "name": bucket}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"accountId": "acct", "authorizationToken": f.token,
			"apiInfo": map[string]any{"storageApi": map[string]any{
				"apiUrl": f.srv.URL, "downloadUrl": f.srv.URL, "allowed": allowed,
			}},
		})
		return
	}
	if strings.HasPrefix(p, "/upload/") {
		f.upload(w, r)
		return
	}
	if r.Header.Get("Authorization") != f.token {
		b2err(w, 401, "bad_auth_token", "invalid token")
		return
	}
	if f.expireTokenOnce {
		f.expireTokenOnce = false
		b2err(w, 401, "expired_auth_token", "token expired")
		return
	}
	q := r.URL.Query()
	switch {
	case p == "/b2api/v4/b2_list_buckets":
		_ = json.NewEncoder(w).Encode(map[string]any{"buckets": []any{map[string]any{"bucketId": bktID, "bucketName": bucket}}})
	case p == "/b2api/v4/b2_get_upload_url":
		if q.Get("bucketId") != bktID {
			b2err(w, 400, "bad_bucket_id", "bad bucket")
			return
		}
		f.seq++
		_ = json.NewEncoder(w).Encode(map[string]any{"uploadUrl": fmt.Sprintf("%s/upload/%d", f.srv.URL, f.seq), "authorizationToken": "up-" + f.token})
	case p == "/b2api/v4/b2_list_file_names":
		f.listNames(w, q)
	case p == "/b2api/v4/b2_list_file_versions":
		var out []map[string]any
		for _, v := range f.sorted() {
			if strings.HasPrefix(v.name, q.Get("prefix")) && v.name >= q.Get("startFileName") {
				out = append(out, map[string]any{"fileName": v.name, "fileId": v.id, "contentLength": len(v.data), "uploadTimestamp": v.ts, "action": "upload"})
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"files": out})
	case p == "/b2api/v4/b2_delete_file_version":
		for i, v := range f.versions {
			if v.id == q.Get("fileId") && v.name == q.Get("fileName") {
				f.versions = append(f.versions[:i], f.versions[i+1:]...)
				_ = json.NewEncoder(w).Encode(map[string]any{"fileId": v.id, "fileName": v.name})
				return
			}
		}
		b2err(w, 400, "file_not_present", "no such version")
	case strings.HasPrefix(p, "/file/"+bucket+"/"):
		name, _ := url.PathUnescape(strings.TrimPrefix(r.URL.EscapedPath(), "/file/"+bucket+"/"))
		f.download(w, r, name)
	default:
		b2err(w, 404, "not_found", "no route "+p)
	}
}

// sorted returns versions by name, newest first within a name.
func (f *fakeB2) sorted() []version {
	vs := append([]version(nil), f.versions...)
	sort.Slice(vs, func(i, j int) bool {
		if vs[i].name != vs[j].name {
			return vs[i].name < vs[j].name
		}
		return vs[i].ts > vs[j].ts
	})
	return vs
}

func (f *fakeB2) latest(name string) (version, bool) {
	for _, v := range f.sorted() {
		if v.name == name {
			return v, true
		}
	}
	return version{}, false
}

func (f *fakeB2) listNames(w http.ResponseWriter, q url.Values) {
	max, _ := strconv.Atoi(q.Get("maxFileCount"))
	seen := map[string]bool{}
	var out []map[string]any
	var next any
	for _, v := range f.sorted() {
		if seen[v.name] || !strings.HasPrefix(v.name, q.Get("prefix")) || v.name < q.Get("startFileName") {
			continue
		}
		if len(out) == max {
			next = v.name
			break
		}
		seen[v.name] = true
		out = append(out, map[string]any{"fileName": v.name, "fileId": v.id, "contentLength": len(v.data), "uploadTimestamp": v.ts, "action": "upload"})
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"files": out, "nextFileName": next})
}

func (f *fakeB2) upload(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.Header.Get("Authorization"), "up-") {
		b2err(w, 401, "bad_auth_token", "bad upload token")
		return
	}
	if f.failUploadsOnce > 0 {
		f.failUploadsOnce--
		b2err(w, 503, "service_unavailable", "try another URL")
		return
	}
	if r.ContentLength < 0 {
		b2err(w, 411, "length_required", "no length")
		return
	}
	data, _ := io.ReadAll(r.Body)
	sum := sha1.Sum(data) //nolint:gosec // matches B2
	if r.Header.Get("X-Bz-Content-Sha1") != hex.EncodeToString(sum[:]) {
		b2err(w, 400, "bad_request", "sha1 mismatch")
		return
	}
	if f.storageCap > 0 && f.used()+int64(len(data)) > f.storageCap {
		b2err(w, 403, "storage_cap_exceeded", "Cannot upload files, storage cap exceeded.")
		return
	}
	name, err := url.PathUnescape(r.Header.Get("X-Bz-File-Name"))
	if err != nil {
		b2err(w, 400, "bad_request", "bad name")
		return
	}
	f.seq++
	v := version{name: name, id: fmt.Sprintf("fid%05d", f.seq), data: data, ts: time.Now().UnixMilli() + int64(f.seq)}
	f.versions = append(f.versions, v)
	_ = json.NewEncoder(w).Encode(map[string]any{"fileId": v.id, "fileName": v.name, "action": "upload"})
}

func (f *fakeB2) download(w http.ResponseWriter, r *http.Request, name string) {
	v, ok := f.latest(name)
	if !ok {
		if r.Method == http.MethodHead {
			w.WriteHeader(404)
			return
		}
		b2err(w, 404, "not_found", "File is not in B2 Cloud Storage")
		return
	}
	w.Header().Set("X-Bz-File-Id", v.id)
	w.Header().Set("X-Bz-Upload-Timestamp", strconv.FormatInt(v.ts, 10))
	data := v.data
	status := 200
	if rh := r.Header.Get("Range"); rh != "" {
		s, e, _ := strings.Cut(strings.TrimPrefix(rh, "bytes="), "-")
		a, _ := strconv.ParseInt(s, 10, 64)
		b := int64(len(data)) - 1
		if e != "" {
			b, _ = strconv.ParseInt(e, 10, 64)
		}
		if a >= int64(len(data)) {
			b2err(w, 416, "range_not_satisfiable", "bad range")
			return
		}
		b = min(b, int64(len(data))-1)
		data, status = data[a:b+1], 206
	}
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write(data)
	}
}

func newProvider(t *testing.T, f *fakeB2, capacity int64) *Provider {
	t.Helper()
	p, err := New(Config{ID: "b2-1", KeyID: keyID, ApplicationKey: appKey, Capacity: capacity, AuthURL: f.srv.URL, HTTPClient: f.srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestConformance(t *testing.T) {
	providertest.Run(t, func(t *testing.T) providers.Provider {
		return newProvider(t, newFake(t), 1<<20)
	}, providertest.Options{Capacity: 1 << 20, SkipQuotaEnforcement: true})
}

func TestReplaceKeepsOneVersionAndDeleteRemovesAll(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f, 1<<30)
	ctx := context.Background()
	for _, s := range []string{"one", "two", "three"} {
		if err := p.Put(ctx, "obj", strings.NewReader(s), int64(len(s))); err != nil {
			t.Fatal(err)
		}
	}
	if len(f.versions) != 1 || string(f.versions[0].data) != "three" {
		t.Fatalf("old versions still use space: %d versions", len(f.versions))
	}
	if err := p.Delete(ctx, "obj"); err != nil {
		t.Fatal(err)
	}
	if len(f.versions) != 0 {
		t.Fatal("delete left versions")
	}
	if f.versions == nil && !strings.HasPrefix("waha-pool/obj", p.cfg.Prefix) {
		t.Fatal("prefix")
	}
}

func TestReauthAndUploadRetry(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f, 1<<30)
	ctx := context.Background()
	_ = p.Put(ctx, "a", strings.NewReader("a"), 1)
	f.mu.Lock()
	f.expireTokenOnce = true
	f.failUploadsOnce = 2
	f.mu.Unlock()
	data := make([]byte, 5000)
	_, _ = rand.Read(data)
	if err := p.Put(ctx, "b", bytes.NewReader(data), int64(len(data))); err != nil {
		t.Fatal(err)
	}
	got, err := providers.ReadAll(ctx, p, "b")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("read back: %v", err)
	}
	if f.authCalls < 2 {
		t.Fatal("expired token should trigger re-authorization")
	}
}

func TestCapsAndBadKey(t *testing.T) {
	f := newFake(t)
	f.storageCap = 10
	p := newProvider(t, f, 1<<30)
	ctx := context.Background()
	if err := p.Put(ctx, "big", strings.NewReader(strings.Repeat("x", 20)), 20); !errors.Is(err, providers.ErrQuotaExceeded) {
		t.Fatalf("storage cap: %v", err)
	}
	bad, _ := New(Config{ID: "b", KeyID: "nope", ApplicationKey: "nope", Capacity: 1, AuthURL: f.srv.URL, HTTPClient: f.srv.Client()})
	if err := bad.HealthCheck(ctx); !errors.Is(err, providers.ErrUnauthorized) {
		t.Fatalf("bad key: %v", err)
	}
	if _, err := New(Config{ID: "b", KeyID: "k", ApplicationKey: "a"}); err == nil {
		t.Fatal("capacity must be required")
	}
}

func TestUnrestrictedKeyLooksUpBucket(t *testing.T) {
	f := newFake(t)
	f.restrictBucket = false
	p, _ := New(Config{ID: "b", KeyID: keyID, ApplicationKey: appKey, Bucket: bucket, Capacity: 1 << 20, AuthURL: f.srv.URL, HTTPClient: f.srv.Client()})
	if err := p.Put(context.Background(), "x", strings.NewReader("x"), 1); err != nil {
		t.Fatal(err)
	}
}

func TestQuotaIsUsageAgainstDeclaredCapacity(t *testing.T) {
	f := newFake(t)
	p := newProvider(t, f, 12345)
	_ = p.Put(context.Background(), "q", strings.NewReader("12345"), 5)
	q, err := p.Quota(context.Background())
	if err != nil || q.Used != 5 || q.Total != 12345 {
		t.Fatalf("%+v %v", q, err)
	}
}
