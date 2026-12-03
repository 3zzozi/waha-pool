package webdav

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/secrets"
	"github.com/3zzozi/waha-pool/internal/service"
)

func setup(t *testing.T) (*Server, *service.Service) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "dav test")
	kdf, _ := keys.DefaultKDFParams()
	kdf.Time, kdf.MemoryKiB, kdf.Threads = 1, 64, 1
	svc, err := service.New(config.PathsIn(filepath.Join(root, "cfg"), filepath.Join(root, "cache")), service.Options{Secrets: &secrets.Mem{}, KDF: &kdf})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	ctx := context.Background()
	_, _ = svc.BeginSetup("correct horse battery staple")
	for i := range 3 {
		if _, err := svc.SetupConnect(ctx, service.ConnectRequest{Kind: "local", Fields: map[string]string{"path": filepath.Join(root, fmt.Sprintf("d%d", i)), "capacity_gb": "1"}}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := svc.FinishSetup(ctx, "balanced", false); err != nil {
		t.Fatal(err)
	}
	s := New(svc, filepath.Join(root, "cache", "dav"))
	if err := s.Listen("127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	go func() { _ = s.Serve(cctx) }()
	return s, svc
}

func req(t *testing.T, s *Server, method, p string, body []byte, auth bool, hdr map[string]string) *http.Response {
	t.Helper()
	r, _ := http.NewRequest(method, s.URL()+strings.TrimPrefix(p, "/"), bytes.NewReader(body))
	if auth {
		r.SetBasicAuth(User, s.Password())
	}
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestWebDAVRoundTrip(t *testing.T) {
	s, svc := setup(t)
	if resp := req(t, s, "PROPFIND", "/", nil, false, nil); resp.StatusCode != 401 {
		t.Fatalf("unauthenticated: %d", resp.StatusCode)
	}
	if resp := req(t, s, "MKCOL", "/My%20Docs", nil, true, nil); resp.StatusCode != 201 {
		t.Fatalf("mkcol: %d", resp.StatusCode)
	}
	data := bytes.Repeat([]byte("webdav "), 3000)
	if resp := req(t, s, "PUT", "/My%20Docs/report.txt", data, true, nil); resp.StatusCode >= 300 {
		t.Fatalf("put: %d", resp.StatusCode)
	}
	req(t, s, "PUT", "/My%20Docs/.DS_Store", []byte("junk"), true, nil)
	resp := req(t, s, "GET", "/My%20Docs/report.txt", nil, true, nil)
	got, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(got, data) {
		t.Fatalf("get: %d bytes", len(got))
	}
	resp = req(t, s, "GET", "/My%20Docs/report.txt", nil, true, map[string]string{"Range": "bytes=7-13"})
	got, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 206 || string(got) != "webdav " {
		t.Fatalf("range: %d %q", resp.StatusCode, got)
	}
	resp = req(t, s, "PROPFIND", "/My%20Docs/", nil, true, map[string]string{"Depth": "1"})
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !strings.Contains(string(b), "report.txt") || strings.Contains(string(b), ".DS_Store") || strings.Contains(string(b), service.DirMarker) {
		t.Fatalf("propfind:\n%s", b)
	}
	resp = req(t, s, "MOVE", "/My%20Docs/report.txt", nil, true, map[string]string{"Destination": s.URL() + "My%20Docs/renamed.txt"})
	if resp.StatusCode >= 300 {
		t.Fatalf("move: %d", resp.StatusCode)
	}
	if _, err := svc.Stat("/My Docs/renamed.txt"); err != nil {
		t.Fatal(err)
	}
	if resp := req(t, s, "DELETE", "/My%20Docs", nil, true, nil); resp.StatusCode >= 300 {
		t.Fatalf("delete: %d", resp.StatusCode)
	}
	if ls, _ := svc.List("/"); len(ls) != 0 {
		t.Fatalf("not deleted: %+v", ls)
	}
}

func TestWebDAVRefusesForeignHostAndNonLoopback(t *testing.T) {
	s, _ := setup(t)
	r, _ := http.NewRequest("PROPFIND", s.URL(), nil)
	r.Host = "attacker.example:80"
	r.SetBasicAuth(User, s.Password())
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusMisdirectedRequest {
		t.Fatalf("foreign host: %d", resp.StatusCode)
	}
	if New(nil, "").Listen("0.0.0.0:0") == nil {
		t.Fatal("must refuse non-loopback")
	}
}
