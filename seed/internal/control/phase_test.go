package control

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/seed/internal/config"
	"github.com/katl-dev/orchestrator/seed/internal/github"
)

var testLimits = config.Limits{Rounds: 3, Attempts: 3, IssueSpend: 10}

func openIssue(labels ...string) github.Issue {
	i := github.Issue{Number: 7, State: "open"}
	for _, l := range labels {
		i.Labels = append(i.Labels, github.Label{Name: l})
	}
	return i
}

func openPR(head string, draft bool) *github.PR {
	p := &github.PR{Number: 70, State: "open", Draft: draft}
	p.Head.SHA = head
	return p
}

func impl(outcome, head string, cost float64) Attempt {
	return Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcome, Head: head, Cost: cost}
}

func TestDerive(t *testing.T) {
	stuck := Attempt{Role: "seed", Outcome: outcomeStuck}
	tests := []struct {
		name   string
		o      observed
		want   actionKind
		reason string // a substring the reason must hold, when set
	}{
		{
			name: "new issue is implemented",
			o:    observed{issue: openIssue()},
			want: actImplement,
		},
		{
			name: "closed issue needs nothing",
			o:    observed{issue: github.Issue{Number: 7, State: "closed"}},
			want: actNone,
		},
		{
			name: "merged PR needs nothing even when its review is stale",
			o:    observed{issue: openIssue(), pr: &github.PR{Number: 70, State: "closed", Merged: true}},
			want: actNone,
		},
		{
			name: "stuck label holds the issue whatever else is true",
			o:    observed{issue: openIssue(labelStuck), pr: openPR("h1", true), ci: ciFailure},
			want: actHold,
		},
		{
			// A crash between the push and opening the PR must not cost a new
			// attempt.
			name: "pushed head without a PR opens the PR",
			o:    observed{issue: openIssue(), branchHead: "h1", ledger: Ledger{Attempts: []Attempt{impl(outcomeDone, "h1", 1)}}},
			want: actOpenPR,
		},
		{
			// Someone else moved the branch: the ledger's attempt is not what
			// the branch holds.
			name: "branch at a head no attempt pushed is implemented again",
			o:    observed{issue: openIssue(), branchHead: "h2", ledger: Ledger{Attempts: []Attempt{impl(outcomeDone, "h1", 1)}}},
			want: actImplement,
		},
		{
			name: "pending CI waits",
			o:    observed{issue: openIssue(), pr: openPR("h1", true), ci: ciPending},
			want: actWait,
		},
		{
			name: "green head without a review is reviewed",
			o:    observed{issue: openIssue(), pr: openPR("h1", true), ci: ciSuccess},
			want: actReview,
		},
		{
			// An approval of an earlier head says nothing about this one.
			name: "approval of an older head is not an approval",
			o: observed{
				issue: openIssue(), pr: openPR("h2", true), ci: ciSuccess,
				review: &Review{Head: "h1", Verdict: outcomeApprove},
			},
			want: actReview,
		},
		{
			name: "approved, green and up to date is merged, draft or not",
			o: observed{
				issue: openIssue(), pr: openPR("h1", true), ci: ciSuccess,
				review: &Review{Head: "h1", Verdict: outcomeApprove},
			},
			want: actMerge,
		},
		{
			// Right after a push Actions has registered no runs, and a carried
			// over approval must not merge the untested head.
			name: "approved with no CI runs yet waits",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), ci: ciNone,
				review: &Review{Head: "h1", Verdict: outcomeApprove},
			},
			want: actWait,
		},
		{
			name: "approved and green but behind is rebased, not merged",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), ci: ciSuccess, behind: true,
				review: &Review{Head: "h1", Verdict: outcomeApprove},
			},
			want: actRebase,
		},
		{
			// A behind PR still gets its review and CI fixed first; rebasing
			// only matters once it is otherwise ready to merge.
			name: "behind with changes requested is fixed first",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), ci: ciSuccess, behind: true,
				review: &Review{Head: "h1", Verdict: outcomeChanges},
			},
			want: actImplement,
		},
		{
			name: "CI failure outranks an approval",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), ci: ciFailure,
				review: &Review{Head: "h1", Verdict: outcomeApprove},
			},
			want: actImplement,
		},
		{
			name: "changes requested on the head are fixed",
			o: observed{
				issue: openIssue(), pr: openPR("h1", true), ci: ciSuccess,
				review: &Review{Head: "h1", Verdict: outcomeChanges},
			},
			want: actImplement,
		},
		{
			name:   "attempt limit makes the issue stuck",
			o:      observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{impl(outcomeChecksFailed, "", 1), impl(outcomeNoProgress, "", 1), impl(outcomeChecksFailed, "", 1)}}},
			want:   actStuck,
			reason: "3 implementer attempts",
		},
		{
			// Removing the stuck label grants a fresh allowance; otherwise the
			// issue would be stuck again at once, forever.
			name: "attempts before the last stuck entry do not count",
			o: observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{
				impl(outcomeChecksFailed, "", 1), impl(outcomeChecksFailed, "", 1), impl(outcomeChecksFailed, "", 1), stuck,
			}}},
			want: actImplement,
		},
		{
			name:   "spend cap makes the issue stuck",
			o:      observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{impl(outcomeChecksFailed, "", 6), impl(outcomeChecksFailed, "", 4.5)}}},
			want:   actStuck,
			reason: "$10.50",
		},
		{
			name: "spend before the last stuck entry does not count",
			o:    observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{impl(outcomeChecksFailed, "", 11), stuck}}},
			want: actImplement,
		},
		{
			name:   "a question goes to the maintainer",
			o:      observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{{Role: config.RoleImplementer, Outcome: outcomeBlocked, Detail: "A or B?"}}}},
			want:   actStuck,
			reason: "A or B?",
		},
		{
			name:   "an open blocker holds new work",
			o:      observed{issue: openIssue(), blockedBy: []int{1, 15}},
			want:   actWait,
			reason: "#1, #15",
		},
		{
			// Blockers gate starting work, not finishing it.
			name: "a blocker does not hold a PR that exists",
			o:    observed{issue: openIssue(), blockedBy: []int{1}, pr: openPR("h1", true), ci: ciSuccess},
			want: actReview,
		},
		{
			name: "a conflict outranks CI and an approval",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), conflict: true, ci: ciFailure,
				review: &Review{Head: "h1", Verdict: outcomeApprove},
			},
			want: actRebase,
		},
		{
			name: "a conflict at the attempt limit goes to the maintainer",
			o: observed{
				issue: openIssue(), pr: openPR("h1", true), conflict: true,
				ledger: Ledger{Attempts: []Attempt{impl(outcomeDone, "h0", 1), impl(outcomeDone, "h0b", 1), impl(outcomeDone, "h1", 1)}},
			},
			want:   actStuck,
			reason: "conflicts",
		},
		{
			// Reviewer failures count against no other limit.
			name: "a harness that keeps failing makes the issue stuck",
			o: observed{
				issue: openIssue(), pr: openPR("h1", true), ci: ciSuccess,
				ledger: Ledger{Attempts: []Attempt{
					{Role: config.RoleReviewer, Outcome: outcomeFailed, Detail: "signed out"},
					{Role: config.RoleReviewer, Outcome: outcomeTimeout},
				}},
			},
			want: actStuck,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derive(tt.o, testLimits)
			if got.kind != tt.want {
				t.Fatalf("derive = %v (%s), want %v", got.kind, got.reason, tt.want)
			}
			if !strings.Contains(got.reason, tt.reason) {
				t.Errorf("reason %q does not mention %q", got.reason, tt.reason)
			}
		})
	}
}

