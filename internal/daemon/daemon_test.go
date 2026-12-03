package daemon

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/3zzozi/waha-pool/internal/alert"
	"github.com/3zzozi/waha-pool/internal/chunker"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/pipeline"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/faulty"
	"github.com/3zzozi/waha-pool/internal/providers/mem"
	"github.com/3zzozi/waha-pool/internal/providers/resilient"
)

type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// loginProvider has a documented inactivity window that needs web logins.
type loginProvider struct{ *faulty.Provider }

func (l loginProvider) Capabilities() providers.Capabilities {
	return providers.Capabilities{Activity: providers.ActivityLoginRequired, InactivityWindow: 60 * 24 * time.Hour}
}

type rig struct {
	e      *engine.Engine
	d      *Daemon
	clock  *clock
	faulty []*faulty.Provider
	rec    *alert.Recorder
}

func newRig(t *testing.T) *rig {
	t.Helper()
	c := &clock{t: time.Date(2026, 1, 1, 9, 0, 0, 0, time.UTC)}
	r := &rig{clock: c, rec: &alert.Recorder{}}
	var provs []providers.Provider
	for i := range 4 {
		f := faulty.Wrap(mem.New(fmt.Sprintf("p%d", i), mem.Options{Capacity: 10 << 30}), uint64(i+1))
		r.faulty = append(r.faulty, f)
		if i == 3 {
			provs = append(provs, loginProvider{f})
		} else {
			provs = append(provs, f)
		}
	}
	kdf, _ := keys.DefaultKDFParams()
	kdf.Time, kdf.MemoryKiB, kdf.Threads = 1, 64, 1
	opts := engine.Options{
		DBPath:    filepath.Join(t.TempDir(), "cfg dir", "meta.db"),
		Providers: provs,
		Retry:     resilient.Policy{MaxAttempts: 2, Sleep: func(context.Context, time.Duration) error { return nil }},
		Health:    health.Policy{FailuresToDegrade: 2, SuccessesToRecover: 1, DeadAfter: 72 * time.Hour, FailuresToDie: 6},
		Clock:     c.Now,
		PipelineConfig: func(k, m int) pipeline.Config {
			p := pipeline.DefaultConfig(k, m)
			p.Chunking = chunker.Config{MinSize: 2 << 10, MaxSize: 16 << 10, AverageBits: 12}
			p.PackThreshold, p.PackTarget = 4<<10, 16<<10
			return p
		},
	}
	e, _, err := engine.Init(context.Background(), opts, []byte("pass"), kdf)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Close() })
	r.e = e
	mgr := &alert.Manager{Store: e.Store(), Notifiers: []alert.Notifier{r.rec}, Clock: c.Now}
	r.d = New(e, mgr, Config{Clock: c.Now})
	return r
}

func jobRun(t *testing.T, r *rig, name string) (lastOK bool, lastEnd, next time.Time) {
	j, err := r.e.Store().JobRun(name)
	if err != nil {
		t.Fatal(err)
	}
	return j.LastOK, j.LastEnd, j.NextAt
}

