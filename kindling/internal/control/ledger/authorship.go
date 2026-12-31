package ledger

import (
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/roles"
)

func (l Ledger) MergedInvestigation(head string) *Attempt {
	investigation, _ := l.Authorship(head, config.RoleInvestigator, true)
	current := l.SinceRelease()
	for i := range current {
		if &current[i] == investigation {
			return investigation
		}
	}
	return nil
}

// LastAuthor returns the latest attempt of the authoring role since the issue
// was last stuck.
func (l Ledger) LastAuthor(role string) *Attempt {
	return LastAuthorIn(l.Current(), role)
}

func LastAuthorIn(attempts []Attempt, role string) *Attempt {
	for i := len(attempts) - 1; i >= 0; i-- {
		if Authored(attempts[i], role) && !attempts[i].Class().OperatorStopped {
			return &attempts[i]
		}
	}
	return nil
}

// Author returns the authoring attempt for open-PR plan and review logic.
func (l Ledger) Author(head, role string) *Attempt {
	a, _ := l.Authorship(head, role, false)
	return a
}

// Authorship walks the recorded rewrite chain backwards in ledger order.
// A checked unchanged plan application can serve review, but filing needs
// the attempt that supplied the change and the rewrites that connect it.
// The recorded rewrites can still provide evidence when no author is known.
func (l Ledger) Authorship(head, role string, requireWriter bool) (*Attempt, []Attempt) {
	var rewrites []Attempt
	for i := len(l.Attempts) - 1; i >= 0 && head != ""; i-- {
		a := &l.Attempts[i]
		if a.Head != head {
			continue
		}
		switch {
		case Authored(*a, role) && a.Outcome == OutcomeDone && (!requireWriter || !a.Unchanged):
			slices.Reverse(rewrites)
			return a, rewrites
		case a.Rewrote() && a.From != head:
			rewrites = append(rewrites, *a)
			head = a.From
		}
	}
	slices.Reverse(rewrites)
	return nil, rewrites
}

// AuthorDecisions returns the latest successful implementer's entire account
// for head, following mechanical rewrites. Sites still refer to the author's
// head. An empty or legacy account replaces earlier accounts just as a nonempty
// one does.
func (l Ledger) AuthorDecisions(head string) []roles.DecisionGroup {
	author, _ := l.Authorship(head, config.RoleImplementer, false)
	if author == nil {
		return nil
	}
	return author.Decisions
}

// Writer returns the profile whose model wrote head, or nil when none did, as
// for the maintainer's push. A resolver or fixer that produced head is its
// Writer. A clean rebase's head is attributed to the profile it records, the
// Writer of the head it rebased. Separate writer records still cover heads
// delivered before attempts were staged.
func (l Ledger) Writer(head string) *string {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		a := l.Attempts[i]
		if a.Head != head {
			continue
		}
		if (a.Outcome == OutcomeDone || a.Outcome == OutcomePushing) && !a.Unchanged && Writes(a.Role) {
			return &a.Profile
		}
		if a.Role == RoleKindling && (a.Outcome == OutcomeRebased || a.Outcome == OutcomePushing) && a.From != "" && a.From != head {
			if a.Profile != "" {
				return &a.Profile
			}
			// Older rebase records lack the profile. Following From still
			// yields nil when no attempt wrote that head.
			return l.Writer(a.From)
		}
	}
	if p, ok := l.Writers[head]; ok {
		return &p
	}
	return nil
}

// LastProfile returns the profile of the role's latest attempt, or empty.
func (l Ledger) LastProfile(role string) string {
	for i := len(l.Attempts) - 1; i >= 0; i-- {
		if l.Attempts[i].Role == role && !l.Attempts[i].Class().OperatorStopped {
			return l.Attempts[i].Profile
		}
	}
	return ""
}

// AuthorStarted identifies the attempt that wrote head's change; it is zero
// when the ledger records none.
func (l Ledger) AuthorStarted(head, role string) time.Time {
	if a := l.Author(head, role); a != nil {
		return a.Started
	}
	return time.Time{}
}
