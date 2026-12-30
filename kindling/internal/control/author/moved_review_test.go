package author_test

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Rejects a nit edit changing which profile the next author attempt takes, or
// which session it resumes.
func TestNitEditDoesNotMoveTheAuthorsProfile(t *testing.T) {
	profiles := []string{"two/c/low", "two/d/low"}
	failed := decidetest.FailedRow(config.RoleImplementer, "", decidetest.WithProfile("two/c/low"))
	edit := decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("two/c/low"))
	edit.Nit, edit.Session = true, "nit-session"
	canResume := func(string) bool { return true }
	wantProfile, wantSession := author.Choose(ledger.Ledger{Attempts: []ledger.Attempt{failed}}, config.RoleImplementer, profiles, canResume)

	profile, session := author.Choose(ledger.Ledger{Attempts: []ledger.Attempt{failed, edit}}, config.RoleImplementer, profiles, canResume)

	if wantProfile != "two/d/low" || profile != wantProfile || session != wantSession {
		t.Errorf("next = %q %q, want %q %q", profile, session, wantProfile, wantSession)
	}
}
