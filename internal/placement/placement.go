// Package placement decides how much a pool can honestly store and where
// each shard goes.
//
// Providers have very different sizes (2–20 GB free tiers), and every shard
// of a chunk must sit in a different failure domain. So usable capacity is
// not "raw × k/(k+m)". With stripe width w = k+m, the most shard data the
// pool can hold is w·X, where X is the largest per-domain load satisfying
//
//	Σ min(capacityᵢ, X) ≥ w·X      (water-filling)
//
// and the user data that fits is k·X. Placing each chunk's shards on the w
// domains with the most free space reaches this bound, which is what the
// Greedy placer does.
package placement

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/providers"
)

// Profile is a redundancy profile: it fixes the number of parity shards.
type Profile string

const (
	MaxCapacity Profile = "max-capacity" // survives losing 1 provider
	Balanced    Profile = "balanced"     // survives losing 2 providers (default)
	Safe        Profile = "safe"         // survives losing 3 providers
)

// Profiles lists the profiles in order of increasing safety.
var Profiles = []Profile{MaxCapacity, Balanced, Safe}

// ParseProfile validates a profile name.
func ParseProfile(s string) (Profile, error) {
	for _, p := range Profiles {
		if string(p) == s {
			return p, nil
		}
	}
	return "", fmt.Errorf("unknown redundancy profile %q (choose max-capacity, balanced or safe)", s)
}

// Parity returns m, the number of providers that can be lost.
func (p Profile) Parity() int {
	switch p {
	case MaxCapacity:
		return 1
	case Safe:
		return 3
	default:
		return 2
	}
}

// MaxK caps the number of data shards; beyond this, reads need too many
// requests for little capacity gain.
const MaxK = 8

// WaterFill returns the largest per-domain load X with Σ min(cᵢ, X) ≥ w·X.
// It returns 0 if there are fewer than w domains with space.
func WaterFill(caps []int64, w int) int64 {
	if w < 1 {
		return 0
	}
	positive := 0
	var sum int64
	for _, c := range caps {
		if c > 0 {
			positive++
			sum += c
		}
	}
	if positive < w {
		return 0
	}
	// X counts stripes (one shard per domain each), so it is bounded by the
	// total capacity spread over w domains, not by the largest domain.
	hi := sum / int64(w)
	// f(X) = Σ min(cᵢ, X) − w·X is concave with f(0) = 0, so {X : f(X) ≥ 0}
	// is an interval [0, X*]; binary search for X*.
	ok := func(x int64) bool {
		var sum int64
		for _, c := range caps {
			sum += min(max(c, 0), x)
		}
		return sum >= int64(w)*x
	}
	lo := int64(0)
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		if ok(mid) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo
}

// Usable returns how many bytes of (sealed) data fit with k data and m parity
// shards over failure domains with the given capacities.
func Usable(caps []int64, k, m int) int64 {
	return int64(k) * WaterFill(caps, k+m)
}

// Choice is a concrete erasure-coding layout for a pool.
type Choice struct {
	Profile Profile
	K, M    int
	Raw     int64 // sum of capacities
	Usable  int64 // data bytes that fit (before compression)
	Warning string
}

// Choose picks k for the profile's parity so usable capacity is as large as
// possible. With too few providers for the profile it lowers m and explains
// why in Warning. caps are per failure domain.
func Choose(caps []int64, profile Profile) (Choice, error) {
	c := Choice{Profile: profile, M: profile.Parity()}
	n := 0
	for _, cp := range caps {
		if cp > 0 {
			n++
			c.Raw += cp
		}
	}
	switch {
	case n == 0:
		return c, errors.New("placement: no provider with free space")
	case n == 1:
		c.K, c.M = 1, 0
		c.Usable = caps[slices.IndexFunc(caps, func(x int64) bool { return x > 0 })]
		c.Warning = "Only one provider is connected, so there is NO redundancy: if it fails, data is lost. Add more providers."
		return c, nil
	case n <= c.M:
		c.Warning = fmt.Sprintf("The %s profile needs at least %d providers; with %d connected, only %d provider loss(es) can be survived.",
			profile, c.M+1, n, n-1)
		c.M = n - 1
	}
	best := int64(-1)
	for k := 1; k <= min(MaxK, n-c.M); k++ {
		u := Usable(caps, k, c.M)
		// Prefer fewer shards when the gain is under 0.5%: fewer requests per
		// read and write for practically the same space.
		if best < 0 || u > best+best/200 {
			best, c.K = u, k
		}
	}
	c.Usable = best
	return c, nil
}

