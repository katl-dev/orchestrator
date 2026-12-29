package budget

import (
	"cmp"
	"math"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/measures"
)

type paceState int

const (
	onPace paceState = iota
	ahead
	spent
)

// Level is the fleet-wide step after selecting a profile. Holding new
// attempts on a spent pool is enforced separately, per dispatch.
type Level int

const (
	StepLowerConcurrency Level = 2
	StepCheaperReviews   Level = 3
	StepHoldUnplanned    Level = 4
)

type resetSource string

// ResetAnchor identifies a reset derived from the configured anchor.
const ResetAnchor = "anchor"

const resetReading resetSource = "reading"

type limitPace struct {
	state        paceState
	reset        time.Time
	source       resetSource
	used         float64
	usedKnown    bool
	lead         float64
	uncalibrated bool
}

type poolPace struct {
	limits []limitPace // in the pool's configuration order
	lead   float64
}

func (p poolPace) forModel(pool agent.Pool, model string) paceState {
	if pool.Off {
		return spent
	}
	state := onPace
	for i, pace := range p.limits {
		if pool.Limits[i].Counts(model) {
			state = max(state, pace.state)
		}
	}
	return state
}

const readingLifetime = 4 * time.Hour

func paceLimit(now time.Time, margin float64, off bool, limit agent.Limit, record limitRecord, attempts []measures.Attempt) limitPace {
	calibration := cmp.Or(record.Measured, record.Calibration)
	if limit.Dollars > 0 {
		calibration = 100 / limit.Dollars
	}
	result := limitPace{source: ResetAnchor, uncalibrated: calibration == 0}
	// The remainder works even when the configured anchor is after now.
	elapsed := now.Sub(limit.Anchor) % limit.Length
	if elapsed < 0 {
		elapsed += limit.Length
	}
	result.reset = now.Add(limit.Length - elapsed)

	reading := record.Reading
	fresh := reading != nil && now.Sub(reading.ObservedAt) <= readingLifetime
	if fresh && !reading.ResetsAt.IsZero() {
		// A reset ends the reading's window even if the reading is still fresh.
		fresh = now.Before(reading.ResetsAt)
		if fresh {
			result.reset, result.source = reading.ResetsAt, resetReading
		}
	}
	start := result.reset.Add(-limit.Length)
	switch {
	case fresh:
		result.used = reading.Used
		if calibration != 0 {
			result.used += calibration * (limitSpend(limit, attempts, nil) - reading.Mark)
		}
	case calibration != 0:
		result.used = calibration * limitSpend(limit, attempts, func(a measures.Attempt) bool {
			return !a.Ended.IsZero() && !a.Ended.Before(start) && a.Ended.Before(now)
		})
	default:
		if off {
			result.state = spent
		}
		return result
	}
	result.usedKnown = true

	if limit.Paced {
		fraction := min(1, max(0, float64(now.Sub(start))/float64(limit.Length)))
		result.lead = result.used - limit.Target*fraction
	}
	switch {
	case off || result.used >= limit.Target:
		result.state = spent
	case limit.Paced && result.lead > margin:
		result.state = ahead
	}
	return result
}

func limitSpend(limit agent.Limit, attempts []measures.Attempt, includes func(measures.Attempt) bool) float64 {
	var total float64
	for _, attempt := range attempts {
		if includes == nil || includes(attempt) {
			dollars, _ := measures.Spend(attempt, limit.Counts)
			total += dollars
		}
	}
	return total
}

func pacePool(now time.Time, margin float64, pool agent.Pool, records poolRecord, attempts []measures.Attempt) poolPace {
	result := poolPace{limits: make([]limitPace, len(pool.Limits))}
	largest := math.Inf(-1)
	for i, limit := range pool.Limits {
		pacing := paceLimit(now, margin, pool.Off, limit, records[limitKey(limit.Window, limit.Scope)], attempts)
		result.limits[i] = pacing
		if limit.Paced {
			largest = max(largest, pacing.lead)
		}
	}
	if !math.IsInf(largest, -1) {
		result.lead = largest
	}
	return result
}

func fleetLevel(pools map[string]poolPace, margin float64) Level {
	if len(pools) == 0 {
		return 0
	}
	smallest := math.Inf(1)
	for _, pool := range pools {
		smallest = min(smallest, pool.lead)
	}
	switch {
	case smallest > 3*margin:
		return StepHoldUnplanned
	case smallest > 2*margin:
		return StepCheaperReviews
	case smallest > margin:
		return StepLowerConcurrency
	default:
		return 0
	}
}

func poolAttempts(pool agent.Pool, records []controlplane.AttemptRecord) []measures.Attempt {
	var attempts []measures.Attempt
	for _, record := range records {
		for _, view := range record.SpendRecords() {
			profile, err := agent.ParseProfile(view.Profile)
			if err == nil && profile.Harness == pool.Harness {
				attempts = append(attempts, view.Measure())
			}
		}
	}
	return attempts
}
