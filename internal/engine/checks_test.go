package engine

import (
	"context"
	"errors"
	"testing"

	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/providers/faulty"
)

func TestLightCheckAndAuthFlag(t *testing.T) {
	r := newRig(t, 4)
	e, _ := r.init()
	if err := e.LightCheck(context.Background(), "p0"); err != nil {
		t.Fatal(err)
	}
	r.faulty[1].Set(faulty.Faults{Unauthorized: true})
	_ = e.LightCheck(context.Background(), "p1")
	_ = e.LightCheck(context.Background(), "p1")
	hs, _ := e.ProviderHealths()
	for _, h := range hs {
		if h.ID == "p1" && (!h.AuthProblem || h.State != health.Degraded) {
			t.Fatalf("p1: %+v", h)
		}
		if h.ID == "p0" && (h.AuthProblem || h.State != health.Healthy || h.QuotaTotal == 0) {
			t.Fatalf("p0: %+v", h)
		}
	}
	ev, _ := e.store.RecentHealthEvents(20)
	found := false
	for _, x := range ev {
		if x.Kind == "light-check" && x.ProviderID == "p0" && x.OK {
			found = true
		}
	}
	if !found {
		t.Fatal("light check not recorded")
	}
}

func TestScrubProviderFindsDamageAndHeartbeats(t *testing.T) {
	r := newRig(t, 4)
	e, _ := r.init()
	files := genFiles(30, 8, "s")
	mustPut(t, e, files)
	// Damage every shard on p2.
	damaged := 0
	for _, name := range r.mems[2].Names() {
		if shardName.MatchString(name) {
			r.mems[2].Mutate(name, func(b []byte) []byte { b[len(b)/2] ^= 1; return b })
			damaged++
		}
	}
	res, err := e.ScrubProvider(context.Background(), "p2", 1, 0)
	if err != nil || res.Corrupt != damaged || !res.Heartbeat {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := r.mems[2].Stat(context.Background(), HeartbeatName); err == nil {
		t.Fatal("heartbeat object left behind")
	}
	if rr, _ := e.Repair(context.Background()); rr.Repaired != damaged {
		t.Fatalf("repair %+v", rr)
	}
	res, _ = e.ScrubProvider(context.Background(), "p2", 1, 0)
	if res.Corrupt != 0 {
		t.Fatal("still corrupt after repair")
	}
	// A sample: 10% but at least 3.
	res, _ = e.ScrubProvider(context.Background(), "p0", 0.1, 3)
	if res.Checked < 3 {
		t.Fatalf("checked %d", res.Checked)
	}
	if _, err := e.ScrubProvider(context.Background(), "nope", 1, 0); err == nil {
		t.Fatal("unknown provider")
	}
	if err := e.ConfirmLogin("p0"); err != nil {
		t.Fatal(err)
	}
	if err := e.ConfirmLogin("nope"); !errors.Is(err, err) || err == nil {
		t.Fatal("unknown provider confirm")
	}
}
