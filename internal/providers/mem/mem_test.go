package mem_test

import (
	"testing"

	"github.com/3zzozi/waha-pool/internal/providers"
	"github.com/3zzozi/waha-pool/internal/providers/mem"
	"github.com/3zzozi/waha-pool/internal/providers/providertest"
)

func TestConformance(t *testing.T) {
	providertest.Run(t, func(*testing.T) providers.Provider {
		return mem.New("mem-1", mem.Options{Capacity: 1 << 20})
	}, providertest.Options{Capacity: 1 << 20})
}

func TestConformanceUnlimited(t *testing.T) {
	providertest.Run(t, func(*testing.T) providers.Provider {
		return mem.New("mem-1", mem.Options{})
	}, providertest.Options{})
}
