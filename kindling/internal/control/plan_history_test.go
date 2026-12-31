package control

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const planHistoryHeading = "## Merges since the plan"

// Pin the checkout before the planner runs, even if a concurrent fetch moves
// the mirror during the turn. Then reject using the mirror tip for a stale PR.
func TestPlanHistoryAcrossDeliveryAndReview(t *testing.T) {
	found := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("delivery.txt", 1, issue.GroundDoneWhen, 0))
	f, h := replanFixture(t, []string{
		marshal(t, plannerResult{DecisionOwners: mechanicalOwners, Status: "plan", Plan: "Update `a.txt`."}),
		replanDelivery,
		replanDelivery,
		replanDelivery,
		found,
		jobstest.ConfirmReview(found),
		found,
		jobstest.ConfirmReview(found),
	})
	r := f.repo
	base := r.Run(r.Origin, "rev-parse", "main")
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	h.scripts = []string{
		fmt.Sprintf(`
printf 'during planning\n' > %[1]q/a.txt
%[2]q -C %[1]q add a.txt
GIT_AUTHOR_DATE=2022-01-01T00:00:00Z GIT_COMMITTER_DATE=2022-01-01T00:00:00Z %[2]q -C %[1]q -c user.name=Fixture -c user.email=fixture@example.com commit -qm 'Land during planning'
%[2]q -C %[3]q fetch -q origin
`, r.Origin, git, r.WS.Mirror()),
		"printf 'first\n' > delivery.txt",
		"printf 'fix on old base\n' > delivery.txt",
		"printf 'fix on new base\n' > delivery.txt",
	}

	f.replanStep(decide.ActPlan)
	doc := f.document()
	if len(doc.Plans) != 1 {
		t.Fatalf("expected one plan, planner attempt %+v", doc.Ledger.Last())
	}
	p := doc.Plans[0].Value
	if p.Base != base {
		t.Fatalf("stored plan base %q, want planner checkout %q", p.Base, base)
	}
	during := r.Run(r.Origin, "rev-parse", "main")
	other := r.Commit("main", map[string]string{"b.txt": "unrelated\n"}, "Land unrelated change")
	f.replanStep(decide.ActImplement)
	duringLine := planHistoryLine(during, "Land during planning", "a.txt")
	briefHas(t, h.specs[1].Brief, []string{duringLine, "Check the parts of the plan"}, []string{issue.ShortSHA(other)})

	later := r.Commit("main", map[string]string{"a.txt": "after planning\n"}, "Land after first delivery")
	laterLine := planHistoryLine(later, "Land after first delivery", "a.txt")
	fix := func() {
		t.Helper()
		o, err := f.s.reader.Read(t.Context(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := runImplement(f.s, t.Context(), jobOf(o), o, implementing(&issue.Fix{Head: o.PR.Head.SHA, Asked: true})); err != nil {
			t.Fatal(err)
		}
	}
	fix()
	briefHas(t, h.specs[2].Brief, []string{duringLine}, []string{issue.ShortSHA(later), issue.ShortSHA(other)})

	r.Run(r.Origin, "rebase", "main", issue.BranchName(7))
	r.Run(r.Origin, "checkout", "-q", "main")
	rebased := r.Run(r.Origin, "rev-parse", issue.BranchName(7))
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = rebased })
	fix()
	briefHas(t, h.specs[3].Brief, []string{laterLine + "\n" + duringLine}, []string{issue.ShortSHA(other)})

	for _, risky := range []bool{false, true} {
		o, err := f.s.reader.Read(t.Context(), 7)
		if err != nil {
			t.Fatal(err)
		}
		o.Risk.Label = risky
		start := len(h.specs)
		if err := runReviewJob(f.s, t.Context(), jobOf(o), o, "two/d/low", "two/c/low"); err != nil {
			t.Fatal(err)
		}
		if len(h.specs) != start+2 {
			t.Fatalf("want a review and a checker, got %d launches", len(h.specs)-start)
		}
		for _, spec := range h.specs[start:] {
			briefHas(t, spec.Brief, []string{"The plan predates these commits", laterLine + "\n" + duringLine}, []string{issue.ShortSHA(other)})
		}
	}
}

