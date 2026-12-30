package control

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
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
		Snapshot: issue.Snapshot{
			Issue:  openIssue(),
			PR:     pr,
			Plan:   inForce,
			Replan: &issue.Attempt{TriageTarget: &issue.TriageTarget{PR: pr.Number}},
			Ledger: issue.Ledger{Attempts: []issue.Attempt{{
				Role: config.RoleImplementer, Outcome: issue.OutcomeDone, Head: pr.Head.SHA,
				PlanStarted: inForce.Started, KeptPRSummary: &summary,
			}}},
		},
	}
	if got := o.pendingKeptUpdate(); got != nil {
		t.Errorf("legacy record with a matching body is pending: %+v", got)
	}
}

// rejected is a green PR head whose review is the ledger's latest review of
// a head.
func rejected(plan *issue.Plan, ledger ...issue.Attempt) observed {
	var verdict string
	for _, a := range ledger {
		if a.Role == config.RoleReviewer && !a.Plan {
			verdict = a.Outcome
		}
	}
	return observed{
		Snapshot: issue.Snapshot{
			Issue:  openIssue(),
			PR:     openPR("h1", true),
			CI:     issue.CISuccess,
			Review: &issue.Review{Head: "h1", Verdict: verdict},
			Ledger: issue.Ledger{Attempts: ledger},
			Plan:   plan,
		},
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
			o.mergeQueue.Queued, o.CI = true, issue.CIFailure
		}, actImplement},
		{"queued and behind with failed CI", func(o *observed) {
			o.mergeQueue.Queued, o.behind, o.CI = true, true, issue.CIFailure
		}, actRebase},
		{"maintainer approved", func(o *observed) { o.own, o.ready, o.maintainerApproved = []string{"kindling/README.md"}, true, true }, actQueue},
		{"maintainer approved, queue off", func(o *observed) {
			o.own, o.ready, o.maintainerApproved = []string{"kindling/README.md"}, true, true
			o.queueConfigured, o.mergeQueue = false, github.MergeQueueState{}
		}, actMerge},
		// The maintainer's approval does not stand in for the reviewer's.
		{"maintainer approved, not reviewed", func(o *observed) {
			o.own, o.ready, o.maintainerApproved, o.Review = []string{"kindling/README.md"}, true, true, nil
		}, actReview},
		{"maintainer asked for changes", func(o *observed) { o.own, o.ready, o.asked = []string{"kindling/README.md"}, true, true }, actImplement},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
				queueConfigured: true,
				mergeQueue:      github.MergeQueueState{On: true},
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
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					Author: tt.author,
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
				behind:          true,
				queueConfigured: true,
				mergeQueue:      github.MergeQueueState{On: true},
				groupFailed:     jobs,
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
	stuck := kindlingRow(issue.OutcomeStuck)
	unresolvedAtLimit := issue.Ledger{Attempts: []issue.Attempt{
		implemented("h0", 1), implemented("h0b", 1), implemented("h1", 1),
		endedRow(config.RoleResolver, issue.OutcomeNotMechanical, withFrom("h1")),
	}}
	rejection := &issue.Review{Head: "h1", Verdict: issue.OutcomeChanges, Findings: []issue.Finding{
		{Severity: issue.SeverityBlocking, Body: "Handle the empty input."},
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
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue()}},
			want: actPlan,
		},
		{
			name: "closed issue needs nothing",
			o:    observed{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 7, State: "closed"}}},
			want: actNone,
		},
		{
			name: "merged PR is filed even when its review is stale",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: &github.PR{Number: 70, State: "closed", Merged: true}}},
			want: actFileDrafts,
		},
		{
			name: "kindling/action-needed holds the issue whatever else is true",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(labelActionNeeded),
					PR:     openPR("h1", true),
					CI:     issue.CIFailure,
					Ledger: issue.Ledger{Attempts: []issue.Attempt{kindlingRow(issue.OutcomeEscalated)}},
				},
			},
			want: actNone,
		},
		{
			// A crash between the push and opening the PR must not cost a new
			// attempt.
			name: "pushed head without a PR opens the PR",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), BranchHead: "h1", Ledger: issue.Ledger{Attempts: []issue.Attempt{implemented("h1", 1)}}}},
			want: actOpenPR,
		},
		{
			// Someone else moved the branch: the ledger's attempt is not what
			// the branch holds.
			name: "branch at a head no attempt pushed is implemented again",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, BranchHead: "h2", Ledger: issue.Ledger{Attempts: []issue.Attempt{implemented("h1", 1)}}}},
			want: actImplement,
		},
		{
			name: "pending CI waits",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", true), CI: issue.CIPending}},
			want: actWait,
		},
		{
			name: "green head without a review is reviewed",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", true), CI: issue.CISuccess}},
			want: actReview,
		},
		{
			// An approval of an earlier head says nothing about this one.
			name: "approval of an older head is not an approval",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h2", true),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
			},
			want: actReview,
		},
		{
			name: "approved, green and up to date is merged, draft or not",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", true),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
			},
			want: actMerge,
		},
		{
			// Right after a push Actions has registered no runs, and a carried
			// over approval must not merge the untested head.
			name: "approved with no CI runs yet waits",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CINone,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
			},
			want: actWait,
		},
		{
			name: "approved and green but behind is rebased, not merged",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
				behind: true,
			},
			want: actRebase,
		},
		{
			// A behind PR still gets its review and CI fixed first; rebasing
			// only matters once it is otherwise ready to merge.
			name: "behind with changes requested is fixed first",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeChanges},
				},
				behind: true,
			},
			want: actImplement,
		},
		{
			name: "CI failure outranks an approval",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CIFailure,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
			},
			want: actImplement,
		},
		{
			name: "CI failure on a head that is behind goes to rebase",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CIFailure,
					Plan:   inForce,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
				behind: true,
			},
			want: actRebase,
		},
		{
			name: "changes requested on the head are fixed",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", true),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeChanges},
				},
			},
			want: actImplement,
		},
		{
			name:   "attempt limit makes the issue stuck",
			o:      observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: issue.Ledger{Attempts: []issue.Attempt{impl(issue.OutcomeChecksFailed, "", 1), impl(issue.OutcomeNoProgress, "", 1), impl(issue.OutcomeChecksFailed, "", 1)}}}},
			want:   actTriage,
			reason: "3 implementer attempts",
		},
		{
			// An old ledger's hold still ends an allowance.
			name: "attempts before an old stuck entry do not count",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue: openIssue(),
					Plan:  inForce,
					Ledger: issue.Ledger{Attempts: []issue.Attempt{
						impl(issue.OutcomeChecksFailed, "", 1), impl(issue.OutcomeChecksFailed, "", 1), impl(issue.OutcomeChecksFailed, "", 1), stuck,
					}},
				},
			},
			want: actImplement,
		},
		{
			name: "an old stuck entry without a label is worked again",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: issue.Ledger{Attempts: []issue.Attempt{stuck}}}},
			want: actPlan,
		},
		{
			// Spend is monitored, not enforced.
			name: "spend alone never makes an issue stuck",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: issue.Ledger{Attempts: []issue.Attempt{impl(issue.OutcomeChecksFailed, "", 500)}}}},
			want: actImplement,
		},
		{
			name:   "a prerequisite goes to final triage when ordinary triage is disabled",
			o:      observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: issue.Ledger{Attempts: []issue.Attempt{stoppedRow(config.RoleImplementer, issue.Need{Kind: issue.NeedPrerequisite, Summary: "A or B?", What: "A or B?"})}}}},
			want:   actTriage,
			reason: "A or B?",
		},
		{
			name:   "an open blocker holds new work",
			o:      observed{Snapshot: issue.Snapshot{Issue: openIssue()}, blockedBy: []int{1, 15}},
			want:   actWait,
			reason: "#1, #15",
		},
		{
			// Blockers gate starting work, not finishing it.
			name: "a blocker does not hold a PR that exists",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", true), CI: issue.CISuccess}, blockedBy: []int{1}},
			want: actReview,
		},
		{
			name: "a conflict outranks CI and an approval",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CIFailure,
					Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				},
				conflict: true,
			},
			want: actRebase,
		},
		{
			// The author answers on the reviewed head before a resolver can
			// rewrite it, even when the pull request conflicts.
			name: "a conflict on a rejected head goes to the author with the review",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CISuccess,
					Review: rejection,
					Ledger: issue.Ledger{Attempts: []issue.Attempt{implemented("h1", 1), reviewed(issue.OutcomeChanges)}},
				},
				conflict: true,
			},
			want: actImplement, wantReviewFix: true,
		},
		{
			name: "a behind rejected head with failing CI goes to the author with both findings",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:    openIssue(),
					PR:       openPR("h1", false),
					CI:       issue.CIFailure,
					CIFailed: []github.Job{{Name: "Checks", Conclusion: "failure"}},
					Review:   rejection,
					Ledger:   issue.Ledger{Attempts: []issue.Attempt{implemented("h1", 1), reviewed(issue.OutcomeChanges)}},
				},
				behind: true,
			},
			want: actImplement, wantReviewFix: true,
		},
		{
			name: "a conflict after the author answers the review goes to rebase",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h2", false),
					CI:     issue.CISuccess,
					Review: rejection,
					Ledger: issue.Ledger{Attempts: []issue.Attempt{implemented("h1", 1), reviewed(issue.OutcomeChanges), implemented("h2", 1)}},
				},
				conflict: true,
			},
			want: actRebase,
		},
		{
			// The resolver costs no implementer attempt, so the limit does
			// not stop it.
			name: "a conflict at the implementer's limit still goes to the resolver",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", true),
					Ledger: issue.Ledger{Attempts: []issue.Attempt{implemented("h0", 1), implemented("h0b", 1), implemented("h1", 1)}},
				},
				conflict: true,
			},
			want: actRebase,
		},
		{
			name: "a conflict the resolver gave up on at the attempt limit outranks CI failure on a head that is behind and goes to final triage",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", true),
					CI:     issue.CIFailure,
					Plan:   inForce,
					Ledger: unresolvedAtLimit,
				},
				conflict: true,
				behind:   true,
			},
			want:   actTriage,
			reason: "conflicts",
		},
		{
			name: "CI failure on a head that is behind respects the rebase attempt limit and goes to final triage",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					PR:     openPR("h1", false),
					CI:     issue.CIFailure,
					Plan:   inForce,
					Ledger: unresolvedAtLimit,
				},
				behind: true,
			},
			want:   actTriage,
			reason: "the resolver could not resolve it",
		},
		{
			// Reviewer failures count against no other limit.
			name: "a harness that keeps failing makes the issue stuck",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue: openIssue(),
					PR:    openPR("h1", true),
					CI:    issue.CISuccess,
					Ledger: issue.Ledger{Attempts: []issue.Attempt{
						failedRow(config.RoleReviewer, "signed out"),
						reviewRow(config.RoleReviewer, issue.OutcomeTimeout, ""),
					}},
				},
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
			if tt.wantReviewFix && (fixOf(got) == nil || fixOf(got).head != tt.o.PR.Head.SHA || fixOf(got).review == nil ||
				fixOf(got).review.Head != tt.o.Review.Head || !reflect.DeepEqual(fixOf(got).review.Findings, tt.o.Review.Findings) ||
				!slices.Equal(fixOf(got).ci, tt.o.CIFailed)) {
				t.Errorf("fix = %+v, want the current head, its review and any failed CI jobs", fixOf(got))
			}
		})
	}
}

