package control

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Most state machine fixtures use artificial prices and test other limits.
var testLimits = config.Limits{
	Rounds: 3, Attempts: 3, ReviewRounds: 3,
	RescopeAt: issues.DollarsByRisk{Ordinary: 500, Risky: 500},
	SpendCap:  issues.DollarsByRisk{Ordinary: 1000, Risky: 1000},
}

// withTriage lets a stop go to the triager instead of the maintainer.
var withTriage = func() config.Limits {
	limits := testLimits
	limits.Triages = 2
	return limits
}()

// Reject an action constant without a name, or two sharing a name.
func TestActionKindNames(t *testing.T) {
	seen := map[string]bool{}
	for kind := actNone; kind < actCount; kind++ {
		name := kind.String()
		if name == "" || seen[name] {
			t.Errorf("action kind %d has empty or duplicate name %q", kind, name)
		}
		seen[name] = true
	}
}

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

// Reject keeping a legacy record pending solely because the PR has a title.
func TestPendingKeptUpdateWithLegacyRecord(t *testing.T) {
	pr := openPR("h1", true)
	summary := "Applied the plan"
	pr.Title = "Existing title"
	pr.Body = deliveryPRBody(7, summary)
	o := observed{
		issue: openIssue(), pr: pr, plan: inForce,
		replan: &Attempt{TriageTarget: &triageTarget{PR: pr.Number}},
		ledger: Ledger{Attempts: []Attempt{{
			Role: config.RoleImplementer, Outcome: outcomeDone, Head: pr.Head.SHA,
			PlanStarted: inForce.Started, KeptPRSummary: &summary,
		}}},
	}
	if got := o.pendingKeptUpdate(); got != nil {
		t.Errorf("legacy record with a matching body is pending: %+v", got)
	}
}

// rejected is a green PR head whose review is the ledger's latest review of
// a head.
func rejected(plan *Plan, ledger ...Attempt) observed {
	var verdict string
	for _, a := range ledger {
		if a.Role == config.RoleReviewer && !a.Plan {
			verdict = a.Outcome
		}
	}
	return observed{
		issue: openIssue(), pr: openPR("h1", true), ci: ciSuccess,
		review: &Review{Head: "h1", Verdict: verdict},
		ledger: Ledger{Attempts: ledger}, plan: plan,
	}
}

// The queue takes a green head even when it is behind, but a conflict still
// needs a rebase and a change to kindling queues only once the maintainer approves it.
func TestMergeQueueDecision(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*observed)
		want actionKind
	}{
		{"behind", func(o *observed) { o.behind = true }, actQueue},
		{"conflicting", func(o *observed) { o.conflict = true }, actRebase},
		{"own paths", func(o *observed) { o.own = []string{"kindling/README.md"} }, actAskMerge},
		{"maintainer already asked", func(o *observed) { o.own, o.ready = []string{"kindling/README.md"}, true }, actWait},
		{"queued with a change request", func(o *observed) { o.mergeQueue.Queued, o.asked = true, true }, actWait},
		// Below the ceiling, queue membership does not take precedence over head CI repair.
		{"queued with failed CI", func(o *observed) {
			o.mergeQueue.Queued, o.ci = true, ciFailure
		}, actImplement},
		{"queued and behind with failed CI", func(o *observed) {
			o.mergeQueue.Queued, o.behind, o.ci = true, true, ciFailure
		}, actRebase},
		{"maintainer approved", func(o *observed) { o.own, o.ready, o.maintainerApproved = []string{"kindling/README.md"}, true, true }, actQueue},
		{"maintainer approved, queue off", func(o *observed) {
			o.own, o.ready, o.maintainerApproved = []string{"kindling/README.md"}, true, true
			o.queueConfigured, o.mergeQueue = false, github.MergeQueueState{}
		}, actMerge},
		// The maintainer's approval does not stand in for the reviewer's.
		{"maintainer approved, not reviewed", func(o *observed) {
			o.own, o.ready, o.maintainerApproved, o.review = []string{"kindling/README.md"}, true, true, nil
		}, actReview},
		{"maintainer asked for changes", func(o *observed) { o.own, o.ready, o.asked = []string{"kindling/README.md"}, true, true }, actImplement},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{
				issue: openIssue(), pr: openPR("h1", false), ci: ciSuccess,
				review:          &Review{Head: "h1", Verdict: outcomeApprove},
				queueConfigured: true, mergeQueue: github.MergeQueueState{On: true},
			}
			tt.edit(&o)
			if act := derive(o, testLimits); act.kind != tt.want {
				t.Errorf("action = %s (%s), want %s", act.kind, act.reason, tt.want)
			}
		})
	}
}

// Treating group failures as head CI failures before checking whether the head
// is behind would rebase it. Ignoring them would queue the failed head again.
func TestMergeGroupFailureDecision(t *testing.T) {
	jobs := []github.Job{{ID: 10, Name: "Integration", Conclusion: "failure"}}
	for _, tt := range []struct {
		author string
		want   actionKind
	}{
		{config.RoleImplementer, actImplement},
		{config.RoleDesigner, actFix},
	} {
		t.Run(tt.author, func(t *testing.T) {
			o := observed{
				issue: openIssue(), pr: openPR("h1", false), author: tt.author, ci: ciSuccess, behind: true,
				review:          &Review{Head: "h1", Verdict: outcomeApprove},
				queueConfigured: true, mergeQueue: github.MergeQueueState{On: true}, groupFailed: jobs,
			}
			act := derive(o, testLimits)
			if act.kind != tt.want || fixOf(act) == nil || fixOf(act).head != "h1" || !fixOf(act).group ||
				fixOf(act).review != nil || !slices.Equal(fixOf(act).ci, jobs) {
				t.Errorf("action = %+v, fix = %+v, want %s on h1 with the merge-group jobs", act, fixOf(act), tt.want)
			}
		})
	}
}

