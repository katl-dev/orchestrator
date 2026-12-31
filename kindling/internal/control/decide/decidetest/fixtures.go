package decidetest

import (
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Deliberate duplication: duplicateInstance in jobs/architecture's tests builds
// the same instance. Join them if a package of test fixtures appears.
func DuplicateInstance() ledger.Instance {
	return ledger.Instance{
		What:       "resolve the repository name",
		Added:      ledger.Location{Path: "b.go", Line: 3},
		Existing:   []ledger.Location{{Path: "a.go", Line: 3}},
		Relation:   "duplicate",
		Risk:       "present",
		Divergence: "A renamed repository would be displayed under its old name by one caller.",
		Cost:       "Call the existing function.",
		Decision:   ledger.DecisionConsolidate,
		Reason:     "Both callers need the current name.",
	}
}

func Designed(outcome, head string) ledger.Attempt {
	return EndedRow(config.RoleDesigner, outcome, WithProfile("claude/fable/medium"), WithHead(head))
}

func Fixed(outcome, from, head string) ledger.Attempt {
	return EndedRow(config.RoleFixer, outcome, WithProfile("claude/sonnet/low"), WithFrom(from), WithHead(head))
}

func HandoverStop(suggest string) ledger.Attempt {
	return StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedHandover, Suggest: suggest, Summary: "Out of context", What: "The queue work is half done.", Why: "The scope is wider than it looks.", State: "Two files edited."}, WithProfile("two/c/low"))
}

// Limits are what most state machine fixtures run under: artificial prices,
// for tests of other limits.
var Limits = config.Limits{
	Rounds:       3,
	Attempts:     3,
	ReviewRounds: 3,
	RescopeAt:    issues.DollarsByRisk{Ordinary: 500, Risky: 500},
	SpendCap:     issues.DollarsByRisk{Ordinary: 1000, Risky: 1000},
}

// TriageLimits lets a stop go to the triager instead of the maintainer.
var TriageLimits = func() config.Limits {
	limits := Limits
	limits.Triages = 2
	return limits
}()

func OpenIssue(labels ...string) github.Issue {
	i := github.Issue{Number: 7, State: "open"}
	for _, l := range labels {
		i.Labels = append(i.Labels, github.Label{Name: l})
	}
	return i
}

func PrerequisiteNeed(numbers ...int) ledger.Need {
	n := ledger.Need{
		Kind:    ledger.NeedPrerequisite,
		Summary: "A prerequisite must land first",
		What:    "The code needs its result.",
		Why:     "The change belongs in a separate issue.",
	}
	if len(numbers) > 0 {
		n.Issue = numbers[0]
		n.Summary = "Blocked by " + issue.NumberList(numbers) + ": the code needs these changes"
	}
	return n
}

func RewrittenRejectionLedger() ledger.Ledger {
	return ledger.Ledger{Attempts: []ledger.Attempt{
		Implemented("h1", 1),
		Reviewed(ledger.OutcomeChanges),
		DoneRow(config.RoleResolver, WithFrom("h1"), WithHead("h2")),
		DoneRow(config.RoleFixer, WithFrom("h2"), WithHead("h3")),
		ReviewRow(config.RoleReviewer, ledger.OutcomeChanges, "h3"),
	}}
}

var BlockedNeed = &ledger.Need{
	Kind:    ledger.NeedPrerequisite,
	Summary: "Blocked by #30, #31: both change the queue",
	What:    "The queue needs the typed Need.",
	Why:     "The planner cannot change two issues' code.",
}

// StoppedBy is the ledger of a hold that the maintainer released.
func StoppedBy(role string, need *ledger.Need) []ledger.Attempt {
	return []ledger.Attempt{
		StoppedRow(role, *need, WithDetail("")),
		TriageRow(ledger.Triage{Action: ledger.TriageMaintainer}),
		KindlingRow(ledger.OutcomeEscalated),
		KindlingRow(ledger.OutcomeReleased),
	}
}

func SpendLimits() config.Limits {
	limits := TriageLimits
	policy := issues.DefaultIssueLimits()
	limits.RescopeAt, limits.SpendCap = policy.RescopeAt, policy.SpendCap
	return limits
}