func TestDeriveFixCarriesWhatToFix(t *testing.T) {
	review := &issue.Review{Head: "h1", Verdict: issue.OutcomeChanges}
	failed := []github.Job{{Name: "Checks", Conclusion: "failure"}}
	got := derive(observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", true), CI: issue.CIFailure, CIFailed: failed, Review: review}}, testLimits)
	if fixOf(got) == nil || fixOf(got).head != "h1" || len(fixOf(got).ci) != 1 || fixOf(got).review != review {
		t.Errorf("fix = %+v, want the head, the CI failure and the review", fixOf(got))
	}

	// A blocking review of an older head is not this head's problem.
	got = derive(observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h2", true), CI: issue.CIFailure, CIFailed: failed, Review: review}}, testLimits)
	if fixOf(got) == nil || fixOf(got).review != nil {
		t.Errorf("fix = %+v, want no review", fixOf(got))
	}
}

func TestChooseImplementer(t *testing.T) {
	profiles := []string{"claude/sonnet/medium", "claude/opus/medium"}
	always := func(string) bool { return true }
	withSession := func(a issue.Attempt, s string) issue.Attempt { a.Session = s; return a }
	review := reviewRow(config.RoleReviewer, issue.OutcomeChanges, "")

	tests := []struct {
		name        string
		ledger      []issue.Attempt
		wantProfile string
		wantResume  string
	}{
		{"first attempt", nil, profiles[0], ""},
		{"one failure escalates", []issue.Attempt{impl(issue.OutcomeChecksFailed, "", 1)}, profiles[1], ""},
		{"escalation stops at the last profile", []issue.Attempt{failedImpl("", 1), failedImpl("", 1), failedImpl("", 1)}, profiles[1], ""},
		{
			"a fix after success resumes the session past the review",
			[]issue.Attempt{impl(issue.OutcomeChecksFailed, "", 1), withSession(implemented("h1", 1), "s1"), review},
			profiles[0], "s1",
		},
		{
			"a stop after success leaves the profile and prevents resume",
			[]issue.Attempt{withSession(implemented("h1", 1), "s1"), stoppedImpl("", 1)},
			profiles[0], "",
		},
		{
			"a stop after abandonment leaves the escalation in force",
			[]issue.Attempt{impl(issue.OutcomeAbandoned, "", 0), stoppedImpl("", 1)},
			profiles[1], "",
		},
		{
			// A failed session is not worth continuing.
			"a failed session is not resumed",
			[]issue.Attempt{withSession(implemented("h1", 1), "s1"), withSession(impl(issue.OutcomeNoProgress, "", 1), "s2")},
			profiles[1], "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, r := author.Choose(issue.Ledger{Attempts: tt.ledger}, config.RoleImplementer, profiles, always)
			if p != tt.wantProfile || r != tt.wantResume {
				t.Errorf("got (%s, %q), want (%s, %q)", p, r, tt.wantProfile, tt.wantResume)
			}
		})
	}

	_, r := author.Choose(issue.Ledger{Attempts: []issue.Attempt{withSession(implemented("h1", 1), "s1")}}, config.RoleImplementer, profiles, func(string) bool { return false })
	if r != "" {
		t.Errorf("resumed %q on a harness without resume", r)
	}
}

func TestSummariseCI(t *testing.T) {
	run := func(status, conclusion string) github.Job {
		return github.Job{Status: status, Conclusion: conclusion}
	}
	tests := []struct {
		name string
		runs []github.Job
		want issue.CIState
	}{
		{"no runs", nil, issue.CINone},
		{"all passed or skipped", []github.Job{run("completed", "success"), run("completed", "skipped")}, issue.CISuccess},
		{"one still running", []github.Job{run("completed", "success"), run("in_progress", "")}, issue.CIPending},
		// A known failure is acted on without waiting for the rest.
		{"failure while another runs", []github.Job{run("completed", "failure"), run("queued", "")}, issue.CIFailure},
		{"cancelled is not a failure", []github.Job{run("completed", "cancelled"), run("completed", "success")}, issue.CISuccess},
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
			o:    rejected(inForce, impl1, reviewed(issue.OutcomeChanges), impl1, reviewed(issue.OutcomeChanges)),
			want: actImplement,
		},
		{
			name:   "the third rejection in a row goes to triage",
			o:      rejected(inForce, impl1, reviewed(issue.OutcomeChanges), impl1, reviewed(issue.OutcomeChanges), impl1, reviewed(issue.OutcomeChanges)),
			want:   actTriage,
			reason: "did not converge: 3 asked for changes",
		},
		{
			// Approvals in between do not reset the count: a rebase or CI fix
			// after an approval is not progress on the review.
			name: "an approval between rejections still counts toward the limit",
			o: rejected(inForce, impl1, reviewed(issue.OutcomeChanges), impl1, reviewed(issue.OutcomeApprove),
				impl1, reviewed(issue.OutcomeChanges), impl1, reviewed(issue.OutcomeChanges)),
			want: actTriage,
		},
		{
			name:   "a reviewer asking for a design goes to triage at once",
			o:      rejected(inForce, impl1, reviewed(issue.OutcomeDesign)),
			want:   actTriage,
			reason: "did not converge",
		},
		{
			name: "an issue at the generation bound gets final triage",
			o: func() observed {
				o := rejected(inForce, impl1, reviewed(issue.OutcomeDesign))
				o.Spawned, o.Generation = true, maxTriageGeneration
				return o
			}(),
			want:   actTriage,
			reason: "did not converge",
		},
		{
			// An earlier ledger's plan review is not a rejection of a head.
			name: "a review of a plan does not count as a rejection",
			o: rejected(inForce, impl1, reviewed(issue.OutcomeChanges), planned(), reviewedPlan(issue.OutcomeChanges),
				impl1, reviewed(issue.OutcomeChanges)),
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
	review := &issue.Review{Head: "h3", Verdict: issue.OutcomeChanges}
	o := observed{
		Snapshot: issue.Snapshot{
			Issue:  openIssue(),
			PR:     openPR("h3", false),
			CI:     issue.CISuccess,
			Review: review,
			Ledger: rewrittenRejectionLedger(),
		},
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
	legacy.Role = issue.RoleArchitect
	tests := []struct {
		name   string
		o      observed
		want   actionKind
		reason string
	}{
		{
			name: "a new implementer issue is planned before any attempt",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue()}},
			want: actPlan,
		},
		{
			name: "a design issue is never planned",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), Author: config.RoleDesigner}},
			want: actImplement,
		},
		{
			name: "with a plan in force the implementer runs",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: issue.Ledger{Attempts: []issue.Attempt{planned()}}}},
			want: actImplement,
		},
		{
			// Plans are written only before a pull request exists.
			name: "an open pull request without a plan is not planned",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", true), CI: issue.CIPending}},
			want: actWait,
		},
		{
			// An earlier ledger recorded the planner as the architect.
			name: "a legacy architect plan is the plan in force",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: issue.Ledger{Attempts: []issue.Attempt{legacy}}}},
			want: actImplement,
		},
		{
			// The comment is posted after the ledger entry; a plan older than
			// the entry means the newer one was lost.
			name: "a plan lost after its ledger entry is planned again",
			o: observed{
				Snapshot: issue.Snapshot{
					Issue:  openIssue(),
					Plan:   &issue.Plan{Started: planStarted.Add(-time.Hour)},
					Ledger: issue.Ledger{Attempts: []issue.Attempt{planned()}},
				},
			},
			want: actPlan,
		},
		{
			name: "a blocked issue waits before it is planned",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue()}, blockedBy: []int{3}},
			want: actWait,
		},
		{
			name: "a failed planner attempt is retried",
			o:    observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: issue.Ledger{Attempts: []issue.Attempt{failedRow(config.RolePlanner, "")}}}},
			want: actPlan,
		},
		{
			name:   "planner attempts are limited",
			o:      observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: issue.Ledger{Attempts: []issue.Attempt{endedRow(config.RolePlanner, issue.OutcomeChecksFailed), endedRow(config.RolePlanner, issue.OutcomeChecksFailed), endedRow(issue.RoleArchitect, issue.OutcomeChecksFailed)}}}},
			want:   actTriage,
			reason: "3 planner attempts",
		},
		{
			name:   "a planner's prerequisite is triaged",
			o:      observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: issue.Ledger{Attempts: []issue.Attempt{stoppedRow(config.RolePlanner, issue.Need{Kind: issue.NeedPrerequisite, Summary: "A or B?", What: "A or B?"})}}}},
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
	writePlan(&b, &issue.Plan{Text: "  Change package x.  "})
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
	failed := []issue.Attempt{failedImpl("", 1), impl(issue.OutcomeChecksFailed, "", 1)}
	p, _ := author.Choose(issue.Ledger{Attempts: failed}, config.RoleImplementer, profiles, func(string) bool { return true })
	if p != profiles[0] {
		t.Errorf("chooseAuthor = %q, want %q", p, profiles[0])
	}

	planFailures := issue.Ledger{Attempts: []issue.Attempt{failedRow(config.RolePlanner, ""), endedRow(config.RolePlanner, issue.OutcomeTimeout)}}
	if got := jobs.Escalate(planFailures, config.RolePlanner, profiles, 0); got != profiles[0] {
		t.Errorf("escalate = %q, want %q", got, profiles[0])
	}

	// Within the attempt limit the issue keeps going on the one profile.
	if got := derive(observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: issue.Ledger{Attempts: failed[:1]}}}, testLimits); got.kind != actImplement {
		t.Errorf("derive = %v (%s), want implement", got.kind, got.reason)
	}
}

