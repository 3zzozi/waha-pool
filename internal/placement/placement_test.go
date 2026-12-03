package placement

import (
	"fmt"
	"testing"

	"pgregory.net/rapid"

	"github.com/3zzozi/waha-pool/internal/keys"
	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/mem"
)

const GB = int64(1) << 30

// The nine free tiers from the README, in GB.
var allTiers = []int64{15 * GB, 20 * GB, 10 * GB, 10 * GB, 10 * GB, 10 * GB, 10 * GB, 5 * GB, 2 * GB}

func approx(got, want int64, tol float64) bool {
	d := float64(got - want)
	return d >= -tol*float64(want) && d <= tol*float64(want)
}

func TestReadmeCapacityNumbers(t *testing.T) {
	// These are the numbers promised in the README; keep them honest.
	for _, c := range []struct {
		p    Profile
		want int64
	}{{MaxCapacity, 72 * GB}, {Balanced, 57 * GB}, {Safe, 45 * GB}} {
		ch, err := Choose(allTiers, c.p)
		if err != nil {
			t.Fatal(err)
		}
		if !approx(ch.Usable, c.want, 0.03) {
			t.Errorf("%s: usable %.1f GB (k=%d m=%d), README says ~%d GB", c.p, float64(ch.Usable)/float64(GB), ch.K, ch.M, c.want/GB)
		}
		if ch.Raw != 92*GB {
			t.Errorf("raw %d", ch.Raw)
		}
	}
}

func TestWaterFillSmallDomainCapsWideStripes(t *testing.T) {
	// 6+3 over all nine: Dropbox's 2 GB caps every domain's load at 2 GB.
	if got := WaterFill(allTiers, 9); got != 2*GB {
		t.Fatalf("X = %d", got)
	}
	if Usable(allTiers, 6, 3) != 12*GB {
		t.Fatal("6+3 over nine tiers should give 12 GB")
	}
	if WaterFill([]int64{10, 10}, 3) != 0 {
		t.Fatal("fewer domains than stripe width must give 0")
	}
	if WaterFill([]int64{10, 10, 10}, 3) != 10 {
		t.Fatal("equal domains fill completely")
	}
}

func TestWaterFillProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		caps := rapid.SliceOfN(rapid.Int64Range(0, 1000), 1, 12).Draw(t, "caps")
		w := rapid.IntRange(1, 12).Draw(t, "w")
		x := WaterFill(caps, w)
		sum := func(x int64) int64 {
			var s int64
			for _, c := range caps {
				s += min(c, x)
			}
			return s
		}
		if x > 0 && sum(x) < int64(w)*x {
			t.Fatalf("X=%d violates the bound", x)
		}
		if sum(x+1) >= int64(w)*(x+1) {
			t.Fatalf("X=%d is not maximal", x)
		}
	})
}

func TestChooseDegradesWithFewProviders(t *testing.T) {
	ch, _ := Choose([]int64{10 * GB}, Balanced)
	if ch.K != 1 || ch.M != 0 || ch.Warning == "" {
		t.Fatalf("one provider: %+v", ch)
	}
	ch, _ = Choose([]int64{10 * GB, 10 * GB}, Balanced)
	if ch.M != 1 || ch.K != 1 || ch.Warning == "" {
		t.Fatalf("two providers, balanced: %+v", ch)
	}
	ch, _ = Choose([]int64{10, 10, 10, 10, 10, 10}, Balanced)
	if ch.K != 4 || ch.M != 2 {
		t.Fatalf("six equal providers should give 4+2, got %d+%d", ch.K, ch.M)
	}
	if _, err := Choose(nil, Balanced); err == nil {
		t.Fatal("no providers must be an error")
	}
}

func TestReserve(t *testing.T) {
	if Reserve(2*GB) != 64<<20 || Reserve(15*GB) != 15*GB/50 || Reserve(1000*GB) != GB {
		t.Fatal("reserve bounds")
	}
	if Placeable(providers.Quota{Used: 9 * GB, Total: 10 * GB}) != GB-Reserve(10*GB) {
		t.Fatal("placeable")
	}
	if Placeable(providers.Quota{Used: 10 * GB, Total: 10 * GB}) != 0 {
		t.Fatal("full provider must have 0 placeable")
	}
}

// TestGreedyReachesWaterFillBound simulates filling the nine tiers chunk by
// chunk and checks the greedy placer stores (close to) the optimum.
func TestGreedyReachesWaterFillBound(t *testing.T) {
	const unit = 64 << 20 // shard size in the simulation
	var provs []providers.Provider
	for i := range allTiers {
		provs = append(provs, mem.New(fmt.Sprintf("p%d", i), mem.Options{}))
	}
	g := NewGreedy(provs)
	for i, c := range allTiers {
		g.Update(provs[i].ID(), c, true)
	}
	k, m := 4, 2
	chunks := 0
	for {
		id := keys.ChunkID{byte(chunks), byte(chunks >> 8), byte(chunks >> 16)}
		c := g.Candidates(id, k+m, unit)
		if len(c) < k+m {
			break
		}
		chunks++
	}
	stored := int64(chunks) * int64(k) * unit
	bound := Usable(allTiers, k, m)
	if stored < bound-int64(k+m)*unit*int64(len(allTiers)) {
		t.Fatalf("greedy stored %.1f GB, bound %.1f GB", float64(stored)/float64(GB), float64(bound)/float64(GB))
	}
}

func TestGreedyRespectsDomainsAndState(t *testing.T) {
	a1 := mem.New("gdrive-1", mem.Options{Domain: "gdrive"})
	a2 := mem.New("gdrive-2", mem.Options{Domain: "gdrive"})
	b := mem.New("b2-1", mem.Options{Domain: "b2"})
	c := mem.New("box-1", mem.Options{Domain: "box"})
	g := NewGreedy([]providers.Provider{a1, a2, b, c})
	for _, p := range []string{"gdrive-1", "gdrive-2", "b2-1", "box-1"} {
		g.Update(p, 100, true)
	}
	got := g.Candidates(keys.ChunkID{1}, 3, 10)
	if len(got) != 3 {
		t.Fatalf("expected one candidate per domain, got %d", len(got))
	}
	seen := map[string]bool{}
	for _, p := range got {
		if seen[p.FailureDomain()] {
			t.Fatal("two candidates in one domain")
		}
		seen[p.FailureDomain()] = true
	}
	g.Update("b2-1", 100, false) // read-only
	for _, p := range g.Candidates(keys.ChunkID{2}, 2, 10) {
		if p.ID() == "b2-1" {
			t.Fatal("read-only provider chosen")
		}
	}
	g.UploadFailed("box-1", providers.ErrQuotaExceeded)
	for _, p := range g.Candidates(keys.ChunkID{3}, 1, 10) {
		if p.ID() == "box-1" {
			t.Fatal("full provider chosen")
		}
	}
	ex := g.CandidatesExcluding(keys.ChunkID{4}, 1, 1, map[string]bool{"gdrive": true})
	for _, p := range ex {
		if p.FailureDomain() == "gdrive" {
			t.Fatal("excluded domain chosen")
		}
	}
}

func TestParseProfile(t *testing.T) {
	for _, p := range Profiles {
		if got, err := ParseProfile(string(p)); err != nil || got != p {
			t.Fatal(p)
		}
	}
	if _, err := ParseProfile("yolo"); err == nil {
		t.Fatal("expected error")
	}
}
