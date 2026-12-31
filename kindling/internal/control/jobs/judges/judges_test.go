package judges

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// chooser has one/a and two/c in family x, one/b and two/d in family y.
func chooser(profiles ...string) Chooser {
	cfg := &config.Config{
		Models: map[string]config.Model{
			"one/a": {Family: "x"},
			"one/b": {Family: "y"},
			"two/c": {Family: "x"},
			"two/d": {Family: "y"},
		},
		Roles: map[string]config.RoleSpec{
			config.RoleReviewer:  {Profiles: profiles},
			config.RoleRechecker: {Profiles: profiles},
		},
	}
	return New(func() *config.Config { return cfg })
}

func wrote(role, profile, outcome, from, head string) ledger.Attempt {
	return ledger.Attempt{Role: role, Profile: profile, Outcome: outcome, From: from, Head: head}
}

func headOf(sha string, attempts ...ledger.Attempt) issue.Snapshot {
	pr := &github.PR{}
	pr.Head.SHA = sha
	return issue.Snapshot{PR: pr, Ledger: ledger.Ledger{Attempts: attempts}}
}

// The roles that judge a head differ in family from the attempt that wrote it,
// not from whoever first wrote the change. The writer shares the first
// candidate's family, so both following rewrites back to the implementer and
// starting the first profile are rejected, as is counting a failed attempt.
func TestJudgesDifferFromTheHeadsWriter(t *testing.T) {
	for _, writer := range []string{config.RoleResolver, config.RoleFixer} {
		for _, judge := range []string{config.RoleReviewer, config.RoleRechecker} {
			t.Run(writer+" "+judge, func(t *testing.T) {
				o := headOf("h2",
					wrote(config.RoleImplementer, "two/d/low", ledger.OutcomeDone, "", "h1"),
					wrote(writer, "two/c/low", ledger.OutcomeDone, "h1", "h2"),
					wrote(config.RoleFixer, "two/d/low", ledger.OutcomeChecksFailed, "h2", "h2"),
				)

				got, err := chooser("one/a/low", "one/b/low").Profile(o, judge, "")

				if err != nil || got != "one/b/low" {
					t.Errorf("profile = %q, %v, want one/b/low", got, err)
				}
			})
		}
	}
}

func TestSameFamilyJudgesWhenNoOtherIsConfigured(t *testing.T) {
	o := headOf("h2",
		wrote(config.RoleImplementer, "two/d/low", ledger.OutcomeDone, "", "h1"),
		wrote(config.RoleFixer, "two/c/low", ledger.OutcomeDone, "h1", "h2"),
	)
	for _, judge := range []string{config.RoleReviewer, config.RoleRechecker} {
		got, err := chooser("one/a/low", "two/c/low").Profile(o, judge, "")

		if err != nil || got != "one/a/low" {
			t.Errorf("%s profile = %q, %v, want one/a/low", judge, got, err)
		}
	}
}

// A removed writer profile has no family to differ from.
func TestWriterProfileNoLongerConfiguredGetsTheFirstJudge(t *testing.T) {
	o := headOf("h1", wrote(config.RoleImplementer, "gone/e/low", ledger.OutcomeDone, "", "h1"))

	got, err := chooser("one/a/low", "one/b/low").Profile(o, config.RoleReviewer, "")

	if err != nil || got != "one/a/low" {
		t.Errorf("profile = %q, %v, want one/a/low", got, err)
	}
}

// A clean rebase's row carries the writer's profile to the new head. Without
// one the head has no known writer.
func TestJudgesOfARebasedHead(t *testing.T) {
	for _, tc := range []struct{ writer, want string }{{"two/c/low", "one/b/low"}, {"", "one/a/low"}} {
		o := headOf("h2", wrote(ledger.RoleKindling, tc.writer, ledger.OutcomeRebased, "h1", "h2"))

		got, err := chooser("one/a/low", "one/b/low").Profile(o, config.RoleReviewer, "")

		if err != nil || got != tc.want {
			t.Errorf("writer %q: profile = %q, %v, want %s", tc.writer, got, err, tc.want)
		}
	}
}