func TestDerive(t *testing.T) {
	stuck := kindlingRow(outcomeStuck)
	unresolvedAtLimit := Ledger{Attempts: []Attempt{
		implemented("h0", 1), implemented("h0b", 1), implemented("h1", 1),
		endedRow(config.RoleResolver, outcomeNotMechanical, withFrom("h1")),
	}}
	rejection := &Review{Head: "h1", Verdict: outcomeChanges, Findings: []Finding{
		{Severity: severityBlocking, Body: "Handle the empty input."},
	}}
	tests := []struct {
		name          string
		o             observed
		want          actionKind
		reason        string // a substring the reason must hold, when set
		wantReviewFix bool
	}{
		{
			name: "new issue is implemented",
			o:    observed{issue: openIssue()},
			want: actPlan,
		},
		{
			name: "closed issue needs nothing",
			o:    observed{issue: github.Issue{Number: 7, State: "closed"}},
			want: actNone,
		},
		{
			name: "merged PR is filed even when its review is stale",
			o:    observed{issue: openIssue(), pr: &github.PR{Number: 70, State: "closed", Merged: true}},
			want: actFileDrafts,
		},
		{
			name: "kindling/action-needed holds the issue whatever else is true",
			o: observed{
				issue: openIssue(labelActionNeeded), pr: openPR("h1", true), ci: ciFailure,
				ledger: Ledger{Attempts: []Attempt{kindlingRow(outcomeEscalated)}},
			},
			want: actNone,
		},
		{
			// A crash between the push and opening the PR must not cost a new
			// attempt.
			name: "pushed head without a PR opens the PR",
			o:    observed{issue: openIssue(), branchHead: "h1", ledger: Ledger{Attempts: []Attempt{implemented("h1", 1)}}},
			want: actOpenPR,
		},
		{
			// Someone else moved the branch: the ledger's attempt is not what
			// the branch holds.
			name: "branch at a head no attempt pushed is implemented again",
			o:    observed{issue: openIssue(), plan: inForce, branchHead: "h2", ledger: Ledger{Attempts: []Attempt{implemented("h1", 1)}}},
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
			name: "CI failure on a head that is behind goes to rebase",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), ci: ciFailure, behind: true, plan: inForce,
				review: &Review{Head: "h1", Verdict: outcomeApprove},
			},
			want: actRebase,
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
			o:      observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: []Attempt{impl(outcomeChecksFailed, "", 1), impl(outcomeNoProgress, "", 1), impl(outcomeChecksFailed, "", 1)}}},
			want:   actTriage,
			reason: "3 implementer attempts",
		},
		{
			// An old ledger's hold still ends an allowance.
			name: "attempts before an old stuck entry do not count",
			o: observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: []Attempt{
				impl(outcomeChecksFailed, "", 1), impl(outcomeChecksFailed, "", 1), impl(outcomeChecksFailed, "", 1), stuck,
			}}},
			want: actImplement,
		},
		{
			name: "an old stuck entry without a label is worked again",
			o:    observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{stuck}}},
			want: actPlan,
		},
		{
			// Spend is monitored, not enforced.
			name: "spend alone never makes an issue stuck",
			o:    observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: []Attempt{impl(outcomeChecksFailed, "", 500)}}},
			want: actImplement,
		},
		{
			name:   "a prerequisite goes to final triage when ordinary triage is disabled",
			o:      observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{stoppedRow(config.RoleImplementer, Need{Kind: needPrerequisite, Summary: "A or B?", What: "A or B?"})}}},
			want:   actTriage,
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
			// The author answers on the reviewed head before a resolver can
			// rewrite it, even when the pull request conflicts.
			name: "a conflict on a rejected head goes to the author with the review",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), conflict: true, ci: ciSuccess,
				review: rejection,
				ledger: Ledger{Attempts: []Attempt{implemented("h1", 1), reviewed(outcomeChanges)}},
			},
			want: actImplement, wantReviewFix: true,
		},
		{
			name: "a behind rejected head with failing CI goes to the author with both findings",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), behind: true, ci: ciFailure,
				ciFailed: []github.Job{{Name: "Checks", Conclusion: "failure"}},
				review:   rejection,
				ledger:   Ledger{Attempts: []Attempt{implemented("h1", 1), reviewed(outcomeChanges)}},
			},
			want: actImplement, wantReviewFix: true,
		},
		{
			name: "a conflict after the author answers the review goes to rebase",
			o: observed{
				issue: openIssue(), pr: openPR("h2", false), conflict: true, ci: ciSuccess,
				review: rejection,
				ledger: Ledger{Attempts: []Attempt{implemented("h1", 1), reviewed(outcomeChanges), implemented("h2", 1)}},
			},
			want: actRebase,
		},
		{
			// The resolver costs no implementer attempt, so the limit does
			// not stop it.
			name: "a conflict at the implementer's limit still goes to the resolver",
			o: observed{
				issue: openIssue(), pr: openPR("h1", true), conflict: true,
				ledger: Ledger{Attempts: []Attempt{implemented("h0", 1), implemented("h0b", 1), implemented("h1", 1)}},
			},
			want: actRebase,
		},
		{
			name: "a conflict the resolver gave up on at the attempt limit outranks CI failure on a head that is behind and goes to final triage",
			o: observed{
				issue: openIssue(), pr: openPR("h1", true), conflict: true, ci: ciFailure, behind: true, plan: inForce,
				ledger: unresolvedAtLimit,
			},
			want:   actTriage,
			reason: "conflicts",
		},
		{
			name: "CI failure on a head that is behind respects the rebase attempt limit and goes to final triage",
			o: observed{
				issue: openIssue(), pr: openPR("h1", false), ci: ciFailure, behind: true, plan: inForce,
				ledger: unresolvedAtLimit,
			},
			want:   actTriage,
			reason: "the resolver could not resolve it",
		},
		{
			// Reviewer failures count against no other limit.
			name: "a harness that keeps failing makes the issue stuck",
			o: observed{
				issue: openIssue(), pr: openPR("h1", true), ci: ciSuccess,
				ledger: Ledger{Attempts: []Attempt{
					failedRow(config.RoleReviewer, "signed out"),
					reviewRow(config.RoleReviewer, outcomeTimeout, ""),
				}},
			},
			want: actEscalate,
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
			if tt.wantReviewFix && (fixOf(got) == nil || fixOf(got).head != tt.o.pr.Head.SHA || fixOf(got).review == nil ||
				fixOf(got).review.Head != tt.o.review.Head || !reflect.DeepEqual(fixOf(got).review.Findings, tt.o.review.Findings) ||
				!slices.Equal(fixOf(got).ci, tt.o.ciFailed)) {
				t.Errorf("fix = %+v, want the current head, its review and any failed CI jobs", fixOf(got))
			}
		})
	}
}

func TestDeriveFixCarriesWhatToFix(t *testing.T) {
	review := &Review{Head: "h1", Verdict: outcomeChanges}
	failed := []github.Job{{Name: "Checks", Conclusion: "failure"}}
	got := derive(observed{issue: openIssue(), pr: openPR("h1", true), ci: ciFailure, ciFailed: failed, review: review}, testLimits)
	if fixOf(got) == nil || fixOf(got).head != "h1" || len(fixOf(got).ci) != 1 || fixOf(got).review != review {
		t.Errorf("fix = %+v, want the head, the CI failure and the review", fixOf(got))
	}

	// A blocking review of an older head is not this head's problem.
	got = derive(observed{issue: openIssue(), pr: openPR("h2", true), ci: ciFailure, ciFailed: failed, review: review}, testLimits)
	if fixOf(got) == nil || fixOf(got).review != nil {
		t.Errorf("fix = %+v, want no review", fixOf(got))
	}
}

func TestChooseImplementer(t *testing.T) {
	profiles := []string{"claude/sonnet/medium", "claude/opus/medium"}
	always := func(string) bool { return true }
	withSession := func(a Attempt, s string) Attempt { a.Session = s; return a }
	review := reviewRow(config.RoleReviewer, outcomeChanges, "")

	tests := []struct {
		name        string
		ledger      []Attempt
		wantProfile string
		wantResume  string
	}{
		{"first attempt", nil, profiles[0], ""},
		{"one failure escalates", []Attempt{impl(outcomeChecksFailed, "", 1)}, profiles[1], ""},
		{"escalation stops at the last profile", []Attempt{failedImpl("", 1), failedImpl("", 1), failedImpl("", 1)}, profiles[1], ""},
		{
			"a fix after success resumes the session past the review",
			[]Attempt{impl(outcomeChecksFailed, "", 1), withSession(implemented("h1", 1), "s1"), review},
			profiles[0], "s1",
		},
		{
			"a stop after success leaves the profile and prevents resume",
			[]Attempt{withSession(implemented("h1", 1), "s1"), stoppedImpl("", 1)},
			profiles[0], "",
		},
		{
			"a stop after abandonment leaves the escalation in force",
			[]Attempt{impl(outcomeAbandoned, "", 0), stoppedImpl("", 1)},
			profiles[1], "",
		},
		{
			// A failed session is not worth continuing.
			"a failed session is not resumed",
			[]Attempt{withSession(implemented("h1", 1), "s1"), withSession(impl(outcomeNoProgress, "", 1), "s2")},
			profiles[1], "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, r := chooseAuthor(Ledger{Attempts: tt.ledger}, config.RoleImplementer, profiles, always)
			if p != tt.wantProfile || r != tt.wantResume {
				t.Errorf("got (%s, %q), want (%s, %q)", p, r, tt.wantProfile, tt.wantResume)
			}
		})
	}

	_, r := chooseAuthor(Ledger{Attempts: []Attempt{withSession(implemented("h1", 1), "s1")}}, config.RoleImplementer, profiles, func(string) bool { return false })
	if r != "" {
		t.Errorf("resumed %q on a harness without resume", r)
	}
}

// A clean rebase changes the head, not the change, so the reviewer must still
// differ from the family that wrote it.
func TestAuthorFollowsCleanRebases(t *testing.T) {
	codexWrote := doneRow(config.RoleImplementer, withProfile("codex/sol/medium"), withHead("h1"))
	l := Ledger{Attempts: []Attempt{
		codexWrote,
		reviewRow(config.RoleReviewer, outcomeApprove, "h1", withProfile("claude/opus/medium")),
		rebasedRow("h1", "h2"),
		rebasedRow("h2", "h3"),
	}}
	if a := l.author("h3", config.RoleImplementer); a == nil || a.Profile != "codex/sol/medium" {
		t.Errorf("author(h3) = %+v, want the codex attempt", a)
	}
	if a := l.author("unknown", config.RoleImplementer); a != nil {
		t.Errorf("author(unknown) = %+v", a)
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

// Review rounds that do not converge stop the issue for triage; planning
// happens before the first attempt only. Rejects an implementation that sends
// a rejected head back to a planner or keeps implementing past the limit.
func TestDeriveReviewsDoNotConverge(t *testing.T) {
	impl1 := implemented("h1", 1)
	tests := []struct {
		name   string
		o      observed
		want   actionKind
		reason string
	}{
		{
			name: "rejections below the limit are fixed by the implementer",
			o:    rejected(inForce, impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeChanges)),
			want: actImplement,
		},
		{
			name:   "the third rejection in a row goes to triage",
			o:      rejected(inForce, impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeChanges)),
			want:   actTriage,
			reason: "did not converge: 3 asked for changes",
		},
		{
			// Approvals in between do not reset the count: a rebase or CI fix
			// after an approval is not progress on the review.
			name: "an approval between rejections still counts toward the limit",
			o: rejected(inForce, impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeApprove),
				impl1, reviewed(outcomeChanges), impl1, reviewed(outcomeChanges)),
			want: actTriage,
		},
		{
			name:   "a reviewer asking for a design goes to triage at once",
			o:      rejected(inForce, impl1, reviewed(outcomeDesign)),
			want:   actTriage,
			reason: "did not converge",
		},
		{
			name: "an issue at the generation bound gets final triage",
			o: func() observed {
				o := rejected(inForce, impl1, reviewed(outcomeDesign))
				o.spawned, o.generation = true, maxTriageGeneration
				return o
			}(),
			want:   actTriage,
			reason: "did not converge",
		},
		{
			// An earlier ledger's plan review is not a rejection of a head.
			name: "a review of a plan does not count as a rejection",
			o: rejected(inForce, impl1, reviewed(outcomeChanges), planned(), reviewedPlan(outcomeChanges),
				impl1, reviewed(outcomeChanges)),
			want: actImplement,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derive(tt.o, withTriage)
			if got.kind != tt.want {
				t.Fatalf("derive = %v (%s), want %v", got.kind, got.reason, tt.want)
			}
			if !strings.Contains(got.reason, tt.reason) {
				t.Errorf("reason %q does not mention %q", got.reason, tt.reason)
			}
		})
	}
}

