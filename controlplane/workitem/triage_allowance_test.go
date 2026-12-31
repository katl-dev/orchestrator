package workitem

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

// Reject charging only successful decisions, renewing slots on restart, or
// restoring a fresh split depth when the maintainer releases the item.
func TestWorkItemTriageAllowanceFromGrants(t *testing.T) {
	for _, outcome := range []measures.Outcome{measures.OutcomeDone, measures.OutcomeFailed} {
		t.Run(string(outcome), func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			origin := filing.IssueOrigin{Key: "90/part", FilingOrigin: issues.FilingOrigin{Generation: 1, SplitDepth: 2}}
			f.repo.issueAuthor = github.Actor{ID: botAccount}
			marker := origin.Marker()
			if outcome == measures.OutcomeFailed {
				legacy := base64.StdEncoding.EncodeToString([]byte(`{"version":1,"key":"90/part","generation":1,"terminal":true}`))
				marker = "<!-- " + issues.ToolPrefix + ":" + filing.OriginKind + " " + legacy + " -->"
			}
			f.repo.issueBody = "Deliver the second part.\n\n" + marker
			requireGrant := func(g controlplane.LeaseGrant, used int) {
				t.Helper()
				a, err := f.store.Attempt(t.Context(), g.ID)
				want := controlplane.TriageLimits{OriginKey: origin.Key, Origin: origin.FilingOrigin, OrdinaryUsed: used, OrdinaryLimit: 2}
				if err != nil || a.Triage == nil || a.Triage.Limits == nil || *a.Triage.Limits != want {
					t.Fatalf("grant %d triage input = %+v, want limits %+v (error %v)", g.Generation, a.Triage, want, err)
				}
				d := triageDecision{Input: a.Triage}
				if err := d.checkTriageBounds("task"); err != nil {
					t.Fatalf("depth limit prevented filing a prerequisite: %v", err)
				}
				if err := d.checkTriageBounds("split"); err == nil || !strings.Contains(err.Error(), "split depth 2") ||
					strings.Contains(g.Brief, "`split`") {
					t.Fatalf("terminal grant offered division: %v\n%s", err, g.Brief)
				}
			}
			stopAuthor := func(generation int64) {
				t.Helper()
				g := f.grant(implementer, generation)
				f.sync(reportStop(t, g, "prerequisite", ""))
				f.pass()
				f.pass()
				f.pass()
			}
			first := f.triageWorkStop()
			requireGrant(first, 0)
			f.reportTriage(first, retryDecision)
			f.pass()
			stopAuthor(4)
			second := f.grant(triager, 5)
			requireGrant(second, 1)
			next := int64(6)
			if outcome == measures.OutcomeDone {
				f.reportTriage(second, retryDecision)
				f.pass()
				stopAuthor(next)
				next++
				final := f.grant(triager, next)
				attempt, err := f.store.Attempt(t.Context(), final.ID)
				if err != nil || attempt.Triage == nil || attempt.Triage.Mode != controlplane.TriageFinal ||
					attempt.Triage.Limits == nil || attempt.Triage.Limits.OrdinaryUsed != 2 {
					t.Fatalf("final triage input = %+v (error %v)", attempt.Triage, err)
				}
				f.endTriageFailed(final)
				next++
			} else {
				f.sync(controlplane.AttemptReport{
					ID:         second.ID,
					Generation: second.Generation,
					Result:     &controlplane.AttemptResult{Outcome: outcome},
				})
			}
			f.restart()
			for range 7 {
				f.pass()
				f.noGrant()
			}
			_, item := f.phase(WaitMaintainer)
			if item.FilingOrigin == nil || *item.FilingOrigin != origin {
				t.Fatalf("stored origin = %+v, want %+v", item.FilingOrigin, origin)
			}
			f.requireStopHold(gh, "ordinary slots used 2/2", "filing generation 1/2", "split depth 2/2")

			gh.labels = nil
			f.repo.issueBody = "Deliver the second part with the retry guidance."
			f.now = f.now.Add(time.Second)
			f.restart()
			f.pass()
			f.pass()
			f.now = f.now.Add(time.Second)
			stopAuthor(next)
			requireGrant(f.grant(triager, next+1), 0)
		})
	}
}