// Reject rebasing on a validation refusal, reusing check failures that
// predate the rejection or rebase, or rebasing when the author cannot retry.
func TestDeriveRebaseRejectedHeadAfterFailedCheck(t *testing.T) {
	const role = config.RoleImplementer
	withFixes := func(n int) rowOption { return func(a *issue.Attempt) { a.FixRounds = new(n) } }
	refused := func(a *issue.Attempt) { a.Refused = true }
	delivery := doneRow(role, withHead("h1"))
	review := reviewRow(config.RoleReviewer, issue.OutcomeChanges, "h1")
	failure := endedRow(role, issue.OutcomeChecksFailed, withFixes(1))
	handover := issue.Need{Kind: issue.NeedHandover, Suggest: "retry"}
	fault := kindlingRow(issue.OutcomeDeferred, func(a *issue.Attempt) {
		a.CeilingDiagnosis = &issue.CeilingDiagnosis{Head: "h1", Role: role}
	})
	replacement := func(a *issue.Attempt) { a.Purpose = issue.PurposeCeilingRecovery }
	started := endedRow(config.RoleChecker, issue.OutcomeVerified, replacement)
	finished := reviewRow(config.RoleReviewer, issue.OutcomeApprove, "older", replacement)
	rebased := []issue.Attempt{review, failure, rebasedRow("h1", "h2")}
	afterRebase := func(o *observed, _ *config.Limits) { o.PR.Head.SHA, o.Review.Head = "h2", "h2" }
	for _, tc := range []struct {
		name string
		rows []issue.Attempt
		edit func(*observed, *config.Limits)
		want actionKind
	}{
		{name: "checks failed", want: actRebase},
		{name: "no progress on checks", rows: []issue.Attempt{review, endedRow(role, issue.OutcomeNoProgress, withFixes(1))}, want: actRebase},
		{name: "check failed in the only round", rows: []issue.Attempt{review, endedRow(role, issue.OutcomeChecksFailed, withFixes(0))}, want: actRebase},
		{name: "timeout after failed check", rows: []issue.Attempt{review, endedRow(role, issue.OutcomeTimeout, withFixes(1))}, want: actRebase},
		{name: "retry handover", rows: []issue.Attempt{review, stoppedRow(role, handover, withFixes(1))}, want: actRebase},
		{name: "head CI failed", edit: func(o *observed, _ *config.Limits) { o.CI = issue.CIFailure }, want: actRebase},
		{name: "merge group failed", edit: func(o *observed, _ *config.Limits) {
			o.groupFailed = []github.Job{{Name: "checks", Conclusion: "failure"}}
		}, want: actRebase},
		{name: "maintainer asked", edit: func(o *observed, _ *config.Limits) { o.asked = true }, want: actRebase},
		{name: "hold released", rows: []issue.Attempt{review, failure, kindlingRow(issue.OutcomeReleased)}, want: actRebase},
		{name: "up to date", edit: func(o *observed, _ *config.Limits) { o.behind = false }, want: actImplement},
		{
			name: "spike", rows: []issue.Attempt{review, endedRow(config.RoleInvestigator, issue.OutcomeChecksFailed, withFixes(1))},
			edit: func(o *observed, _ *config.Limits) { o.Author = config.RoleInvestigator }, want: actImplement,
		},
		{name: "first answer", rows: []issue.Attempt{review}, want: actImplement},
		{name: "failed before the rejection", rows: []issue.Attempt{failure, review}, want: actImplement},
		{
			name: "handover without a failed check", rows: []issue.Attempt{review, failure, stoppedRow(role, handover, withFixes(0))},
			edit: func(_ *observed, limits *config.Limits) { limits.Attempts++ }, want: actImplement,
		},
		{name: "refusal at round limit", rows: []issue.Attempt{review, endedRow(role, issue.OutcomeChecksFailed, withFixes(0), refused)}, want: actImplement},
		{name: "no progress on refusals", rows: []issue.Attempt{review, endedRow(role, issue.OutcomeNoProgress, withFixes(0))}, want: actImplement},
		{name: "already rebased", rows: rebased, edit: afterRebase, want: actImplement},
		{name: "maintainer still asks after rebase", rows: rebased, edit: func(o *observed, limits *config.Limits) {
			afterRebase(o, limits)
			o.asked = true
		}, want: actImplement},
		{name: "suspended author", edit: func(o *observed, _ *config.Limits) {
			o.Suspended = &issue.SuspendedJob{Kind: actImplement.String(), Expected: "h1"}
		}, want: actImplement},
		{name: "operator-stopped author row", rows: []issue.Attempt{review, failure, operatorStoppedRow(role)}, want: actRebase},
		{name: "replacement available", rows: []issue.Attempt{review, failure, fault}, want: actRebase},
		{name: "replacement started", rows: []issue.Attempt{review, failure, fault, started}, want: actEscalate},
		{name: "replacement finished", rows: []issue.Attempt{review, failure, fault, started, finished}, want: actImplement},
		{name: "author allowance spent", edit: func(_ *observed, limits *config.Limits) { limits.Attempts = 2 }, want: actTriage},
		{name: "review rounds spent", edit: func(_ *observed, limits *config.Limits) { limits.ReviewRounds = 1 }, want: actTriage},
		{name: "recovery review pending", edit: func(o *observed, _ *config.Limits) { o.Rereview = true }, want: actReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := tc.rows
			if rows == nil {
				rows = []issue.Attempt{review, failure}
			}
			attempts := append([]issue.Attempt{delivery}, rows...)
			for i := range attempts {
				attempts[i].Started = planStarted.Add(time.Duration(i+1) * time.Second)
			}
			o := rejected(inForce, attempts...)
			o.Review.Verdict, o.behind = issue.OutcomeChanges, true
			limits := withTriage
			if tc.edit != nil {
				tc.edit(&o, &limits)
			}
			got := derive(o, limits)
			if got.kind != tc.want {
				t.Fatalf("derive = %s (%s), want %s", got.kind, got.reason, tc.want)
			}
			if got.kind == actImplement && (fixOf(got) == nil || fixOf(got).head != o.PR.Head.SHA) {
				t.Fatalf("implement input = %+v, want head %s", fixOf(got), o.PR.Head.SHA)
			}
			if got.kind == actImplement && o.asked && fixOf(got).review != o.Review {
				t.Errorf("implement input after rebase = %+v, want the carried review", fixOf(got))
			}
		})
	}
}