func TestDeriveFixCarriesWhatToFix(t *testing.T) {
	review := &Review{Head: "h1", Verdict: outcomeChanges}
	failed := []github.Job{{Name: "Checks", Conclusion: "failure"}}
	got := derive(observed{issue: openIssue(), pr: openPR("h1", true), ci: ciFailure, ciFailed: failed, review: review}, testLimits)
	if got.fix == nil || got.fix.head != "h1" || len(got.fix.ci) != 1 || got.fix.review != review {
		t.Errorf("fix = %+v, want the head, the CI failure and the review", got.fix)
	}

	// A blocking review of an older head is not this head's problem.
	got = derive(observed{issue: openIssue(), pr: openPR("h2", true), ci: ciFailure, ciFailed: failed, review: review}, testLimits)
	if got.fix == nil || got.fix.review != nil {
		t.Errorf("fix = %+v, want no review", got.fix)
	}
}

func TestChooseImplementer(t *testing.T) {
	profiles := []string{"claude/sonnet/medium", "claude/opus/medium"}
	always := func(string) bool { return true }
	withSession := func(a Attempt, s string) Attempt { a.Session = s; return a }
	review := Attempt{Role: config.RoleReviewer, Outcome: outcomeChanges}

	tests := []struct {
		name        string
		ledger      []Attempt
		wantProfile string
		wantResume  string
	}{
		{"first attempt", nil, profiles[0], ""},
		{"one failure escalates", []Attempt{impl(outcomeChecksFailed, "", 1)}, profiles[1], ""},
		{"escalation stops at the last profile", []Attempt{impl(outcomeFailed, "", 1), impl(outcomeFailed, "", 1), impl(outcomeFailed, "", 1)}, profiles[1], ""},
		{
			"a fix after success resumes the session past the review",
			[]Attempt{impl(outcomeChecksFailed, "", 1), withSession(impl(outcomeDone, "h1", 1), "s1"), review},
			profiles[0], "s1",
		},
		{
			// A failed session is not worth continuing.
			"a failed session is not resumed",
			[]Attempt{withSession(impl(outcomeDone, "h1", 1), "s1"), withSession(impl(outcomeNoProgress, "", 1), "s2")},
			profiles[1], "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, r := chooseImplementer(Ledger{Attempts: tt.ledger}, profiles, always)
			if p != tt.wantProfile || r != tt.wantResume {
				t.Errorf("got (%s, %q), want (%s, %q)", p, r, tt.wantProfile, tt.wantResume)
			}
		})
	}

	_, r := chooseImplementer(Ledger{Attempts: []Attempt{withSession(impl(outcomeDone, "h1", 1), "s1")}}, profiles, func(string) bool { return false })
	if r != "" {
		t.Errorf("resumed %q on a harness without resume", r)
	}
}

