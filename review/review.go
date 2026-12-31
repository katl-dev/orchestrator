// Package review implements the disposition rule as a pure function of the
// verified fields described in docs/design/delivery.md#review-convergence.
package review

import (
	"slices"

	"github.com/katl-dev/orchestrator/field"
)

type Question string

const (
	DoneWhen          Question = "done_when"
	Defect            Question = "defect"
	Contract          Question = "contract"
	Rule              Question = "rule"
	QuestionStructure Question = "structure"
)

type Origin string

const (
	Change Origin = "change"
	Main   Origin = "main"
)

// Basis identifies what establishes a finding independently of the plan, if anything.
type Basis string

const (
	BasisIssue     Basis = "issue"
	BasisDesign    Basis = "design"
	BasisGuidance  Basis = "guidance"
	BasisBehaviour Basis = "behaviour"
	BasisPlanOnly  Basis = "plan_only"
)

type Trigger string

const (
	Ordinary   Trigger = "ordinary"
	Untrusted  Trigger = "untrusted"
	Operator   Trigger = "operator"
	Coinciding Trigger = "coinciding"
	None       Trigger = "none"
)

type Consequence string

const (
	WrongResult     Consequence = "wrong_result"
	CrashOrHang     Consequence = "crash_or_hang"
	DataLoss        Consequence = "data_loss"
	UnsafeRepeat    Consequence = "unsafe_repeat"
	SpuriousRefusal Consequence = "spurious_refusal"
	WeakTest        Consequence = "weak_test"
	Diagnostics     Consequence = "diagnostics"
	Cosmetic        Consequence = "cosmetic"
	Other           Consequence = "other"
)

type Disposition string

const (
	Structure            Disposition = "structure"
	Nit                  Disposition = "nit"
	ArchitectureFollowUp Disposition = "architecture follow-up"
	FollowUp             Disposition = "follow-up"
	Block                Disposition = "block"
)

type Verdict string

const (
	Approve Verdict = "approve"
	Changes Verdict = "changes"
	Design  Verdict = "design"
)

// Facts describes a finding. Elsewhere contains the sites listed by the finder
// or confirmed by the checker, according to whose facts these are.
type Facts struct {
	Question
	Origin
	Basis
	Trigger
	Consequence
	Elsewhere []field.Location
}

// Check supplies the verified fields for a finding that holds.
type Check struct {
	Origin
	Basis
	Trigger
	Consequence
	Confirmed []field.Location
}

// Decision records the first rule that matched and whether a later round
// capped its disposition.
type Decision struct {
	Disposition
	Rule   int
	Capped bool
}

// Decide applies the disposition rules in order.
func Decide(f Facts) Decision {
	switch {
	case f.Question == QuestionStructure:
		return Decision{Disposition: Structure, Rule: 0}
	case f.Consequence == Cosmetic:
		return Decision{Disposition: Nit, Rule: 1}
	case len(f.Elsewhere) > 0:
		return Decision{Disposition: ArchitectureFollowUp, Rule: 2}
	case f.Basis == BasisPlanOnly || f.Trigger == Operator || f.Trigger == Coinciding:
		return Decision{Disposition: FollowUp, Rule: 3}
	case f.Consequence == WeakTest || f.Consequence == Diagnostics:
		return Decision{Disposition: FollowUp, Rule: 4}
	case f.Origin == Main && f.Question != DoneWhen:
		return Decision{Disposition: FollowUp, Rule: 5}
	case f.Question == DoneWhen || f.Question == Rule:
		return Decision{Disposition: Block, Rule: 6}
	case f.Origin == Change && (f.Trigger == Ordinary || f.Trigger == Untrusted):
		switch f.Consequence {
		case WrongResult, CrashOrHang, DataLoss, UnsafeRepeat, SpuriousRefusal:
			return Decision{Disposition: Block, Rule: 7}
		}
	}
	return Decision{Disposition: FollowUp, Rule: 8}
}

// VerdictOf derives the review's verdict from its dispositions.
func VerdictOf(ds []Disposition, openDecision bool) Verdict {
	if !slices.Contains(ds, Block) {
		return Approve
	}
	if openDecision {
		return Design
	}
	return Changes
}

// Added reports whether the diff since the earlier review added the finding's
// line, whether it is outside the change's own diff, or whether the failure
// survived a move unchanged.
type Added int

const (
	OnAddedLine Added = iota
	OffAddedLines
	DiffUnreadable
	OutsideChange
	Relocated // added line with the same verified failure as an earlier capped follow-up
)

// LaterRound caps a finding that carries no earlier block at follow-up if the
// line is unchanged, the verified failure survived a move unchanged, or the
// line is outside the change's own diff and verified to originate on main.
// An unreadable diff leaves the disposition unchanged.
func LaterRound(d Decision, origin Origin, carriesBlock bool, added Added) Decision {
	if d.Disposition == Block && !carriesBlock && (added == OffAddedLines || added == Relocated || added == OutsideChange && origin == Main) {
		d.Disposition = FollowUp
		d.Capped = true
	}
	return d
}

// Verify uses the checker's fields and keeps the finder's question.
func Verify(finder Facts, c Check) Facts {
	return Facts{
		Question:    finder.Question,
		Origin:      c.Origin,
		Basis:       c.Basis,
		Trigger:     c.Trigger,
		Consequence: c.Consequence,
		Elsewhere:   c.Confirmed,
	}
}

// Judgement holds the verified facts and both decisions before any later-round cap.
type Judgement struct {
	Verified Facts
	Reported Decision
	Decided  Decision
}

// Judge compares the disposition on the finder's facts with the verified one.
func Judge(finder Facts, c Check) Judgement {
	verified := Verify(finder, c)
	return Judgement{
		Verified: verified,
		Reported: Decide(finder),
		Decided:  Decide(verified),
	}
}

// Overturned reports whether verification removed a block.
func (j Judgement) Overturned() bool {
	return j.Reported.Disposition == Block && j.Decided.Disposition != Block
}
