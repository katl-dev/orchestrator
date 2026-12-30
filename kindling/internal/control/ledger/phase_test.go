package ledger

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// A clean rebase changes the head, not the change, so the reviewer must still
// differ from the family that wrote it.
func TestAuthorFollowsCleanRebases(t *testing.T) {
	codexWrote := doneRow(config.RoleImplementer, withProfile("codex/sol/medium"), withHead("h1"))
	l := Ledger{Attempts: []Attempt{
		codexWrote,
		reviewRow(config.RoleReviewer, OutcomeApprove, "h1", withProfile("claude/opus/medium")),
		rebasedRow("h1", "h2"),
		rebasedRow("h2", "h3"),
	}}
	if a := l.Author("h3", config.RoleImplementer); a == nil || a.Profile != "codex/sol/medium" {
		t.Errorf("author(h3) = %+v, want the codex attempt", a)
	}
	if a := l.Author("unknown", config.RoleImplementer); a != nil {
		t.Errorf("author(unknown) = %+v", a)
	}
}

// A mechanically resolved rebase is still the implementer's change, so the
// reviewer must differ from the implementer's family, not the resolver's.
func TestAuthorFollowsResolvedRebases(t *testing.T) {
	l := Ledger{Attempts: []Attempt{
		doneRow(config.RoleImplementer, withProfile("codex/sol/medium"), withHead("h1")),
		doneRow(config.RoleResolver, withProfile("claude/haiku/low"), withFrom("h1"), withHead("h2")),
	}}
	if a := l.Author("h2", config.RoleImplementer); a == nil || a.Profile != "codex/sol/medium" {
		t.Errorf("author(h2) = %+v, want the codex implementer", a)
	}
}

// A fix after a rebase does not change who wrote the change.
func TestAuthorFollowsFixedRebases(t *testing.T) {
	l := Ledger{Attempts: []Attempt{
		doneRow(config.RoleImplementer, withProfile("codex/sol/medium"), withHead("h1")),
		doneRow(config.RoleResolver, withProfile("claude/haiku/low"), withFrom("h1"), withHead("h2")),
		doneRow(config.RoleFixer, withProfile("claude/sonnet/medium"), withFrom("h2"), withHead("h3")),
		// A failed fix pushed nothing, so it names no head.
		endedRow(config.RoleFixer, OutcomeChecksFailed, withProfile("claude/sonnet/medium"), withFrom("h3")),
	}}
	if a := l.Author("h3", config.RoleImplementer); a == nil || a.Profile != "codex/sol/medium" {
		t.Errorf("author(h3) = %+v, want the codex implementer", a)
	}
	if !l.RebasedTo("h3") || l.RebasedTo("h1") {
		t.Error("rebasedTo should hold for the fixed rebase and not for the implementer's head")
	}
}

// A clean rebase and a rewrite confirmed by a rechecker preserve a judgment.
// A new implementer head and an unchecked mechanical rewrite cannot carry it.
func TestKeptScoutedChange(t *testing.T) {
	l := Ledger{Attempts: []Attempt{
		endedRow("", OutcomeRebased, withFrom("scouted"), withHead("rebased")),
		doneRow(config.RoleResolver, withFrom("rebased"), withHead("resolved")),
		reviewRow(config.RoleRechecker, OutcomeHolds, "resolved"),
		implemented("implementation", 0),
		doneRow(config.RoleResolver, withFrom("rebased"), withHead("unchecked")),
	}}
	for head, want := range map[string]bool{"rebased": true, "resolved": true, "implementation": false, "unchecked": false} {
		if got := l.KeptChange(head, "scouted"); got != want {
			t.Errorf("keptChange(%q, scouted) = %t, want %t", head, got, want)
		}
	}
}
