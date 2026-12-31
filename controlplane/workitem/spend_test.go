package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/holdtest"
	"github.com/katl-dev/orchestrator/issues"
)

type spendIssueSource struct {
	issueSource // Only cached issue and pull request reads are needed.
	snapshot    github.Issue
	err         error
	knownErr    error
	pr          github.PR
	prErr       error
}

func (s spendIssueSource) Issue(context.Context, int) (github.Issue, error) {
	return s.snapshot, s.err
}

func (s spendIssueSource) KnownIssue(context.Context, int) (github.Issue, error) {
	return s.snapshot, s.knownErr
}

func (s spendIssueSource) PR(_ context.Context, number int) (github.PR, error) {
	if number != s.pr.Number {
		return github.PR{}, errors.New("unexpected pull request read")
	}
	return s.pr, s.prErr
}

func writeSpendItem(t *testing.T, store *controlplane.Store, item itemRecord) {
	t.Helper()
	data, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Write(t.Context(), controlplane.IssueKey(item.Issue), controlplane.Change{
		Phase: "admitted",
		Data:  data,
		Cause: "admitted",
	}); err != nil {
		t.Fatal(err)
	}
}

func TestSpendCap(t *testing.T) {
	// Reject default caps, case-sensitive labels, any-plan-ever risk and
	// a non-nil but empty risk list. Resolve only WorkItems with valid config.
	// Reject caps for finished work and individual reads of evicted closed
	// issues, while permitting caps again when a reopen is observed.
	readErr := errors.New("issue unavailable")
	prReadErr := errors.New("pull request unavailable")
	unexpectedRead := errors.New("unexpected issue read")
	marked := Plan{Generation: 1, Risk: []PlanRisk{{Category: "security", Reason: "parses registry input"}}}
	cleared := Plan{Generation: 2, Risk: []PlanRisk{}}
	for _, tc := range []struct {
		name           string
		noTarget       bool
		noItem         bool
		labels         map[string]github.Attribution
		noRiskLabel    bool
		pr             github.PR
		prErr          error
		pathsRisky     bool
		plans          []Plan
		state          string
		closedObserved bool
		issueErr       error
		knownErr       error
		want           float64
		ok             bool
		wantErr        error
	}{
		{name: "no target", noTarget: true},
		{name: "no WorkItem", noItem: true},
		{name: "ordinary", want: 3, ok: true},
		{name: "risk label", labels: map[string]github.Attribution{"RISK/CHANGE": {}}, want: 9, ok: true},
		{name: "path mark without risk label configured", noRiskLabel: true, pr: github.PR{Number: 42}, prErr: prReadErr, pathsRisky: true, want: 9, ok: true},
		{name: "pull request label", pr: github.PR{Number: 42, Labels: []string{"RISK/CHANGE"}}, want: 9, ok: true},
		{name: "missing pull request", pr: github.PR{Number: 42}, prErr: github.ErrNotFound, want: 3, ok: true},
		{name: "failed pull request read", pr: github.PR{Number: 42}, prErr: prReadErr, wantErr: prReadErr},
		{name: "risky plan", plans: []Plan{marked}, want: 9, ok: true},
		{name: "latest plan clears mark", plans: []Plan{cleared, marked}, want: 3, ok: true},
		{name: "missing issue", issueErr: github.ErrNotFound},
		{name: "failed read", issueErr: readErr, wantErr: readErr},
		{name: "closed issue", state: "CLOSED", plans: []Plan{marked}},
		{name: "observed closure", closedObserved: true, state: "CLOSED"},
		{name: "evicted closed issue", closedObserved: true, knownErr: github.ErrNotFound},
		{name: "reopened issue", closedObserved: true, state: "OPEN", plans: []Plan{marked}, want: 9, ok: true},
		{name: "failed known read", closedObserved: true, knownErr: readErr, wantErr: readErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var store *controlplane.Store
			const number = 21
			if tc.noTarget {
				store = fixtureStore(t)
			} else {
				label := `label = "risk/change"`
				if tc.noRiskLabel {
					label = ""
				}
				store = setup(t, "[work.spend_cap]", "ordinary = 3", "risky = 9", "[risk]", label).store
			}
			if !tc.noItem {
				item := itemRecord{Issue: number, Plans: tc.plans, ClosedObserved: tc.closedObserved}
				if tc.pr.Number != 0 {
					item.HeadRisk = &headRisk{PR: tc.pr.Number, Paths: tc.pathsRisky}
				}
				writeSpendItem(t, store, item)
			}
			source := spendIssueSource{
				snapshot: github.Issue{State: tc.state, Labels: tc.labels},
				err:      tc.issueErr,
				knownErr: tc.knownErr,
				pr:       tc.pr,
				prErr:    tc.prErr,
			}
			// A completed item must avoid an individual lookup after cache
			// eviction, while an item with no observed closure can fetch.
			if tc.noItem || tc.closedObserved {
				source.err = unexpectedRead
			} else {
				source.knownErr = unexpectedRead
			}
			terms, err := SpendTerms(store, source)(t.Context(), number)
			got, ok := terms.Cap, terms.HasCap
			if got != tc.want || ok != tc.ok || !errors.Is(err, tc.wantErr) {
				t.Fatalf("cap = %v, %v, %v, want %v, %v, %v", got, ok, err, tc.want, tc.ok, tc.wantErr)
			}
		})
	}
}