// The resolver gets one try per head; what it cannot resolve goes to the
// implementer, and a resolution of an older head does not count.
func TestDeriveRebaseEscalation(t *testing.T) {
	conflicting := func(ledger ...issue.Attempt) observed {
		return observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h2", true), Ledger: issue.Ledger{Attempts: ledger}}, conflict: true}
	}
	resolver := func(outcome, from string) issue.Attempt {
		return endedRow(config.RoleResolver, outcome, withFrom(from))
	}
	tests := []struct {
		name          string
		o             observed
		wantEscalated bool
	}{
		{"first conflict goes to the resolver", conflicting(implemented("h2", 1)), false},
		{"a conflict the resolver called judgment goes to the implementer", conflicting(resolver(issue.OutcomeNotMechanical, "h2")), true},
		{"a resolution failing the checks goes to the implementer", conflicting(resolver(issue.OutcomeChecksFailed, "h2")), true},
		{"a resolver that gave up on another head tries this one", conflicting(resolver(issue.OutcomeNotMechanical, "h1")), false},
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
	fixer := endedRow(config.RoleFixer, issue.OutcomeChecksFailed, withFrom("h2"), withStarted(time.Now()))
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
		delivery   issue.Attempt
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
			o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR(tc.head, true), CI: issue.CIFailure, CIFailed: jobs}, behind: true, conflict: tc.conflict}
			o.Ledger.Attempts = []issue.Attempt{implemented("h1", 1)}
			if tc.delivery.Role != "" {
				o.Ledger.Attempts = append(o.Ledger.Attempts, tc.delivery, fixer)
			}
			if tc.design {
				o.Author = config.RoleDesigner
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

// A head a mechanical rebase made from a reviewed head is rechecked cheaply;
// anything else, or a head the rechecker would not vouch for, is reviewed.
func TestDeriveRecheck(t *testing.T) {
	wrote := implemented("h1", 1)
	resolved := doneRow(config.RoleResolver, withFrom("h1"), withHead("h2"))
	fixed := doneRow(config.RoleFixer, withFrom("h2"), withHead("h3"))
	recheck := func(outcome, head string) issue.Attempt {
		return reviewRow(config.RoleRechecker, outcome, head)
	}
	at := func(head string, ledger ...issue.Attempt) observed {
		return observed{
			Snapshot: issue.Snapshot{
				Issue:  openIssue(),
				PR:     openPR(head, false),
				CI:     issue.CISuccess,
				Review: &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove},
				Ledger: issue.Ledger{Attempts: ledger},
			},
		}
	}
	design := at("h2", wrote, resolved)
	design.Author = config.RoleDesigner
	tests := []struct {
		name string
		o    observed
		want actionKind
	}{
		{"a resolved rebase of the reviewed head is rechecked", at("h2", wrote, resolved), actRecheck},
		{"a resolved rebase of a design is rechecked", design, actRecheck},
		{"a fix on top of a resolved rebase is rechecked", at("h3", wrote, resolved, fixed), actRecheck},
		{"a head the rechecker found stale is reviewed", at("h2", wrote, resolved, recheck(issue.OutcomeStale, "h2")), actReview},
		{"a head whose recheck failed to run is reviewed", at("h2", wrote, resolved, failedRow(config.RoleRechecker, "", withHead("h2"))), actReview},
		{"a stale verdict on another head does not count", at("h3", wrote, resolved, recheck(issue.OutcomeStale, "h2"), fixed), actRecheck},
		// The implementer's head is a new change, whatever it was based on.
		{"an implementer's head is reviewed", at("h2", wrote, implemented("h2", 1)), actReview},
		// A failed resolution pushed nothing and names no head.
		{"a head no rebase produced is reviewed", at("h2", wrote, endedRow(config.RoleResolver, issue.OutcomeNotMechanical, withFrom("h1"))), actReview},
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
	raw := reviewResultJSON(issue.OutcomeChanges, blockingAt("a.go", 9, issue.GroundRule, 1))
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
	approval := issue.Review{
		Head: head, Verdict: issue.OutcomeApprove, Profile: "two/c/low",
		Summary: "Carried approval with a capped follow-up.", Findings: []issue.Finding{prior},
		Carried: &issue.CarriedReview{From: "earlier", Origin: "earlier"},
	}
	block := blockingAt("a.go", 9, issue.GroundRule, 1)
	block.Disposition = reviewpolicy.Block
	rejection := issue.Review{
		Head: head, Verdict: issue.OutcomeChanges, Profile: "two/c/low",
		Summary: "Erroneous promotion.", Findings: []issue.Finding{block},
	}
	f.seedReview(approval)
	f.seedReview(rejection)
	history := f.postedReviews()

	rejected := issue.Attempt{Role: config.RoleReviewer, Head: head, Outcome: issue.OutcomeChanges}
	var exhausted []issue.Attempt
	for range testLimits.ReviewRounds {
		exhausted = append(exhausted, impl(issue.OutcomeDone, head, 1), rejected)
	}
	if count, _ := (issue.Ledger{Attempts: exhausted}).Rejections(time.Time{}, config.RoleImplementer); count != testLimits.ReviewRounds {
		t.Fatalf("fixture has %d rejections, want exhausted review rounds", count)
	}
	diagnosis := issue.Attempt{
		Role: config.RoleDiagnoser, Outcome: issue.OutcomeDone,
		Triage: &issue.Triage{Action: issue.TriageExisting, Reason: "The cap rule promotes a follow-up.", BlockedBy: []int{41}},
	}
	grant := issue.Attempt{Role: issue.RoleKindling, Outcome: issue.OutcomeDeferred, Blockers: []int{41}}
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
	failed := issue.Attempt{Role: config.RoleReviewer, Head: head, Outcome: issue.OutcomeFailed}
	for _, tc := range []struct {
		name     string
		attempts []issue.Attempt
	}{
		{"timeout", []issue.Attempt{{Role: config.RoleReviewer, Head: head, Outcome: issue.OutcomeTimeout}}},
		{"abandoned", []issue.Attempt{{Role: config.RoleReviewer, Head: head, Outcome: issue.OutcomeAbandoned}}},
		{"low-risk handoff", []issue.Attempt{{Role: config.RoleRiskyReviewer, Head: head, Outcome: issue.OutcomeLowRisk}}},
		{"checker failure", []issue.Attempt{
			{Role: config.RoleReviewer, Head: head, Outcome: issue.OutcomeFailed, Detail: issue.CheckerFailedDetail},
			{Role: config.RoleChecker, Head: head, Outcome: issue.OutcomeFailed},
		}},
	} {
		f.record(append(slices.Clone(deferred), tc.attempts...)...)
		if next := f.next(); next.kind != actReview {
			t.Errorf("after %s = %s (%s), want to retry the recovery review", tc.name, next.kind, next.reason)
		}
	}
	f.record(append(slices.Clone(deferred), failed, failed)...)
	if next := f.next(); next.kind != actEscalate || next.statement.Cause != issue.CauseHarness {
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
	if o.Review == nil || o.Review.Summary != approval.Summary || !reflect.DeepEqual(o.Reviews, history) {
		t.Fatalf("review = %+v, history = %+v, want the approval in force with history intact", o.Review, o.Reviews)
	}
	for _, tc := range []struct {
		name     string
		conflict bool
		ci       issue.CIState
		behind   bool
	}{
		{"conflicting head", true, issue.CISuccess, true},
		{"failed CI behind main", false, issue.CIFailure, true},
		{"failed CI up to date", false, issue.CIFailure, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recovery := o
			recovery.conflict, recovery.CI, recovery.behind = tc.conflict, tc.ci, tc.behind
			if tc.ci == issue.CIFailure {
				recovery.CIFailed = []github.Job{{Name: "Checks", Conclusion: "failure"}}
			}
			if next := derive(recovery, testLimits); next.kind != actReview {
				t.Errorf("derive = %s (%s), want a recovery review", next.kind, next.reason)
			}
			if recovery.Review == nil || recovery.Review.Summary != approval.Summary {
				t.Errorf("review = %+v, want the earlier approval", recovery.Review)
			}
		})
	}
	o.CI = issue.CIPending
	if next := derive(o, testLimits); next.kind != actWait {
		t.Errorf("with CI pending = %s (%s), want to wait", next.kind, next.reason)
	}

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if last := f.document().Ledger.Last(); last == nil || last.Outcome != issue.OutcomeFailed {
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
		reviews[2].Verdict != issue.OutcomeApprove || len(reviews[2].Findings) != 1 ||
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
	raw := reviewResultJSON(issue.OutcomeChanges, blockingAt("a.go", 9, issue.GroundRule, 1))
	h := &scriptedReviewer{results: []string{raw, confirmReview(raw)}}
	f, earlier := reviewFixture(t, h, false, "")
	lines := f.repo.Run(f.repo.Origin, "show", earlier+":a.go") + "\n"
	head := f.repo.Commit(branchName(7), map[string]string{"a.go": strings.Replace(lines, "\nline 5\n", "\nline five\n", 1)}, "resolved rebase")
	f.edit(func(st *ghState) { st.PR.Head.SHA = head })
	prior := followUpAt("a.go", 9, tableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	approval := issue.Review{
		Head: earlier, Verdict: issue.OutcomeApprove, Profile: "two/c/low",
		Summary: "Earlier capped follow-up.", Findings: []issue.Finding{prior},
	}
	block := blockingAt("a.go", 9, issue.GroundRule, 1)
	block.Disposition = reviewpolicy.Block
	f.seedReview(approval)
	f.seedReview(issue.Review{Head: head, Verdict: issue.OutcomeChanges, Profile: "two/c/low", Findings: []issue.Finding{block}})
	history := f.postedReviews()

	deferred := []issue.Attempt{
		impl(issue.OutcomeDone, earlier, 1),
		{Role: config.RoleResolver, Outcome: issue.OutcomeDone, From: earlier, Head: head},
		{Role: config.RoleRechecker, Outcome: issue.OutcomeStale, Head: head},
		{Role: config.RoleReviewer, Outcome: issue.OutcomeChanges, Head: head},
		{Role: config.RoleDiagnoser, Outcome: issue.OutcomeDone, Triage: &issue.Triage{Action: issue.TriageExisting, BlockedBy: []int{41}}},
		{Role: issue.RoleKindling, Outcome: issue.OutcomeDeferred, Blockers: []int{41}},
	}
	f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
	for _, outcome := range []string{issue.OutcomeHolds, issue.OutcomeStale, issue.OutcomeFailed, issue.OutcomeTimeout, issue.OutcomeAbandoned} {
		f.record(append(slices.Clone(deferred), issue.Attempt{Role: config.RoleRechecker, Head: head, Outcome: outcome})...)
		o, err := f.s.observe(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if next := derive(o, testLimits); next.kind != actReview {
			t.Errorf("after recheck %s = %s (%s), want a full recovery review", outcome, next.kind, next.reason)
		}
		if !o.Rereview || o.Review == nil || o.Review.Head != earlier || o.Review.Verdict != issue.OutcomeApprove || o.Review.Summary != approval.Summary {
			t.Errorf("after recheck %s: review = %+v, rereview = %t, want recovery with the earlier approval", outcome, o.Review, o.Rereview)
		}
	}
	f.record(append(slices.Clone(deferred), issue.Attempt{Role: config.RoleRechecker, Head: earlier, Outcome: issue.OutcomeHolds})...)
	if next := f.next(); next.kind != actReview {
		t.Fatalf("after recheck on the ancestor head = %s (%s), want a full recovery review", next.kind, next.reason)
	}
	for _, attempt := range []issue.Attempt{
		{Role: config.RoleRechecker, Head: "unrelated", Outcome: issue.OutcomeHolds},
		{Role: config.RoleRechecker, Head: head, PlanStarted: time.Unix(1, 0), Outcome: issue.OutcomeHolds},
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
		reviews[2].Verdict != issue.OutcomeApprove || len(reviews[2].Findings) != 1 ||
		!reviews[2].Findings[0].Capped || reviews[2].Findings[0].Draft == nil {
		t.Fatalf("after recovery = %+v, want the history and corrected approval", reviews)
	}
}

func TestDeriveTriage(t *testing.T) {
	limits := testLimits
	limits.Triages = 2
	blocked := stoppedRow(config.RoleImplementer, issue.Need{Kind: issue.NeedPrerequisite, Summary: "no module", What: "no module"})
	held := kindlingRow(issue.OutcomeEscalated)
	released := kindlingRow(issue.OutcomeReleased)
	triaged := triageRow(issue.Triage{Action: issue.TriageTask})
	forMe := triageRow(issue.Triage{Action: issue.TriageMaintainer, Reason: "buy it"})
	broke := failedRow(config.RoleTriager, "signed out")
	stopped := operatorStoppedRow(config.RoleTriager)
	deferred := kindlingRow(issue.OutcomeDeferred)
	failed := failedRow(config.RoleImplementer, "")
	refused := failedRow(config.RoleScout, "")
	refused.Refused = true
	ledger := func(a ...issue.Attempt) issue.Ledger { return issue.Ledger{Attempts: a} }

	for _, tt := range []struct {
		name  string
		o     observed
		want  actionKind
		cause string
	}{
		{"a prerequisite is triaged", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(blocked)}}, actTriage, ""},
		{"operator stops preserve the prerequisite and both triage attempts", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(blocked, stopped, stopped)}}, actTriage, ""},
		{"a decision is carried out", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(blocked, triaged)}}, actUnblock, ""},
		{"a decision for the maintainer is handed over", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(blocked, forMe)}}, actEscalate, issue.CauseTriage},
		{"a triage that did not run is asked again", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(blocked, broke)}}, actTriage, ""},
		{"a triage that keeps failing to run is handed over", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(blocked, broke, broke)}}, actEscalate, issue.CauseHarness},
		{"waits on the blocker, with a PR too", observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR("h1", true), Ledger: ledger(blocked, triaged, deferred)}, blockedBy: []int{9}}, actWait, ""},
		{"retries once the blocker closes", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: ledger(blocked, triaged, deferred)}}, actImplement, ""},
		{"triage runs out", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(triaged, deferred, triaged, deferred, blocked)}}, actTriage, ""},
		{"a release grants triage afresh", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(triaged, deferred, triaged, held, released, blocked)}}, actTriage, ""},
		{"an issue kindling filed gets triage", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Spawned: true, Ledger: ledger(blocked)}}, actTriage, ""},
		{"a broken harness is not triaged", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(failed, failed)}}, actEscalate, issue.CauseHarness},
		{"a refused result is not blamed on the harness", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(refused, refused)}}, actEscalate, issue.CauseRefused},
		{"a hold is released only once the label is gone", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger(blocked, held)}}, actRelease, ""},
		{"a release grants attempts afresh", observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce, Ledger: ledger(failed, failed, held, released)}}, actImplement, ""},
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
	approve := &issue.Review{Head: "h1", Verdict: issue.OutcomeApprove}
	triaged := triageRow(issue.Triage{Action: issue.TriageRetry})
	stuck := kindlingRow(issue.OutcomeStuck, withDetail("the implementer asks: A?"))
	held := kindlingRow(issue.OutcomeEscalated)
	for name, o := range map[string]observed{
		"mergeable":       {PR: openPR("h1", false), CI: issue.CISuccess, Review: approve},
		"behind":          {PR: openPR("h1", false), CI: issue.CISuccess, Review: approve, behind: true},
		"conflicting":     {PR: openPR("h1", false), conflict: true},
		"own":             {PR: openPR("h1", false), CI: issue.CISuccess, Review: approve, own: []string{"kindling/x"}},
		"asked":           {PR: openPR("h1", false), asked: true},
		"triaged":         {Ledger: issue.Ledger{Attempts: []issue.Attempt{triaged}}},
		"old stuck entry": {Ledger: issue.Ledger{Attempts: []issue.Attempt{stuck}}},
		"finished push":   {BranchHead: "h1", Ledger: issue.Ledger{Attempts: []issue.Attempt{implemented("h1", 1)}}},
	} {
		o.Issue = openIssue(labelActionNeeded)
		if got := derive(o, testLimits); got.kind != actRecordHold {
			t.Errorf("%s, unrecorded: %v", name, got.kind)
		}
		recorded := o
		recorded.Ledger = issue.Ledger{Attempts: append(append([]issue.Attempt{}, o.Ledger.Attempts...), held)}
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
	drafts := &issue.AttemptDrafts{Drafts: []issue.Draft{{Key: "a"}, {Key: "b"}}}
	design := func(labels ...string) observed {
		return observed{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: openIssue(labels...), PR: merged, Drafts: drafts}}
	}

	if got := derive(design(), testLimits); got.kind != actFileDrafts {
		t.Errorf("merged design with drafts: %v (%s), want file-drafts", got.kind, got.reason)
	}

	held := design(labelActionNeeded)
	if got := derive(held, testLimits); got.kind != actRecordHold {
		t.Errorf("merged design with the label, unrecorded: %v, want record-hold", got.kind)
	}
	held.Ledger = issue.Ledger{Attempts: []issue.Attempt{kindlingRow(issue.OutcomeEscalated)}}
	if got := derive(held, testLimits); got.kind != actNone {
		t.Errorf("merged design with the label, recorded: %v, want none", got.kind)
	}

	missing := design()
	missing.Drafts = nil
	got := derive(missing, testLimits)
	if got.kind != actEscalate || got.statement.Cause != issue.CauseDrafts {
		t.Errorf("merged design without drafts: %v %+v, want an escalation for the drafts", got.kind, got.statement)
	}

	// An implementer's merged pull request needs no comment of drafts: it may
	// have had no follow-ups.
	ordinary := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: merged}}
	if got := derive(ordinary, testLimits); got.kind != actFileDrafts {
		t.Errorf("merged implementer PR: %v, want file-drafts", got.kind)
	}
	ordinary.Issue = openIssue(labelActionNeeded)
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
		{issue.NeedMaintainer, "", 1, actEscalate},
		{issue.NeedPrerequisite, "", 1, actTriage},
		{issue.NeedDesign, "", 1, actTriage},
		{issue.NeedHandover, "split", 1, actTriage},
		{issue.NeedHandover, "design", 1, actTriage},
		{issue.NeedHandover, "retry", 1, actImplement},
		{issue.NeedHandover, "retry", limits.Attempts, actTriage},
	} {
		t.Run(tc.kind+"/"+tc.suggest+fmt.Sprint(tc.attempts), func(t *testing.T) {
			n := issue.Need{
				Kind: tc.kind, Suggest: tc.suggest, Summary: "Request access",
				What: "The data needs access", Why: "The author has read-only access",
				Do: "Grant read access", Category: "access",
			}
			o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), Plan: inForce}}
			for range tc.attempts {
				a := attemptRow(config.RoleImplementer)
				a.Stop(n)
				o.Ledger.Attempts = append(o.Ledger.Attempts, a)
			}
			got := derive(o, limits)
			if got.kind != tc.want {
				t.Fatalf("action = %+v, want %v", got, tc.want)
			}
			if tc.kind == issue.NeedMaintainer {
				want := issue.Statement{Summary: n.Summary, Blocks: n.What, Why: n.Why, Do: n.Do, Category: n.Category, Cause: issue.CauseNeed}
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
	timeout := issue.Attempt{
		Role: config.RoleImplementer, Profile: profiles[0], Outcome: issue.OutcomeTimeout, Session: "old",
		Need: &issue.Need{Kind: issue.NeedHandover, Suggest: "retry"},
	}
	retry := stoppedRow(timeout.Role, *timeout.Need, withProfile(timeout.Profile))
	retry.Session = timeout.Session
	failed := timeout
	failed.Outcome = issue.OutcomeChecksFailed
	for _, tc := range []struct {
		name     string
		attempts []issue.Attempt
		want     string
	}{
		{"one timeout", []issue.Attempt{timeout}, profiles[0]},
		{"two timeouts", []issue.Attempt{timeout, timeout}, profiles[1]},
		{"handover", []issue.Attempt{retry}, profiles[1]},
		{"checks failed", []issue.Attempt{failed}, profiles[1]},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := issue.Ledger{Attempts: tc.attempts}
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

// Reject filing through the generic delivery close, losing the author on a
// rebase, grooming a released report, and closing an inconclusive spike.
func TestMergedSpikeObservation(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		releaseCause string
		want         actionKind
	}{
		{"rebased", "answered", "", actGroom},
		{"released", "answered", issue.CauseSpike, actImplement},
		{"released legacy filing hold", "answered", issue.CauseDrafts, actImplement},
		{"inconclusive", "inconclusive", "", actEscalate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t, "kind/spike")
			pr := openPR("rebased-head", true)
			pr.State, pr.Merged = "closed", true
			pr.Head.Ref = branchName(7)
			f.edit(func(st *ghState) { st.PR = pr })
			attempts := []issue.Attempt{
				doneRow(config.RoleInvestigator, withHead("author-head"), func(a *issue.Attempt) { a.Answer = tc.answer }),
				rebasedRow("author-head", "rebased-head"),
			}
			if tc.releaseCause != "" {
				hold := kindlingRow(issue.OutcomeEscalated, withHead(pr.Head.SHA))
				hold.Statement = &issue.Statement{Cause: tc.releaseCause}
				attempts = append(attempts, hold, kindlingRow(issue.OutcomeReleased))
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
			if got.kind != tc.want || tc.want == actEscalate && (got.statement == nil || got.statement.Cause != issue.CauseSpike) {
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
	scout.Trigger = issue.ScoutAdded
	more := reviewRow(config.RoleArchitecture, issue.OutcomeMore, head, withStarted(planStarted.Add(time.Minute)), withDetail("search for callers"))
	restructure := issue.Attempt{
		Role: config.RoleArchitecture, Head: head, Outcome: issue.OutcomeRestructure,
		Instances: []issue.Instance{duplicateInstance()},
	}
	storedReview := issue.Review{Head: head, Verdict: issue.OutcomeApprove, Findings: []issue.Finding{{Severity: "structure", Body: "a second name resolver"}}}
	for _, tt := range []struct {
		name    string
		edit    func(*observed)
		want    actionKind
		trigger string
	}{
		{"empty report", func(o *observed) { o.Scout = &scout }, actReview, ""},
		{"no code added since scout", func(o *observed) {
			o.Scout = &scout
			o.PR.Head.SHA = "fix"
		}, actReview, ""},
		{"rerun for more", func(o *observed) {
			o.Scout, o.arch = &scout, &more
			o.Ledger.Attempts = []issue.Attempt{scout, more}
		}, actScout, issue.ScoutMore},
		{"stored structure finding keeps approval", func(o *observed) {
			o.Scout = &scout
			o.ScoutReport = &issue.ScoutReport{Head: head, Started: scout.Started}
			o.Review = &storedReview
		}, actMerge, ""},
		{"no third scout for more", func(o *observed) {
			wider := scout
			wider.Trigger, wider.Started = issue.ScoutMore, more.Started.Add(time.Minute)
			again := more
			again.Started = wider.Started.Add(time.Minute)
			o.Scout, o.arch = &wider, &again
			o.Ledger.Attempts = []issue.Attempt{scout, more, wider, again}
		}, actReview, ""},
		{"legacy consolidation proceeds to correctness review", func(o *observed) {
			o.arch = &restructure
			o.Ledger.Attempts = []issue.Attempt{restructure}
		}, actReview, ""},
		{"leave with no marks proceeds to correctness review", func(o *observed) {
			in := duplicateInstance()
			in.Decision = decisionLeave
			o.arch = &issue.Attempt{Role: config.RoleArchitecture, Head: head, Outcome: issue.OutcomeStructured, Instances: []issue.Instance{in}}
		}, actReview, ""},
		{"two restructuring decisions proceed to correctness review", func(o *observed) {
			o.arch = &restructure
			o.Ledger.Attempts = []issue.Attempt{restructure, restructure}
		}, actReview, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR(head, true), CI: issue.CISuccess}}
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
	if got := (&scoutJob{cfg: s.config}).profile(issue.Snapshot{Ledger: issue.Ledger{Attempts: []issue.Attempt{scout, more}}}); got != "two/b/low" {
		t.Errorf("profile after more = %q, want second profile", got)
	}
	// Counting stored structure findings as misses would select the second profile.
	if got := (&scoutJob{cfg: s.config}).profile(issue.Snapshot{Ledger: issue.Ledger{Attempts: []issue.Attempt{scout}}, Reviews: []issue.Review{storedReview}}); got != "one/a/low" {
		t.Errorf("profile with a stored structure finding = %q, want first profile", got)
	}
}

// Reject exempting harness failures as well as refused results.
func TestArchitecturalHarnessFailureStillEscalates(t *testing.T) {
	for _, role := range []string{config.RoleScout, config.RoleArchitecture} {
		t.Run(role, func(t *testing.T) {
			const head = "h1"
			o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: openPR(head, true), CI: issue.CISuccess}, addedSince: 1}
			failed := failedRow(role, "harness could not start", withHead(head))
			o.Ledger.Attempts = []issue.Attempt{failed, failed}
			act := derive(o, withTriage)
			if act.kind != actEscalate || act.statement == nil || act.statement.Cause != issue.CauseHarness {
				t.Fatalf("next action = %+v, want harness escalation", act)
			}
		})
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
		o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), Spawned: true, Generation: tt.generation}}
		for range tt.triages {
			o.Ledger.Attempts = append(o.Ledger.Attempts, doneRow(config.RoleTriager))
		}
		if got := triageable(o.Snapshot, limits); got != tt.want {
			t.Errorf("%s: triageable = %v, want %v", tt.name, got, tt.want)
		}
	}
}
