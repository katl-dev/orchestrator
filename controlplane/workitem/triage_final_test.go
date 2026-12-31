package workitem

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

const (
	finalAllowanceReason  = "The ordinary triage allowance (work.triages) is exhausted."
	finalGenerationReason = "The filing generation limit prevents ordinary triage."
	finalLinkLimitRefusal = "The final existing-decision allowance was exhausted at grant."
	finalActions          = "`existing`, `maintainer`"
)

func setupFinalTriage(t *testing.T, bound, stop string) (triageFixture, *stopHoldGitHub, controlplane.LeaseGrant) {
	t.Helper()
	var target []string
	if bound == "allowance" {
		target = []string{"[work]\ntriages = 0\n"}
	}
	f := setup(t, target...)
	hold := f.setupStopHolds()
	if bound == "generation" {
		origin := filing.IssueOrigin{Key: "90/part", FilingOrigin: issues.FilingOrigin{Generation: 2}}
		f.repo.issueAuthor = github.Actor{ID: botAccount}
		f.repo.issueBody = "Deliver the filed part.\n\n" + origin.Marker()
	}
	triage, grant := existingTriageFixture(f, stop)
	return triage, hold, grant
}

func (f *fixture) requireFinalOffer(grant controlplane.LeaseGrant, used int, actions string, evidence ...string) {
	f.t.Helper()
	a, err := f.store.Attempt(f.t.Context(), grant.ID)
	if err != nil || a.Triage == nil || a.Triage.Mode != controlplane.TriageFinal || a.Triage.Limits == nil ||
		a.Triage.Limits.FinalLinksUsed != used || a.Triage.ScopeChoices == nil || len(a.Triage.ScopeChoices) != 0 {
		f.t.Fatalf("final grant input = %+v, want %d final links used and empty scope choices (error %v)", a.Triage, used, err)
	}
	_, section, found := strings.Cut(grant.Brief, "\n## Final triage\n")
	section, _, _ = strings.Cut(section, "\n## Attempt history\n")
	if !found || !slices.Contains(strings.Split(section, "\n"), "Actions on offer: "+actions+".") {
		f.t.Fatalf("final triage brief did not offer exactly %s:\n%s", actions, grant.Brief)
	}
	for _, want := range evidence {
		if !strings.Contains(grant.Brief, want) {
			f.t.Errorf("final triage brief missing %q:\n%s", want, grant.Brief)
		}
	}
}

func (f *fixture) endTriageFailed(grant controlplane.LeaseGrant) {
	f.t.Helper()
	f.sync(controlplane.AttemptReport{
		ID:         grant.ID,
		Generation: grant.Generation,
		Result:     &controlplane.AttemptResult{Outcome: measures.OutcomeFailed},
	})
}

func (f triageFixture) restartWithDependencies() {
	f.restart()
	f.issues, f.reconciler.repo = f.gh, f.gh
}

func (f triageFixture) requireNoTriageFiling() {
	f.t.Helper()
	keys, err := f.store.List(f.t.Context(), controlplane.Filing)
	if err != nil || len(keys) != 0 {
		f.t.Fatalf("filings = %v, error = %v", keys, err)
	}
}

// Reject stopping immediately at either bound and checking for cycles before
// releasing a dependant whose blocker makes the proposed link cyclic.
func TestWorkItemFinalTriageAtBothBounds(t *testing.T) {
	for _, tc := range []struct{ bound, reason, limits string }{
		{"allowance", finalAllowanceReason, "ordinary slots used 0/0"},
		{"generation", finalGenerationReason, "filing generation 2/2"},
	} {
		t.Run(tc.bound+"/existing", func(t *testing.T) {
			f, _, grant := setupFinalTriage(t, tc.bound, "author")
			f.requireFinalOffer(grant, 0, finalActions, tc.reason, tc.limits, "final existing decisions used 0/4")
			f.gh.blockers[successor] = []int{waiter}
			f.gh.blockers[waiter] = []int{issueNumber}
			f.reportTriage(grant, existingTriageResult(t, []int{successor}, []int{waiter}))
			f.pass()
			f.publishExistingWait(true)
			f.pass()
			f.pass()
			f.phase(WaitBlockers)
			f.noGrant()
			f.requireTriageCompletion(grant.Generation, true)
			if !slices.Equal(f.gh.writes, []string{"unlink", "add"}) ||
				!slices.Equal(f.gh.blockers[issueNumber], []int{successor}) || len(f.gh.blockers[waiter]) != 0 {
				t.Fatalf("writes = %v, edges = %v", f.gh.writes, f.gh.blockers)
			}
			holds, err := decisions.ListHolds(t.Context(), f.store)
			if err != nil || len(holds) != 0 {
				t.Fatalf("holds = %+v, error = %v", holds, err)
			}
			f.requireNoTriageFiling()
		})
		t.Run(tc.bound+"/maintainer", func(t *testing.T) {
			f, hold, grant := setupFinalTriage(t, tc.bound, "author")
			f.requireFinalOffer(grant, 0, finalActions, tc.reason, tc.limits)
			f.reportTriage(grant, maintainerDecision)
			for range 6 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitMaintainer)
			f.requireTriageCompletion(grant.Generation, true)
			f.requireStopHold(hold, "Fixture access", "The fixture is private.", "Access must be granted.", "Grant fixture access.")
			f.requirePrerequisiteLinks()
			f.requireNoTriageFiling()
		})
	}
}