func TestRiskClassSpendHold(t *testing.T) {
	// Reject admission using a single cap for both items, and a hold that
	// stops the fleet instead of the ordinary item at its configured cap.
	f := setup(t, "[work.spend_cap]", "ordinary = 5", "risky = 9")
	ctx := t.Context()
	const riskyIssue = 8
	riskyKey := controlplane.IssueKey(riskyIssue)
	writeSpendItem(t, f.store, itemRecord{
		Issue: riskyIssue,
		Plans: []Plan{{Generation: 1, Risk: []PlanRisk{{Category: "security", Reason: "parses registry input"}}}},
	})
	gh := holdtest.NewGitHub()
	holds, err := decisions.New(f.store, gh, nil, decisions.Config{Prefix: "seter"})
	if err != nil {
		t.Fatal(err)
	}
	pacing, err := budget.New(f.store, fixtureAgents(false), holds, budget.Config{SpendTerms: SpendTerms(f.store, f.repo)})
	if err != nil {
		t.Fatal(err)
	}
	billed, err := f.store.GrantAttempt(ctx, controlplane.Grant{
		WorkItem: "99",
		Role:     implementer,
		Profile:  "fixture/write/medium",
		Runner:   "worker",
		Charged:  []int{issueNumber, riskyIssue},
		Rates:    map[string]agent.Price{"write-model": {Input: 2}},
	})
	if err != nil {
		t.Fatal(err)
	}
	leases := controlplane.NewLeases(f.store, controlplane.LeaseConfig{Admit: pacing.Admits})
	if _, err := leases.RecordUsage(ctx, "worker", billed.ID, billed.Generation, controlplane.UsageSnapshot{
		Sequence: 1,
		Usage:    map[string]agent.Tokens{"write-model": {Input: 6_000_000}},
	}); err != nil {
		t.Fatal(err)
	}
	pass := func() {
		t.Helper()
		if _, err := pacing.Pass(ctx); err != nil {
			t.Fatal(err)
		}
	}
	for range 10 {
		pass()
	}
	if gh.LastID != 1 || gh.LabelAdds != 1 || len(gh.Posted[issueNumber]) != 1 ||
		!slices.Equal(gh.IssueLabels[issueNumber], []string{"seter/action-needed"}) {
		t.Fatalf("expected one hold for the ordinary item: comments=%v labels=%v", gh.Posted, gh.IssueLabels)
	}
	if body := gh.Posted[issueNumber][0].Body; !strings.Contains(body, "$6.00 against its cap of $5.00") {
		t.Fatalf("wrong spend statement: %s", body)
	}
	for _, key := range []controlplane.Key{f.key, riskyKey} {
		if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{
			WorkItem: key.ID,
			Role:     implementer,
			Profile:  "fixture/write/medium",
			Runner:   "worker",
		}}); err != nil {
			t.Fatal(err)
		}
	}
	assertGrant := func(want string) {
		t.Helper()
		answer, err := leases.Sync(ctx, "worker", controlplane.SyncReport{Labels: []string{"fixture"}})
		if err != nil || len(answer.Granted) != 1 || answer.Granted[0].WorkItem != want {
			t.Fatalf("grants = %v, err = %v, want only %s", answer.Granted, err, want)
		}
	}
	assertGrant(riskyKey.ID)
	delete(gh.IssueLabels, issueNumber)
	pass()
	assertGrant(f.key.ID)

	// Late usage can put finished work over the cap. Replaying the pass
	// must never raise another hold for a closed item.
	f.repo.state = "CLOSED"
	if _, err := leases.RecordUsage(ctx, "worker", billed.ID, billed.Generation, controlplane.UsageSnapshot{
		Sequence: 2,
		Usage:    map[string]agent.Tokens{"write-model": {Input: 12_000_000}},
	}); err != nil {
		t.Fatal(err)
	}
	for range 10 {
		pass()
	}
	if gh.LastID != 1 || gh.LabelAdds != 1 {
		t.Fatalf("closed work received a spend hold: comments=%v labels=%v", gh.Posted, gh.IssueLabels)
	}
}