func TestScheduleCatchUpAndJitter(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	if _, err := r.d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	// Light checks were spread over the first hour, not run all at once.
	if ok, _, next := jobRun(t, r, "light-check:p0"); ok || next.IsZero() || next.After(r.clock.Now().Add(time.Hour)) {
		t.Fatalf("light check initial schedule: ok=%v next=%v", ok, next)
	}
	r.clock.Add(2 * time.Hour)
	_, _ = r.d.RunOnce(ctx)
	ok, end, next := jobRun(t, r, "light-check:p0")
	if !ok {
		t.Fatal("light check did not run")
	}
	day := 24 * time.Hour
	if d := next.Sub(end); d < day*9/10 || d > day*11/10 {
		t.Fatalf("next light check in %v, want 24h ±10%%", d)
	}

	// The machine is off for 40 days: everything overdue runs exactly once.
	r.clock.Add(40 * day)
	_, _ = r.d.RunOnce(ctx)
	before, _ := r.e.Store().JobRuns()
	_, _ = r.d.RunOnce(ctx) // nothing is due any more
	after, _ := r.e.Store().JobRuns()
	for i := range before {
		if !before[i].LastEnd.Equal(after[i].LastEnd) && before[i].Name != "alerts" && before[i].Name != "repair" {
			t.Fatalf("job %s ran twice in a row", before[i].Name)
		}
	}
	if ok, _, _ := jobRun(t, r, "scrub:p1"); !ok {
		t.Fatal("overdue monthly scrub did not catch up")
	}
	ev, _ := r.e.Store().RecentHealthEvents(200)
	kinds := map[string]bool{}
	for _, x := range ev {
		kinds[x.Kind] = true
	}
	if !kinds["light-check"] || !kinds["scrub"] {
		t.Fatalf("expected light-check and scrub events, got %v", kinds)
	}
}

func TestAuthAlertRaisedAndResolved(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.faulty[1].Set(faulty.Faults{Unauthorized: true})
	_ = r.e.LightCheck(ctx, "p1")
	_ = r.e.LightCheck(ctx, "p1")
	if err := r.d.evaluateAlerts(ctx); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, m := range r.rec.Messages {
		if m.Key == "auth:p1" && m.Severity == alert.Critical && strings.Contains(m.Title, "Reconnect") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no reconnect alert: %+v", r.rec.Messages)
	}
	r.faulty[1].Revive()
	_ = r.e.LightCheck(ctx, "p1")
	_ = r.d.evaluateAlerts(ctx)
	active, _ := r.e.Store().Alerts(true, 50)
	for _, a := range active {
		if a.Key == "auth:p1" {
			t.Fatal("alert not resolved after reconnecting")
		}
	}
}

func TestLoginReminder(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	_ = r.d.evaluateAlerts(ctx)
	if hasAlert(t, r, "login:p3") {
		t.Fatal("reminder too early")
	}
	r.clock.Add(31 * 24 * time.Hour) // window 60 days, reminder 30 days before
	_ = r.d.evaluateAlerts(ctx)
	if !hasAlert(t, r, "login:p3") {
		t.Fatal("expected a sign-in reminder")
	}
	if err := r.e.ConfirmLogin("p3"); err != nil {
		t.Fatal(err)
	}
	_ = r.d.evaluateAlerts(ctx)
	if hasAlert(t, r, "login:p3") {
		t.Fatal("confirming the login should clear the reminder")
	}
	if hasAlert(t, r, "login:p0") {
		t.Fatal("providers where API activity counts need no reminder")
	}
}

func hasAlert(t *testing.T, r *rig, key string) bool {
	active, err := r.e.Store().Alerts(true, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range active {
		if a.Key == key {
			return true
		}
	}
	return false
}

func TestRunStopsOnCancel(t *testing.T) {
	r := newRig(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.d.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not stop")
	}
	jobs, _ := r.d.Jobs()
	if len(jobs) == 0 {
		t.Fatal("no job status")
	}
}

func TestRulesQuotaAndRedundancy(t *testing.T) {
	now := time.Now()
	hs := []engine.ProviderHealth{{ID: "a", Kind: "x", State: health.Healthy, QuotaUsed: 95, QuotaTotal: 100}}
	conds := Rules(now, hs, engine.Status{Warning: "only one provider"}, Facts{UnrecoverableChunks: 2})
	want := map[string]bool{"quota:a": true, "redundancy": true, "data-at-risk": true, "auth:a": false, "dead:a": false}
	for _, c := range conds {
		if w, ok := want[c.Key]; ok && w != c.Active {
			t.Errorf("%s active=%v, want %v", c.Key, c.Active, w)
		}
	}
	if human(1536) != "1.5 KiB" || human(10) != "10 B" {
		t.Fatal(human(1536))
	}
}
