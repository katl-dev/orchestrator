package decide

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Reject an action constant without a name, or two sharing a name.
func TestActionKindNames(t *testing.T) {
	seen := map[string]bool{}
	for kind := ActNone; kind < ActCount; kind++ {
		name := kind.String()
		if name == "" || seen[name] {
			t.Errorf("action kind %d has empty or duplicate name %q", kind, name)
		}
		seen[name] = true
	}
}

// Reject keeping a legacy record pending solely because the PR has a title.
func TestPendingKeptUpdateWithLegacyRecord(t *testing.T) {
	pr := githubtest.OpenPR("h1", true)
	summary := "Applied the plan"
	pr.Title = "Existing title"
	pr.Body = issue.DeliveryPRBody(7, summary)
	o := Facts{
		Snapshot: issue.Snapshot{
			Issue:  decidetest.OpenIssue(),
			PR:     pr,
			Plan:   decidetest.InForce,
			Replan: &ledger.Attempt{TriageTarget: &ledger.TriageTarget{PR: pr.Number}},
			Ledger: ledger.Ledger{Attempts: []ledger.Attempt{{
				Role:          config.RoleImplementer,
				Outcome:       ledger.OutcomeDone,
				Head:          pr.Head.SHA,
				PlanStarted:   decidetest.InForce.Started,
				KeptPRSummary: &summary,
			}}},
		},
	}
	if got := o.PendingKeptUpdate(); got != nil {
		t.Errorf("legacy record with a matching body is pending: %+v", got)
	}
}

// rejected is a green PR head whose review is the ledger's latest review of
// a head.
func rejected(plan *issue.Plan, history ...ledger.Attempt) Facts {
	var verdict string
	for _, a := range history {
		if a.Role == config.RoleReviewer && !a.Plan {
			verdict = a.Outcome
		}
	}
	return Facts{
		Snapshot: issue.Snapshot{
			Issue:  decidetest.OpenIssue(),
			PR:     githubtest.OpenPR("h1", true),
			CI:     issue.CISuccess,
			Review: &issue.Review{Head: "h1", Verdict: verdict},
			Ledger: ledger.Ledger{Attempts: history},
			Plan:   plan,
		},
	}
}

// The queue takes a green head even when it is behind, but a conflict still
// needs a rebase and a change to kindling queues only once the maintainer approves it.
func TestMergeQueueDecision(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*Facts)
		want ActionKind
	}{
		{"behind", func(o *Facts) { o.Behind = true }, ActQueue},
		{"conflicting", func(o *Facts) { o.Conflict = true }, ActRebase},
		{"own paths", func(o *Facts) { o.Own = []string{"kindling/README.md"} }, ActAskMerge},
		{"maintainer already asked", func(o *Facts) { o.Own, o.Ready = []string{"kindling/README.md"}, true }, ActWait},
		{"queued with a change request", func(o *Facts) { o.MergeQueue.Queued, o.Asked = true, true }, ActWait},
		// Below the ceiling, queue membership does not take precedence over head CI repair.
		{
			"queued with failed CI",
			func(o *Facts) {
				o.MergeQueue.Queued, o.CI = true, issue.CIFailure
			},
			ActImplement,
		},
		{
			"queued and behind with failed CI",
			func(o *Facts) {
				o.MergeQueue.Queued, o.Behind, o.CI = true, true, issue.CIFailure
			},
			ActRebase,
		},
		{
			"maintainer approved",
			func(o *Facts) {
				o.Own, o.Ready, o.MaintainerApproved = []string{"kindling/README.md"}, true, true
			},
			ActQueue,
		},
		{
			"maintainer approved, queue off",
			func(o *Facts) {
				o.Own, o.Ready, o.MaintainerApproved = []string{"kindling/README.md"}, true, true
				o.MergeQueue = github.MergeQueueState{}
			},
			ActMerge,
		},
		// The maintainer's approval does not stand in for the reviewer's.
		{
			"maintainer approved, not reviewed",
			func(o *Facts) {
				o.Own, o.Ready, o.MaintainerApproved, o.Review = []string{"kindling/README.md"}, true, true, nil
			},
			ActReview,
		},
		{"maintainer asked for changes", func(o *Facts) { o.Own, o.Ready, o.Asked = []string{"kindling/README.md"}, true, true }, ActImplement},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				},
				MergeQueue: github.MergeQueueState{On: true},
			}
			tt.edit(&o)
			// merge.queue agrees with the branch rules.
			decide := derive
			if o.MergeQueue.On {
				decide = deriveQueued
			}
			if act := decide(o, decidetest.Limits); act.Kind != tt.want {
				t.Errorf("action = %s (%s), want %s", act.Kind, act.Reason, tt.want)
			}
		})
	}
}

// Reject buying an author turn on a behind head or rebasing again for the
// same failing job after the first rebase changed the run and job IDs.
func TestMergeGroupFailureDecision(t *testing.T) {
	jobs := []github.Job{{ID: 10, Name: "Integration", Conclusion: "failure"}}
	previous := decidetest.RebasedRow("old", "h1", func(a *ledger.Attempt) {
		a.GroupFailed = []github.Job{{ID: 9, Name: "Integration", Conclusion: "failure"}}
	})
	afterRebase := func(o *Facts) {
		o.Ledger.Attempts = []ledger.Attempt{
			decidetest.Implemented("old", 1),
			previous,
			decidetest.KindlingRow(ledger.OutcomeReleased),
		}
	}
	for _, tt := range []struct {
		name string
		edit func(*Facts)
		want ActionKind
	}{
		{name: "implementer rebases", want: ActRebase},
		{name: "design goes to fixer", edit: func(o *Facts) { o.Author = config.RoleDesigner }, want: ActFix},
		{name: "up to date", edit: func(o *Facts) { o.Behind = false }, want: ActImplement},
		{
			name: "retry handover",
			edit: func(o *Facts) {
				o.Ledger.Attempts = []ledger.Attempt{
					decidetest.Implemented("h1", 1),
					decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedHandover, Suggest: "retry"}, decidetest.WithHead("h1")),
				}
			},
			want: ActRebase,
		},
		{name: "same job in another group", edit: afterRebase, want: ActImplement},
		{
			name: "same job on head CI",
			edit: func(o *Facts) {
				afterRebase(o)
				o.CI, o.CIFailed = issue.CIFailure, jobs
				o.RealGroupFailures, o.GroupFailed = nil, nil
			},
			want: ActImplement,
		},
		{
			name: "different job",
			edit: func(o *Facts) {
				afterRebase(o)
				o.GroupFailed = []github.Job{{ID: 11, Name: "Unit tests", Conclusion: "failure"}}
				o.RealGroupFailures = o.GroupFailed
			},
			want: ActRebase,
		},
		{
			name: "author delivery after rebase",
			edit: func(o *Facts) {
				afterRebase(o)
				o.PR.Head.SHA, o.Review.Head = "h2", "h2"
				o.Ledger.Attempts = append(o.Ledger.Attempts, decidetest.Implemented("h2", 1))
			},
			want: ActRebase,
		},
		{
			name: "failed push",
			edit: func(o *Facts) {
				failed := previous
				failed.Outcome = ledger.OutcomePushFailed
				o.Ledger.Attempts = []ledger.Attempt{failed}
			},
			want: ActRebase,
		},
		{
			name: "suspended author",
			edit: func(o *Facts) {
				o.Suspended = &issue.SuspendedJob{Kind: ActImplement.String(), Expected: "h1"}
			},
			want: ActImplement,
		},
		{
			name: "own interruption",
			edit: func(o *Facts) {
				o.RealGroupFailures, o.GroupOwnCause = nil, true
			},
			want: ActImplement,
		},
		{
			name: "allowance spent",
			edit: func(o *Facts) {
				o.Plan = decidetest.InForce
				o.Ledger.Attempts = []ledger.Attempt{
					decidetest.Implemented("older", 1),
					decidetest.Implemented("old", 1),
					decidetest.Implemented("h1", 1),
				}
			},
			want: ActTriage,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := Facts{
				Snapshot: issue.Snapshot{
					Issue:             decidetest.OpenIssue(),
					PR:                githubtest.OpenPR("h1", false),
					CI:                issue.CISuccess,
					Review:            &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
					RealGroupFailures: jobs,
				},
				Behind:      true,
				MergeQueue:  github.MergeQueueState{On: true},
				GroupFailed: jobs,
			}
			if tt.edit != nil {
				tt.edit(&o)
			}
			act := deriveQueued(o, decidetest.TriageLimits)
			if act.Kind != tt.want {
				t.Fatalf("action = %s (%s), want %s", act.Kind, act.Reason, tt.want)
			}
			if act.Kind == ActImplement || act.Kind == ActFix {
				fix := decidetest.FixOf(act.Job)
				group := o.CI != issue.CIFailure
				if fix == nil || fix.Head != o.PR.Head.SHA || fix.Group != group ||
					fix.Review != nil || !slices.Equal(fix.CI, jobs) {
					t.Errorf("fix = %+v, want the failed jobs on %s", fix, o.PR.Head.SHA)
				}
			}
		})
	}
}

