package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/snapshot"
)

// RewrapResult reports where an updated key envelope was written.
type RewrapResult struct {
	Updated []string `json:"updated"`
	// Pending providers still hold the previous envelope (they were
	// unreachable). Until they are updated, the old passphrase or recovery
	// key still unlocks the pool through them. Light checks retry daily.
	Pending map[string]string `json:"pending,omitempty"`
}

// RewrapKeys changes how the master key is wrapped (new passphrase or new
// recovery key). The master key and all data stay the same, so this is
// instant. mutate receives a copy of the envelope and the master key.
func (e *Engine) RewrapKeys(ctx context.Context, mutate func(env *keys.Envelope, master keys.MasterKey) error) (RewrapResult, error) {
	res := RewrapResult{Pending: map[string]string{}}
	e.mu.Lock()
	next := *e.env
	if err := mutate(&next, e.master); err != nil {
		e.mu.Unlock()
		return res, err
	}
	raw, err := json.Marshal(&next)
	if err != nil {
		e.mu.Unlock()
		return res, err
	}
	// The local database first: it is the source of truth, and the next
	// snapshot carries it to every provider.
	if err := e.store.SetMeta("envelope", string(raw)); err != nil {
		e.mu.Unlock()
		return res, fmt.Errorf("saving the new key envelope: %w", err)
	}
	e.env = &next
	e.mu.Unlock()
	e.markDirty()

	for _, t := range e.providerList() {
		if err := e.writeControlObjects(ctx, t); err != nil {
			res.Pending[t.ID()] = err.Error()
			continue
		}
		res.Updated = append(res.Updated, t.ID())
	}
	if len(res.Pending) == 0 {
		res.Pending = nil
	}
	return res, nil
}

// envelopeJSON returns the current envelope, serialized.
func (e *Engine) envelopeJSON() ([]byte, error) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return json.Marshal(e.env)
}

// refreshEnvelope rewrites a provider's copy of the key envelope if it is
// missing or out of date (e.g. it was offline during a passphrase change).
func (e *Engine) refreshEnvelope(ctx context.Context, t *tracked) error {
	want, err := e.envelopeJSON()
	if err != nil {
		return err
	}
	have, err := providers.ReadAll(ctx, t, snapshot.EnvelopeName)
	if err == nil && bytes.Equal(have, want) {
		return nil
	}
	if err != nil && !errors.Is(err, providers.ErrNotFound) {
		return err
	}
	return e.writeControlObjects(ctx, t)
}