// Counting a second rejection after only a mechanical rewrite would stop the
// issue for triage before the author had a chance to answer either review.
func TestStepReviewRoundsAfterRewrite(t *testing.T) {
	review := &Review{Head: "h3", Verdict: outcomeChanges}
	o := observed{
		issue: openIssue(), pr: openPR("h3", false), ci: ciSuccess,
		review: review, ledger: rewrittenRejectionLedger(),
	}
	limits := withTriage
	limits.ReviewRounds = 2
	got := step(o, limits)
	if got.kind != actImplement || fixOf(got) == nil || fixOf(got).review != review {
		t.Errorf("step = %v (%s), fix %+v, want implement with the current review", got.kind, got.reason, fixOf(got))
	}
}

// An implementer issue is planned before its first attempt. Rejects planning
// design issues, planning after a pull request exists, planning twice, and an
// implementer that starts before the plan is in force.
func TestDerivePlan(t *testing.T) {
	legacy := planned()
	legacy.Role = roleArchitect
	tests := []struct {
		name   string
		o      observed
		want   actionKind
		reason string
	}{
		{
			name: "a new implementer issue is planned before any attempt",
			o:    observed{issue: openIssue()},
			want: actPlan,
		},
		{
			name: "a design issue is never planned",
			o:    observed{issue: openIssue(), author: config.RoleDesigner},
			want: actImplement,
		},
		{
			name: "with a plan in force the implementer runs",
			o:    observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: []Attempt{planned()}}},
			want: actImplement,
		},
		{
			// Plans are written only before a pull request exists.
			name: "an open pull request without a plan is not planned",
			o:    observed{issue: openIssue(), pr: openPR("h1", true), ci: ciPending},
			want: actWait,
		},
		{
			// An earlier ledger recorded the planner as the architect.
			name: "a legacy architect plan is the plan in force",
			o:    observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: []Attempt{legacy}}},
			want: actImplement,
		},
		{
			// The comment is posted after the ledger entry; a plan older than
			// the entry means the newer one was lost.
			name: "a plan lost after its ledger entry is planned again",
			o: observed{
				issue: openIssue(), plan: &Plan{Started: planStarted.Add(-time.Hour)},
				ledger: Ledger{Attempts: []Attempt{planned()}},
			},
			want: actPlan,
		},
		{
			name: "a blocked issue waits before it is planned",
			o:    observed{issue: openIssue(), blockedBy: []int{3}},
			want: actWait,
		},
		{
			name: "a failed planner attempt is retried",
			o:    observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{failedRow(config.RolePlanner, "")}}},
			want: actPlan,
		},
		{
			name:   "planner attempts are limited",
			o:      observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{endedRow(config.RolePlanner, outcomeChecksFailed), endedRow(config.RolePlanner, outcomeChecksFailed), endedRow(roleArchitect, outcomeChecksFailed)}}},
			want:   actTriage,
			reason: "3 planner attempts",
		},
		{
			name:   "a planner's prerequisite is triaged",
			o:      observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{stoppedRow(config.RolePlanner, Need{Kind: needPrerequisite, Summary: "A or B?", What: "A or B?"})}}},
			want:   actTriage,
			reason: "planner stopped (prerequisite): A or B?",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derive(tt.o, withTriage)
			if got.kind != tt.want {
				t.Fatalf("derive = %v (%s), want %v", got.kind, got.reason, tt.want)
			}
			if !strings.Contains(got.reason, tt.reason) {
				t.Errorf("reason %q does not mention %q", got.reason, tt.reason)
			}
		})
	}
}

// The implementer's brief carries the plan once it is posted. Rejects a brief
// that omits the plan or invents one when there is none.
func TestWritePlan(t *testing.T) {
	var b strings.Builder
	writePlan(&b, &Plan{Text: "  Change package x.  "})
	if !strings.Contains(b.String(), "Change package x.") {
		t.Errorf("brief lacks the plan: %q", b.String())
	}

	b.Reset()
	writePlan(&b, nil)
	if b.Len() != 0 {
		t.Errorf("brief without a plan holds %q", b.String())
	}
}

// A one-profile ladder is used as it is: failures never run past its end, and
// the issue is not failed for it. Rejects an index past the list and a ladder
// that needs two profiles.
func TestOneProfileLadder(t *testing.T) {
	profiles := []string{"claude/opus/high"}
	failed := []Attempt{failedImpl("", 1), impl(outcomeChecksFailed, "", 1)}
	p, _ := chooseAuthor(Ledger{Attempts: failed}, config.RoleImplementer, profiles, func(string) bool { return true })
	if p != profiles[0] {
		t.Errorf("chooseAuthor = %q, want %q", p, profiles[0])
	}

	planFailures := Ledger{Attempts: []Attempt{failedRow(config.RolePlanner, ""), endedRow(config.RolePlanner, outcomeTimeout)}}
	if got := escalate(planFailures, config.RolePlanner, profiles, 0); got != profiles[0] {
		t.Errorf("escalate = %q, want %q", got, profiles[0])
	}

	// Within the attempt limit the issue keeps going on the one profile.
	if got := derive(observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: failed[:1]}}, testLimits); got.kind != actImplement {
		t.Errorf("derive = %v (%s), want implement", got.kind, got.reason)
	}
}