// Reject raising a second hold when the author stops during a hand-added hold,
// or keeping prior ordinary charges when the maintainer releases either label.
func TestWorkItemTriageAllowanceAfterManualRelease(t *testing.T) {
	for _, tc := range []struct {
		name          string
		onPR          bool
		stopWhileHeld bool
	}{
		{name: "issue"},
		{name: "pull request", onPR: true},
		{name: "stop during issue hold", stopWhileHeld: true},
		{name: "stop during pull request hold", onPR: true, stopWhileHeld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t)
			gh := holdtest.NewGitHub()
			var err error
			f.decisions, err = decisions.New(f.store, gh, nil, decisions.Config{Prefix: issues.ToolPrefix, Now: func() time.Time { return f.now }})
			if err != nil {
				t.Fatal(err)
			}
			first := f.triageWorkStop()
			stop := func(author controlplane.LeaseGrant) {
				f.sync(reportStop(t, author, "prerequisite", ""))
				for range 3 {
					f.pass()
				}
			}
			f.reportTriage(first, retryDecision)
			f.pass()
			stop(f.grant(implementer, 4))
			f.reportTriage(f.grant(triager, 5), retryDecision)
			f.pass()
			author := f.grant(implementer, 6)

			const pr = 42
			f.repo.prs = []github.PR{{Number: pr, State: "OPEN", HeadOID: deliveryHead, Author: github.Actor{ID: botAccount}}}
			number := issueNumber
			if tc.onPR {
				number = pr
				f.repo.prs[0].Labels = []string{issues.ActionNeededLabel}
			} else {
				f.repo.liveLabels = map[string]github.Attribution{issues.ActionNeededLabel: {}}
			}
			gh.IssueLabels[number] = []string{issues.ActionNeededLabel}
			f.pass()
			f.phase(WaitMaintainer)
			if tc.stopWhileHeld {
				stop(author)
				f.noGrant()
				holds, err := decisions.ListHolds(t.Context(), f.store)
				if err != nil || len(holds) != 1 || holds[0].Category != decisions.HoldManual {
					t.Fatalf("holds after the author stopped = %+v (error %v), want one manual hold", holds, err)
				}
			}
			f.restart()
			f.pass()
			f.now = f.now.Add(time.Second)
			delete(gh.IssueLabels, number)
			delete(f.repo.liveLabels, issues.ActionNeededLabel)
			f.repo.prs[0].Labels = nil
			f.pass()
			f.pass()
			if !tc.stopWhileHeld {
				stop(author)
			}
			grant := f.grant(triager, 7)
			a, err := f.store.Attempt(t.Context(), grant.ID)
			if err != nil || a.Triage == nil || a.Triage.Limits == nil || a.Triage.Limits.OrdinaryUsed != 0 {
				t.Fatalf("post-release grant input = %+v (error %v)", a.Triage, err)
			}
			if len(gh.Posted) != 0 || gh.LabelAdds != 0 {
				t.Fatalf("manual hold published comments %v or added %d labels", gh.Posted, gh.LabelAdds)
			}
		})
	}
}

// Reject routing a stopped journey planner as ordinary work on a legacy
// closed WorkItem whose origin already reached both bounds.
func TestClosedJourneySpecRecoversTriageOrigin(t *testing.T) {
	for _, source := range []string{"legacy footer", "retained filing"} {
		t.Run(source, func(t *testing.T) {
			f := setup(t, journeyLabels)
			gh := f.setupStopHolds()
			f.markedHead(true)
			origin := filing.IssueOrigin{Key: "90/part", FilingOrigin: issues.FilingOrigin{Generation: 2, SplitDepth: 2}}
			f.repo.issueAuthor = github.Actor{ID: botAccount}
			f.repo.issueBody = "Deliver the terminal part."
			if source == "legacy footer" {
				legacy := base64.StdEncoding.EncodeToString([]byte(`{"version":1,"key":"90/part","generation":2,"terminal":true}`))
				f.repo.issueBody += "\n\n<!-- " + issues.ToolPrefix + ":" + filing.OriginKind + " " + legacy + " -->"
			} else {
				f.attachWorkflowFiler()
				_, err := f.store.Write(t.Context(), controlplane.Key{Kind: controlplane.Filing, ID: "90"}, controlplane.Change{
					Phase: string(filing.Filed),
					Cause: "filing checkpointed",
					Data:  json.RawMessage(`{"drafts":{"part":{"standing":7,"origin":{"generation":2,"split_depth":2}}}}`),
				})
				if err != nil {
					t.Fatal(err)
				}
			}
			f.pass()
			plan := f.grant(planner, 1)
			f.sync(reportStop(t, plan, "design", ""))
			f.restart()
			for range 7 {
				f.pass()
				f.noGrant()
			}
			_, item := f.phase(Done)
			if item.FilingOrigin == nil || *item.FilingOrigin != origin {
				t.Fatalf("stored closed item origin = %+v, want %+v", item.FilingOrigin, origin)
			}
			f.requireStopHold(gh, "filing generation limit prevents ordinary triage", "split depth 2/2")
		})
	}
}

// Reject treating an explicit zero as a request for the default allowance.
func TestWorkItemTriageZeroSlots(t *testing.T) {
	f := setup(t, "[work]\ntriages = 0\n")
	gh := f.setupStopHolds()
	f.pass()
	a := f.grant(planner, 1)
	f.sync(reportStop(t, a, "prerequisite", ""))
	f.pass()
	f.pass()
	final := f.grant(triager, 2)
	f.requireFinalOffer(final, 0, finalActions, "ordinary slots used 0/0")
	// Missing required role fields leaves no decision for the controller to apply.
	f.reportTriage(final, `{"action":"existing","reason":"The named work must land first."}`)
	for range 7 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	f.requireAttempts(2)
	f.requireStopHold(gh, "Final triage ended without a usable decision.", "ordinary triage allowance (work.triages) is exhausted", "ordinary slots used 0/0")
}

