package issues

import (
	"fmt"
	"math"
)

// DollarsByRisk holds a list-price dollar amount for each risk class.
type DollarsByRisk struct {
	Ordinary float64 `toml:"ordinary"`
	Risky    float64 `toml:"risky"`
}

// IssueLimits holds the configured ceiling for one scope and the cap for all
// work on the issue since its last maintainer release or reset.
type IssueLimits struct {
	RescopeAt DollarsByRisk
	SpendCap  DollarsByRisk
}

func DefaultIssueLimits() IssueLimits {
	return IssueLimits{
		RescopeAt: DollarsByRisk{Ordinary: 5, Risky: 10},
		SpendCap:  DollarsByRisk{Ordinary: 20, Risky: 40},
	}
}

func (l IssueLimits) Validate() error {
	if err := l.RescopeAt.validate("rescope_at", true); err != nil {
		return err
	}
	return l.SpendCap.validate("spend_cap", false)
}

func (d DollarsByRisk) validate(key string, positive bool) error {
	for _, entry := range []struct {
		class  string
		amount float64
	}{
		{"ordinary", d.Ordinary},
		{"risky", d.Risky},
	} {
		v := entry.amount
		if !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0 && (!positive || v > 0) {
			continue
		}
		constraint := "non-negative"
		if positive {
			constraint = "positive"
		}
		return fmt.Errorf("%s.%s must be a finite, %s amount", key, entry.class, constraint)
	}
	return nil
}

type SpendOutcome int

const (
	BelowLimits SpendOutcome = iota
	AtCeiling
	AtCap
)

// AssessSpend compares the unrounded recorded total with the ceiling bound at
// first grant and the cap for the current risk class. The cap always wins.
func AssessSpend(total, ceiling, cap float64) SpendOutcome {
	switch {
	case total >= cap:
		return AtCap
	case total >= ceiling:
		return AtCeiling
	default:
		return BelowLimits
	}
}