// Reject rebasing on a validation refusal, reusing check failures that
// predate the rejection or rebase, or rebasing when the author cannot retry.
func TestDeriveRebaseRejectedHeadAfterFailedCheck(t *testing.T) {
	const role = config.RoleImplementer
	withFixes := func(n int) rowOption { return func(a *Attempt) { a.FixRounds = new(n) } }
	refused := func(a *Attempt) { a.Refused = true }
	delivery := doneRow(role, withHead("h1"))
	review := reviewRow(config.RoleReviewer, outcomeChanges, "h1")
	failure := endedRow(role, outcomeChecksFailed, withFixes(1))
	handover := Need{Kind: needHandover, Suggest: "retry"}
	fault := kindlingRow(outcomeDeferred, func(a *Attempt) {
		a.CeilingDiagnosis = &ceilingDiagnosis{Head: "h1", Role: role}
	})
	replacement := func(a *Attempt) { a.Purpose = purposeCeilingRecovery }
	started := endedRow(config.RoleChecker, outcomeVerified, replacement)
	finished := reviewRow(config.RoleReviewer, outcomeApprove, "older", replacement)
	rebased := []Attempt{review, failure, rebasedRow("h1", "h2")}
	afterRebase := func(o *observed, _ *config.Limits) { o.pr.Head.SHA, o.review.Head = "h2", "h2" }
	for _, tc := range []struct {
		name string
		rows []Attempt
		edit func(*observed, *config.Limits)
		want actionKind
	}{
		{name: "checks failed", want: actRebase},
		{name: "no progress on checks", rows: []Attempt{review, endedRow(role, outcomeNoProgress, withFixes(1))}, want: actRebase},
		{name: "check failed in the only round", rows: []Attempt{review, endedRow(role, outcomeChecksFailed, withFixes(0))}, want: actRebase},
		{name: "timeout after failed check", rows: []Attempt{review, endedRow(role, outcomeTimeout, withFixes(1))}, want: actRebase},
		{name: "retry handover", rows: []Attempt{review, stoppedRow(role, handover, withFixes(1))}, want: actRebase},
		{name: "head CI failed", edit: func(o *observed, _ *config.Limits) { o.ci = ciFailure }, want: actRebase},
		{name: "merge group failed", edit: func(o *observed, _ *config.Limits) {
			o.groupFailed = []github.Job{{Name: "checks", Conclusion: "failure"}}
		}, want: actRebase},
		{name: "maintainer asked", edit: func(o *observed, _ *config.Limits) { o.asked = true }, want: actRebase},
		{name: "hold released", rows: []Attempt{review, failure, kindlingRow(outcomeReleased)}, want: actRebase},
		{name: "up to date", edit: func(o *observed, _ *config.Limits) { o.behind = false }, want: actImplement},
		{
			name: "spike", rows: []Attempt{review, endedRow(config.RoleInvestigator, outcomeChecksFailed, withFixes(1))},
			edit: func(o *observed, _ *config.Limits) { o.author = config.RoleInvestigator }, want: actImplement,
		},
		{name: "first answer", rows: []Attempt{review}, want: actImplement},
		{name: "failed before the rejection", rows: []Attempt{failure, review}, want: actImplement},
		{
			name: "handover without a failed check", rows: []Attempt{review, failure, stoppedRow(role, handover, withFixes(0))},
			edit: func(_ *observed, limits *config.Limits) { limits.Attempts++ }, want: actImplement,
		},
		{name: "refusal at round limit", rows: []Attempt{review, endedRow(role, outcomeChecksFailed, withFixes(0), refused)}, want: actImplement},
		{name: "no progress on refusals", rows: []Attempt{review, endedRow(role, outcomeNoProgress, withFixes(0))}, want: actImplement},
		{name: "already rebased", rows: rebased, edit: afterRebase, want: actImplement},
		{name: "maintainer still asks after rebase", rows: rebased, edit: func(o *observed, limits *config.Limits) {
			afterRebase(o, limits)
			o.asked = true
		}, want: actImplement},
		{name: "suspended author", edit: func(o *observed, _ *config.Limits) {
			o.suspended = &suspendedJob{Kind: actImplement.String(), Expected: "h1"}
		}, want: actImplement},
		{name: "operator-stopped author row", rows: []Attempt{review, failure, operatorStoppedRow(role)}, want: actRebase},
		{name: "replacement available", rows: []Attempt{review, failure, fault}, want: actRebase},
		{name: "replacement started", rows: []Attempt{review, failure, fault, started}, want: actEscalate},
		{name: "replacement finished", rows: []Attempt{review, failure, fault, started, finished}, want: actImplement},
		{name: "author allowance spent", edit: func(_ *observed, limits *config.Limits) { limits.Attempts = 2 }, want: actTriage},
		{name: "review rounds spent", edit: func(_ *observed, limits *config.Limits) { limits.ReviewRounds = 1 }, want: actTriage},
		{name: "recovery review pending", edit: func(o *observed, _ *config.Limits) { o.rereview = true }, want: actReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := tc.rows
			if rows == nil {
				rows = []Attempt{review, failure}
			}
			attempts := append([]Attempt{delivery}, rows...)
			for i := range attempts {
				attempts[i].Started = planStarted.Add(time.Duration(i+1) * time.Second)
			}
			o := rejected(inForce, attempts...)
			o.review.Verdict, o.behind = outcomeChanges, true
			limits := withTriage
			if tc.edit != nil {
				tc.edit(&o, &limits)
			}
			got := derive(o, limits)
			if got.kind != tc.want {
				t.Fatalf("derive = %s (%s), want %s", got.kind, got.reason, tc.want)
			}
			if got.kind == actImplement && (fixOf(got) == nil || fixOf(got).head != o.pr.Head.SHA) {
				t.Fatalf("implement input = %+v, want head %s", fixOf(got), o.pr.Head.SHA)
			}
			if got.kind == actImplement && o.asked && fixOf(got).review != o.review {
				t.Errorf("implement input after rebase = %+v, want the carried review", fixOf(got))
			}
		})
	}
}

// The resolver gets one try per head; what it cannot resolve goes to the
// implementer, and a resolution of an older head does not count.
func TestDeriveRebaseEscalation(t *testing.T) {
	conflicting := func(ledger ...Attempt) observed {
		return observed{issue: openIssue(), pr: openPR("h2", true), conflict: true, ledger: Ledger{Attempts: ledger}}
	}
	resolver := func(outcome, from string) Attempt {
		return endedRow(config.RoleResolver, outcome, withFrom(from))
	}
	tests := []struct {
		name          string
		o             observed
		wantEscalated bool
	}{
		{"first conflict goes to the resolver", conflicting(implemented("h2", 1)), false},
		{"a conflict the resolver called judgment goes to the implementer", conflicting(resolver(outcomeNotMechanical, "h2")), true},
		{"a resolution failing the checks goes to the implementer", conflicting(resolver(outcomeChecksFailed, "h2")), true},
		{"a resolver that gave up on another head tries this one", conflicting(resolver(outcomeNotMechanical, "h1")), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derive(tt.o, testLimits)
			if got.kind != actRebase || got.escalated != tt.wantEscalated {
				t.Errorf("derive = %v escalated=%v (%s), want rebase escalated=%v", got.kind, got.escalated, got.reason, tt.wantEscalated)
			}
		})
	}
}

// Reject repeating the mechanical repair on a delivered failing head, or
// skipping the first rebase of an unrelated author head.
func TestDeriveFailedRebaseRepair(t *testing.T) {
	fixer := endedRow(config.RoleFixer, outcomeChecksFailed, withFrom("h2"), withStarted(time.Now()))
	delivered := withStarted(fixer.Started.Add(time.Second))
	earlier := withStarted(fixer.Started.Add(-time.Second))
	resolvedAmended := doneRow(config.RoleResolver, withFrom("h1"), withHead("h2-amended"), earlier)
	resolvedAmended.RebaseRepair = &fixer.Started
	unrepaired := rebasedRow("h1", "h2", delivered)
	unrepaired.RebaseRepair = new(time.Time)
	wrongRepair := rebasedRow("h1", "h2", delivered)
	otherStart := fixer.Started.Add(-time.Minute)
	wrongRepair.RebaseRepair = &otherStart
	jobs := []github.Job{{Name: "checks", Conclusion: "failure"}}
	for _, tc := range []struct {
		name, head string
		delivery   Attempt
		design     bool
		conflict   bool
		want       actionKind
	}{
		{name: "first failure", head: "h1", want: actRebase},
		{name: "failed clean rebase", head: "h2", delivery: rebasedRow("h1", "h2", delivered), want: actImplement},
		{name: "new author head", head: "h3", delivery: rebasedRow("h1", "h2", delivered), want: actRebase},
		{name: "amended delivery", head: "h2-amended", delivery: rebasedRow("h1", "h2-amended", delivered), want: actImplement},
		{name: "resolved rebase", head: "h2", delivery: doneRow(config.RoleResolver, withFrom("h1"), withHead("h2"), earlier), want: actImplement},
		{name: "amended resolved delivery", head: "h2-amended", delivery: resolvedAmended, want: actImplement},
		{name: "standalone fixer after clean delivery", head: "h1-rebased", delivery: rebasedRow("h1", "h1-rebased", earlier), want: actRebase},
		{name: "later fixer on same head", head: "h2", delivery: rebasedRow("h1", "h2", earlier), want: actRebase},
		{name: "standalone fixer after resolver delivery", head: "h1-rebased", delivery: doneRow(config.RoleResolver, withFrom("h1"), withHead("h1-rebased"), earlier), want: actRebase},
		{name: "delivery with no failed repair", head: "h2", delivery: unrepaired, want: actRebase},
		{name: "delivery identifies another repair", head: "h2", delivery: wrongRepair, want: actRebase},
		{name: "design", head: "h2", delivery: rebasedRow("h1", "h2", delivered), design: true, want: actRebase},
		{name: "conflict", head: "h2", delivery: rebasedRow("h1", "h2", delivered), conflict: true, want: actRebase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := observed{issue: openIssue(), pr: openPR(tc.head, true), ci: ciFailure, ciFailed: jobs, behind: true, conflict: tc.conflict}
			o.ledger.Attempts = []Attempt{implemented("h1", 1)}
			if tc.delivery.Role != "" {
				o.ledger.Attempts = append(o.ledger.Attempts, tc.delivery, fixer)
			}
			if tc.design {
				o.author = config.RoleDesigner
			}
			got := derive(o, testLimits)
			if got.kind != tc.want {
				t.Fatalf("next = %s (%s), want %s", got.kind, got.reason, tc.want)
			}
			if tc.want == actImplement && (fixOf(got) == nil || !reflect.DeepEqual(fixOf(got).repair, &fixer) || !reflect.DeepEqual(fixOf(got).ci, jobs)) {
				t.Fatalf("fix = %+v, want the failed fixer and CI jobs", fixOf(got))
			}
		})
	}
}

