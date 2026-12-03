package daemon

import (
	"fmt"
	"time"

	"github.com/3zzozi/waha-pool/internal/alert"
	"github.com/3zzozi/waha-pool/internal/engine"
	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/providers"
)

// reminderLead is how long before an inactivity deadline the user is told
// to sign in on the provider's website.
const reminderLead = 30 * 24 * time.Hour

// Rules turns provider health and pool status into alert conditions. Every
// key a rule can raise is also reported inactive when the problem is gone,
// so alerts resolve themselves.
func Rules(now time.Time, hs []engine.ProviderHealth, st engine.Status, facts Facts) []alert.Condition {
	var out []alert.Condition
	add := func(active bool, key, sev, title, body, provider string) {
		out = append(out, alert.Condition{Key: key, Severity: sev, Title: title, Body: body, ProviderID: provider, Active: active})
	}
	for _, h := range hs {
		name := fmt.Sprintf("%s (%s)", h.Kind, h.ID)

		add(h.AuthProblem, "auth:"+h.ID, alert.Critical, "Reconnect "+name,
			fmt.Sprintf("Waha Pool can no longer sign in to %s: the token expired or access was revoked. "+
				"Reconnect it in the dashboard or with `waha add --reconnect %s`. Your files are still readable from the other providers.", name, h.ID), h.ID)

		add(h.State == health.Degraded && !h.AuthProblem, "failing:"+h.ID, alert.Warning, name+" is failing",
			fmt.Sprintf("%s has failed repeatedly (last error: %s). Waha Pool keeps retrying. If it does not recover within 3 days, "+
				"its data will be rebuilt on the other providers automatically.", name, h.LastError), h.ID)

		add(h.State == health.Dead, "dead:"+h.ID, alert.Critical, name+" is unreachable",
			fmt.Sprintf("%s has been failing for days, so its data is being rebuilt on the other providers. "+
				"If the account is gone for good, remove it with `waha rm-provider %s`.", name, h.ID), h.ID)

		nearlyFull := !h.QuotaUnlimited && h.QuotaTotal > 0 && float64(h.QuotaUsed) >= 0.9*float64(h.QuotaTotal)
		add(nearlyFull, "quota:"+h.ID, alert.Warning, name+" is nearly full",
			fmt.Sprintf("%s has %s free of %s. New data goes to the other providers; free up space or add a provider to keep full capacity.",
				name, human(h.QuotaTotal-h.QuotaUsed), human(h.QuotaTotal)), h.ID)

		key, sev, title, body, active := inactivity(now, h, name)
		add(active, key, sev, title, body, h.ID)
	}

	add(st.Warning != "", "redundancy", alert.Warning, "Reduced redundancy", st.Warning, "")
	add(facts.UnrecoverableChunks > 0, "data-at-risk", alert.Critical, "Some data cannot be repaired right now",
		fmt.Sprintf("%d chunk(s) have fewer readable pieces than needed. Bring failing providers back online; repair retries automatically.",
			facts.UnrecoverableChunks), "")
	add(facts.SnapshotFailing, "snapshot", alert.Warning, "File list backup is failing",
		"Waha Pool could not store its encrypted file list on any provider. Recovery on a new machine would miss recent changes until this succeeds.", "")
	return out
}

// Facts are results of recent jobs that rules need.
type Facts struct {
	UnrecoverableChunks int
	SnapshotFailing     bool
}

// inactivity reminds the user before a provider's documented inactivity
// window ends. For providers where API calls count, Waha Pool's own checks
// keep the account active and only a lack of successful calls is a problem.
func inactivity(now time.Time, h engine.ProviderHealth, name string) (key, sev, title, body string, active bool) {
	w := h.Capabilities.InactivityWindow
	if w <= 0 {
		return "login:" + h.ID, alert.Info, "", "", false
	}
	if h.Capabilities.Activity == providers.ActivityAPICounts {
		last := h.LastSuccess
		if last.IsZero() {
			last = h.AddedAt
		}
		due := last.Add(w)
		return "inactive:" + h.ID, alert.Warning, name + " may be deleted for inactivity",
			fmt.Sprintf("Waha Pool has not reached %s successfully since %s; its inactivity policy may remove the account after %s.",
				name, last.Format("2006-01-02"), due.Format("2006-01-02")), now.After(due.Add(-reminderLead))
	}
	last := h.LoginConfirmedAt
	if h.AddedAt.After(last) {
		last = h.AddedAt
	}
	due := last.Add(w)
	sev = alert.Info
	if now.After(due.Add(-7 * 24 * time.Hour)) {
		sev = alert.Warning
	}
	return "login:" + h.ID, sev, "Sign in to " + h.Kind + " on its website",
		fmt.Sprintf("%s's inactivity policy may close the account if you don't sign in by %s, and Waha Pool's background activity "+
			"may not count. Sign in on the provider's website, then confirm with `waha provider confirm-login %s` or in the dashboard.",
			name, due.Format("2006-01-02"), h.ID), now.After(due.Add(-reminderLead))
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
