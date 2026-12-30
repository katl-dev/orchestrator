package ledger

import (
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

type attemptKind int

const (
	KindAuthor attemptKind = iota
	KindReviewAttempt
	KindJudge
	KindMechanical
	KindNit
	KindClosureAttempt
	KindKindling
	numAttemptKinds
)

type attemptClass struct {
	kind            attemptKind
	OperatorStopped bool
}

// Class derives the kind from the ledger's existing fields. Job marks take
// precedence over the role because they can reuse roles that do other work.
func (a Attempt) Class() attemptClass {
	c := attemptClass{OperatorStopped: a.OperatorStopped()}
	switch {
	case a.Nit:
		c.kind = KindNit
	case !a.ClosureFor.IsZero() || a.Purpose == PurposeEpicSplit:
		c.kind = KindClosureAttempt
	case a.Role == RoleKindling:
		c.kind = KindKindling
	case MechanicalRole(a.Role):
		c.kind = KindMechanical
	case Reviews(a.Role):
		c.kind = KindReviewAttempt
	case config.Declared(a.Role).Judges:
		c.kind = KindJudge
	default:
		c.kind = KindAuthor
	}
	return c
}

func (c attemptClass) Is(kinds ...attemptKind) bool {
	return slices.Contains(kinds, c.kind)
}

func (c attemptClass) Active(kinds ...attemptKind) bool {
	return !c.OperatorStopped && c.Is(kinds...)
}

const RoleKindling = "kindling"

// Writes reports whether role's attempts change the worktree, and so can be
// the writer of a head.
func Writes(role string) bool {
	return config.Declared(role).Writes
}

func MechanicalRole(role string) bool {
	return config.Declared(role).Mechanical
}

// RoleArchitect is what earlier ledgers recorded the planner as.
const RoleArchitect = "architect"

// Authored reports whether a was run by role. A design issue's designer attempts
// were once recorded as the implementer's, and the planner's as the architect's,
// so those entries still count.
func Authored(a Attempt, role string) bool {
	if !a.Class().Is(KindAuthor, KindMechanical) {
		return false
	}
	return a.Role == role ||
		role == config.RoleDesigner && a.Role == config.RoleImplementer ||
		role == config.RolePlanner && a.Role == RoleArchitect
}

func Reviews(role string) bool {
	return config.Declared(role).Reviews
}