// A mechanically resolved rebase is still the implementer's change, so the
// reviewer must differ from the implementer's family, not the resolver's.
func TestAuthorFollowsResolvedRebases(t *testing.T) {
	l := Ledger{Attempts: []Attempt{
		doneRow(config.RoleImplementer, withProfile("codex/sol/medium"), withHead("h1")),
		doneRow(config.RoleResolver, withProfile("claude/haiku/low"), withFrom("h1"), withHead("h2")),
	}}
	if a := l.author("h2", config.RoleImplementer); a == nil || a.Profile != "codex/sol/medium" {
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
		endedRow(config.RoleFixer, outcomeChecksFailed, withProfile("claude/sonnet/medium"), withFrom("h3")),
	}}
	if a := l.author("h3", config.RoleImplementer); a == nil || a.Profile != "codex/sol/medium" {
		t.Errorf("author(h3) = %+v, want the codex implementer", a)
	}
	if !l.rebasedTo("h3") || l.rebasedTo("h1") {
		t.Error("rebasedTo should hold for the fixed rebase and not for the implementer's head")
	}
}

// A head a mechanical rebase made from a reviewed head is rechecked cheaply;
// anything else, or a head the rechecker would not vouch for, is reviewed.
func TestDeriveRecheck(t *testing.T) {
	wrote := implemented("h1", 1)
	resolved := doneRow(config.RoleResolver, withFrom("h1"), withHead("h2"))
	fixed := doneRow(config.RoleFixer, withFrom("h2"), withHead("h3"))
	recheck := func(outcome, head string) Attempt {
		return reviewRow(config.RoleRechecker, outcome, head)
	}
	at := func(head string, ledger ...Attempt) observed {
		return observed{
			issue: openIssue(), pr: openPR(head, false), ci: ciSuccess,
			review: &Review{Head: "h1", Verdict: outcomeApprove}, ledger: Ledger{Attempts: ledger},
		}
	}
	design := at("h2", wrote, resolved)
	design.author = config.RoleDesigner
	tests := []struct {
		name string
		o    observed
		want actionKind
	}{
		{"a resolved rebase of the reviewed head is rechecked", at("h2", wrote, resolved), actRecheck},
		{"a resolved rebase of a design is rechecked", design, actRecheck},
		{"a fix on top of a resolved rebase is rechecked", at("h3", wrote, resolved, fixed), actRecheck},
		{"a head the rechecker found stale is reviewed", at("h2", wrote, resolved, recheck(outcomeStale, "h2")), actReview},
		{"a head whose recheck failed to run is reviewed", at("h2", wrote, resolved, failedRow(config.RoleRechecker, "", withHead("h2"))), actReview},
		{"a stale verdict on another head does not count", at("h3", wrote, resolved, recheck(outcomeStale, "h2"), fixed), actRecheck},
		// The implementer's head is a new change, whatever it was based on.
		{"an implementer's head is reviewed", at("h2", wrote, implemented("h2", 1)), actReview},
		// A failed resolution pushed nothing and names no head.
		{"a head no rebase produced is reviewed", at("h2", wrote, endedRow(config.RoleResolver, outcomeNotMechanical, withFrom("h1"))), actReview},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := derive(tt.o, testLimits); got.kind != tt.want {
				t.Errorf("derive = %v (%s), want %v", got.kind, got.reason, tt.want)
			}
		})
	}
}

