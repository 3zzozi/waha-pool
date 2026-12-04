package engine

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"math"
	mrand "math/rand/v2"
	"time"

	"github.com/3zzozi/waha-pool/internal/erasure"
	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/placement"
	"github.com/3zzozi/waha-pool/internal/providers"
)

// HeartbeatName is the tiny object written and deleted by monthly scrubs.
const HeartbeatName = "waha-heartbeat.v1"

// ProviderHealth is a provider's live state for alerting and the dashboard.
type ProviderHealth struct {
	ID               string
	Kind             string
	State            health.State
	AuthProblem      bool // the last failure was "not authorized"
	LastError        string
	LastSuccess      time.Time
	LoginConfirmedAt time.Time
	AddedAt          time.Time
	QuotaUsed        int64
	QuotaTotal       int64
	QuotaUnlimited   bool
	Placeable        int64
	Capabilities     providers.Capabilities
}

// ProviderHealths returns every configured provider's state.
func (e *Engine) ProviderHealths() ([]ProviderHealth, error) {
	var out []ProviderHealth
	for _, t := range e.providerList() {
		rec, _, err := e.store.Provider(t.ID())
		if err != nil {
			return nil, err
		}
		login, _ := e.store.LoginConfirmedAt(t.ID())
		e.hmu.Lock()
		st := e.status[t.ID()]
		auth := e.authFailed[t.ID()]
		e.hmu.Unlock()
		if st.State == "" {
			st.State = health.Healthy
		}
		q := providers.Quota{Used: rec.QuotaUsed, Total: rec.QuotaTotal, Unlimited: rec.QuotaUnlimited}
		out = append(out, ProviderHealth{
			ID: t.ID(), Kind: t.Kind(), State: st.State, AuthProblem: auth, LastError: st.LastError,
			LastSuccess: st.LastSuccessAt, LoginConfirmedAt: login, AddedAt: rec.AddedAt,
			QuotaUsed: rec.QuotaUsed, QuotaTotal: rec.QuotaTotal, QuotaUnlimited: rec.QuotaUnlimited,
			Placeable: placement.Placeable(q), Capabilities: t.Capabilities(),
		})
	}
	return out, nil
}

// LightCheck is the daily keepalive: it refreshes the provider's token (via
// the authorized call), reads the quota and lists the app folder. It is
// minimal, real activity, never synthetic traffic.
func (e *Engine) LightCheck(ctx context.Context, id string) error {
	t, ok := e.provider(id)
	if !ok {
		return fmt.Errorf("unknown provider %q", id)
	}
	err := t.HealthCheck(ctx)
	if err == nil {
		// Catch up on a key change this provider missed while offline.
		_ = e.ensureControlObjects(ctx, t)
		var q providers.Quota
		if q, err = t.Quota(ctx); err == nil {
			_ = e.store.SetQuota(id, q.Used, q.Total, q.Unlimited)
			e.hmu.Lock()
			old := e.status[id]
			ns, changed := health.QuotaRefreshed(old, placement.Placeable(q))
			e.status[id] = ns
			e.hmu.Unlock()
			if changed {
				e.persistHealth(id, ns)
				e.stateChanged(id, old.State, ns)
			}
		}
	}
	detail := "ok"
	if err != nil {
		detail = err.Error()
	}
	_ = e.store.AddHealthEvent(id, "light-check", err == nil, detail)
	e.markDirty()
	return err
}

// ScrubResult summarizes a provider scrub.
type ScrubResult struct {
	Checked     int
	Missing     int
	Corrupt     int
	Unreachable int
	Heartbeat   bool
}

// ScrubProvider downloads a random sample of the shards stored on one
// provider (fraction of them, at least minShards) and verifies each against
// its checksum, queuing anything missing or corrupt for repair. It then
// writes, reads back and deletes a tiny heartbeat object.
func (e *Engine) ScrubProvider(ctx context.Context, id string, fraction float64, minShards int) (ScrubResult, error) {
	var res ScrubResult
	t, ok := e.provider(id)
	if !ok {
		return res, fmt.Errorf("unknown provider %q", id)
	}
	locs, err := e.store.ShardsOnProvider(id)
	if err != nil {
		return res, err
	}
	n := min(len(locs), max(minShards, int(math.Ceil(float64(len(locs))*fraction))))
	perm := mrand.Perm(len(locs)) //nolint:gosec // sampling, not security
	for _, i := range perm[:n] {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		loc := locs[i]
		ref, ok, err := e.store.Chunk(loc.Chunk)
		if err != nil || !ok {
			continue
		}
		sh := ref.Shards[loc.Index]
		res.Checked++
		blob, err := providers.ReadAll(ctx, t, sh.Name)
		switch {
		case errors.Is(err, providers.ErrNotFound):
			res.Missing++
			_ = e.store.EnqueueRepair(loc.Chunk, loc.Index, "missing")
			continue
		case err != nil:
			res.Unreachable++
			continue
		}
		h, verr := erasure.VerifyShard(blob)
		if verr != nil || h.DataChecksum != sh.Checksum || int(h.Index) != sh.Index {
			res.Corrupt++
			_ = e.store.EnqueueRepair(loc.Chunk, loc.Index, "corrupt")
			continue
		}
		_ = e.store.MarkVerified(loc.Chunk, loc.Index)
	}
	res.Heartbeat = e.heartbeat(ctx, t) == nil
	_ = e.store.AddHealthEvent(id, "scrub", res.Missing+res.Corrupt == 0 && res.Heartbeat,
		fmt.Sprintf("checked %d shards: %d missing, %d corrupt, %d unreachable; heartbeat ok=%v",
			res.Checked, res.Missing, res.Corrupt, res.Unreachable, res.Heartbeat))
	return res, nil
}

func (e *Engine) heartbeat(ctx context.Context, t *tracked) error {
	data := make([]byte, 32)
	if _, err := rand.Read(data); err != nil {
		return err
	}
	if err := t.Put(ctx, HeartbeatName, bytes.NewReader(data), int64(len(data))); err != nil {
		return err
	}
	got, err := providers.ReadAll(ctx, t, HeartbeatName)
	if err != nil {
		return err
	}
	derr := t.Delete(ctx, HeartbeatName)
	if !bytes.Equal(got, data) {
		return errors.New("heartbeat read back different bytes")
	}
	return derr
}

// ConfirmLogin records that the user signed in to the provider's website.
func (e *Engine) ConfirmLogin(id string) error {
	if _, ok := e.provider(id); !ok {
		return fmt.Errorf("unknown provider %q", id)
	}
	return e.store.ConfirmLogin(id)
}