func TestDerive(t *testing.T) {
	stuck := decidetest.KindlingRow(ledger.OutcomeStuck)
	unresolvedAtLimit := ledger.Ledger{Attempts: []ledger.Attempt{
		decidetest.Implemented("h0", 1),
		decidetest.Implemented("h0b", 1),
		decidetest.Implemented("h1", 1),
		decidetest.EndedRow(config.RoleResolver, ledger.OutcomeNotMechanical, decidetest.WithFrom("h1")),
	}}
	rejection := &issue.Review{
		Head:    "h1",
		Verdict: ledger.OutcomeChanges,
		Findings: []issue.Finding{
			{Severity: issue.SeverityBlocking, Body: "Handle the empty input."},
		},
	}
	tests := []struct {
		name          string
		o             Facts
		want          ActionKind
		reason        string // a substring the reason must hold, when set
		wantReviewFix bool
	}{
		{
			name: "new issue is implemented",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}},
			want: ActPlan,
		},
		{
			name: "closed issue needs nothing",
			o:    Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 7, State: "closed"}}},
			want: ActNone,
		},
		{
			name: "merged PR is filed even when its review is stale",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: &github.PR{Number: 70, State: "closed", Merged: true}}},
			want: ActFileDrafts,
		},
		{
			name: "kindling/action-needed holds the issue whatever else is true",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(issue.LabelActionNeeded),
					PR:     githubtest.OpenPR("h1", true),
					CI:     issue.CIFailure,
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.KindlingRow(ledger.OutcomeEscalated)}},
				},
			},
			want: ActNone,
		},
		{
			// A crash between the push and opening the PR must not cost a new
			// attempt.
			name: "pushed head without a PR opens the PR",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), BranchHead: "h1", Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Implemented("h1", 1)}}}},
			want: ActOpenPR,
		},
		{
			// Someone else moved the branch: the ledger's attempt is not what
			// the branch holds.
			name: "branch at a head no attempt pushed is implemented again",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, BranchHead: "h2", Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Implemented("h1", 1)}}}},
			want: ActImplement,
		},
		{
			name: "pending CI waits",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", true), CI: issue.CIPending}},
			want: ActWait,
		},
		{
			name: "green head without a review is reviewed",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", true), CI: issue.CISuccess}},
			want: ActReview,
		},
		{
			// An approval of an earlier head says nothing about this one.
			name: "approval of an older head is not an approval",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h2", true),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				},
			},
			want: ActReview,
		},
		{
			name: "approved, green and up to date is merged, draft or not",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", true),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				},
			},
			want: ActMerge,
		},
		{
			// Right after a push Actions has registered no runs, and a carried
			// over approval must not merge the untested head.
			name: "approved with no CI runs yet waits",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CINone,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				},
			},
			want: ActWait,
		},
		{
			name: "approved and green but behind is rebased, not merged",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				},
				Behind: true,
			},
			want: ActRebase,
		},
		{
			// A behind PR still gets its review and CI fixed first; rebasing
			// only matters once it is otherwise ready to merge.
			name: "behind with changes requested is fixed first",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeChanges},
				},
				Behind: true,
			},
			want: ActImplement,
		},
		{
			name: "CI failure outranks an approval",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CIFailure,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				},
			},
			want: ActImplement,
		},
		{
			name: "CI failure on a head that is behind goes to rebase",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CIFailure,
					Plan:   decidetest.InForce,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				},
				Behind: true,
			},
			want: ActRebase,
		},
		{
			name: "changes requested on the head are fixed",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", true),
					CI:     issue.CISuccess,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeChanges},
				},
			},
			want: ActImplement,
		},
		{
			name:   "attempt limit makes the issue stuck",
			o:      Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Impl(ledger.OutcomeChecksFailed, "", 1), decidetest.Impl(ledger.OutcomeNoProgress, "", 1), decidetest.Impl(ledger.OutcomeChecksFailed, "", 1)}}}},
			want:   ActTriage,
			reason: "3 implementer attempts",
		},
		{
			// An old ledger's hold still ends an allowance.
			name: "attempts before an old stuck entry do not count",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue: decidetest.OpenIssue(),
					Plan:  decidetest.InForce,
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
						decidetest.Impl(ledger.OutcomeChecksFailed, "", 1),
						decidetest.Impl(ledger.OutcomeChecksFailed, "", 1),
						decidetest.Impl(ledger.OutcomeChecksFailed, "", 1),
						stuck,
					}},
				},
			},
			want: ActImplement,
		},
		{
			name: "an old stuck entry without a label is worked again",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{stuck}}}},
			want: ActPlan,
		},
		{
			// Spend is monitored, not enforced.
			name: "spend alone never makes an issue stuck",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Impl(ledger.OutcomeChecksFailed, "", 500)}}}},
			want: ActImplement,
		},
		{
			name:   "a prerequisite goes to final triage when ordinary triage is disabled",
			o:      Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "A or B?", What: "A or B?"})}}}},
			want:   ActTriage,
			reason: "A or B?",
		},
		{
			name:   "an open blocker holds new work",
			o:      Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}, BlockedBy: []int{1, 15}},
			want:   ActWait,
			reason: "#1, #15",
		},
		{
			// Blockers gate starting work, not finishing it.
			name: "a blocker does not hold a PR that exists",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", true), CI: issue.CISuccess}, BlockedBy: []int{1}},
			want: ActReview,
		},
		{
			name: "a conflict outranks CI and an approval",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CIFailure,
					Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				},
				Conflict: true,
			},
			want: ActRebase,
		},
		{
			// The author answers on the reviewed head before a resolver can
			// rewrite it, even when the pull request conflicts.
			name: "a conflict on a rejected head goes to the author with the review",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CISuccess,
					Review: rejection,
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Implemented("h1", 1), decidetest.Reviewed(ledger.OutcomeChanges)}},
				},
				Conflict: true,
			},
			want:          ActImplement,
			wantReviewFix: true,
		},
		{
			name: "a behind rejected head with failing CI goes to the author with both findings",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:    decidetest.OpenIssue(),
					PR:       githubtest.OpenPR("h1", false),
					CI:       issue.CIFailure,
					CIFailed: []github.Job{{Name: "Checks", Conclusion: "failure"}},
					Review:   rejection,
					Ledger:   ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Implemented("h1", 1), decidetest.Reviewed(ledger.OutcomeChanges)}},
				},
				Behind: true,
			},
			want:          ActImplement,
			wantReviewFix: true,
		},
		{
			name: "a conflict after the author answers the review goes to rebase",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h2", false),
					CI:     issue.CISuccess,
					Review: rejection,
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Implemented("h1", 1), decidetest.Reviewed(ledger.OutcomeChanges), decidetest.Implemented("h2", 1)}},
				},
				Conflict: true,
			},
			want: ActRebase,
		},
		{
			// The resolver costs no implementer attempt, so the limit does
			// not stop it.
			name: "a conflict at the implementer's limit still goes to the resolver",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", true),
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Implemented("h0", 1), decidetest.Implemented("h0b", 1), decidetest.Implemented("h1", 1)}},
				},
				Conflict: true,
			},
			want: ActRebase,
		},
		{
			name: "a conflict the resolver gave up on at the attempt limit outranks CI failure on a head that is behind and goes to final triage",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", true),
					CI:     issue.CIFailure,
					Plan:   decidetest.InForce,
					Ledger: unresolvedAtLimit,
				},
				Conflict: true,
				Behind:   true,
			},
			want:   ActTriage,
			reason: "conflicts",
		},
		{
			name: "CI failure on a head that is behind respects the rebase attempt limit and goes to final triage",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					PR:     githubtest.OpenPR("h1", false),
					CI:     issue.CIFailure,
					Plan:   decidetest.InForce,
					Ledger: unresolvedAtLimit,
				},
				Behind: true,
			},
			want:   ActTriage,
			reason: "the resolver could not resolve it",
		},
		{
			// Reviewer failures count against no other limit.
			name: "a harness that keeps failing makes the issue stuck",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue: decidetest.OpenIssue(),
					PR:    githubtest.OpenPR("h1", true),
					CI:    issue.CISuccess,
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
						decidetest.FailedRow(config.RoleReviewer, "signed out"),
						decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeTimeout, ""),
					}},
				},
			},
			want: ActEscalate,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derive(tt.o, decidetest.Limits)
			if got.Kind != tt.want {
				t.Fatalf("derive = %v (%s), want %v", got.Kind, got.Reason, tt.want)
			}
			if !strings.Contains(got.Reason, tt.reason) {
				t.Errorf("reason %q does not mention %q", got.Reason, tt.reason)
			}
			if tt.wantReviewFix && (decidetest.FixOf(got.Job) == nil || decidetest.FixOf(got.Job).Head != tt.o.PR.Head.SHA || decidetest.FixOf(got.Job).Review == nil ||
				decidetest.FixOf(got.Job).Review.Head != tt.o.Review.Head || !reflect.DeepEqual(decidetest.FixOf(got.Job).Review.Findings, tt.o.Review.Findings) ||
				!slices.Equal(decidetest.FixOf(got.Job).CI, tt.o.CIFailed)) {
				t.Errorf("fix = %+v, want the current head, its review and any failed CI jobs", decidetest.FixOf(got.Job))
			}
		})
	}
}