func planHistoryLine(hash, subject, path string) string {
	return fmt.Sprintf("- `%s` %s `%s`", issue.ShortSHA(hash), subject, path)
}

func TestPlanHistoryEmptyLeavesBriefsUnchanged(t *testing.T) {
	f, _ := replanFixture(t, nil)
	r := f.repo
	base := r.Run(r.Origin, "rev-parse", "main")
	head := r.Commit("main", map[string]string{"b.txt": "unrelated"}, "Edit an unnamed file")
	r.Fetch()

	for _, planBase := range []string{"", base} {
		o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: f.state().Issue, PR: githubtest.OpenPR(head, true), Plan: &issue.Plan{Base: planBase, Text: "Edit a.txt."}}}}
		// The review reads the history itself, so its baseline is a text that
		// has none.
		all := func(text reviewText, o observe.Observation) []string {
			implement, err := briefsFor(f.s).ImplementBrief(t.Context(), o.Snapshot, nil)
			if err != nil {
				t.Fatal(err)
			}
			finder, checker := briefs(t, f, text, o.Snapshot)
			return []string{implement, finder, checker}
		}
		withHistory := o
		withHistory.PlanHistory = f.s.facts.PlanHistory(t.Context(), 7, o.Plan, head)
		want, got := all(noHistory{f.s.facts}, o), all(f.s.facts, withHistory)
		for i := range want {
			if got[i] != want[i] || strings.Contains(got[i], planHistoryHeading) {
				t.Fatalf("plan base %q changed the brief without matching commits:\n%s", planBase, got[i])
			}
		}
	}
}

func TestPlanHistoryFailureStillLaunchesImplementer(t *testing.T) {
	f, h := replanFixture(t, []string{replanDelivery}, "printf 'delivered\n' > delivery.txt")
	var logs bytes.Buffer
	f.logs.capture(&logs, slog.LevelInfo)
	missing := strings.Repeat("f", 40)
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: f.state().Issue, Plan: &issue.Plan{Base: missing, Text: "Edit a.txt."}}}}
	if err := runImplement(f.s, t.Context(), jobOf(o), o, decide.Action{}); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 1 {
		t.Fatalf("want one implementer launch, got %d", len(h.specs))
	}
	briefHas(t, h.specs[0].Brief, []string{"## Plan"}, []string{planHistoryHeading})
	if got := logs.String(); !strings.Contains(got, "level=WARN msg=\"read merges since the plan\" issue=7 base="+missing) {
		t.Errorf("want a history warning naming the issue and base, got %s", got)
	}
}

func TestPlanHistoryReplacementRecordsItsOwnBase(t *testing.T) {
	f, h := replanFixture(t, []string{
		planResult(t),
		triageResult(t, ledger.TriageRedo, ""),
		marshal(t, plannerResult{DecisionOwners: mechanicalOwners, Status: "plan", Plan: "Edit a.txt."}),
		replanDelivery,
	}, "", "", "", "printf 'delivered\n' > delivery.txt")
	r := f.repo
	first := r.Run(r.Origin, "rev-parse", "main")
	f.replanStep(decide.ActPlan)
	second := r.Commit("main", map[string]string{"a.txt": "new default"}, "Move default branch")
	f.record(append(f.ledger(), decidetest.StoppedRow(config.RoleImplementer, ledger.Need{
		Kind:    ledger.NeedDesign,
		Summary: "Plan against the revised queue",
	}))...)
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	f.replanStep(decide.ActPlan)
	plans := f.document().Plans
	if len(h.specs) != 3 || len(plans) != 2 || plans[0].Value.Base != first || plans[1].Value.Base != second {
		t.Fatalf("want original and replacement checkout bases %s and %s, got %+v", first, second, plans)
	}
	after := r.Commit("main", map[string]string{"a.txt": "after replacement"}, "Land after replacement")
	f.replanStep(decide.ActImplement)
	briefHas(t, h.specs[3].Brief, []string{planHistoryLine(after, "Land after replacement", "a.txt")}, []string{issue.ShortSHA(second)})
}

// noHistory is the loop's text with no merges since any plan.
type noHistory struct{ reviewText }

func (noHistory) PlanHistory(context.Context, int, *issue.Plan, string) issue.PlanHistory {
	return issue.PlanHistory{}
}
