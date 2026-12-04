package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"time"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/service"
)

// Client talks to a running daemon.
type Client struct {
	rt   Runtime
	http *http.Client
}

// ErrNoDaemon means no daemon is running.
var ErrNoDaemon = errors.New("the waha daemon is not running")

// Dial connects to the daemon described by the runtime file, if it is
// running and answering.
func Dial(ctx context.Context, runtimePath string) (*Client, error) {
	b, err := os.ReadFile(runtimePath) //nolint:gosec // our own runtime file
	if err != nil {
		return nil, ErrNoDaemon
	}
	var rt Runtime
	if err := json.Unmarshal(b, &rt); err != nil || rt.Addr == "" || rt.Token == "" {
		return nil, ErrNoDaemon
	}
	c := &Client{rt: rt, http: &http.Client{}}
	pctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := c.State(pctx); err != nil {
		return nil, ErrNoDaemon
	}
	return c, nil
}

// WebDAV returns the daemon's WebDAV login, or nil if it isn't serving it.
func (c *Client) WebDAV() *WebDAVLogin { return c.rt.WebDAV }

// RemoteError is an error returned by the daemon.
type RemoteError struct {
	Status  int
	Message string
	Confirm string
}

func (e *RemoteError) Error() string { return e.Message }

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, "http://"+c.rt.Addr+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.rt.Token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 {
		var e apiError
		_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&e)
		if e.Confirm != "" {
			return &service.ConfirmationError{Warning: e.Confirm}
		}
		return &RemoteError{Status: resp.StatusCode, Message: e.Error}
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// State returns the daemon's pool state.
func (c *Client) State(ctx context.Context) (service.State, error) {
	var v struct{ State service.State }
	err := c.do(ctx, http.MethodGet, "/api/v1/state", nil, &v)
	return v.State, err
}

// Overview returns status.
func (c *Client) Overview(ctx context.Context, refresh bool) (service.Overview, error) {
	var v service.Overview
	q := ""
	if refresh {
		q = "?refresh=1"
	}
	return v, c.do(ctx, http.MethodGet, "/api/v1/overview"+q, nil, &v)
}

// List lists a directory.
func (c *Client) List(ctx context.Context, dir string) ([]service.Entry, error) {
	var v []service.Entry
	return v, c.do(ctx, http.MethodGet, "/api/v1/files?dir="+url.QueryEscape(dir), nil, &v)
}

// PutLocal asks the daemon to store local files.
func (c *Client) PutLocal(ctx context.Context, paths []string, dest string) (service.PutResult, error) {
	var v service.PutResult
	return v, c.do(ctx, http.MethodPost, "/api/v1/local/put", map[string]any{"Paths": paths, "Dest": dest}, &v)
}

// GetLocal asks the daemon to write files to a local path.
func (c *Client) GetLocal(ctx context.Context, p, dest string) (int, error) {
	var v struct{ Files int }
	return v.Files, c.do(ctx, http.MethodPost, "/api/v1/local/get", map[string]string{"Path": p, "Dest": dest}, &v)
}

// Remove deletes a file or folder.
func (c *Client) Remove(ctx context.Context, p string, recursive bool) (int, error) {
	var v struct{ Removed int }
	r := "0"
	if recursive {
		r = "1"
	}
	return v.Removed, c.do(ctx, http.MethodDelete, "/api/v1/files?path="+url.QueryEscape(p)+"&recursive="+r, nil, &v)
}

// Mkdir creates a folder.
func (c *Client) Mkdir(ctx context.Context, p string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/files/mkdir", map[string]string{"Path": p}, nil)
}

// Rename moves a file or folder.
func (c *Client) Rename(ctx context.Context, from, to string) (int, error) {
	var v struct{ Moved int }
	return v.Moved, c.do(ctx, http.MethodPost, "/api/v1/files/rename", map[string]string{"From": from, "To": to}, &v)
}

// ScrubAll runs a scrub of every provider.
func (c *Client) ScrubAll(ctx context.Context) (map[string]engine.ScrubResult, engine.RepairResult, error) {
	var v struct {
		Providers map[string]engine.ScrubResult
		Repair    engine.RepairResult
	}
	err := c.do(ctx, http.MethodPost, "/api/v1/scrub", map[string]any{}, &v)
	return v.Providers, v.Repair, err
}

// Repair runs the repair queue.
func (c *Client) Repair(ctx context.Context) (engine.RepairResult, error) {
	var v engine.RepairResult
	return v, c.do(ctx, http.MethodPost, "/api/v1/repair", map[string]any{}, &v)
}

// ChangePassphrase replaces the passphrase (the current one, or the
// recovery key, authorizes it).
func (c *Client) ChangePassphrase(ctx context.Context, current, newPassphrase string) (engine.RewrapResult, error) {
	var v engine.RewrapResult
	return v, c.do(ctx, http.MethodPost, "/api/v1/keys/passphrase", map[string]string{"Current": current, "New": newPassphrase}, &v)
}

// NewRecoveryKey replaces the recovery key and returns the new one.
func (c *Client) NewRecoveryKey(ctx context.Context, current string) (string, engine.RewrapResult, error) {
	var v KeyResult
	err := c.do(ctx, http.MethodPost, "/api/v1/keys/recovery", map[string]string{"Current": current}, &v)
	return v.RecoveryKey, v.RewrapResult, err
}

// ConfirmLogin records a web login.
func (c *Client) ConfirmLogin(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodPost, "/api/v1/providers/"+url.PathEscape(id)+"/confirm-login", map[string]any{}, nil)
}

// RemoveProvider drains and disconnects a provider.
func (c *Client) RemoveProvider(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/providers/"+url.PathEscape(id), nil, nil)
}

// AddProvider connects a provider through the daemon, reporting the OAuth
// URL (if any) via onURL, and waits for the result.
func (c *Client) AddProvider(ctx context.Context, req service.ConnectRequest, onURL func(string)) (config.Provider, error) {
	var job struct{ Job string }
	if err := c.do(ctx, http.MethodPost, "/api/v1/connect", req, &job); err != nil {
		return config.Provider{}, err
	}
	shown := ""
	for {
		var st connectJob
		if err := c.do(ctx, http.MethodGet, "/api/v1/connect/"+job.Job, nil, &st); err != nil {
			return config.Provider{}, err
		}
		if st.AuthURL != "" && st.AuthURL != shown && onURL != nil {
			onURL(st.AuthURL)
			shown = st.AuthURL
		}
		switch st.Status {
		case "done":
			var p config.Provider
			return p, json.Unmarshal(st.Provider, &p)
		case "error":
			return config.Provider{}, errors.New(st.Error)
		case "confirm":
			return config.Provider{}, &service.ConfirmationError{Warning: st.Warning}
		}
		select {
		case <-ctx.Done():
			return config.Provider{}, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// Doctor runs diagnostics.
func (c *Client) Doctor(ctx context.Context) ([]service.Check, error) {
	var v []service.Check
	return v, c.do(ctx, http.MethodGet, "/api/v1/doctor", nil, &v)
}

// UILink asks the daemon for a one-time dashboard sign-in URL.
func (c *Client) UILink(ctx context.Context) (string, error) {
	var v struct{ URL string }
	err := c.do(ctx, http.MethodPost, "/api/v1/ui-link", map[string]any{}, &v)
	if err == nil && v.URL == "" {
		err = fmt.Errorf("daemon returned no link")
	}
	return v.URL, err
}
