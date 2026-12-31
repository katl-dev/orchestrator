package issues

import (
	"fmt"
	"math"
	"slices"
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

// AssessSpendAdmission applies the monetary limit to an ordinary due step.
// Controllers check holds and readiness, supply the ordinary retry limits
// and persist grants before dispatch. Admission confers no review coverage.
func AssessSpendAdmission(request SpendRequest, history SpendHistory) SpendAdmission {
	if request.GrantID != "" {
		if i := slices.IndexFunc(history.Grants, func(g SpendGrant) bool { return g.ID == request.GrantID }); i >= 0 {
			g := history.Grants[i]
			return SpendAdmission{
				Path:     SpendRecorded,
				Sequence: g.Step.Sequence,
				Member:   g.Step.Member,
				Resume:   g.State == SpendInFlight && g.Step == request.Step,
				Reason:   "The grant identity is already recorded.",
			}
		}
	}
	switch {
	case request.Spend == AtCap:
		return SpendAdmission{Path: SpendCapPath, Reason: "The issue spend cap is reached."}
	case request.ResolutionPending:
		return SpendAdmission{Path: SpendCeilingPath, Reason: "A recorded resolution owns the next step."}
	case request.RecordedFault:
		return SpendAdmission{Path: SpendCeilingPath, Reason: "The recorded fault owns recovery."}
	case request.PositiveScope:
		return SpendAdmission{Path: SpendCeilingPath, Reason: "Positive scope evidence calls for restricted triage."}
	case request.WithoutModel && request.ConfirmedBlocker:
		return SpendAdmission{Path: SpendCeilingPath, Reason: "A confirmed review blocker remains."}
	}
	step := request.Step
	if request.Spend == AtCeiling && !request.WithoutModel &&
		(step.Sequence.Route == FirstReview || step.Sequence.Route == NarrowedReplan) &&
		step.Slot <= request.Slots && history.admits(step) {
		return SpendAdmission{
			Path:     SpendException,
			Sequence: step.Sequence,
			Member:   step.Member,
			Reason:   "The due step is within its credited sequence.",
		}
	}
	first := history.firstFinishingGrant()
	approved := spendApproval(history.latestSpendVerdict())
	if (first >= 0 || history.FinishingStop != "") &&
		(request.Spend == AtCeiling || history.FinishingStop == "" && approved) {
		return history.assessFinishing(request, first)
	}
	if request.WithoutModel {
		return spendWithoutModel(SpendSequence{})
	}
	if request.Spend == BelowLimits {
		return SpendAdmission{Path: SpendOrdinary, Reason: "Spend is below both limits."}
	}
	if step.Sequence.Route == ApprovedDelivery || step.Sequence == (SpendSequence{}) && approved {
		return history.assessFinishing(request, first)
	}
	return SpendAdmission{Path: SpendCeilingPath, Reason: "The due step has no remaining ceiling allowance."}
}

func spendWithoutModel(sequence SpendSequence) SpendAdmission {
	return SpendAdmission{
		Path:     SpendWithoutModel,
		Sequence: sequence,
		Reason:   "Ordinary delivery is ready without another model attempt.",
	}
}
