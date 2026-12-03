package gdrive

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDrive mimics the parts of the Drive v3 REST API the adapter uses.
type fakeDrive struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	files    map[string]*fakeFile
	seq      int
	limit    int64
	sessions map[string]*session

	rateLimitNext    int  // fail the next N requests with 403 userRateLimitExceeded
	breakNextUpload  bool // accept only half of the next resumable PUT, then 503
	requests         int
	resumableUploads int
}

type fakeFile struct {
	id, name, mime string
	parents        []string
	data           []byte
	created, mod   time.Time
}

type session struct {
	fileID string // "" for create
	meta   map[string]any
	total  int64
	got    []byte
}

func newFakeDrive(t *testing.T) *fakeDrive {
	f := &fakeDrive{t: t, files: map[string]*fakeFile{}, sessions: map[string]*session{}, limit: 15 << 30}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeDrive) client() *http.Client {
	return &http.Client{Transport: bearer{http.DefaultTransport}}
}

type bearer struct{ rt http.RoundTripper }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer test-access")
	return b.rt.RoundTrip(r)
}

func jsonErr(w http.ResponseWriter, code int, reason, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": code, "message": msg, "errors": []map[string]any{{"reason": reason}}}})
}

func (f *fakeDrive) used() int64 {
	var n int64
	for _, x := range f.files {
		n += int64(len(x.data))
	}
	return n
}

func (f *fakeDrive) meta(x *fakeFile) map[string]any {
	return map[string]any{"id": x.id, "name": x.name, "mimeType": x.mime, "size": strconv.Itoa(len(x.data)),
		"modifiedTime": x.mod.Format(time.RFC3339Nano), "createdTime": x.created.Format(time.RFC3339Nano)}
}

func (f *fakeDrive) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.requests++
	if r.Header.Get("Authorization") != "Bearer test-access" {
		jsonErr(w, 401, "authError", "Invalid Credentials")
		return
	}
	if f.rateLimitNext > 0 {
		f.rateLimitNext--
		jsonErr(w, 403, "userRateLimitExceeded", "User Rate Limit Exceeded")
		return
	}
	p := r.URL.Path
	switch {
	case p == "/drive/v3/about" && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(map[string]any{"storageQuota": map[string]any{"limit": strconv.FormatInt(f.limit, 10), "usage": strconv.FormatInt(f.used(), 10)}})
	case p == "/drive/v3/files" && r.Method == http.MethodGet:
		f.list(w, r)
	case p == "/drive/v3/files" && r.Method == http.MethodPost:
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		x := f.create(m, nil)
		_ = json.NewEncoder(w).Encode(f.meta(x))
	case strings.HasPrefix(p, "/drive/v3/files/") && r.Method == http.MethodGet && r.URL.Query().Get("alt") == "media":
		f.download(w, r, strings.TrimPrefix(p, "/drive/v3/files/"))
	case strings.HasPrefix(p, "/drive/v3/files/") && r.Method == http.MethodDelete:
		id := strings.TrimPrefix(p, "/drive/v3/files/")
		if _, ok := f.files[id]; !ok {
			jsonErr(w, 404, "notFound", "File not found: "+id)
			return
		}
		delete(f.files, id)
		w.WriteHeader(http.StatusNoContent)
	case strings.HasPrefix(p, "/upload/drive/v3/files"):
		f.upload(w, r, strings.TrimPrefix(strings.TrimPrefix(p, "/upload/drive/v3/files"), "/"))
	case strings.HasPrefix(p, "/upload/session/"):
		f.sessionPut(w, r, strings.TrimPrefix(p, "/upload/session/"))
	default:
		jsonErr(w, 404, "notFound", "no route "+r.Method+" "+p)
	}
}

var (
	reParent = regexp.MustCompile(`'([^']+)' in parents`)
	reName   = regexp.MustCompile(`name = '([^']+)'`)
	reMime   = regexp.MustCompile(`mimeType = '([^']+)'`)
)

func (f *fakeDrive) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query().Get("q")
	if !strings.Contains(q, "trashed = false") {
		f.t.Errorf("list without trashed = false: %q", q)
	}
	var out []*fakeFile
	for _, x := range f.files {
		if m := reParent.FindStringSubmatch(q); m != nil && !slices.Contains(x.parents, m[1]) {
			continue
		}
		if m := reName.FindStringSubmatch(q); m != nil && x.name != m[1] {
			continue
		}
		if m := reMime.FindStringSubmatch(q); m != nil && x.mime != m[1] {
			continue
		}
		out = append(out, x)
	}
	slices.SortFunc(out, func(a, b *fakeFile) int { return a.created.Compare(b.created) })
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	if pageSize <= 0 || pageSize > 1000 {
		pageSize = 1000
	}
	start, _ := strconv.Atoi(r.URL.Query().Get("pageToken"))
	end := min(start+pageSize, len(out))
	resp := map[string]any{}
	var files []map[string]any
	for _, x := range out[start:end] {
		files = append(files, f.meta(x))
	}
	resp["files"] = files
	if end < len(out) {
		resp["nextPageToken"] = strconv.Itoa(end)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakeDrive) create(m map[string]any, data []byte) *fakeFile {
	f.seq++
	now := time.Now().Add(time.Duration(f.seq) * time.Millisecond)
	x := &fakeFile{id: fmt.Sprintf("id%04d", f.seq), mime: "application/octet-stream", data: data, created: now, mod: now}
	if n, ok := m["name"].(string); ok {
		x.name = n
	}
	if mt, ok := m["mimeType"].(string); ok {
		x.mime = mt
	}
	if ps, ok := m["parents"].([]any); ok {
		for _, p := range ps {
			x.parents = append(x.parents, p.(string))
		}
	}
	f.files[x.id] = x
	return x
}