// Reject rebinding a WorkItem's ceiling to a later plan or using its cap
// outcome in place of the fixed-ceiling outcome.
func TestWorkItemSpendAcrossPlans(t *testing.T) {
	f := setup(t)
	ctx := t.Context()
	terms := SpendTerms(f.store, f.repo)
	leases := controlplane.NewLeases(f.store, controlplane.LeaseConfig{SpendTerms: terms})
	if err := leases.Want(controlplane.Job{Grant: controlplane.Grant{
		WorkItem: f.key.ID,
		Role:     implementer,
		Profile:  "fixture/write/medium",
		Charged:  []int{issueNumber},
		Rates:    map[string]agent.Price{"write-model": {Input: 1}},
	}}); err != nil {
		t.Fatal(err)
	}
	answer, err := leases.Sync(ctx, "worker", controlplane.SyncReport{Labels: []string{"fixture"}})
	if err != nil || len(answer.Granted) != 1 {
		t.Fatalf("first grant = %+v, %v", answer.Granted, err)
	}
	grant := answer.Granted[0]
	if _, err := leases.RecordUsage(ctx, "worker", grant.ID, grant.Generation, controlplane.UsageSnapshot{
		Sequence: 1,
		Usage:    map[string]agent.Tokens{"write-model": {Input: 6_000_000}},
	}); err != nil {
		t.Fatal(err)
	}
	expect := func(ceiling float64, outcome issues.SpendOutcome) {
		t.Helper()
		limit, err := terms(ctx, issueNumber)
		if err != nil {
			t.Fatal(err)
		}
		spends, err := f.store.AssessIssueSpend(ctx, map[int]controlplane.SpendTerms{issueNumber: limit})
		spend := spends[issueNumber]
		if err != nil || spend.Dollars != 6 || spend.Outcome != outcome || spend.Ceiling == nil || spend.Ceiling.Amount != ceiling ||
			spend.Ceiling.FirstGrant != grant.ID || spend.Ceiling.InitialAmount != 5 || spend.Ceiling.InitialRisky {
			t.Fatalf("spend = %+v, ceiling = %+v, err = %v, want $6 with ceiling $%g and outcome %v", spend, spend.Ceiling, err, ceiling, outcome)
		}
	}
	recordPlan := func(plan Plan) {
		t.Helper()
		row, err := f.store.Get(ctx, f.key)
		if err != nil {
			t.Fatal(err)
		}
		var item itemRecord
		if err := json.Unmarshal(row.Data, &item); err != nil {
			t.Fatal(err)
		}
		item.Plans = append(item.Plans, plan)
		data, err := json.Marshal(item)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.store.Write(ctx, f.key, controlplane.Change{ExpectedRevision: row.Revision, Phase: row.Phase, Data: data}); err != nil {
			t.Fatal(err)
		}
	}
	recordPlan(Plan{Generation: 1})
	expect(5, issues.AtCeiling)
	recordPlan(Plan{Generation: 2, Risk: []PlanRisk{{Category: "security", Reason: "parses registry input"}}})
	expect(10, issues.BelowLimits)
	recordPlan(Plan{Generation: 3})
	expect(10, issues.BelowLimits)
}