// Reject losing the count on restart, refusing the fourth decision by
// rechecking against live limits, or carrying charges past release.
func TestWorkItemFinalTriageLinkLimit(t *testing.T) {
	f, hold, grant := setupFinalTriage(t, "generation", "author")
	stopNextAuthor := func(generation int64) controlplane.LeaseGrant {
		t.Helper()
		author := f.grant(implementer, generation)
		f.sync(reportStop(t, author, "prerequisite", ""))
		f.pass()
		f.pass()
		return f.grant(triager, generation+1)
	}
	for round := range 4 {
		f.requireFinalOffer(grant, round, finalActions, fmt.Sprintf("final existing decisions used %d/4", round))
		blocker := 60 + round
		f.reportTriage(grant, existingTriageResult(t, []int{blocker}, []int{}))
		f.pass()
		f.publishExistingWait(true)
		f.pass()
		f.pass()
		f.phase(WaitBlockers)
		f.noGrant()
		f.requireTriageCompletion(grant.Generation, true)
		if round == 1 {
			f.restartWithDependencies()
		}
		f.closePrerequisite(blocker)
		f.publishExistingWait(false)
		f.pass()
		grant = stopNextAuthor(grant.Generation + 1)
	}

	f.requireFinalOffer(grant, 4, "`maintainer`", "final existing decisions used 4/4")
	f.reportTriage(grant, existingTriageResult(t, []int{64}, []int{}))
	f.restartWithDependencies()
	for range 7 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	f.requireStopHold(hold, finalLinkLimitRefusal)
	f.requirePrerequisiteLinks(60, 61, 62, 63)
	f.requireNoTriageFiling()

	hold.labels = nil
	f.now = f.now.Add(time.Second)
	for range 4 {
		f.pass()
	}
	f.now = f.now.Add(time.Second)
	next := stopNextAuthor(grant.Generation + 1)
	f.requireFinalOffer(next, 0, finalActions, "final existing decisions used 0/4")
}

// Reject retrying final triage after a refusal, including after restart.
func TestWorkItemFinalTriageRefusedLink(t *testing.T) {
	f, hold, grant := setupFinalTriage(t, "generation", "author")
	f.gh.missing[successor] = true
	f.reportTriage(grant, existingTriageResult(t, []int{successor}, []int{}))
	f.requireExistingHold(grant.Generation, hold, "endpoint #52 is missing")
	f.restartWithDependencies()
	f.requireExistingHold(grant.Generation, hold, "endpoint #52 is missing")
	f.requireAttempts(int(grant.Generation))
	f.requirePrerequisiteLinks()
	f.requireNoTriageFiling()
}

// Reject dispatching an oversized final brief or omitting the limits from
// the stop hold that replaces it.
func TestWorkItemFinalTriageOversizedBrief(t *testing.T) {
	f := setup(t, "[work]\ntriages = 0\n")
	hold := f.setupStopHolds()
	handovers := f.oversizedHandovers("retry")
	f.settleHistoricalStop(implementer, "prerequisite", "", nil)
	for range 4 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	f.requireAttempts(handovers + 1)
	f.requireStopHold(hold, oversizedTriageReason, "ordinary slots used 0/0", "final existing decisions used 0/4")
}

// Reject relying on the template enum, checking only scope actions, or
// settling a valid but unoffered result without recording its refusal.
func TestWorkItemFinalTriageRefusesUnofferedActions(t *testing.T) {
	const draft = `{"title":"Recover worker","body":"**Done when:** A stopped worker starts again.","workflow":null,"blocked_by":[],"defect":"none","defect_pull_request":null}`
	for _, tc := range []struct {
		action, result, refusal string
		replacement             bool
	}{
		{"retry", retryDecision, "", false},
		{"task", `{"action":"task","reason":"Recovery must land first.","guidance":"Retry after recovery lands.","draft":` + draft + `,"mode":"plan"}`, "does not permit filing a new prerequisite", false},
		{"design", `{"action":"design","reason":"Recovery must be designed first.","draft":` + draft + `}`, "does not permit filing a new prerequisite", false},
		{"redo", strings.Replace(redoDecision, `"pr_disposition":null`, `"pr_disposition":"keep"`, 1), "", true},
		{"split", fmt.Sprintf(twoPartSplit, `"close"`), "", false},
		{"close_issue", `{"action":"close_issue","reason":"The issue is obsolete.","evidence":"The current check already exercises recovery."}`, "", false},
		{"change", strings.Replace(redoDecision, `"action":"redo"`, `"action":"change"`, 1), "", true},
	} {
		t.Run(tc.action, func(t *testing.T) {
			// Generation two has ordinary slots left, so an unoffered split
			// passes the bounds check. The planner stop has neither a plan nor a PR.
			f, hold, grant := setupFinalTriage(t, "generation", "planner")
			if tc.replacement {
				files := map[string][]byte{"replacement.md": []byte(replacementText)}
				if _, err := f.leases.RecordRoundFiles(t.Context(), "worker", grant.ID, grant.Generation, 1, files); err != nil {
					t.Fatal(err)
				}
			}
			f.reportTriage(grant, tc.result)
			for range 7 {
				f.pass()
				f.noGrant()
			}
			refusal := tc.refusal
			if refusal == "" {
				refusal = "Triage choice `" + tc.action + "` was not offered in the grant."
			}
			_, item := f.phase(WaitMaintainer)
			f.requireStopHold(hold, refusal)
			f.requirePrerequisiteLinks()
			f.requireNoTriageFiling()
			if len(item.TriageDecisions) != 1 || !strings.Contains(item.TriageDecisions[0].Progress.Refusal, refusal) ||
				len(item.IssueRewrites) != 0 || f.repo.closes != 0 {
				t.Fatalf("unexpected effects for refused choice: decisions %+v, rewrites %+v, closes %d",
					item.TriageDecisions, item.IssueRewrites, f.repo.closes)
			}
		})
	}
}
