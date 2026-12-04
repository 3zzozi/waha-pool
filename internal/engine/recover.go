package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/resilient"
	"github.com/3zzozi/waha-pool/internal/snapshot"
)

// RecoverReport describes what Recover found.
type RecoverReport struct {
	PoolID           string
	SnapshotSeq      uint64
	SnapshotTime     time.Time
	Matched          map[string]string // configured provider id → id in the pool
	Unmatched        []string          // configured providers without this pool's data
	MissingProviders []string          // providers in the pool that are not configured
}

// Recover rebuilds a pool on a fresh machine from the passphrase (or
// recovery key) and the providers. Each provider carries the key envelope,
// its identity in the pool and encrypted metadata snapshots; the newest
// snapshot that decrypts is restored. Every file is readable as long as no
// more than m providers holding its data are missing.
func Recover(ctx context.Context, opts Options, unlock Unlocker) (*Engine, RecoverReport, error) {
	opts.defaults()
	var rep RecoverReport
	if _, err := os.Stat(opts.DBPath); err == nil {
		return nil, rep, fmt.Errorf("a pool already exists at %s; move it away before recovering", opts.DBPath)
	}
	provs := make([]providers.Provider, len(opts.Providers))
	for i, p := range opts.Providers {
		provs[i] = resilient.Wrap(p, opts.Retry)
	}

	// 1. Find the key envelope and unlock it.
	var env *keys.Envelope
	var master keys.MasterKey
	lastErr := errors.New("no provider holds a Waha Pool key envelope")
	tried := map[string]bool{}
	for _, p := range provs {
		raw, err := providers.ReadAll(ctx, p, snapshot.EnvelopeName)
		if err != nil {
			continue
		}
		// Try every distinct copy: a provider that was offline during a
		// passphrase change still holds the previous envelope.
		var cand keys.Envelope
		if json.Unmarshal(raw, &cand) != nil || tried[string(raw)] {
			continue
		}
		tried[string(raw)] = true
		m, err := unlock(&cand)
		if err != nil {
			lastErr = err
			continue
		}
		env, master = &cand, m
		break
	}
	if env == nil {
		return nil, rep, lastErr
	}
	rep.PoolID = env.PoolID
	k, err := keys.Derive(master)
	if err != nil {
		return nil, rep, err
	}

	// 2. Map configured providers to their ids in the pool.
	rep.Matched = map[string]string{}
	renamedProvs := make([]providers.Provider, len(opts.Providers))
	for i, p := range provs {
		renamedProvs[i] = opts.Providers[i]
		raw, err := providers.ReadAll(ctx, p, snapshot.IdentityName)
		var id identity
		if err != nil || json.Unmarshal(raw, &id) != nil || id.PoolID != env.PoolID {
			rep.Unmatched = append(rep.Unmatched, p.ID())
			continue
		}
		rep.Matched[p.ID()] = id.ProviderID
		if id.ProviderID != p.ID() {
			renamedProvs[i] = renamed{Provider: opts.Providers[i], id: id.ProviderID}
		}
	}

	// 3. Restore the newest snapshot that decrypts.
	type cand struct {
		seq uint64
		p   providers.Provider
	}
	var cands []cand
	for _, p := range provs {
		for info, err := range p.List(ctx) {
			if err != nil {
				break
			}
			if s, ok := snapshot.ParseName(info.Name); ok {
				cands = append(cands, cand{s, p})
			}
		}
	}
	slices.SortFunc(cands, func(a, b cand) int {
		switch {
		case a.seq > b.seq:
			return -1
		case a.seq < b.seq:
			return 1
		}
		return 0
	})
	var db []byte
	for _, c := range cands {
		blob, err := providers.ReadAll(ctx, c.p, snapshot.Name(c.seq))
		if err != nil {
			continue
		}
		seq, created, data, err := snapshot.Open(k.MetadataKey(), env.PoolID, blob)
		if err != nil {
			continue
		}
		db, rep.SnapshotSeq, rep.SnapshotTime = data, seq, created
		break
	}
	if db == nil {
		return nil, rep, errors.New("found the pool's keys but no readable metadata snapshot on any provider")
	}
	if err := writeFileAtomic(opts.DBPath, db); err != nil {
		return nil, rep, err
	}

	// 4. Open the restored pool with providers under their pool ids.
	opts.Providers = renamedProvs
	e, err := Open(ctx, opts, func(*keys.Envelope) (keys.MasterKey, error) { return master, nil })
	if err != nil {
		_ = removeDB(opts.DBPath)
		return nil, rep, err
	}
	recs, err := e.store.Providers()
	if err == nil {
		for _, r := range recs {
			if !e.known(r.ID) {
				rep.MissingProviders = append(rep.MissingProviders, r.ID)
			}
		}
	}
	return e, rep, nil
}

func writeFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".recover-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	_, werr := tmp.Write(data)
	serr := tmp.Sync()
	cerr := tmp.Close()
	if err := errors.Join(werr, serr, cerr); err != nil {
		_ = os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil && !errors.Is(err, fs.ErrPermission) {
		_ = os.Remove(name)
		return err
	}
	return os.Rename(name, path)
}
