package engine

import (
	"time"

	"github.com/3zzozi/waha-pool/internal/health"
	"github.com/3zzozi/waha-pool/internal/placement"
	"github.com/3zzozi/waha-pool/internal/providers"
)

// ProviderStatus is one provider's view in Status.
type ProviderStatus struct {
	ID             string       `json:"id"`
	Kind           string       `json:"kind"`
	Domain         string       `json:"failure_domain"`
	State          health.State `json:"state"`
	Configured     bool         `json:"configured"`
	Draining       bool         `json:"draining"`
	QuotaUsed      int64        `json:"quota_used"`
	QuotaTotal     int64        `json:"quota_total"`
	QuotaUnlimited bool         `json:"quota_unlimited"`
	Stored         int64        `json:"stored_by_waha"`
	LastError      string       `json:"last_error,omitempty"`
	LastSuccess    time.Time    `json:"last_success,omitzero"`
}

// Status is an honest summary of capacity and health.
type Status struct {
	Profile placement.Profile `json:"profile"`
	K       int               `json:"data_shards"`
	M       int               `json:"parity_shards"`
	Warning string            `json:"warning,omitempty"`

	// Raw is what the provider accounts report (including space used by
	// other things, e.g. mail).
	RawTotal int64 `json:"raw_total"`
	RawFree  int64 `json:"raw_free"`
	// Usable is how much data fits with the current layout, after parity
	// overhead and safety reserves, before compression.
	UsableTotal int64 `json:"usable_total"`
	UsableFree  int64 `json:"usable_free"`
	// EstimatedFreeWithCompression applies the compression ratio measured
	// on the data stored so far to UsableFree. It is an estimate: future
	// data may compress differently.
	EstimatedFreeWithCompression int64   `json:"estimated_free_with_compression"`
	CompressionRatio             float64 `json:"compression_ratio"`

	Files            int   `json:"files"`
	LogicalBytes     int64 `json:"logical_bytes"`
	UniqueBytes      int64 `json:"unique_bytes"`
	StoredBytes      int64 `json:"stored_bytes"`
	ShardBytes       int64 `json:"shard_bytes"`
	DedupSaved       int64 `json:"dedup_saved"`
	CompressionSaved int64 `json:"compression_saved"`

	RepairQueue  int              `json:"repair_queue"`
	LastSnapshot string           `json:"last_snapshot,omitempty"`
	Providers    []ProviderStatus `json:"providers"`
}

// Status reports capacity and health from stored data and the latest quota
// readings (call RefreshQuotas or CheckHealth first for fresh numbers).
func (e *Engine) Status() (Status, error) {
	if _, err := e.currentPool(); err != nil {
		return Status{}, err
	}
	st, err := e.store.Stats()
	if err != nil {
		return Status{}, err
	}
	recs, err := e.store.Providers()
	if err != nil {
		return Status{}, err
	}
	e.mu.RLock()
	choice := e.choice
	e.mu.RUnlock()

	s := Status{
		Profile: choice.Profile, K: choice.K, M: choice.M, Warning: choice.Warning,
		Files: st.Files, LogicalBytes: st.LogicalBytes, UniqueBytes: st.UniqueBytes,
		StoredBytes: st.SealedBytes, ShardBytes: st.ShardBytes, RepairQueue: st.RepairQueue,
		DedupSaved:       max(st.LogicalBytes-st.UniqueBytes, 0),
		CompressionSaved: max(st.UniqueBytes-st.SealedBytes, 0),
	}
	s.LastSnapshot, _, _ = e.store.Meta("last_snapshot_at")

	totalCaps := map[string]int64{}
	freeCaps := map[string]int64{}
	for _, r := range recs {
		_, configured := e.provider(r.ID)
		state := health.State(r.State)
		if configured {
			state = e.state(r.ID)
		}
		ps := ProviderStatus{
			ID: r.ID, Kind: r.Kind, Domain: r.Domain, State: state, Configured: configured, Draining: r.Draining,
			QuotaUsed: r.QuotaUsed, QuotaTotal: r.QuotaTotal, QuotaUnlimited: r.QuotaUnlimited,
			Stored: st.ByProvider[r.ID], LastError: r.LastError, LastSuccess: r.LastSuccessAt,
		}
		s.Providers = append(s.Providers, ps)
		if !configured || state == health.Dead || r.Draining {
			continue
		}
		if !r.QuotaUnlimited {
			s.RawTotal += r.QuotaTotal
			s.RawFree += max(r.QuotaTotal-r.QuotaUsed, 0)
		}
		placeable := placement.Placeable(providers.Quota{Used: r.QuotaUsed, Total: r.QuotaTotal, Unlimited: r.QuotaUnlimited})
		totalCaps[r.Domain] += placeable + ps.Stored
		if state.Writable() {
			freeCaps[r.Domain] += placeable
		}
	}
	s.UsableTotal = placement.Usable(values(totalCaps), choice.K, choice.M)
	s.UsableFree = placement.Usable(values(freeCaps), choice.K, choice.M)
	s.EstimatedFreeWithCompression = s.UsableFree
	if st.UniqueBytes > 0 && st.SealedBytes > 0 {
		s.CompressionRatio = float64(st.SealedBytes) / float64(st.UniqueBytes)
		if s.CompressionRatio < 1 {
			s.EstimatedFreeWithCompression = int64(float64(s.UsableFree) / s.CompressionRatio)
		}
	}
	return s, nil
}

func values(m map[string]int64) []int64 {
	out := make([]int64, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}