func TestDeriveFixCarriesWhatToFix(t *testing.T) {
	review := &issue.Review{Head: "h1", Verdict: ledger.OutcomeChanges}
	failed := []github.Job{{Name: "Checks", Conclusion: "failure"}}
	got := derive(Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", true), CI: issue.CIFailure, CIFailed: failed, Review: review}}, decidetest.Limits)
	if decidetest.FixOf(got.Job) == nil || decidetest.FixOf(got.Job).Head != "h1" || len(decidetest.FixOf(got.Job).CI) != 1 || decidetest.FixOf(got.Job).Review != review {
		t.Errorf("fix = %+v, want the head, the CI failure and the review", decidetest.FixOf(got.Job))
	}

	// A blocking review of an older head is not this head's problem.
	got = derive(Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h2", true), CI: issue.CIFailure, CIFailed: failed, Review: review}}, decidetest.Limits)
	if decidetest.FixOf(got.Job) == nil || decidetest.FixOf(got.Job).Review != nil {
		t.Errorf("fix = %+v, want no review", decidetest.FixOf(got.Job))
	}
}

// Review rounds that do not converge stop the issue for triage; planning
// happens before the first attempt only. Rejects an implementation that sends
// a rejected head back to a planner or keeps implementing past the limit.
func TestDeriveReviewsDoNotConverge(t *testing.T) {
	impl1 := decidetest.Implemented("h1", 1)
	tests := []struct {
		name   string
		o      Facts
		want   ActionKind
		reason string
	}{
		{
			name: "rejections below the limit are fixed by the implementer",
			o:    rejected(decidetest.InForce, impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeChanges)),
			want: ActImplement,
		},
		{
			name:   "the third rejection in a row goes to triage",
			o:      rejected(decidetest.InForce, impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeChanges)),
			want:   ActTriage,
			reason: "did not converge: 3 asked for changes",
		},
		{
			// Approvals in between do not reset the count: a rebase or CI fix
			// after an approval is not progress on the review.
			name: "an approval between rejections still counts toward the limit",
			o: rejected(decidetest.InForce, impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeApprove),
				impl1, decidetest.Reviewed(ledger.OutcomeChanges), impl1, decidetest.Reviewed(ledger.OutcomeChanges)),
			want: ActTriage,
		},
		{
			name:   "a reviewer asking for a design goes to triage at once",
			o:      rejected(decidetest.InForce, impl1, decidetest.Reviewed(ledger.OutcomeDesign)),
			want:   ActTriage,
			reason: "did not converge",
		},
		{
			name: "an issue at the generation bound gets final triage",
			o: func() Facts {
				o := rejected(decidetest.InForce, impl1, decidetest.Reviewed(ledger.OutcomeDesign))
				o.Spawned, o.Generation = true, MaxTriageGeneration
				return o
			}(),
			want:   ActTriage,
			reason: "did not converge",
		},
		{
			// An earlier ledger's plan review is not a rejection of a head.
			name: "a review of a plan does not count as a rejection",
			o: rejected(decidetest.InForce, impl1, decidetest.Reviewed(ledger.OutcomeChanges), decidetest.Planned(), decidetest.ReviewedPlan(ledger.OutcomeChanges),
				impl1, decidetest.Reviewed(ledger.OutcomeChanges)),
			want: ActImplement,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derive(tt.o, decidetest.TriageLimits)
			if got.Kind != tt.want {
				t.Fatalf("derive = %v (%s), want %v", got.Kind, got.Reason, tt.want)
			}
			if !strings.Contains(got.Reason, tt.reason) {
				t.Errorf("reason %q does not mention %q", got.Reason, tt.reason)
			}
		})
	}
}

