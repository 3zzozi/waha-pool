// Package daemon runs a pool unattended: daily light checks (the keepalive),
// monthly scrubs with a heartbeat, repairs, garbage collection, snapshots,
// rebalancing and alerts. Job times are persisted, so jobs missed while the
// machine was off run at the next start, and timing is jittered so checks
// don't happen at robotic, fixed times.
//
// Keepalive is minimal real activity (token refresh, quota read, listing,
// and a monthly verified read plus a tiny heartbeat write/delete). It never
// generates fake traffic and never tries to look like a human.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/3zzozi/waha-pool/internal/alert"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/store"
)

// Config tunes the schedule. Zero values use the defaults.
type Config struct {
	LightCheckEvery time.Duration // default 24h
	ScrubEvery      time.Duration // default 30 days
	ScrubFraction   float64       // default 0.02 (2%)
	ScrubMinShards  int           // default 20
	RepairEvery     time.Duration // default 15m
	GCEvery         time.Duration // default 24h
	SnapshotEvery   time.Duration // default 24h
	RebalanceEvery  time.Duration // default 7 days
	AlertEvery      time.Duration // default 15m
	// Jitter is the fraction of each interval added or removed at random
	// (default 0.1).
	Jitter float64
	// Tick is how often the scheduler looks for due jobs (default 30s).
	Tick  time.Duration
	Clock func() time.Time
	Log   *slog.Logger
}

func (c *Config) defaults() {
	set := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	set(&c.LightCheckEvery, 24*time.Hour)
	set(&c.ScrubEvery, 30*24*time.Hour)
	set(&c.RepairEvery, 15*time.Minute)
	set(&c.GCEvery, 24*time.Hour)
	set(&c.SnapshotEvery, 24*time.Hour)
	set(&c.RebalanceEvery, 7*24*time.Hour)
	set(&c.AlertEvery, 15*time.Minute)
	set(&c.Tick, 30*time.Second)
	if c.ScrubFraction <= 0 {
		c.ScrubFraction = 0.02
	}
	if c.ScrubMinShards <= 0 {
		c.ScrubMinShards = 20
	}
	if c.Jitter <= 0 {
		c.Jitter = 0.1
	}
	if c.Clock == nil {
		c.Clock = time.Now
	}
	if c.Log == nil {
		c.Log = slog.Default()
	}
}

// Daemon schedules maintenance for one engine.
type Daemon struct {
	cfg    Config
	e      *engine.Engine
	store  *store.Store
	alerts *alert.Manager

	mu      sync.Mutex
	facts   Facts
	running string
	rng     *rand.Rand
}

// New returns a daemon. alerts may be nil (no notifications, alerts still
// recorded if the store is shared).
func New(e *engine.Engine, alerts *alert.Manager, cfg Config) *Daemon {
	cfg.defaults()
	if alerts == nil {
		alerts = &alert.Manager{Store: e.Store(), Clock: cfg.Clock}
	}
	return &Daemon{cfg: cfg, e: e, store: e.Store(), alerts: alerts,
		rng: rand.New(rand.NewPCG(uint64(cfg.Clock().UnixNano()), 0x5eed))} //nolint:gosec // jitter only
}

type job struct {
	name  string
	every time.Duration
	run   func(ctx context.Context) error
}

func (d *Daemon) jobs() ([]job, error) {
	hs, err := d.e.ProviderHealths()
	if err != nil {
		return nil, err
	}
	var js []job
	for _, h := range hs {
		id := h.ID
		js = append(js,
			job{"light-check:" + id, d.cfg.LightCheckEvery, func(ctx context.Context) error { return d.e.LightCheck(ctx, id) }},
			job{"scrub:" + id, d.cfg.ScrubEvery, func(ctx context.Context) error {
				_, err := d.e.ScrubProvider(ctx, id, d.cfg.ScrubFraction, d.cfg.ScrubMinShards)
				if err == nil {
					err = d.repair(ctx)
				}
				return err
			}},
		)
	}
	js = append(js,
		job{"repair", d.cfg.RepairEvery, d.repair},
		job{"gc", d.cfg.GCEvery, func(ctx context.Context) error { _, err := d.e.GC(ctx); return err }},
		job{"snapshot", d.cfg.SnapshotEvery, d.snapshot},
		job{"rebalance", d.cfg.RebalanceEvery, func(ctx context.Context) error {
			_, err := d.e.Rebalance(ctx, engine.RebalanceOptions{MaxMoves: 500})
			return err
		}},
		job{"alerts", d.cfg.AlertEvery, d.evaluateAlerts},
	)
	return js, nil
}

func (d *Daemon) repair(ctx context.Context) error {
	res, err := d.e.Repair(ctx)
	d.mu.Lock()
	d.facts.UnrecoverableChunks = res.Unrecoverable
	d.mu.Unlock()
	return err
}