// A clean rebase changes the head, not the change, so the reviewer must still
// differ from the family that wrote it.
func TestAuthorFollowsCleanRebases(t *testing.T) {
	codexWrote := Attempt{Role: config.RoleImplementer, Profile: "codex/sol/medium", Outcome: outcomeDone, Head: "h1"}
	l := Ledger{Attempts: []Attempt{
		codexWrote,
		{Role: config.RoleReviewer, Profile: "claude/opus/medium", Outcome: outcomeApprove, Head: "h1"},
		{Role: "seed", Outcome: outcomeRebased, From: "h1", Head: "h2"},
		{Role: "seed", Outcome: outcomeRebased, From: "h2", Head: "h3"},
	}}
	if a := l.author("h3"); a == nil || a.Profile != "codex/sol/medium" {
		t.Errorf("author(h3) = %+v, want the codex attempt", a)
	}
	if a := l.author("unknown"); a != nil {
		t.Errorf("author(unknown) = %+v", a)
	}
}

func TestChooseReviewer(t *testing.T) {
	families := map[string]string{"codex/sol/medium": "openai", "claude/opus/medium": "anthropic"}
	family := func(p string) string { return families[p] }
	profiles := []string{"codex/sol/medium", "claude/opus/medium"}

	if got := chooseReviewer(profiles, "anthropic", family); got != "codex/sol/medium" {
		t.Errorf("anthropic author reviewed by %s", got)
	}
	if got := chooseReviewer(profiles, "openai", family); got != "claude/opus/medium" {
		t.Errorf("openai author reviewed by %s", got)
	}
	if got := chooseReviewer(profiles, "", family); got != "codex/sol/medium" {
		t.Errorf("unknown author reviewed by %s", got)
	}
}

func TestSummariseCI(t *testing.T) {
	run := func(status, conclusion string) github.Job {
		return github.Job{Status: status, Conclusion: conclusion}
	}
	tests := []struct {
		name string
		runs []github.Job
		want ciState
	}{
		{"no runs", nil, ciNone},
		{"all passed or skipped", []github.Job{run("completed", "success"), run("completed", "skipped")}, ciSuccess},
		{"one still running", []github.Job{run("completed", "success"), run("in_progress", "")}, ciPending},
		// A known failure is acted on without waiting for the rest.
		{"failure while another runs", []github.Job{run("completed", "failure"), run("queued", "")}, ciFailure},
		{"cancelled is not a failure", []github.Job{run("completed", "cancelled"), run("completed", "success")}, ciSuccess},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got, _ := summariseCI(tt.runs); got != tt.want {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}