// Counting a second rejection after only a mechanical rewrite would stop the
// issue for triage before the author had a chance to answer either review.
func TestStepReviewRoundsAfterRewrite(t *testing.T) {
	review := &issue.Review{Head: "h3", Verdict: ledger.OutcomeChanges}
	o := Facts{
		Snapshot: issue.Snapshot{
			Issue:  decidetest.OpenIssue(),
			PR:     githubtest.OpenPR("h3", false),
			CI:     issue.CISuccess,
			Review: review,
			Ledger: decidetest.RewrittenRejectionLedger(),
		},
	}
	limits := decidetest.TriageLimits
	limits.ReviewRounds = 2
	got := step(o, limits)
	if got.Kind != ActImplement || decidetest.FixOf(got.Job) == nil || decidetest.FixOf(got.Job).Review != review {
		t.Errorf("step = %v (%s), fix %+v, want implement with the current review", got.Kind, got.Reason, decidetest.FixOf(got.Job))
	}
}

// An implementer issue is planned before its first attempt. Rejects planning
// design issues, planning after a pull request exists, planning twice, and an
// implementer that starts before the plan is in force.
func TestDerivePlan(t *testing.T) {
	legacy := decidetest.Planned()
	legacy.Role = ledger.RoleArchitect
	tests := []struct {
		name   string
		o      Facts
		want   ActionKind
		reason string
	}{
		{
			name: "a new implementer issue is planned before any attempt",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}},
			want: ActPlan,
		},
		{
			name: "a design issue is never planned",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Author: config.RoleDesigner}},
			want: ActImplement,
		},
		{
			name: "with a plan in force the implementer runs",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Planned()}}}},
			want: ActImplement,
		},
		{
			// Plans are written only before a pull request exists.
			name: "an open pull request without a plan is not planned",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", true), CI: issue.CIPending}},
			want: ActWait,
		},
		{
			// An earlier ledger recorded the planner as the architect.
			name: "a legacy architect plan is the plan in force",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{legacy}}}},
			want: ActImplement,
		},
		{
			// The comment is posted after the ledger entry; a plan older than
			// the entry means the newer one was lost.
			name: "a plan lost after its ledger entry is planned again",
			o: Facts{
				Snapshot: issue.Snapshot{
					Issue:  decidetest.OpenIssue(),
					Plan:   &issue.Plan{Started: decidetest.PlanStarted.Add(-time.Hour)},
					Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Planned()}},
				},
			},
			want: ActPlan,
		},
		{
			name: "a blocked issue waits before it is planned",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue()}, BlockedBy: []int{3}},
			want: ActWait,
		},
		{
			name: "a failed planner attempt is retried",
			o:    Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.FailedRow(config.RolePlanner, "")}}}},
			want: ActPlan,
		},
		{
			name:   "planner attempts are limited",
			o:      Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.EndedRow(config.RolePlanner, ledger.OutcomeChecksFailed), decidetest.EndedRow(config.RolePlanner, ledger.OutcomeChecksFailed), decidetest.EndedRow(ledger.RoleArchitect, ledger.OutcomeChecksFailed)}}}},
			want:   ActTriage,
			reason: "3 planner attempts",
		},
		{
			name:   "a planner's prerequisite is triaged",
			o:      Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.StoppedRow(config.RolePlanner, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "A or B?", What: "A or B?"})}}}},
			want:   ActTriage,
			reason: "planner stopped (prerequisite): A or B?",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derive(tt.o, decidetest.TriageLimits)
			if got.Kind != tt.want {
				t.Fatalf("derive = %v (%s), want %v", got.Kind, got.Reason, tt.want)
			}
			if !strings.Contains(got.Reason, tt.reason) {
				t.Errorf("reason %q does not mention %q", got.Reason, tt.reason)
			}
		})
	}
}

// A one-profile ladder is used as it is: failures never run past its end, and
// the issue is not failed for it. Rejects an index past the list and a ladder
// that needs two profiles.
func TestOneProfileLadder(t *testing.T) {
	profiles := []string{"claude/opus/high"}
	failed := []ledger.Attempt{decidetest.FailedImpl("", 1), decidetest.Impl(ledger.OutcomeChecksFailed, "", 1)}
	p, _ := author.Choose(ledger.Ledger{Attempts: failed}, config.RoleImplementer, profiles, func(string) bool { return true })
	if p != profiles[0] {
		t.Errorf("chooseAuthor = %q, want %q", p, profiles[0])
	}

	planFailures := ledger.Ledger{Attempts: []ledger.Attempt{decidetest.FailedRow(config.RolePlanner, ""), decidetest.EndedRow(config.RolePlanner, ledger.OutcomeTimeout)}}
	if got := jobs.Escalate(planFailures, config.RolePlanner, profiles, 0); got != profiles[0] {
		t.Errorf("escalate = %q, want %q", got, profiles[0])
	}

	// Within the attempt limit the issue keeps going on the one profile.
	if got := derive(Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: ledger.Ledger{Attempts: failed[:1]}}}, decidetest.Limits); got.Kind != ActImplement {
		t.Errorf("derive = %v (%s), want implement", got.Kind, got.Reason)
	}
}

