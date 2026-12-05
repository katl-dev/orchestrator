package agent_test

import (
	"math"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
)

func TestPriceCost(t *testing.T) {
	tokens := agent.Tokens{
		Input: 1e6, Output: 2e6, CacheRead: 3e6,
		CacheWriteShort: 4e6, CacheWriteLong: 5e6, CacheWriteUnstated: 6e6,
	}
	for _, tc := range []struct {
		name  string
		price agent.Price
		want  float64
	}{
		{"long dearer", agent.Price{Input: 1, Output: 10, CacheRead: 100, CacheWrite: 2, CacheWriteLong: 3}, 1 + 20 + 300 + 8 + 15 + 18},
		{"short dearer", agent.Price{Input: 1, Output: 10, CacheRead: 100, CacheWrite: 3, CacheWriteLong: 2}, 1 + 20 + 300 + 12 + 10 + 18},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.price.Cost(tokens); math.Abs(got-tc.want) > 1e-9 {
				t.Errorf("cost = %v, want %v", got, tc.want)
			}
		})
	}
}
