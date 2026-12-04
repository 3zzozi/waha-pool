package main

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/3zzozi/waha-pool/internal/api"
	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/service"
)

// backend is what day-to-day commands need. It is either the running
// daemon (through the local API) or the service in this process; both end
// up in the same service methods.
type backend interface {
	Overview(ctx context.Context, refresh bool) (service.Overview, error)
	List(ctx context.Context, dir string) ([]service.Entry, error)
	PutLocal(ctx context.Context, paths []string, dest string) (service.PutResult, error)
	GetLocal(ctx context.Context, p, dest string) (int, error)
	Remove(ctx context.Context, p string, recursive bool) (int, error)
	Mkdir(ctx context.Context, p string) error
	Rename(ctx context.Context, from, to string) (int, error)
	ScrubAll(ctx context.Context) (map[string]engine.ScrubResult, engine.RepairResult, error)
	Repair(ctx context.Context) (engine.RepairResult, error)
	ConfirmLogin(ctx context.Context, id string) error
	RemoveProvider(ctx context.Context, id string) error
	AddProvider(ctx context.Context, req service.ConnectRequest, onURL func(string)) (config.Provider, error)
	Doctor(ctx context.Context) ([]service.Check, error)
	ChangePassphrase(ctx context.Context, current, newPassphrase string) (engine.RewrapResult, error)
	NewRecoveryKey(ctx context.Context, current string) (string, engine.RewrapResult, error)
	Close() error
}

type remote struct{ *api.Client }

func (remote) Close() error { return nil }

type local struct{ s *service.Service }

func (l local) Overview(ctx context.Context, refresh bool) (service.Overview, error) {
	return l.s.Overview(ctx, refresh)
}
func (l local) List(_ context.Context, dir string) ([]service.Entry, error) { return l.s.List(dir) }
func (l local) PutLocal(ctx context.Context, paths []string, dest string) (service.PutResult, error) {
	return l.s.PutLocal(ctx, paths, dest)
}
func (l local) GetLocal(ctx context.Context, p, dest string) (int, error) {
	return l.s.GetLocal(ctx, p, dest)
}
func (l local) Remove(ctx context.Context, p string, r bool) (int, error) {
	return l.s.Remove(ctx, p, r)
}
func (l local) Mkdir(ctx context.Context, p string) error { return l.s.Mkdir(ctx, p) }
func (l local) Rename(ctx context.Context, from, to string) (int, error) {
	return l.s.Rename(ctx, from, to)
}
func (l local) ScrubAll(ctx context.Context) (map[string]engine.ScrubResult, engine.RepairResult, error) {
	return l.s.ScrubAll(ctx, 0.05)
}
func (l local) Repair(ctx context.Context) (engine.RepairResult, error) { return l.s.Repair(ctx) }
func (l local) ConfirmLogin(_ context.Context, id string) error         { return l.s.ConfirmLogin(id) }
func (l local) RemoveProvider(ctx context.Context, id string) error {
	return l.s.RemoveProvider(ctx, id)
}
func (l local) AddProvider(ctx context.Context, req service.ConnectRequest, onURL func(string)) (config.Provider, error) {
	return l.s.AddProviderWith(ctx, req, onURL)
}
func (l local) Doctor(ctx context.Context) ([]service.Check, error) { return l.s.Doctor(ctx), nil }
func (l local) Close() error                                        { return l.s.Close() }
func (l local) ChangePassphrase(ctx context.Context, current, newPassphrase string) (engine.RewrapResult, error) {
	return l.s.ChangePassphrase(ctx, current, newPassphrase)
}
func (l local) NewRecoveryKey(ctx context.Context, current string) (string, engine.RewrapResult, error) {
	return l.s.NewRecoveryKey(ctx, current)
}

// openBackend prefers the running daemon; otherwise it opens the pool here
// (unattended unlock from the keyring, or a passphrase prompt).
func openBackend(ctx context.Context, g *globals) (backend, error) {
	paths, err := g.paths()
	if err != nil {
		return nil, err
	}
	if c, err := api.Dial(ctx, paths.Runtime); err == nil {
		st, err := c.State(ctx)
		if err == nil && st == service.Ready {
			return remote{c}, nil
		}
		if st == service.Locked {
			return nil, errors.New("the daemon is running but the pool is locked; unlock it in the dashboard (`waha ui`)")
		}
	}
	s, err := newService(g, paths)
	if err != nil {
		return nil, err
	}
	switch s.State() {
	case service.Uninitialized:
		return nil, config.ErrNotFound
	case service.Locked:
		if err := s.UnlockUnattended(ctx); err != nil {
			if !isTerminal(os.Stdin) {
				return nil, err
			}
			pass, perr := promptSecret("Passphrase (or recovery key): ")
			if perr != nil {
				return nil, perr
			}
			if err := s.Unlock(ctx, pass); err != nil {
				return nil, fmt.Errorf("unlock: %w", err)
			}
		}
	}
	return local{s}, nil
}