// Reject rebasing on a validation refusal, reusing check failures that
// predate the rejection or rebase, or rebasing when the author cannot retry.
func TestDeriveRebaseRejectedHeadAfterFailedCheck(t *testing.T) {
	const role = config.RoleImplementer
	withFixes := func(n int) decidetest.RowOption { return func(a *ledger.Attempt) { a.FixRounds = new(n) } }
	refused := func(a *ledger.Attempt) { a.Refused = true }
	delivery := decidetest.DoneRow(role, decidetest.WithHead("h1"))
	review := decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeChanges, "h1")
	failure := decidetest.EndedRow(role, ledger.OutcomeChecksFailed, withFixes(1))
	handover := ledger.Need{Kind: ledger.NeedHandover, Suggest: "retry"}
	fault := decidetest.KindlingRow(ledger.OutcomeDeferred, func(a *ledger.Attempt) {
		a.CeilingDiagnosis = &ledger.CeilingDiagnosis{Head: "h1", Role: role}
	})
	replacement := func(a *ledger.Attempt) { a.Purpose = ledger.PurposeCeilingRecovery }
	started := decidetest.EndedRow(config.RoleChecker, ledger.OutcomeVerified, replacement)
	finished := decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeApprove, "older", replacement)
	rebased := []ledger.Attempt{review, failure, decidetest.RebasedRow("h1", "h2")}
	afterRebase := func(o *Facts, _ *config.Limits) { o.PR.Head.SHA, o.Review.Head = "h2", "h2" }
	for _, tc := range []struct {
		name string
		rows []ledger.Attempt
		edit func(*Facts, *config.Limits)
		want ActionKind
	}{
		{name: "checks failed", want: ActRebase},
		{name: "no progress on checks", rows: []ledger.Attempt{review, decidetest.EndedRow(role, ledger.OutcomeNoProgress, withFixes(1))}, want: ActRebase},
		{name: "check failed in the only round", rows: []ledger.Attempt{review, decidetest.EndedRow(role, ledger.OutcomeChecksFailed, withFixes(0))}, want: ActRebase},
		{name: "timeout after failed check", rows: []ledger.Attempt{review, decidetest.EndedRow(role, ledger.OutcomeTimeout, withFixes(1))}, want: ActRebase},
		{name: "retry handover", rows: []ledger.Attempt{review, decidetest.StoppedRow(role, handover, withFixes(1))}, want: ActRebase},
		{name: "head CI failed", edit: func(o *Facts, _ *config.Limits) { o.CI = issue.CIFailure }, want: ActRebase},
		{
			name: "merge group failed",
			edit: func(o *Facts, _ *config.Limits) {
				o.GroupFailed = []github.Job{{Name: "checks", Conclusion: "failure"}}
			},
			want: ActRebase,
		},
		{name: "maintainer asked", edit: func(o *Facts, _ *config.Limits) { o.Asked = true }, want: ActRebase},
		{name: "hold released", rows: []ledger.Attempt{review, failure, decidetest.KindlingRow(ledger.OutcomeReleased)}, want: ActRebase},
		{name: "up to date", edit: func(o *Facts, _ *config.Limits) { o.Behind = false }, want: ActImplement},
		{
			name: "spike",
			rows: []ledger.Attempt{review, decidetest.EndedRow(config.RoleInvestigator, ledger.OutcomeChecksFailed, withFixes(1))},
			edit: func(o *Facts, _ *config.Limits) { o.Author = config.RoleInvestigator },
			want: ActImplement,
		},
		{name: "first answer", rows: []ledger.Attempt{review}, want: ActImplement},
		{name: "failed before the rejection", rows: []ledger.Attempt{failure, review}, want: ActImplement},
		{
			name: "handover without a failed check",
			rows: []ledger.Attempt{review, failure, decidetest.StoppedRow(role, handover, withFixes(0))},
			edit: func(_ *Facts, limits *config.Limits) { limits.Attempts++ },
			want: ActImplement,
		},
		{name: "refusal at round limit", rows: []ledger.Attempt{review, decidetest.EndedRow(role, ledger.OutcomeChecksFailed, withFixes(0), refused)}, want: ActImplement},
		{name: "no progress on refusals", rows: []ledger.Attempt{review, decidetest.EndedRow(role, ledger.OutcomeNoProgress, withFixes(0))}, want: ActImplement},
		{name: "already rebased", rows: rebased, edit: afterRebase, want: ActImplement},
		{
			name: "maintainer still asks after rebase",
			rows: rebased,
			edit: func(o *Facts, limits *config.Limits) {
				afterRebase(o, limits)
				o.Asked = true
			},
			want: ActImplement,
		},
		{
			name: "suspended author",
			edit: func(o *Facts, _ *config.Limits) {
				o.Suspended = &issue.SuspendedJob{Kind: ActImplement.String(), Expected: "h1"}
			},
			want: ActImplement,
		},
		{name: "operator-stopped author row", rows: []ledger.Attempt{review, failure, decidetest.OperatorStoppedRow(role)}, want: ActRebase},
		{name: "replacement available", rows: []ledger.Attempt{review, failure, fault}, want: ActRebase},
		{name: "replacement started", rows: []ledger.Attempt{review, failure, fault, started}, want: ActEscalate},
		{name: "replacement finished", rows: []ledger.Attempt{review, failure, fault, started, finished}, want: ActImplement},
		{name: "author allowance spent", edit: func(_ *Facts, limits *config.Limits) { limits.Attempts = 2 }, want: ActTriage},
		{name: "review rounds spent", edit: func(_ *Facts, limits *config.Limits) { limits.ReviewRounds = 1 }, want: ActTriage},
		{name: "recovery review pending", edit: func(o *Facts, _ *config.Limits) { o.Rereview = true }, want: ActReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := tc.rows
			if rows == nil {
				rows = []ledger.Attempt{review, failure}
			}
			attempts := append([]ledger.Attempt{delivery}, rows...)
			for i := range attempts {
				attempts[i].Started = decidetest.PlanStarted.Add(time.Duration(i+1) * time.Second)
			}
			o := rejected(decidetest.InForce, attempts...)
			o.Review.Verdict, o.Behind = ledger.OutcomeChanges, true
			limits := decidetest.TriageLimits
			if tc.edit != nil {
				tc.edit(&o, &limits)
			}
			got := derive(o, limits)
			if got.Kind != tc.want {
				t.Fatalf("derive = %s (%s), want %s", got.Kind, got.Reason, tc.want)
			}
			if got.Kind == ActImplement && (decidetest.FixOf(got.Job) == nil || decidetest.FixOf(got.Job).Head != o.PR.Head.SHA) {
				t.Fatalf("implement input = %+v, want head %s", decidetest.FixOf(got.Job), o.PR.Head.SHA)
			}
			if got.Kind == ActImplement && o.Asked && decidetest.FixOf(got.Job).Review != o.Review {
				t.Errorf("implement input after rebase = %+v, want the carried review", decidetest.FixOf(got.Job))
			}
		})
	}
}

// The resolver gets one try per head; what it cannot resolve goes to the
// implementer, and a resolution of an older head does not count.
func TestDeriveRebaseEscalation(t *testing.T) {
	conflicting := func(history ...ledger.Attempt) Facts {
		return Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h2", true), Ledger: ledger.Ledger{Attempts: history}}, Conflict: true}
	}
	resolver := func(outcome, from string) ledger.Attempt {
		return decidetest.EndedRow(config.RoleResolver, outcome, decidetest.WithFrom(from))
	}
	tests := []struct {
		name          string
		o             Facts
		wantEscalated bool
	}{
		{"first conflict goes to the resolver", conflicting(decidetest.Implemented("h2", 1)), false},
		{"a conflict the resolver called judgment goes to the implementer", conflicting(resolver(ledger.OutcomeNotMechanical, "h2")), true},
		{"a resolution failing the checks goes to the implementer", conflicting(resolver(ledger.OutcomeChecksFailed, "h2")), true},
		{"a resolver that gave up on another head tries this one", conflicting(resolver(ledger.OutcomeNotMechanical, "h1")), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := derive(tt.o, decidetest.Limits)
			if got.Kind != ActRebase || got.Escalated != tt.wantEscalated {
				t.Errorf("derive = %v escalated=%v (%s), want rebase escalated=%v", got.Kind, got.Escalated, got.Reason, tt.wantEscalated)
			}
		})
	}
}

