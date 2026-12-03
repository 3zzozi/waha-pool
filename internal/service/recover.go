package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/3zzozi/waha-pool/internal/config"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/registry"
	"github.com/3zzozi/waha-pool/internal/secrets"
)

// BeginRecovery starts restoring an existing pool on this machine: connect
// the providers with SetupConnect, then call FinishRecovery with the
// passphrase or recovery key.
func (s *Service) BeginRecovery() error {
	if st := s.State(); st == Ready || st == Locked {
		return errors.New("this machine already has a pool; recovery needs a fresh configuration directory")
	}
	cfg := config.Default()
	cfg.PoolID = "recovery-" + RandomToken(6)
	s.mu.Lock()
	s.setup = &pendingSetup{recovery: true, cfg: cfg}
	s.mu.Unlock()
	return nil
}

// FinishRecovery restores the newest metadata snapshot from the connected
// providers and opens the pool.
func (s *Service) FinishRecovery(ctx context.Context, secret string) (engine.RecoverReport, error) {
	s.mu.Lock()
	su := s.setup
	s.mu.Unlock()
	if su == nil || !su.recovery {
		return engine.RecoverReport{}, errors.New("start recovery first")
	}
	var unlock engine.Unlocker
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(secret)), "WAHA-RK1") {
		rk, err := keys.ParseRecoveryKey(secret)
		if err != nil {
			return engine.RecoverReport{}, err
		}
		unlock = engine.WithRecoveryKey(rk)
	} else {
		unlock = engine.WithPassphrase([]byte(secret))
	}
	var master keys.MasterKey
	capture := func(env *keys.Envelope) (keys.MasterKey, error) {
		m, err := unlock(env)
		master = m
		return m, err
	}
	opts, err := s.engineOptions(su.cfg)
	if err != nil {
		return engine.RecoverReport{}, err
	}
	eng, rep, err := engine.Recover(ctx, opts, capture)
	if err != nil {
		return rep, err
	}
	// Move credentials from the temporary names to the pool's names, and
	// give providers the ids they had in the pool.
	tempID := su.cfg.PoolID
	cfg := su.cfg
	cfg.PoolID = rep.PoolID
	for i, p := range cfg.Providers {
		newID := p.ID
		if m, ok := rep.Matched[p.ID]; ok {
			newID = m
		}
		for _, f := range []string{"token", "client_secret", "application_key", "app_password", "session"} {
			v, err := s.sec.Get(secrets.Name(tempID, p.ID, f))
			if err != nil {
				continue
			}
			if err := s.sec.Set(secrets.Name(rep.PoolID, newID, f), v); err != nil {
				_ = eng.Close()
				return rep, fmt.Errorf("moving credentials: %w", err)
			}
			_ = s.sec.Delete(secrets.Name(tempID, p.ID, f))
		}
		cfg.Providers[i].ID = newID
	}
	if err := cfg.Save(s.Paths.Config); err != nil {
		_ = eng.Close()
		return rep, err
	}
	if err := s.sec.setKey(master); err != nil {
		_ = eng.Close()
		return rep, err
	}
	s.mu.Lock()
	s.cfg, s.eng, s.setup = cfg, eng, nil
	s.mu.Unlock()
	s.startAlerts()
	_ = s.storeMasterKey(master)
	// Rebuild providers under their final ids (secrets moved above).
	if err := s.Close(); err != nil {
		return rep, err
	}
	return rep, s.open(ctx, engine.UnlockWithMasterKey(master), false)
}

// ProviderTypes lists the provider catalog.
func (s *Service) ProviderTypes() []registry.Type { return registry.Types() }