func (d *Daemon) snapshot(ctx context.Context) error {
	_, err := d.e.Snapshot(ctx)
	d.mu.Lock()
	d.facts.SnapshotFailing = err != nil
	d.mu.Unlock()
	return err
}

func (d *Daemon) evaluateAlerts(ctx context.Context) error {
	hs, err := d.e.ProviderHealths()
	if err != nil {
		return err
	}
	st, err := d.e.Status()
	if err != nil {
		return err
	}
	d.mu.Lock()
	facts := d.facts
	d.mu.Unlock()
	return d.alerts.Apply(ctx, Rules(d.cfg.Clock(), hs, st, facts))
}

// jittered returns base ± Jitter·base.
func (d *Daemon) jittered(base time.Duration) time.Duration {
	d.mu.Lock()
	defer d.mu.Unlock()
	span := float64(base) * d.cfg.Jitter
	return base + time.Duration((d.rng.Float64()*2-1)*span)
}

// RunOnce runs every job that is due (or overdue, e.g. after the machine was
// off), oldest first, one at a time. It returns how many ran.
func (d *Daemon) RunOnce(ctx context.Context) (int, error) {
	js, err := d.jobs()
	if err != nil {
		return 0, err
	}
	now := d.cfg.Clock()
	type due struct {
		j  job
		at time.Time
	}
	var dues []due
	for _, j := range js {
		r, err := d.store.JobRun(j.name)
		if err != nil {
			return 0, err
		}
		if r.NextAt.IsZero() {
			// First time: spread new jobs out instead of running them all at
			// once (light checks soon, scrubs within the first interval).
			first := now.Add(time.Duration(d.rng.Float64() * float64(min(j.every, time.Hour))))
			if j.name == "alerts" || j.name == "repair" {
				first = now
			}
			if err := d.store.SaveJobRun(store.JobRun{Name: j.name, NextAt: first}); err != nil {
				return 0, err
			}
			r.NextAt = first
		}
		if !r.NextAt.After(now) {
			dues = append(dues, due{j, r.NextAt})
		}
	}
	slices.SortFunc(dues, func(a, b due) int { return a.at.Compare(b.at) })
	ran := 0
	for _, x := range dues {
		if ctx.Err() != nil {
			break
		}
		d.runJob(ctx, x.j)
		ran++
	}
	if ran > 0 {
		// Problems found by jobs show up as alerts promptly.
		_ = d.evaluateAlerts(ctx)
	}
	return ran, ctx.Err()
}

func (d *Daemon) runJob(ctx context.Context, j job) {
	d.mu.Lock()
	d.running = j.name
	d.mu.Unlock()
	start := d.cfg.Clock()
	err := j.run(ctx)
	end := d.cfg.Clock()
	d.mu.Lock()
	d.running = ""
	d.mu.Unlock()
	if errors.Is(err, context.Canceled) {
		// Interrupted by shutdown: leave it due so it runs at next start.
		return
	}
	r := store.JobRun{Name: j.name, LastStart: start, LastEnd: end, LastOK: err == nil, NextAt: end.Add(d.jittered(j.every))}
	if err != nil {
		r.LastError = err.Error()
		// Retry failed jobs sooner, but not in a tight loop.
		r.NextAt = end.Add(min(j.every, d.jittered(time.Hour)))
		d.cfg.Log.Warn("job failed", "job", j.name, "err", err)
	} else {
		d.cfg.Log.Info("job done", "job", j.name, "took", end.Sub(start).Round(time.Millisecond))
	}
	_ = d.store.SaveJobRun(r)
}

// Run loops until ctx is canceled (SIGINT/SIGTERM in the CLI). A job in
// progress is canceled through ctx and left due for the next start.
func (d *Daemon) Run(ctx context.Context) error {
	d.cfg.Log.Info("daemon started")
	t := time.NewTicker(d.cfg.Tick)
	defer t.Stop()
	for {
		if _, err := d.RunOnce(ctx); err != nil && !errors.Is(err, context.Canceled) {
			d.cfg.Log.Error("scheduler", "err", err)
		}
		select {
		case <-ctx.Done():
			d.cfg.Log.Info("daemon stopping")
			return nil
		case <-t.C:
		}
	}
}

// JobStatus describes a scheduled job (for status and the dashboard).
type JobStatus struct {
	store.JobRun
	Running bool
}

// Jobs returns the schedule.
func (d *Daemon) Jobs() ([]JobStatus, error) {
	runs, err := d.store.JobRuns()
	if err != nil {
		return nil, err
	}
	d.mu.Lock()
	running := d.running
	d.mu.Unlock()
	out := make([]JobStatus, len(runs))
	for i, r := range runs {
		out[i] = JobStatus{JobRun: r, Running: r.Name == running}
	}
	return out, nil
}

// String implements fmt.Stringer for logs.
func (j JobStatus) String() string {
	return fmt.Sprintf("%s next=%s ok=%v", j.Name, j.NextAt.Format(time.RFC3339), j.LastOK)
}