// Reject repeating the mechanical repair on a delivered failing head, or
// skipping the first rebase of an unrelated author head.
func TestDeriveFailedRebaseRepair(t *testing.T) {
	fixer := decidetest.EndedRow(config.RoleFixer, ledger.OutcomeChecksFailed, decidetest.WithFrom("h2"), decidetest.WithStarted(time.Now()))
	delivered := decidetest.WithStarted(fixer.Started.Add(time.Second))
	earlier := decidetest.WithStarted(fixer.Started.Add(-time.Second))
	resolvedAmended := decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("h1"), decidetest.WithHead("h2-amended"), earlier)
	resolvedAmended.RebaseRepair = &fixer.Started
	unrepaired := decidetest.RebasedRow("h1", "h2", delivered)
	unrepaired.RebaseRepair = new(time.Time)
	wrongRepair := decidetest.RebasedRow("h1", "h2", delivered)
	otherStart := fixer.Started.Add(-time.Minute)
	wrongRepair.RebaseRepair = &otherStart
	jobs := []github.Job{{Name: "checks", Conclusion: "failure"}}
	for _, tc := range []struct {
		name, head string
		delivery   ledger.Attempt
		design     bool
		conflict   bool
		want       ActionKind
	}{
		{name: "first failure", head: "h1", want: ActRebase},
		{name: "failed clean rebase", head: "h2", delivery: decidetest.RebasedRow("h1", "h2", delivered), want: ActImplement},
		{name: "new author head", head: "h3", delivery: decidetest.RebasedRow("h1", "h2", delivered), want: ActRebase},
		{name: "amended delivery", head: "h2-amended", delivery: decidetest.RebasedRow("h1", "h2-amended", delivered), want: ActImplement},
		{name: "resolved rebase", head: "h2", delivery: decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("h1"), decidetest.WithHead("h2"), earlier), want: ActImplement},
		{name: "amended resolved delivery", head: "h2-amended", delivery: resolvedAmended, want: ActImplement},
		{name: "standalone fixer after clean delivery", head: "h1-rebased", delivery: decidetest.RebasedRow("h1", "h1-rebased", earlier), want: ActRebase},
		{name: "later fixer on same head", head: "h2", delivery: decidetest.RebasedRow("h1", "h2", earlier), want: ActRebase},
		{name: "standalone fixer after resolver delivery", head: "h1-rebased", delivery: decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("h1"), decidetest.WithHead("h1-rebased"), earlier), want: ActRebase},
		{name: "delivery with no failed repair", head: "h2", delivery: unrepaired, want: ActRebase},
		{name: "delivery identifies another repair", head: "h2", delivery: wrongRepair, want: ActRebase},
		{name: "design", head: "h2", delivery: decidetest.RebasedRow("h1", "h2", delivered), design: true, want: ActRebase},
		{name: "conflict", head: "h2", delivery: decidetest.RebasedRow("h1", "h2", delivered), conflict: true, want: ActRebase},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR(tc.head, true), CI: issue.CIFailure, CIFailed: jobs}, Behind: true, Conflict: tc.conflict}
			o.Ledger.Attempts = []ledger.Attempt{decidetest.Implemented("h1", 1)}
			if tc.delivery.Role != "" {
				o.Ledger.Attempts = append(o.Ledger.Attempts, tc.delivery, fixer)
			}
			if tc.design {
				o.Author = config.RoleDesigner
			}
			got := derive(o, decidetest.Limits)
			if got.Kind != tc.want {
				t.Fatalf("next = %s (%s), want %s", got.Kind, got.Reason, tc.want)
			}
			if tc.want == ActImplement && (decidetest.FixOf(got.Job) == nil || !reflect.DeepEqual(decidetest.FixOf(got.Job).Repair, &fixer) || !reflect.DeepEqual(decidetest.FixOf(got.Job).CI, jobs)) {
				t.Fatalf("fix = %+v, want the failed fixer and CI jobs", decidetest.FixOf(got.Job))
			}
		})
	}
}

// A head a mechanical rebase made from a reviewed head is rechecked cheaply;
// anything else, or a head the rechecker would not vouch for, is reviewed.
func TestDeriveRecheck(t *testing.T) {
	wrote := decidetest.Implemented("h1", 1)
	resolved := decidetest.DoneRow(config.RoleResolver, decidetest.WithFrom("h1"), decidetest.WithHead("h2"))
	fixed := decidetest.DoneRow(config.RoleFixer, decidetest.WithFrom("h2"), decidetest.WithHead("h3"))
	recheck := func(outcome, head string) ledger.Attempt {
		return decidetest.ReviewRow(config.RoleRechecker, outcome, head)
	}
	at := func(head string, history ...ledger.Attempt) Facts {
		return Facts{
			Snapshot: issue.Snapshot{
				Issue:  decidetest.OpenIssue(),
				PR:     githubtest.OpenPR(head, false),
				CI:     issue.CISuccess,
				Review: &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove},
				Ledger: ledger.Ledger{Attempts: history},
			},
		}
	}
	design := at("h2", wrote, resolved)
	design.Author = config.RoleDesigner
	tests := []struct {
		name string
		o    Facts
		want ActionKind
	}{
		{"a resolved rebase of the reviewed head is rechecked", at("h2", wrote, resolved), ActRecheck},
		{"a resolved rebase of a design is rechecked", design, ActRecheck},
		{"a fix on top of a resolved rebase is rechecked", at("h3", wrote, resolved, fixed), ActRecheck},
		{"a head the rechecker found stale is reviewed", at("h2", wrote, resolved, recheck(ledger.OutcomeStale, "h2")), ActReview},
		{"a head whose recheck failed to run is reviewed", at("h2", wrote, resolved, decidetest.FailedRow(config.RoleRechecker, "", decidetest.WithHead("h2"))), ActReview},
		{"a stale verdict on another head does not count", at("h3", wrote, resolved, recheck(ledger.OutcomeStale, "h2"), fixed), ActRecheck},
		// The implementer's head is a new change, whatever it was based on.
		{"an implementer's head is reviewed", at("h2", wrote, decidetest.Implemented("h2", 1)), ActReview},
		// A failed resolution pushed nothing and names no head.
		{"a head no rebase produced is reviewed", at("h2", wrote, decidetest.EndedRow(config.RoleResolver, ledger.OutcomeNotMechanical, decidetest.WithFrom("h1"))), ActReview},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := derive(tt.o, decidetest.Limits); got.Kind != tt.want {
				t.Errorf("derive = %v (%s), want %v", got.Kind, got.Reason, tt.want)
			}
		})
	}
}