// Reject conflating the filing and division bounds on a final grant.
func TestFinalTriageDivisionAtGenerationLimit(t *testing.T) {
	origin := issues.FilingOrigin{Generation: issues.MaxFilingGeneration, SplitDepth: 1}
	facts := Facts{
		filingOrigin: filing.IssueOrigin{Key: "90/part", FilingOrigin: origin},
		triageLimit:  2,
	}
	stop := facts.resolveStop(workStop{phase: ToTriage}, 0)
	want := controlplane.TriageLimits{OriginKey: "90/part", Origin: origin, OrdinaryLimit: 2}
	if stop.phase != ToTriage || !stop.grantTriager || stop.triageMode != controlplane.TriageFinal ||
		stop.triageBound == nil || *stop.triageBound != want {
		t.Fatalf("generation bound = %+v", stop)
	}
	for _, mode := range []controlplane.TriageMode{controlplane.TriageFinal, controlplane.TriageRestricted} {
		d := triageDecision{Input: &controlplane.TriageInput{Mode: mode, Limits: stop.triageBound}}
		if err := d.checkTriageBounds("split"); err != nil {
			t.Fatalf("eligible %s split at generation two: %v", mode, err)
		}
		if err := d.checkTriageBounds("task"); err == nil {
			t.Fatalf("%s grant permits a fresh prerequisite at generation two", mode)
		}
	}
}

// The final router owns grants of its own. Seed those grants to exercise the
// retained ledger and the refusal path without applying either decision.
func TestWorkItemTriageChargesRefusedDivision(t *testing.T) {
	for _, mode := range []controlplane.TriageMode{controlplane.TriageFinal, controlplane.TriageRestricted} {
		t.Run(string(mode), func(t *testing.T) {
			f := setup(t)
			gh := f.setupStopHolds()
			limits := controlplane.TriageLimits{
				OriginKey:     "90/terminal",
				Origin:        issues.FilingOrigin{Generation: 2, SplitDepth: 2},
				OrdinaryLimit: 2,
			}
			record := func(mode controlplane.TriageMode, result string, progress triageProgress) {
				t.Helper()
				input := &controlplane.TriageInput{Stop: "stop", Mode: mode, Limits: &limits}
				a, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{WorkItem: f.key.ID, Role: triager, Triage: input})
				if err != nil {
					t.Fatal(err)
				}
				if _, ok, err := f.store.EndAttempt(t.Context(), a.ID, controlplane.AttemptResult{
					Outcome: measures.OutcomeDone,
					Body:    json.RawMessage(result),
				}); err != nil || !ok {
					t.Fatalf("end triage: %t, %v", ok, err)
				}
				if ok, err := f.store.SettleApplied(t.Context(), a.ID); err != nil || !ok {
					t.Fatalf("settle triage: %t, %v", ok, err)
				}
				if err := recordTriageDecision(t.Context(), f.store, issueNumber, triageDecision{
					Generation: a.Generation,
					Input:      input,
					Result:     json.RawMessage(result),
					Progress:   progress,
				}); err != nil {
					t.Fatal(err)
				}
			}
			record(controlplane.TriageFinal, `{"action":"existing"}`, triageProgress{Superseded: true, Refusal: "Link refused."})
			limits.FinalLinksUsed++
			record(mode, `{"action":"split"}`, triageProgress{})
			f.restart()
			for range 7 {
				f.pass()
				f.noGrant()
			}
			f.phase(WaitMaintainer)
			f.requireStopHold(gh, "split depth 2 does not permit division", "ordinary slots used 1/2", "final existing decisions used 1/4")
		})
	}
}

// Reject dropping a charge when settlement refuses the answer before it
// can enter the application ledger.
func TestWorkItemTriageChargesDivisionRefusedAtSettlement(t *testing.T) {
	f := setup(t)
	limits := controlplane.TriageLimits{OrdinaryLimit: 2}
	a, err := f.store.GrantAttempt(t.Context(), controlplane.Grant{
		WorkItem: f.key.ID,
		Role:     triager,
		Triage:   &controlplane.TriageInput{Mode: controlplane.TriageFinal, Limits: &limits},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := f.store.EndAttempt(t.Context(), a.ID, controlplane.AttemptResult{
		Outcome: measures.OutcomeDone,
		Body:    json.RawMessage(`{"action":"split"}`),
	}); err != nil || !ok {
		t.Fatalf("end triage: %t, %v", ok, err)
	}
	if ok, err := f.store.SettleFailed(t.Context(), a.ID); err != nil || !ok {
		t.Fatalf("refuse triage: %t, %v", ok, err)
	}
	f.restart()
	attempts, err := f.store.WorkItemAttempts(t.Context(), f.key.ID)
	if err != nil {
		t.Fatal(err)
	}
	facts := Facts{Attempts: attempts, triageLimit: 2}
	if got := facts.triageLimits(); got.OrdinaryUsed != 1 || got.FinalLinksUsed != 0 {
		t.Fatalf("refused split limits = %+v", got)
	}
}