// Reject resuming the stale rejection after a diagnosed fix lands, relaxing
// the head's pending CI gate, rewriting the head before its recovery review,
// spending the recovery on an attempt without a verdict, or granting another
// recovery review after a reviewer has returned a verdict.
func TestDiagnosedReviewRejectionResumesWithEarlierApproval(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundRule, 1))
	invalid := strings.Replace(raw, `"trigger":"ordinary"`, `"trigger":null`, 1)
	h := &scriptedReviewer{results: []string{invalid, invalid, raw, confirmReview(raw)}}
	f, _ := reviewFixture(t, h, false, "")
	// The PR already includes the prerequisite. The running build still
	// lacks it, so recovery must wait for that build as before.
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.setBuildCommit(f.repo.Run(f.repo.Origin, "rev-parse", "main"))
	merged := f.repo.Commit("main", map[string]string{"kindling/fix.go": "package main\n"}, "correct the cap")
	f.repo.Run(f.repo.Origin, "checkout", branchName(7))
	f.repo.Run(f.repo.Origin, "rebase", "main")
	head := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "main")
	f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
	f.edit(func(st *ghState) {
		st.PR.Head.SHA = head
		fix := openPR(merged, false)
		fix.Head.Ref, fix.State = branchName(41), "closed"
		fix.Merged, fix.MergeCommitSHA = true, merged
		st.OtherPRs = []github.PR{*fix}
	})
	prior := followUpAt("a.go", 9, tableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	approval := Review{
		Head: head, Verdict: outcomeApprove, Profile: "two/c/low",
		Summary: "Carried approval with a capped follow-up.", Findings: []Finding{prior},
		Carried: &carriedReview{From: "earlier", Origin: "earlier"},
	}
	block := blockingAt("a.go", 9, groundRule, 1)
	block.Disposition = reviewpolicy.Block
	rejection := Review{
		Head: head, Verdict: outcomeChanges, Profile: "two/c/low",
		Summary: "Erroneous promotion.", Findings: []Finding{block},
	}
	f.seedReview(approval)
	f.seedReview(rejection)
	history := f.postedReviews()

	rejected := Attempt{Role: config.RoleReviewer, Head: head, Outcome: outcomeChanges}
	var exhausted []Attempt
	for range testLimits.ReviewRounds {
		exhausted = append(exhausted, impl(outcomeDone, head, 1), rejected)
	}
	if count, _ := (Ledger{Attempts: exhausted}).rejections(time.Time{}, config.RoleImplementer); count != testLimits.ReviewRounds {
		t.Fatalf("fixture has %d rejections, want exhausted review rounds", count)
	}
	diagnosis := Attempt{
		Role: config.RoleDiagnoser, Outcome: outcomeDone,
		Triage: &Triage{Action: triageExisting, Reason: "The cap rule promotes a follow-up.", BlockedBy: []int{41}},
	}
	grant := Attempt{Role: roleKindling, Outcome: outcomeDeferred, Blockers: []int{41}}
	deferred := append(slices.Clone(exhausted), diagnosis, grant)
	f.record(deferred...)

	if next := f.next(); next.kind != actWait || next.waitStage != "Waiting for build" {
		t.Fatalf("before rebuild = %s (%s), want to wait for the corrected build", next.kind, next.reason)
	}
	f.s.setBuildCommit(merged)

	f.record(append(slices.Clone(exhausted), grant)...)
	if next := f.next(); next.kind != actImplement {
		t.Errorf("ordinary deferral = %s (%s), want to fix the rejection", next.kind, next.reason)
	}
	f.record(append(slices.Clone(deferred), rejected)...)
	if next := f.next(); next.kind != actImplement {
		t.Errorf("after spending a fresh review = %s (%s), want to fix the rejection", next.kind, next.reason)
	}
	failed := Attempt{Role: config.RoleReviewer, Head: head, Outcome: outcomeFailed}
	for _, tc := range []struct {
		name     string
		attempts []Attempt
	}{
		{"timeout", []Attempt{{Role: config.RoleReviewer, Head: head, Outcome: outcomeTimeout}}},
		{"abandoned", []Attempt{{Role: config.RoleReviewer, Head: head, Outcome: outcomeAbandoned}}},
		{"low-risk handoff", []Attempt{{Role: config.RoleRiskyReviewer, Head: head, Outcome: outcomeLowRisk}}},
		{"checker failure", []Attempt{
			{Role: config.RoleReviewer, Head: head, Outcome: outcomeFailed, Detail: checkerFailedDetail},
			{Role: config.RoleChecker, Head: head, Outcome: outcomeFailed},
		}},
	} {
		f.record(append(slices.Clone(deferred), tc.attempts...)...)
		if next := f.next(); next.kind != actReview {
			t.Errorf("after %s = %s (%s), want to retry the recovery review", tc.name, next.kind, next.reason)
		}
	}
	f.record(append(slices.Clone(deferred), failed, failed)...)
	if next := f.next(); next.kind != actEscalate || next.statement.Cause != causeHarness {
		t.Errorf("after repeated harness failures = %s (%s), want the harness failure limit", next.kind, next.reason)
	}
	f.record(deferred...)
	o, err := f.s.observe(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if next := derive(o, testLimits); next.kind != actReview {
		t.Fatalf("after rebuild = %s (%s), want a recovery review", next.kind, next.reason)
	}
	if o.review == nil || o.review.Summary != approval.Summary || !reflect.DeepEqual(o.reviews, history) {
		t.Fatalf("review = %+v, history = %+v, want the approval in force with history intact", o.review, o.reviews)
	}
	for _, tc := range []struct {
		name     string
		conflict bool
		ci       ciState
		behind   bool
	}{
		{"conflicting head", true, ciSuccess, true},
		{"failed CI behind main", false, ciFailure, true},
		{"failed CI up to date", false, ciFailure, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recovery := o
			recovery.conflict, recovery.ci, recovery.behind = tc.conflict, tc.ci, tc.behind
			if tc.ci == ciFailure {
				recovery.ciFailed = []github.Job{{Name: "Checks", Conclusion: "failure"}}
			}
			if next := derive(recovery, testLimits); next.kind != actReview {
				t.Errorf("derive = %s (%s), want a recovery review", next.kind, next.reason)
			}
			if recovery.review == nil || recovery.review.Summary != approval.Summary {
				t.Errorf("review = %+v, want the earlier approval", recovery.review)
			}
		})
	}
	o.ci = ciPending
	if next := derive(o, testLimits); next.kind != actWait {
		t.Errorf("with CI pending = %s (%s), want to wait", next.kind, next.reason)
	}

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if last := f.document().Ledger.last(); last == nil || last.Outcome != outcomeFailed {
		t.Fatalf("first recovery attempt = %+v, want a failed reviewer without a verdict", last)
	}
	if reviews := f.postedReviews(); !reflect.DeepEqual(reviews, history) {
		t.Fatalf("failed recovery changed review history: %+v", reviews)
	}
	if next := f.next(); next.kind != actReview {
		t.Fatalf("after a failed recovery attempt = %s (%s), want to retry the recovery review", next.kind, next.reason)
	}
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 4 {
		t.Fatalf("got %d launches, want failed review and repair, then review and checker", len(h.specs))
	}
	for _, i := range []int{0, 2} {
		briefHas(t, h.specs[i].Brief, []string{approval.Summary, "[1] follow-up"}, []string{"[1] block"})
	}
	reviews := f.postedReviews()
	if len(reviews) != 3 || !reflect.DeepEqual(reviews[:2], history) || reviews[2].Head != head ||
		reviews[2].Verdict != outcomeApprove || len(reviews[2].Findings) != 1 ||
		!reviews[2].Findings[0].Capped || reviews[2].Findings[0].Draft == nil {
		t.Fatalf("after recovery = %+v, want the history and corrected approval", reviews)
	}
	if f.state().Issue.HasLabel(labelActionNeeded) || len(f.statements()) != 0 {
		t.Error("recovery required a maintainer release")
	}
	o, err = f.s.observe(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	o.conflict = true
	if next := derive(o, testLimits); next.kind != actRebase {
		t.Errorf("conflict after recovery approval = %s (%s), want a rebase", next.kind, next.reason)
	}
}

// Reject rechecking instead of reviewing during recovery, or restoring the
// erroneous rejection after a recheck attempt, including an interrupted carry.
func TestDiagnosedReviewRecoveryOnRebasedHead(t *testing.T) {
	raw := reviewResultJSON(outcomeChanges, blockingAt("a.go", 9, groundRule, 1))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, earlier := reviewFixture(t, h, false, "")
	lines := f.repo.Run(f.repo.Origin, "show", earlier+":a.go") + "\n"
	head := f.repo.Commit(branchName(7), map[string]string{"a.go": strings.Replace(lines, "\nline 5\n", "\nline five\n", 1)}, "resolved rebase")
	f.edit(func(st *ghState) { st.PR.Head.SHA = head })
	prior := followUpAt("a.go", 9, tableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	approval := Review{
		Head: earlier, Verdict: outcomeApprove, Profile: "two/c/low",
		Summary: "Earlier capped follow-up.", Findings: []Finding{prior},
	}
	block := blockingAt("a.go", 9, groundRule, 1)
	block.Disposition = reviewpolicy.Block
	f.seedReview(approval)
	f.seedReview(Review{Head: head, Verdict: outcomeChanges, Profile: "two/c/low", Findings: []Finding{block}})
	history := f.postedReviews()

	deferred := []Attempt{
		impl(outcomeDone, earlier, 1),
		{Role: config.RoleResolver, Outcome: outcomeDone, From: earlier, Head: head},
		{Role: config.RoleRechecker, Outcome: outcomeStale, Head: head},
		{Role: config.RoleReviewer, Outcome: outcomeChanges, Head: head},
		{Role: config.RoleDiagnoser, Outcome: outcomeDone, Triage: &Triage{Action: triageExisting, BlockedBy: []int{41}}},
		{Role: roleKindling, Outcome: outcomeDeferred, Blockers: []int{41}},
	}
	f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
	for _, outcome := range []string{outcomeHolds, outcomeStale, outcomeFailed, outcomeTimeout, outcomeAbandoned} {
		f.record(append(slices.Clone(deferred), Attempt{Role: config.RoleRechecker, Head: head, Outcome: outcome})...)
		o, err := f.s.observe(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if next := derive(o, testLimits); next.kind != actReview {
			t.Errorf("after recheck %s = %s (%s), want a full recovery review", outcome, next.kind, next.reason)
		}
		if !o.rereview || o.review == nil || o.review.Head != earlier || o.review.Verdict != outcomeApprove || o.review.Summary != approval.Summary {
			t.Errorf("after recheck %s: review = %+v, rereview = %t, want recovery with the earlier approval", outcome, o.review, o.rereview)
		}
	}
	f.record(append(slices.Clone(deferred), Attempt{Role: config.RoleRechecker, Head: earlier, Outcome: outcomeHolds})...)
	if next := f.next(); next.kind != actReview {
		t.Fatalf("after recheck on the ancestor head = %s (%s), want a full recovery review", next.kind, next.reason)
	}
	for _, attempt := range []Attempt{
		{Role: config.RoleRechecker, Head: "unrelated", Outcome: outcomeHolds},
		{Role: config.RoleRechecker, Head: head, PlanStarted: time.Unix(1, 0), Outcome: outcomeHolds},
	} {
		f.record(append(slices.Clone(deferred), attempt)...)
		if next := f.next(); next.kind != actImplement {
			t.Errorf("after recheck on head %s with plan %v = %s (%s), want to fix the rejection", attempt.Head, attempt.PlanStarted, next.kind, next.reason)
		}
	}
	f.record(deferred...)
	if next := f.next(); next.kind != actReview {
		t.Fatalf("after deferral = %s (%s), want a full recovery review", next.kind, next.reason)
	}
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	briefHas(t, h.specs[0].Brief, []string{approval.Summary, "[1] follow-up"}, []string{"[1] block"})
	reviews := f.postedReviews()
	if len(reviews) != 3 || !reflect.DeepEqual(reviews[:2], history) || reviews[2].Head != head ||
		reviews[2].Verdict != outcomeApprove || len(reviews[2].Findings) != 1 ||
		!reviews[2].Findings[0].Capped || reviews[2].Findings[0].Draft == nil {
		t.Fatalf("after recovery = %+v, want the history and corrected approval", reviews)
	}
}

func TestDeriveTriage(t *testing.T) {
	limits := testLimits
	limits.Triages = 2
	blocked := stoppedRow(config.RoleImplementer, Need{Kind: needPrerequisite, Summary: "no module", What: "no module"})
	held := kindlingRow(outcomeEscalated)
	released := kindlingRow(outcomeReleased)
	triaged := triageRow(Triage{Action: triageTask})
	forMe := triageRow(Triage{Action: triageMaintainer, Reason: "buy it"})
	broke := failedRow(config.RoleTriager, "signed out")
	stopped := operatorStoppedRow(config.RoleTriager)
	deferred := kindlingRow(outcomeDeferred)
	failed := failedRow(config.RoleImplementer, "")
	refused := failedRow(config.RoleScout, "")
	refused.Refused = true
	ledger := func(a ...Attempt) Ledger { return Ledger{Attempts: a} }

	for _, tt := range []struct {
		name  string
		o     observed
		want  actionKind
		cause string
	}{
		{"a prerequisite is triaged", observed{issue: openIssue(), ledger: ledger(blocked)}, actTriage, ""},
		{"operator stops preserve the prerequisite and both triage attempts", observed{issue: openIssue(), ledger: ledger(blocked, stopped, stopped)}, actTriage, ""},
		{"a decision is carried out", observed{issue: openIssue(), ledger: ledger(blocked, triaged)}, actUnblock, ""},
		{"a decision for the maintainer is handed over", observed{issue: openIssue(), ledger: ledger(blocked, forMe)}, actEscalate, causeTriage},
		{"a triage that did not run is asked again", observed{issue: openIssue(), ledger: ledger(blocked, broke)}, actTriage, ""},
		{"a triage that keeps failing to run is handed over", observed{issue: openIssue(), ledger: ledger(blocked, broke, broke)}, actEscalate, causeHarness},
		{"waits on the blocker, with a PR too", observed{issue: openIssue(), pr: openPR("h1", true), blockedBy: []int{9}, ledger: ledger(blocked, triaged, deferred)}, actWait, ""},
		{"retries once the blocker closes", observed{issue: openIssue(), plan: inForce, ledger: ledger(blocked, triaged, deferred)}, actImplement, ""},
		{"triage runs out", observed{issue: openIssue(), ledger: ledger(triaged, deferred, triaged, deferred, blocked)}, actTriage, ""},
		{"a release grants triage afresh", observed{issue: openIssue(), ledger: ledger(triaged, deferred, triaged, held, released, blocked)}, actTriage, ""},
		{"an issue kindling filed gets triage", observed{issue: openIssue(), spawned: true, ledger: ledger(blocked)}, actTriage, ""},
		{"a broken harness is not triaged", observed{issue: openIssue(), ledger: ledger(failed, failed)}, actEscalate, causeHarness},
		{"a refused result is not blamed on the harness", observed{issue: openIssue(), ledger: ledger(refused, refused)}, actEscalate, causeRefused},
		{"a hold is released only once the label is gone", observed{issue: openIssue(), ledger: ledger(blocked, held)}, actRelease, ""},
		{"a release grants attempts afresh", observed{issue: openIssue(), plan: inForce, ledger: ledger(failed, failed, held, released)}, actImplement, ""},
	} {
		got := derive(tt.o, limits)
		if got.kind != tt.want {
			t.Errorf("%s: got %v (%s), want %v", tt.name, got.kind, got.reason, tt.want)
			continue
		}
		if tt.cause != "" && got.statement.Cause != tt.cause {
			t.Errorf("%s: cause %q, want %q", tt.name, got.statement.Cause, tt.cause)
		}
	}
}

// While the label is set nothing but the record of the hold is ever derived,
// whatever else the issue's history calls for.
func TestActionNeededIsTerminal(t *testing.T) {
	approve := &Review{Head: "h1", Verdict: outcomeApprove}
	triaged := triageRow(Triage{Action: triageRetry})
	stuck := kindlingRow(outcomeStuck, withDetail("the implementer asks: A?"))
	held := kindlingRow(outcomeEscalated)
	for name, o := range map[string]observed{
		"mergeable":       {pr: openPR("h1", false), ci: ciSuccess, review: approve},
		"behind":          {pr: openPR("h1", false), ci: ciSuccess, review: approve, behind: true},
		"conflicting":     {pr: openPR("h1", false), conflict: true},
		"own":             {pr: openPR("h1", false), ci: ciSuccess, review: approve, own: []string{"kindling/x"}},
		"asked":           {pr: openPR("h1", false), asked: true},
		"triaged":         {ledger: Ledger{Attempts: []Attempt{triaged}}},
		"old stuck entry": {ledger: Ledger{Attempts: []Attempt{stuck}}},
		"finished push":   {branchHead: "h1", ledger: Ledger{Attempts: []Attempt{implemented("h1", 1)}}},
	} {
		o.issue = openIssue(labelActionNeeded)
		if got := derive(o, testLimits); got.kind != actRecordHold {
			t.Errorf("%s, unrecorded: %v", name, got.kind)
		}
		recorded := o
		recorded.ledger = Ledger{Attempts: append(append([]Attempt{}, o.ledger.Attempts...), held)}
		if got := derive(recorded, testLimits); got.kind != actNone {
			t.Errorf("%s, recorded: %v", name, got.kind)
		}
	}
}

// Wrong implementation: ending at a merged PR that is not a design's, which
// drops its follow-ups, or placing the filing case before the hold cases, which
// would file under a label that stops everything.
func TestMergedPullRequestFilesItsDrafts(t *testing.T) {
	merged := &github.PR{Number: 70, State: "closed", Merged: true}
	drafts := &attemptDrafts{Drafts: []draft{{Key: "a"}, {Key: "b"}}}
	design := func(labels ...string) observed {
		return observed{author: config.RoleDesigner, issue: openIssue(labels...), pr: merged, drafts: drafts}
	}

	if got := derive(design(), testLimits); got.kind != actFileDrafts {
		t.Errorf("merged design with drafts: %v (%s), want file-drafts", got.kind, got.reason)
	}

	held := design(labelActionNeeded)
	if got := derive(held, testLimits); got.kind != actRecordHold {
		t.Errorf("merged design with the label, unrecorded: %v, want record-hold", got.kind)
	}
	held.ledger = Ledger{Attempts: []Attempt{kindlingRow(outcomeEscalated)}}
	if got := derive(held, testLimits); got.kind != actNone {
		t.Errorf("merged design with the label, recorded: %v, want none", got.kind)
	}

	missing := design()
	missing.drafts = nil
	got := derive(missing, testLimits)
	if got.kind != actEscalate || got.statement.Cause != causeDrafts {
		t.Errorf("merged design without drafts: %v %+v, want an escalation for the drafts", got.kind, got.statement)
	}

	// An implementer's merged pull request needs no comment of drafts: it may
	// have had no follow-ups.
	ordinary := observed{issue: openIssue(), pr: merged}
	if got := derive(ordinary, testLimits); got.kind != actFileDrafts {
		t.Errorf("merged implementer PR: %v, want file-drafts", got.kind)
	}
	ordinary.issue = openIssue(labelActionNeeded)
	if got := derive(ordinary, testLimits); got.kind != actRecordHold {
		t.Errorf("merged implementer PR with the label, unrecorded: %v, want record-hold", got.kind)
	}
}

// The action follows the typed need even when a triager is available, and a
// retry uses the remaining author allowance.
func TestStopRouting(t *testing.T) {
	limits := testLimits
	limits.Triages = 2
	for _, tc := range []struct {
		kind, suggest string
		attempts      int
		want          actionKind
	}{
		{needMaintainer, "", 1, actEscalate},
		{needPrerequisite, "", 1, actTriage},
		{needDesign, "", 1, actTriage},
		{needHandover, "split", 1, actTriage},
		{needHandover, "design", 1, actTriage},
		{needHandover, "retry", 1, actImplement},
		{needHandover, "retry", limits.Attempts, actTriage},
	} {
		t.Run(tc.kind+"/"+tc.suggest+fmt.Sprint(tc.attempts), func(t *testing.T) {
			n := Need{
				Kind: tc.kind, Suggest: tc.suggest, Summary: "Request access",
				What: "The data needs access", Why: "The author has read-only access",
				Do: "Grant read access", Category: "access",
			}
			o := observed{issue: openIssue(), plan: inForce}
			for range tc.attempts {
				a := attemptRow(config.RoleImplementer)
				a.stop(n)
				o.ledger.Attempts = append(o.ledger.Attempts, a)
			}
			got := derive(o, limits)
			if got.kind != tc.want {
				t.Fatalf("action = %+v, want %v", got, tc.want)
			}
			if tc.kind == needMaintainer {
				want := Statement{Summary: n.Summary, Blocks: n.What, Why: n.Why, Do: n.Do, Category: n.Category, Cause: causeNeed}
				if got.statement == nil || *got.statement != want {
					t.Errorf("statement = %+v, want %+v", got.statement, want)
				}
			}
		})
	}
}

// The first timeout grants only one fresh session on a profile. A handover
// asking to retry immediately advances, and timeouts with handovers are not
// harness failures.
func TestChooseAuthorAfterHandover(t *testing.T) {
	profiles := []string{"one/a/low", "two/c/low"}
	timeout := Attempt{
		Role: config.RoleImplementer, Profile: profiles[0], Outcome: outcomeTimeout, Session: "old",
		Need: &Need{Kind: needHandover, Suggest: "retry"},
	}
	retry := stoppedRow(timeout.Role, *timeout.Need, withProfile(timeout.Profile))
	retry.Session = timeout.Session
	failed := timeout
	failed.Outcome = outcomeChecksFailed
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     string
	}{
		{"one timeout", []Attempt{timeout}, profiles[0]},
		{"two timeouts", []Attempt{timeout, timeout}, profiles[1]},
		{"handover", []Attempt{retry}, profiles[1]},
		{"checks failed", []Attempt{failed}, profiles[1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Ledger{Attempts: tc.attempts}
			profile, resume := chooseAuthor(l, config.RoleImplementer, profiles, func(string) bool { return true })
			if profile != tc.want || resume != "" {
				t.Errorf("profile = %s, resume = %q, want %s fresh", profile, resume, tc.want)
			}
			if n, _ := l.trailingHarnessFailures(); n != 0 {
				t.Error("a handover was counted as a harness failure")
			}
		})
	}
}

// Reject filing through the generic delivery close, losing the author on a
// rebase, grooming a released report, and closing an inconclusive spike.
func TestMergedSpikeObservation(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		releaseCause string
		want         actionKind
	}{
		{"rebased", "answered", "", actGroom},
		{"released", "answered", causeSpike, actImplement},
		{"released legacy filing hold", "answered", causeDrafts, actImplement},
		{"inconclusive", "inconclusive", "", actEscalate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t, "kind/spike")
			pr := openPR("rebased-head", true)
			pr.State, pr.Merged = "closed", true
			pr.Head.Ref = branchName(7)
			f.edit(func(st *ghState) { st.PR = pr })
			attempts := []Attempt{
				doneRow(config.RoleInvestigator, withHead("author-head"), func(a *Attempt) { a.Answer = tc.answer }),
				rebasedRow("author-head", "rebased-head"),
			}
			if tc.releaseCause != "" {
				hold := kindlingRow(outcomeEscalated, withHead(pr.Head.SHA))
				hold.Statement = &Statement{Cause: tc.releaseCause}
				attempts = append(attempts, hold, kindlingRow(outcomeReleased))
			}
			f.record(attempts...)

			got := f.next()
			if tc.want == actEscalate {
				f.must()
				assertHeld(t, f)
				if f.state().Issue.State != "open" {
					t.Fatal("an inconclusive spike with no follow-ups must stay open")
				}
			}
			if got.kind != tc.want || tc.want == actEscalate && (got.statement == nil || got.statement.Cause != causeSpike) {
				t.Fatalf("action = %+v, want %s", got, tc.want)
			}
		})
	}
}