func TestDeriveTriage(t *testing.T) {
	limits := decidetest.Limits
	limits.Triages = 2
	blocked := decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "no module", What: "no module"})
	held := decidetest.KindlingRow(ledger.OutcomeEscalated)
	released := decidetest.KindlingRow(ledger.OutcomeReleased)
	triaged := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageTask})
	forMe := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageMaintainer, Reason: "buy it"})
	broke := decidetest.FailedRow(config.RoleTriager, "signed out")
	stopped := decidetest.OperatorStoppedRow(config.RoleTriager)
	deferred := decidetest.KindlingRow(ledger.OutcomeDeferred)
	failed := decidetest.FailedRow(config.RoleImplementer, "")
	refused := decidetest.FailedRow(config.RoleScout, "")
	refused.Refused = true
	history := func(a ...ledger.Attempt) ledger.Ledger { return ledger.Ledger{Attempts: a} }

	for _, tt := range []struct {
		name  string
		o     Facts
		want  ActionKind
		cause string
	}{
		{"a prerequisite is triaged", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(blocked)}}, ActTriage, ""},
		{"operator stops preserve the prerequisite and both triage attempts", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(blocked, stopped, stopped)}}, ActTriage, ""},
		{"a decision is carried out", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(blocked, triaged)}}, ActUnblock, ""},
		{"a decision for the maintainer is handed over", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(blocked, forMe)}}, ActEscalate, ledger.CauseTriage},
		{"a triage that did not run is asked again", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(blocked, broke)}}, ActTriage, ""},
		{"a triage that keeps failing to run is handed over", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(blocked, broke, broke)}}, ActEscalate, ledger.CauseHarness},
		{"waits on the blocker, with a PR too", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR("h1", true), Ledger: history(blocked, triaged, deferred)}, BlockedBy: []int{9}}, ActWait, ""},
		{"retries once the blocker closes", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: history(blocked, triaged, deferred)}}, ActImplement, ""},
		{"triage runs out", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(triaged, deferred, triaged, deferred, blocked)}}, ActTriage, ""},
		{"a release grants triage afresh", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(triaged, deferred, triaged, held, released, blocked)}}, ActTriage, ""},
		{"an issue kindling filed gets triage", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Spawned: true, Ledger: history(blocked)}}, ActTriage, ""},
		{"a broken harness is not triaged", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(failed, failed)}}, ActEscalate, ledger.CauseHarness},
		{"a refused result is not blamed on the harness", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(refused, refused)}}, ActEscalate, ledger.CauseRefused},
		{"a hold is released only once the label is gone", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Ledger: history(blocked, held)}}, ActRelease, ""},
		{"a release grants attempts afresh", Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce, Ledger: history(failed, failed, held, released)}}, ActImplement, ""},
	} {
		got := derive(tt.o, limits)
		if got.Kind != tt.want {
			t.Errorf("%s: got %v (%s), want %v", tt.name, got.Kind, got.Reason, tt.want)
			continue
		}
		if tt.cause != "" && got.Statement.Cause != tt.cause {
			t.Errorf("%s: cause %q, want %q", tt.name, got.Statement.Cause, tt.cause)
		}
	}
}

// While the label is set nothing but the record of the hold is ever derived,
// whatever else the issue's history calls for.
func TestActionNeededIsTerminal(t *testing.T) {
	approve := &issue.Review{Head: "h1", Verdict: ledger.OutcomeApprove}
	triaged := decidetest.TriageRow(ledger.Triage{Action: ledger.TriageRetry})
	stuck := decidetest.KindlingRow(ledger.OutcomeStuck, decidetest.WithDetail("the implementer asks: A?"))
	held := decidetest.KindlingRow(ledger.OutcomeEscalated)
	for name, o := range map[string]Facts{
		"mergeable":       {PR: githubtest.OpenPR("h1", false), CI: issue.CISuccess, Review: approve},
		"behind":          {PR: githubtest.OpenPR("h1", false), CI: issue.CISuccess, Review: approve, Behind: true},
		"conflicting":     {PR: githubtest.OpenPR("h1", false), Conflict: true},
		"own":             {PR: githubtest.OpenPR("h1", false), CI: issue.CISuccess, Review: approve, Own: []string{"kindling/x"}},
		"asked":           {PR: githubtest.OpenPR("h1", false), Asked: true},
		"triaged":         {Ledger: ledger.Ledger{Attempts: []ledger.Attempt{triaged}}},
		"old stuck entry": {Ledger: ledger.Ledger{Attempts: []ledger.Attempt{stuck}}},
		"finished push":   {BranchHead: "h1", Ledger: ledger.Ledger{Attempts: []ledger.Attempt{decidetest.Implemented("h1", 1)}}},
	} {
		o.Issue = decidetest.OpenIssue(issue.LabelActionNeeded)
		if got := derive(o, decidetest.Limits); got.Kind != ActRecordHold {
			t.Errorf("%s, unrecorded: %v", name, got.Kind)
		}
		recorded := o
		recorded.Ledger = ledger.Ledger{Attempts: append(append([]ledger.Attempt{}, o.Ledger.Attempts...), held)}
		if got := derive(recorded, decidetest.Limits); got.Kind != ActNone {
			t.Errorf("%s, recorded: %v", name, got.Kind)
		}
	}
}

// Wrong implementation: ending at a merged PR that is not a design's, which
// drops its follow-ups, or placing the filing case before the hold cases, which
// would file under a label that stops everything.
func TestMergedPullRequestFilesItsDrafts(t *testing.T) {
	merged := &github.PR{Number: 70, State: "closed", Merged: true}
	drafts := &issue.AttemptDrafts{Drafts: []issue.Draft{{Key: "a"}, {Key: "b"}}}
	design := func(labels ...string) Facts {
		return Facts{Snapshot: issue.Snapshot{Author: config.RoleDesigner, Issue: decidetest.OpenIssue(labels...), PR: merged, Drafts: drafts}}
	}

	if got := derive(design(), decidetest.Limits); got.Kind != ActFileDrafts {
		t.Errorf("merged design with drafts: %v (%s), want file-drafts", got.Kind, got.Reason)
	}

	held := design(issue.LabelActionNeeded)
	if got := derive(held, decidetest.Limits); got.Kind != ActRecordHold {
		t.Errorf("merged design with the label, unrecorded: %v, want record-hold", got.Kind)
	}
	held.Ledger = ledger.Ledger{Attempts: []ledger.Attempt{decidetest.KindlingRow(ledger.OutcomeEscalated)}}
	if got := derive(held, decidetest.Limits); got.Kind != ActNone {
		t.Errorf("merged design with the label, recorded: %v, want none", got.Kind)
	}

	missing := design()
	missing.Drafts = nil
	got := derive(missing, decidetest.Limits)
	if got.Kind != ActEscalate || got.Statement.Cause != ledger.CauseDrafts {
		t.Errorf("merged design without drafts: %v %+v, want an escalation for the drafts", got.Kind, got.Statement)
	}

	// An implementer's merged pull request needs no comment of drafts: it may
	// have had no follow-ups.
	ordinary := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: merged}}
	if got := derive(ordinary, decidetest.Limits); got.Kind != ActFileDrafts {
		t.Errorf("merged implementer PR: %v, want file-drafts", got.Kind)
	}
	ordinary.Issue = decidetest.OpenIssue(issue.LabelActionNeeded)
	if got := derive(ordinary, decidetest.Limits); got.Kind != ActRecordHold {
		t.Errorf("merged implementer PR with the label, unrecorded: %v, want record-hold", got.Kind)
	}
}

