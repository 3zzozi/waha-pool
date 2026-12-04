package service

import (
	"context"
	"errors"

	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/keys"
)

// verifyCurrent checks the current passphrase or recovery key before a key
// change, so an unlocked session alone can't lock the owner out.
func (s *Service) verifyCurrent(eng *engine.Engine, current string) error {
	unlock, err := unlockerFor(current)
	if err != nil {
		return err
	}
	if _, err := unlock(eng.Envelope()); err != nil {
		if errors.Is(err, keys.ErrWrongSecret) {
			return errors.New("the current passphrase or recovery key is wrong")
		}
		return err
	}
	return nil
}

// ChangePassphrase replaces the passphrase. The recovery key, the master
// key and all stored data stay the same.
func (s *Service) ChangePassphrase(ctx context.Context, current, newPassphrase string) (engine.RewrapResult, error) {
	eng, err := s.ready()
	if err != nil {
		return engine.RewrapResult{}, err
	}
	if err := s.verifyCurrent(eng, current); err != nil {
		return engine.RewrapResult{}, err
	}
	if err := ValidatePassphrase(newPassphrase); err != nil {
		return engine.RewrapResult{}, err
	}
	kdf, err := s.kdf()
	if err != nil {
		return engine.RewrapResult{}, err
	}
	return eng.RewrapKeys(ctx, func(env *keys.Envelope, m keys.MasterKey) error {
		return env.ChangePassphrase(m, []byte(newPassphrase), kdf)
	})
}

// NewRecoveryKey replaces the recovery key and returns the new one, which
// must be shown to the user exactly once. The old key stops working.
func (s *Service) NewRecoveryKey(ctx context.Context, current string) (string, engine.RewrapResult, error) {
	eng, err := s.ready()
	if err != nil {
		return "", engine.RewrapResult{}, err
	}
	if err := s.verifyCurrent(eng, current); err != nil {
		return "", engine.RewrapResult{}, err
	}
	var rk keys.RecoveryKey
	res, err := eng.RewrapKeys(ctx, func(env *keys.Envelope, m keys.MasterKey) (err error) {
		rk, err = env.RotateRecoveryKey(m)
		return err
	})
	if err != nil {
		return "", res, err
	}
	return rk.Encode(), res, nil
}
