package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/snapshot"
)

func storedEnvelope(t *testing.T, p providers.Provider) (*keys.Envelope, []byte) {
	t.Helper()
	raw, err := providers.ReadAll(context.Background(), p, snapshot.EnvelopeName)
	if err != nil {
		t.Fatal(err)
	}
	var env keys.Envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	return &env, raw
}

func TestRewrapKeys(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, 6)
	e, rk := r.init()
	files := genFiles(11, 10, "docs")
	mustPut(t, e, files)
	newPass := []byte("a completely different passphrase")

	// p5 is offline during the change.
	r.faulty[5].Kill()
	res, err := e.RewrapKeys(ctx, func(env *keys.Envelope, m keys.MasterKey) error {
		return env.ChangePassphrase(m, newPass, fastKDF(t))
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 5 || res.Pending["p5"] == "" {
		t.Fatalf("result: %+v", res)
	}
	env0, raw0 := storedEnvelope(t, r.mems[0])
	if _, err := env0.UnlockWithPassphrase(passphrase); !errors.Is(err, keys.ErrWrongSecret) {
		t.Fatalf("old passphrase must stop working: %v", err)
	}
	if _, err := env0.UnlockWithPassphrase(newPass); err != nil {
		t.Fatal(err)
	}
	if _, err := env0.UnlockWithRecoveryKey(rk); err != nil {
		t.Fatalf("recovery key must be unchanged: %v", err)
	}
	if _, raw5 := storedEnvelope(t, r.mems[5]); bytes.Equal(raw5, raw0) {
		t.Fatal("the offline provider can't have the new envelope yet")
	}

	// Back online: the next light check brings its copy up to date.
	r.faulty[5].Revive()
	if err := e.LightCheck(ctx, "p5"); err != nil {
		t.Fatal(err)
	}
	if _, raw5 := storedEnvelope(t, r.mems[5]); !bytes.Equal(raw5, raw0) {
		t.Fatal("light check didn't refresh the stale envelope")
	}

	// A new recovery key replaces the old one.
	var rk2 keys.RecoveryKey
	if _, err := e.RewrapKeys(ctx, func(env *keys.Envelope, m keys.MasterKey) (err error) {
		rk2, err = env.RotateRecoveryKey(m)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	env0, _ = storedEnvelope(t, r.mems[0])
	if _, err := env0.UnlockWithRecoveryKey(rk); !errors.Is(err, keys.ErrWrongSecret) {
		t.Fatalf("old recovery key must stop working: %v", err)
	}
	if _, err := env0.UnlockWithRecoveryKey(rk2); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = e.Close()

	// The data is untouched: a fresh machine recovers with the new secrets.
	opts := r.opts
	opts.DBPath = filepath.Join(t.TempDir(), "fresh", "meta.db")
	e2, _, err := Recover(ctx, opts, WithPassphrase(newPass))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = e2.Close() }()
	checkAll(t, e2, files)
	if _, err := e2.Envelope().UnlockWithRecoveryKey(rk2); err != nil {
		t.Fatalf("recovered pool lost the new recovery key: %v", err)
	}
}

// Recovery tries every distinct envelope copy, so a provider that missed a
// passphrase change can't hide the current one.
func TestRecoverSkipsStaleEnvelope(t *testing.T) {
	ctx := context.Background()
	r := newRig(t, 6)
	e, _ := r.init()
	files := genFiles(12, 5, "x")
	mustPut(t, e, files)
	newPass := []byte("another fresh passphrase here")
	r.faulty[0].Kill() // providers are tried in order; p0 keeps the old envelope
	if _, err := e.RewrapKeys(ctx, func(env *keys.Envelope, m keys.MasterKey) error {
		return env.ChangePassphrase(m, newPass, fastKDF(t))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.Snapshot(ctx); err != nil {
		t.Fatal(err)
	}
	_ = e.Close()
	r.faulty[0].Revive()

	opts := r.opts
	opts.DBPath = filepath.Join(t.TempDir(), "fresh", "meta.db")
	e2, _, err := Recover(ctx, opts, WithPassphrase(newPass))
	if err != nil {
		t.Fatalf("recover with the new passphrase: %v", err)
	}
	defer func() { _ = e2.Close() }()
	checkAll(t, e2, files)
}