// These observations distinguish a skipped scout, a wider search and a
// nonblocking architectural decision. An obsolete trigger would scout an
// approved head whose stored review contains a structure finding.
func TestDeriveArchitecturalReview(t *testing.T) {
	const head = "h1"
	scout := doneRow(config.RoleScout, withHead(head), withStarted(planStarted))
	scout.Trigger = scoutAdded
	more := reviewRow(config.RoleArchitecture, outcomeMore, head, withStarted(planStarted.Add(time.Minute)), withDetail("search for callers"))
	restructure := Attempt{
		Role: config.RoleArchitecture, Head: head, Outcome: outcomeRestructure,
		Instances: []Instance{duplicateInstance()},
	}
	storedReview := Review{Head: head, Verdict: outcomeApprove, Findings: []Finding{{Severity: "structure", Body: "a second name resolver"}}}
	for _, tt := range []struct {
		name    string
		edit    func(*observed)
		want    actionKind
		trigger string
	}{
		{"empty report", func(o *observed) { o.scout = &scout }, actReview, ""},
		{"no code added since scout", func(o *observed) {
			o.scout = &scout
			o.pr.Head.SHA = "fix"
		}, actReview, ""},
		{"rerun for more", func(o *observed) {
			o.scout, o.arch = &scout, &more
			o.ledger.Attempts = []Attempt{scout, more}
		}, actScout, scoutMore},
		{"stored structure finding keeps approval", func(o *observed) {
			o.scout = &scout
			o.scoutReport = &scoutReport{Head: head, Started: scout.Started}
			o.review = &storedReview
		}, actMerge, ""},
		{"no third scout for more", func(o *observed) {
			wider := scout
			wider.Trigger, wider.Started = scoutMore, more.Started.Add(time.Minute)
			again := more
			again.Started = wider.Started.Add(time.Minute)
			o.scout, o.arch = &wider, &again
			o.ledger.Attempts = []Attempt{scout, more, wider, again}
		}, actReview, ""},
		{"legacy consolidation proceeds to correctness review", func(o *observed) {
			o.arch = &restructure
			o.ledger.Attempts = []Attempt{restructure}
		}, actReview, ""},
		{"leave with no marks proceeds to correctness review", func(o *observed) {
			in := duplicateInstance()
			in.Decision = decisionLeave
			o.arch = &Attempt{Role: config.RoleArchitecture, Head: head, Outcome: outcomeStructured, Instances: []Instance{in}}
		}, actReview, ""},
		{"two restructuring decisions proceed to correctness review", func(o *observed) {
			o.arch = &restructure
			o.ledger.Attempts = []Attempt{restructure, restructure}
		}, actReview, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{issue: openIssue(), pr: openPR(head, true), ci: ciSuccess}
			tt.edit(&o)
			act := derive(o, withTriage)
			if act.kind != tt.want {
				t.Fatalf("next action = %s, want %s (%s)", act.kind, tt.want, act.reason)
			}
			if tt.trigger != "" && (scoutOf(act) == nil || scoutOf(act).trigger != tt.trigger) {
				t.Errorf("scout input = %+v, want %s", scoutOf(act), tt.trigger)
			}
		})
	}

	s := &Kindling{cfg: holding(&config.Config{Roles: map[string]config.RoleSpec{
		config.RoleScout: {Profiles: []string{"one/a/low", "two/b/low"}},
	}})}
	if got := (&scoutJob{cfg: s.config}).profile(observed{ledger: Ledger{Attempts: []Attempt{scout, more}}}); got != "two/b/low" {
		t.Errorf("profile after more = %q, want second profile", got)
	}
	// Counting stored structure findings as misses would select the second profile.
	if got := (&scoutJob{cfg: s.config}).profile(observed{ledger: Ledger{Attempts: []Attempt{scout}}, reviews: []Review{storedReview}}); got != "one/a/low" {
		t.Errorf("profile with a stored structure finding = %q, want first profile", got)
	}
}

