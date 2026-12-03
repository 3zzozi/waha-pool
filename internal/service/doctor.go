package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/providers/mega"
	"github.com/3zzozi/waha-pool/internal/svcinstall"
)

// Check is one doctor finding.
type Check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Doctor diagnoses common problems and says how to fix each.
func (s *Service) Doctor(ctx context.Context) []Check {
	var out []Check
	add := func(name string, ok bool, detail, fix string) {
		out = append(out, Check{Name: name, OK: ok, Detail: detail, Fix: fix})
	}
	st := s.State()
	add("pool", st == Ready, string(st), map[State]string{
		Uninitialized: "run `waha init` (or open `waha ui`) to set up a pool",
		Locked:        "unlock it with `waha unlock`, or start the daemon",
		SettingUp:     "finish the setup wizard",
	}[st])

	probe := "doctor/probe/" + RandomToken(4)
	kr := s.sec.primary // the OS keyring (or a test double)
	err := kr.Set(probe, []byte("x"))
	if err == nil {
		_ = kr.Delete(probe)
	}
	add("OS keyring", err == nil, errDetail(err, "available"),
		"credentials fall back to an encrypted file; the daemon needs WAHA_PASSPHRASE_FILE to unlock unattended")

	cfg := s.Config()
	for _, p := range cfg.Providers {
		if p.Type == "mega" {
			_, err := mega.FindMEGAcmd()
			add("MEGAcmd", err == nil, errDetail(err, "installed"), "install MEGAcmd from https://mega.io/cmd and run `mega-login`")
			break
		}
	}

	rel, _, rerr := svcinstall.Render(runtime.GOOS, svcinstall.Spec{Binary: "/x"})
	if rerr == nil {
		home, _ := os.UserHomeDir()
		_, err := os.Stat(filepath.Join(home, rel))
		add("background service", err == nil, errDetail(err, "installed"), "run `waha service install`")
	}

	eng, err := s.ready()
	if err != nil {
		return out
	}
	s.mu.Lock()
	for id, e := range s.built {
		add("provider "+id, false, e.Error(), "reconnect it in the dashboard, or with `waha add --reconnect "+id+"`")
	}
	s.mu.Unlock()
	_ = eng.RefreshQuotas(ctx)
	hs, _ := eng.ProviderHealths()
	for _, h := range hs {
		ok := h.State == health.Healthy && !h.AuthProblem
		fix := ""
		switch {
		case h.AuthProblem:
			fix = "reconnect: the sign-in expired or was revoked"
		case h.State == health.ReadOnly:
			fix = "the account is full; free space or add another provider"
		case h.State != health.Healthy:
			fix = "check the provider's status page; Waha Pool keeps retrying"
		}
		add("provider "+h.ID, ok, fmt.Sprintf("%s, %s of %s used", h.State, human(h.QuotaUsed), human(h.QuotaTotal)), fix)
	}
	status, err := eng.Status()
	if err == nil {
		add("redundancy", status.Warning == "", fmt.Sprintf("%d+%d (%s)", status.K, status.M, status.Profile), status.Warning)
		add("repair queue", status.RepairQueue == 0, fmt.Sprintf("%d shard(s) waiting", status.RepairQueue), "run `waha repair`")
		last, perr := time.Parse(time.RFC3339, status.LastSnapshot)
		add("metadata backup", perr == nil && time.Since(last) < 48*time.Hour, "last snapshot "+status.LastSnapshot,
			"make sure the daemon is running; snapshots let you recover on a new machine")
	}
	alerts, _ := eng.Store().Alerts(true, 100)
	add("alerts", len(alerts) == 0, fmt.Sprintf("%d active", len(alerts)), "see `waha status` or the dashboard's Activity page")
	return out
}

func errDetail(err error, ok string) string {
	if err != nil {
		return err.Error()
	}
	return ok
}

func human(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