func (f *fakeDrive) store(w http.ResponseWriter, fileID string, meta map[string]any, data []byte) {
	var old int
	if fileID != "" {
		x, ok := f.files[fileID]
		if !ok {
			jsonErr(w, 404, "notFound", "File not found")
			return
		}
		old = len(x.data)
	}
	if f.used()-int64(old)+int64(len(data)) > f.limit {
		jsonErr(w, 403, "storageQuotaExceeded", "The user's Drive storage quota has been exceeded.")
		return
	}
	var x *fakeFile
	if fileID != "" {
		x = f.files[fileID]
		x.data, x.mod = data, time.Now()
	} else {
		x = f.create(meta, data)
	}
	_ = json.NewEncoder(w).Encode(f.meta(x))
}

func (f *fakeDrive) upload(w http.ResponseWriter, r *http.Request, fileID string) {
	if r.Method == http.MethodPatch && fileID == "" || r.Method == http.MethodPost && fileID != "" {
		jsonErr(w, 400, "badRequest", "bad method")
		return
	}
	switch r.URL.Query().Get("uploadType") {
	case "multipart":
		mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
		if err != nil || mt != "multipart/related" {
			jsonErr(w, 400, "badContent", "need multipart/related")
			return
		}
		mr := multipart.NewReader(r.Body, params["boundary"])
		part, _ := mr.NextPart()
		var meta map[string]any
		_ = json.NewDecoder(part).Decode(&meta)
		part, _ = mr.NextPart()
		data, _ := io.ReadAll(part)
		f.store(w, fileID, meta, data)
	case "resumable":
		var meta map[string]any
		_ = json.NewDecoder(r.Body).Decode(&meta)
		total, _ := strconv.ParseInt(r.Header.Get("X-Upload-Content-Length"), 10, 64)
		f.seq++
		sid := fmt.Sprintf("s%d", f.seq)
		f.sessions[sid] = &session{fileID: fileID, meta: meta, total: total}
		f.resumableUploads++
		w.Header().Set("Location", f.srv.URL+"/upload/session/"+sid)
		w.WriteHeader(http.StatusOK)
	default:
		jsonErr(w, 400, "badRequest", "unknown uploadType")
	}
}

func (f *fakeDrive) sessionPut(w http.ResponseWriter, r *http.Request, sid string) {
	s, ok := f.sessions[sid]
	if !ok {
		jsonErr(w, 404, "notFound", "session expired")
		return
	}
	cr := r.Header.Get("Content-Range")
	if strings.HasPrefix(cr, "bytes */") { // status query
		if int64(len(s.got)) == s.total {
			f.finish(w, sid, s)
			return
		}
		if len(s.got) > 0 {
			w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(s.got)-1))
		}
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	var start int64
	if cr != "" {
		_, _ = fmt.Sscanf(cr, "bytes %d-", &start)
	}
	if start != int64(len(s.got)) {
		jsonErr(w, 400, "badRange", "wrong offset")
		return
	}
	body, _ := io.ReadAll(r.Body)
	if f.breakNextUpload {
		f.breakNextUpload = false
		s.got = append(s.got, body[:len(body)/2]...)
		jsonErr(w, 503, "backendError", "Backend Error")
		return
	}
	s.got = append(s.got, body...)
	if int64(len(s.got)) < s.total {
		w.Header().Set("Range", fmt.Sprintf("bytes=0-%d", len(s.got)-1))
		w.WriteHeader(http.StatusPermanentRedirect)
		return
	}
	f.finish(w, sid, s)
}

func (f *fakeDrive) finish(w http.ResponseWriter, sid string, s *session) {
	delete(f.sessions, sid)
	f.store(w, s.fileID, s.meta, s.got)
}

func (f *fakeDrive) download(w http.ResponseWriter, r *http.Request, id string) {
	x, ok := f.files[id]
	if !ok {
		jsonErr(w, 404, "notFound", "File not found: "+id)
		return
	}
	data := x.data
	if rh := r.Header.Get("Range"); rh != "" {
		b := int64(len(data)) - 1
		spec := strings.TrimPrefix(rh, "bytes=")
		s, e, _ := strings.Cut(spec, "-")
		a, _ := strconv.ParseInt(s, 10, 64)
		if e != "" {
			b, _ = strconv.ParseInt(e, 10, 64)
		}
		b = min(b, int64(len(data))-1)
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", a, b, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[a : b+1])
		return
	}
	_, _ = w.Write(data)
}

// addDuplicate plants a second file with an existing name (as Drive allows).
func (f *fakeDrive) addDuplicate(parent, name string, data []byte, newer bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	x := f.create(map[string]any{"name": name, "parents": []any{parent}}, data)
	if !newer {
		x.mod = time.Unix(0, 0)
	} else {
		x.mod = time.Now().Add(time.Hour)
	}
}

func (f *fakeDrive) countNamed(name string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, x := range f.files {
		if x.name == name {
			n++
		}
	}
	return n
}