// Reject exempting harness failures as well as refused results.
func TestArchitecturalHarnessFailureStillEscalates(t *testing.T) {
	for _, role := range []string{config.RoleScout, config.RoleArchitecture} {
		t.Run(role, func(t *testing.T) {
			const head = "h1"
			o := observed{issue: openIssue(), pr: openPR(head, true), ci: ciSuccess, addedSince: 1}
			failed := failedRow(role, "harness could not start", withHead(head))
			o.ledger.Attempts = []Attempt{failed, failed}
			act := derive(o, withTriage)
			if act.kind != actEscalate || act.statement == nil || act.statement.Cause != causeHarness {
				t.Fatalf("next action = %+v, want harness escalation", act)
			}
		})
	}
}

// A clean rebase and a rewrite confirmed by a rechecker preserve a judgment.
// A new implementer head and an unchecked mechanical rewrite cannot carry it.
func TestKeptScoutedChange(t *testing.T) {
	l := Ledger{Attempts: []Attempt{
		endedRow("", outcomeRebased, withFrom("scouted"), withHead("rebased")),
		doneRow(config.RoleResolver, withFrom("rebased"), withHead("resolved")),
		reviewRow(config.RoleRechecker, outcomeHolds, "resolved"),
		implemented("implementation", 0),
		doneRow(config.RoleResolver, withFrom("rebased"), withHead("unchecked")),
	}}
	for head, want := range map[string]bool{"rebased": true, "resolved": true, "implementation": false, "unchecked": false} {
		if got := l.keptChange(head, "scouted"); got != want {
			t.Errorf("keptChange(%q, scouted) = %t, want %t", head, got, want)
		}
	}
}

func TestTriageableBoundsGenerations(t *testing.T) {
	limits := config.Limits{Triages: 2}
	for _, tt := range []struct {
		name       string
		generation int
		triages    int
		want       bool
	}{
		// A blanket rule against issues kindling filed fails the first case.
		{"a draft of another role", 0, 0, true},
		{"one below the bound", maxTriageGeneration - 1, 0, true},
		{"at the bound", maxTriageGeneration, 0, false},
		{"past the bound", maxTriageGeneration + 1, 0, false},
		{"allowance spent", 0, 2, false},
	} {
		o := observed{issue: openIssue(), spawned: true, generation: tt.generation}
		for range tt.triages {
			o.ledger.Attempts = append(o.ledger.Attempts, doneRow(config.RoleTriager))
		}
		if got := triageable(o, limits); got != tt.want {
			t.Errorf("%s: triageable = %v, want %v", tt.name, got, tt.want)
		}
	}
}