// The action follows the typed need even when a triager is available, and a
// retry uses the remaining author allowance.
func TestStopRouting(t *testing.T) {
	limits := decidetest.Limits
	limits.Triages = 2
	for _, tc := range []struct {
		kind, suggest string
		attempts      int
		want          ActionKind
	}{
		{ledger.NeedMaintainer, "", 1, ActEscalate},
		{ledger.NeedPrerequisite, "", 1, ActTriage},
		{ledger.NeedDesign, "", 1, ActTriage},
		{ledger.NeedHandover, "split", 1, ActTriage},
		{ledger.NeedHandover, "design", 1, ActTriage},
		{ledger.NeedHandover, "retry", 1, ActImplement},
		{ledger.NeedHandover, "retry", limits.Attempts, ActTriage},
	} {
		t.Run(tc.kind+"/"+tc.suggest+fmt.Sprint(tc.attempts), func(t *testing.T) {
			n := ledger.Need{
				Kind:     tc.kind,
				Suggest:  tc.suggest,
				Summary:  "Request access",
				What:     "The data needs access",
				Why:      "The author has read-only access",
				Do:       "Grant read access",
				Category: "access",
			}
			o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Plan: decidetest.InForce}}
			for range tc.attempts {
				a := decidetest.AttemptRow(config.RoleImplementer)
				a.Stop(n)
				o.Ledger.Attempts = append(o.Ledger.Attempts, a)
			}
			got := derive(o, limits)
			if got.Kind != tc.want {
				t.Fatalf("action = %+v, want %v", got, tc.want)
			}
			if tc.kind == ledger.NeedMaintainer {
				want := ledger.Statement{Summary: n.Summary, Blocks: n.What, Why: n.Why, Do: n.Do, Category: n.Category, Cause: ledger.CauseNeed}
				if got.Statement == nil || *got.Statement != want {
					t.Errorf("statement = %+v, want %+v", got.Statement, want)
				}
			}
		})
	}
}

// These observations distinguish a skipped scout, a wider search and a
// nonblocking architectural decision. An obsolete trigger would scout an
// approved head whose stored review contains a structure finding.
func TestDeriveArchitecturalReview(t *testing.T) {
	const head = "h1"
	scout := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(head), decidetest.WithStarted(decidetest.PlanStarted))
	scout.Trigger = issue.ScoutAdded
	more := decidetest.ReviewRow(config.RoleArchitecture, ledger.OutcomeMore, head, decidetest.WithStarted(decidetest.PlanStarted.Add(time.Minute)), decidetest.WithDetail("search for callers"))
	restructure := ledger.Attempt{
		Role:      config.RoleArchitecture,
		Head:      head,
		Outcome:   ledger.OutcomeRestructure,
		Instances: []ledger.Instance{decidetest.DuplicateInstance()},
	}
	storedReview := issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Findings: []issue.Finding{{Severity: "structure", Body: "a second name resolver"}}}
	for _, tt := range []struct {
		name    string
		edit    func(*Facts)
		want    ActionKind
		trigger string
	}{
		{"empty report", func(o *Facts) { o.Scout = &scout }, ActReview, ""},
		{
			"no code added since scout",
			func(o *Facts) {
				o.Scout = &scout
				o.PR.Head.SHA = "fix"
			},
			ActReview,
			"",
		},
		{
			"rerun for more",
			func(o *Facts) {
				o.Scout, o.Arch = &scout, &more
				o.Ledger.Attempts = []ledger.Attempt{scout, more}
			},
			ActScout,
			issue.ScoutMore,
		},
		{
			"stored structure finding keeps approval",
			func(o *Facts) {
				o.Scout = &scout
				o.ScoutReport = &issue.ScoutReport{Head: head, Started: scout.Started}
				o.Review = &storedReview
			},
			ActMerge,
			"",
		},
		{
			"no third scout for more",
			func(o *Facts) {
				wider := scout
				wider.Trigger, wider.Started = issue.ScoutMore, more.Started.Add(time.Minute)
				again := more
				again.Started = wider.Started.Add(time.Minute)
				o.Scout, o.Arch = &wider, &again
				o.Ledger.Attempts = []ledger.Attempt{scout, more, wider, again}
			},
			ActReview,
			"",
		},
		{
			"legacy consolidation proceeds to correctness review",
			func(o *Facts) {
				o.Arch = &restructure
				o.Ledger.Attempts = []ledger.Attempt{restructure}
			},
			ActReview,
			"",
		},
		{
			"leave with no marks proceeds to correctness review",
			func(o *Facts) {
				in := decidetest.DuplicateInstance()
				in.Decision = ledger.DecisionLeave
				o.Arch = &ledger.Attempt{Role: config.RoleArchitecture, Head: head, Outcome: ledger.OutcomeStructured, Instances: []ledger.Instance{in}}
			},
			ActReview,
			"",
		},
		{
			"two restructuring decisions proceed to correctness review",
			func(o *Facts) {
				o.Arch = &restructure
				o.Ledger.Attempts = []ledger.Attempt{restructure, restructure}
			},
			ActReview,
			"",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR(head, true), CI: issue.CISuccess}}
			tt.edit(&o)
			act := derive(o, decidetest.TriageLimits)
			if act.Kind != tt.want {
				t.Fatalf("next action = %s, want %s (%s)", act.Kind, tt.want, act.Reason)
			}
			if tt.trigger != "" && (decidetest.ScoutOf(act.Job) == nil || decidetest.ScoutOf(act.Job).Trigger != tt.trigger) {
				t.Errorf("scout input = %+v, want %s", decidetest.ScoutOf(act.Job), tt.trigger)
			}
		})
	}
}

// Reject exempting harness failures as well as refused results.
func TestArchitecturalHarnessFailureStillEscalates(t *testing.T) {
	for _, role := range []string{config.RoleScout, config.RoleArchitecture} {
		t.Run(role, func(t *testing.T) {
			const head = "h1"
			o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), PR: githubtest.OpenPR(head, true), CI: issue.CISuccess}, AddedSince: 1}
			failed := decidetest.FailedRow(role, "harness could not start", decidetest.WithHead(head))
			o.Ledger.Attempts = []ledger.Attempt{failed, failed}
			act := derive(o, decidetest.TriageLimits)
			if act.Kind != ActEscalate || act.Statement == nil || act.Statement.Cause != ledger.CauseHarness {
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
		{"one below the bound", MaxTriageGeneration - 1, 0, true},
		{"at the bound", MaxTriageGeneration, 0, false},
		{"past the bound", MaxTriageGeneration + 1, 0, false},
		{"allowance spent", 0, 2, false},
	} {
		o := Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(), Spawned: true, Generation: tt.generation}}
		for range tt.triages {
			o.Ledger.Attempts = append(o.Ledger.Attempts, decidetest.DoneRow(config.RoleTriager))
		}
		if got := Triageable(o.Snapshot, limits); got != tt.want {
			t.Errorf("%s: triageable = %v, want %v", tt.name, got, tt.want)
		}
	}
}