// Reserve is the safety margin kept free on every provider (some share their
// quota with mail or photos): 2% of the total, at least 64 MiB, at most 1 GiB.
func Reserve(total int64) int64 {
	return min(max(total/50, 64<<20), 1<<30)
}

// Placeable returns the space waha may use on a provider given its quota.
func Placeable(q providers.Quota) int64 {
	if q.Unlimited {
		return 1 << 50
	}
	return max(q.Free()-Reserve(q.Total), 0)
}

// Greedy places shards on the failure domains with the most free space,
// tracking reservations between quota refreshes. It implements
// pipeline.Placer and is safe for concurrent use.
type Greedy struct {
	mu   sync.Mutex
	byID map[string]*entry
	doms map[string][]*entry
}

type entry struct {
	p        providers.Provider
	free     int64
	writable bool
}

// NewGreedy creates a placer; call Update with real quotas before use.
// Providers start writable with unknown (zero) free space.
func NewGreedy(provs []providers.Provider) *Greedy {
	g := &Greedy{byID: map[string]*entry{}, doms: map[string][]*entry{}}
	for _, p := range provs {
		e := &entry{p: p, writable: true}
		g.byID[p.ID()] = e
		g.doms[p.FailureDomain()] = append(g.doms[p.FailureDomain()], e)
	}
	return g
}

// Update sets a provider's placeable space and whether new shards may go
// there (false for read-only, dead or draining providers).
func (g *Greedy) Update(id string, placeable int64, writable bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if e, ok := g.byID[id]; ok {
		e.free, e.writable = placeable, writable
	}
}

// Candidates returns one provider per failure domain, most free space first,
// skipping domains in exclude and those without room for a shard. The first
// n are reserved for this chunk; the rest are fallbacks.
func (g *Greedy) Candidates(id keys.ChunkID, n int, shardSize int64) []providers.Provider {
	return g.CandidatesExcluding(id, n, shardSize, nil)
}

// CandidatesExcluding is Candidates with some failure domains excluded (used
// by repair, where the chunk's other shards already occupy domains).
func (g *Greedy) CandidatesExcluding(id keys.ChunkID, n int, shardSize int64, exclude map[string]bool) []providers.Provider {
	g.mu.Lock()
	defer g.mu.Unlock()
	type cand struct {
		e   *entry
		tie [8]byte
	}
	var cands []cand
	for dom, group := range g.doms {
		if exclude[dom] {
			continue
		}
		var best *entry
		for _, e := range group {
			if !e.writable || e.free < shardSize {
				continue
			}
			if best == nil || e.free > best.free || (e.free == best.free && e.p.ID() < best.p.ID()) {
				best = e
			}
		}
		if best == nil {
			continue
		}
		h := sha256.Sum256(append(id[:], dom...))
		var tie [8]byte
		copy(tie[:], h[:8])
		cands = append(cands, cand{best, tie})
	}
	// Bucket free space to ~1/64 of the largest so near-equal domains are
	// spread by hash instead of always picking the same one.
	var top int64
	for _, c := range cands {
		top = max(top, c.e.free)
	}
	bucket := max(top/64, 1)
	slices.SortFunc(cands, func(a, b cand) int {
		if fa, fb := a.e.free/bucket, b.e.free/bucket; fa != fb {
			if fa > fb {
				return -1
			}
			return 1
		}
		return slices.Compare(a.tie[:], b.tie[:])
	})
	out := make([]providers.Provider, len(cands))
	for i, c := range cands {
		out[i] = c.e.p
		if i < n {
			c.e.free -= shardSize
		}
	}
	return out
}

// UploadFailed marks a provider full when an upload hits its quota.
func (g *Greedy) UploadFailed(id string, err error) {
	if !errors.Is(err, providers.ErrQuotaExceeded) && !errors.Is(err, providers.ErrReadOnly) {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if e, ok := g.byID[id]; ok {
		e.free = 0
	}
}
