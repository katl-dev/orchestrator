package author_test

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

func TestChooseImplementer(t *testing.T) {
	profiles := []string{"claude/sonnet/medium", "claude/opus/medium"}
	always := func(string) bool { return true }
	withSession := func(a ledger.Attempt, s string) ledger.Attempt { a.Session = s; return a }
	review := reviewRow(config.RoleReviewer, ledger.OutcomeChanges, "")

	tests := []struct {
		name        string
		ledger      []ledger.Attempt
		wantProfile string
		wantResume  string
	}{
		{"first attempt", nil, profiles[0], ""},
		{"one failure escalates", []ledger.Attempt{impl(ledger.OutcomeChecksFailed, "", 1)}, profiles[1], ""},
		{"escalation stops at the last profile", []ledger.Attempt{failedImpl("", 1), failedImpl("", 1), failedImpl("", 1)}, profiles[1], ""},
		{
			"a fix after success resumes the session past the review",
			[]ledger.Attempt{impl(ledger.OutcomeChecksFailed, "", 1), withSession(implemented("h1", 1), "s1"), review},
			profiles[0], "s1",
		},
		{
			"a stop after success leaves the profile and prevents resume",
			[]ledger.Attempt{withSession(implemented("h1", 1), "s1"), stoppedImpl("", 1)},
			profiles[0], "",
		},
		{
			"a stop after abandonment leaves the escalation in force",
			[]ledger.Attempt{impl(ledger.OutcomeAbandoned, "", 0), stoppedImpl("", 1)},
			profiles[1], "",
		},
		{
			// A failed session is not worth continuing.
			"a failed session is not resumed",
			[]ledger.Attempt{withSession(implemented("h1", 1), "s1"), withSession(impl(ledger.OutcomeNoProgress, "", 1), "s2")},
			profiles[1], "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, r := author.Choose(ledger.Ledger{Attempts: tt.ledger}, config.RoleImplementer, profiles, always)
			if p != tt.wantProfile || r != tt.wantResume {
				t.Errorf("got (%s, %q), want (%s, %q)", p, r, tt.wantProfile, tt.wantResume)
			}
		})
	}

	_, r := author.Choose(ledger.Ledger{Attempts: []ledger.Attempt{withSession(implemented("h1", 1), "s1")}}, config.RoleImplementer, profiles, func(string) bool { return false })
	if r != "" {
		t.Errorf("resumed %q on a harness without resume", r)
	}
}

// The first timeout grants only one fresh session on a profile. A handover
// asking to retry immediately advances, and timeouts with handovers are not
// harness failures.
func TestChooseAuthorAfterHandover(t *testing.T) {
	profiles := []string{"one/a/low", "two/c/low"}
	timeout := ledger.Attempt{
		Role: config.RoleImplementer, Profile: profiles[0], Outcome: ledger.OutcomeTimeout, Session: "old",
		Need: &ledger.Need{Kind: ledger.NeedHandover, Suggest: "retry"},
	}
	retry := stoppedRow(timeout.Role, *timeout.Need)
	retry.Profile = timeout.Profile
	retry.Session = timeout.Session
	failed := timeout
	failed.Outcome = ledger.OutcomeChecksFailed
	for _, tc := range []struct {
		name     string
		attempts []ledger.Attempt
		want     string
	}{
		{"one timeout", []ledger.Attempt{timeout}, profiles[0]},
		{"two timeouts", []ledger.Attempt{timeout, timeout}, profiles[1]},
		{"handover", []ledger.Attempt{retry}, profiles[1]},
		{"checks failed", []ledger.Attempt{failed}, profiles[1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := ledger.Ledger{Attempts: tc.attempts}
			profile, resume := author.Choose(l, config.RoleImplementer, profiles, func(string) bool { return true })
			if profile != tc.want || resume != "" {
				t.Errorf("profile = %s, resume = %q, want %s fresh", profile, resume, tc.want)
			}
			if n, _ := l.TrailingHarnessFailures(); n != 0 {
				t.Error("a handover was counted as a harness failure")
			}
		})
	}
}
