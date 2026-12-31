package budget

import (
	"maps"
	"slices"
	"time"
)

// Pacing is the fleet and pool state from one published pass.
type Pacing struct {
	Level Level
	Pools []PoolPacing
}

type PoolPacing struct {
	Name   string
	Limits []LimitPacing
}

type LimitPacing struct {
	Window, Scope string
	Paced         bool
	State         string
	Used, Lead    float64
	UsedKnown     bool
	Reset         time.Time
	ResetSource   string
	Uncalibrated  bool
}

// Pacing returns a copy of the last published pass, if any.
func (b *Budget) Pacing() (Pacing, bool) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if !b.last.ready {
		return Pacing{}, false
	}

	view := Pacing{Level: b.last.level, Pools: make([]PoolPacing, 0, len(b.last.pools))}
	for _, name := range slices.Sorted(maps.Keys(b.last.pools)) {
		pool := b.agents.Pools[name]
		limits := make([]LimitPacing, 0, len(pool.Limits))
		for i, pace := range b.last.pools[name].limits {
			limit := pool.Limits[i]
			limits = append(limits, LimitPacing{
				Window:       limit.Window,
				Scope:        limit.Scope,
				Paced:        limit.Paced,
				State:        pace.state.String(),
				Used:         pace.used,
				Lead:         pace.lead,
				UsedKnown:    pace.usedKnown,
				Reset:        pace.reset,
				ResetSource:  string(pace.source),
				Uncalibrated: pace.uncalibrated,
			})
		}
		view.Pools = append(view.Pools, PoolPacing{Name: name, Limits: limits})
	}
	return view, true
}

func (s paceState) String() string {
	switch s {
	case onPace:
		return "on pace"
	case ahead:
		return "ahead"
	case spent:
		return "spent"
	default:
		return "unknown"
	}
}
