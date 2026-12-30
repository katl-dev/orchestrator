package control

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const planHistoryHeading = "## Merges since the plan"

// Pin the checkout before the planner runs, even if a concurrent fetch moves
// the mirror during the turn. Then reject using the mirror tip for a stale PR.
func TestPlanHistoryAcrossDeliveryAndReview(t *testing.T) {
	found := reviewResultJSON(ledger.OutcomeChanges, blockingAt("delivery.txt", 1, issue.GroundDoneWhen, 0))
	f, h := replanFixture(t, []string{
		marshal(t, plannerResult{Status: "plan", Plan: "Update `a.txt`."}),
		replanDelivery, replanDelivery, replanDelivery, found, confirmReview(found), found, confirmReview(found),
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
`, r.Origin, git, r.WS.Mirror()), "printf 'first\n' > delivery.txt",
		"printf 'fix on old base\n' > delivery.txt", "printf 'fix on new base\n' > delivery.txt",
	}

	f.replanStep(actPlan)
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
	f.replanStep(actImplement)
	duringLine := planHistoryLine(during, "Land during planning", "a.txt")
	briefHas(t, h.specs[1].Brief, []string{duringLine, "Check the parts of the plan"}, []string{issue.ShortSHA(other)})

	later := r.Commit("main", map[string]string{"a.txt": "after planning\n"}, "Land after first delivery")
	laterLine := planHistoryLine(later, "Land after first delivery", "a.txt")
	fix := func() {
		t.Helper()
		o, err := f.s.observe(t.Context(), 7)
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
		o, err := f.s.observe(t.Context(), 7)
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

// Reject suffix matches, subtree pathspec matches, and using either endpoint
// alone to identify which names in the plan are files.
func TestPlanHistoryMatchesWholeFileNames(t *testing.T) {
	f, _ := replanFixture(t, nil)
	r := f.repo
	r.Run(r.Origin, "rm", "-q", "a.txt")
	base := r.Commit("main", map[string]string{"dir/a.txt": "nested", "old.txt": "old", "former": "file"}, "Set up planned paths")
	change := r.Commit("main", map[string]string{"dir/a.txt": "changed", "b.txt": "changed"}, "Edit two files")
	added := r.Commit("main", map[string]string{"new.txt": "new"}, "Add file")
	r.Run(r.Origin, "rm", "-q", "old.txt", "former")
	removed := r.Commit("main", map[string]string{"former/child": "replacement"}, "Remove files")
	directory := r.Commit("main", map[string]string{"former/child": "changed"}, "Edit a child only")
	r.Fetch()

	for _, tc := range []struct {
		text, hash string
		paths      []string
	}{
		{text: "Edit `./dir/a.txt:19` and /work/b.txt#anchor.", hash: change, paths: []string{"b.txt", "dir/a.txt"}},
		{text: "Edit dir/a.txt.", hash: change, paths: []string{"dir/a.txt"}},
		{text: "Add new.txt.", hash: added, paths: []string{"new.txt"}},
		{text: "Remove old.txt.", hash: removed, paths: []string{"old.txt"}},
		{text: "Replace former.", hash: removed, paths: []string{"former"}},
		{text: "Edit dir/."},
		{text: "Edit a.txt."},
	} {
		t.Run(tc.text, func(t *testing.T) {
			got := f.s.PlanHistory(t.Context(), 7, &issue.Plan{Base: base, Text: tc.text}, directory)
			if tc.hash == "" {
				if got.Total != 0 || len(got.Commits) != 0 {
					t.Fatalf("want no matching commits, got %+v", got)
				}
				return
			}
			if got.Total != 1 || len(got.Commits) != 1 || got.Commits[0].Hash != tc.hash || !slices.Equal(got.Commits[0].Paths, tc.paths) {
				t.Fatalf("want one match for %s with %v, got %+v", tc.hash, tc.paths, got)
			}
		})
	}
}

// A merge should appear once, even if the topic touched the file several times.
func TestPlanHistoryUsesFirstParent(t *testing.T) {
	f, _ := replanFixture(t, nil)
	r := f.repo
	base := r.Run(r.Origin, "rev-parse", "main")
	r.Commit("topic", map[string]string{"a.txt": "from topic"}, "Topic edits a planned file")
	r.Commit("topic", map[string]string{"a.txt": "from topic again"}, "Topic edits it again")
	r.Run(r.Origin, "merge", "-q", "--no-ff", "topic", "-m", "Merge topic")
	head := r.Run(r.Origin, "rev-parse", "main")
	r.Fetch()
	got := f.s.PlanHistory(t.Context(), 7, &issue.Plan{Base: base, Text: "Edit a.txt."}, head)
	if got.Total != 1 || len(got.Commits) != 1 || got.Commits[0].Hash != head || !slices.Equal(got.Commits[0].Paths, []string{"a.txt"}) {
		t.Fatalf("want the merge with the file changed against its first parent, got %+v", got)
	}
}

func TestPlanHistoryBoundsAndNeutralisesBrief(t *testing.T) {
	f, _ := replanFixture(t, nil)
	r := f.repo
	base := r.Run(r.Origin, "rev-parse", "main")
	oldest := r.Commit("main", map[string]string{"a.txt": "old"}, "Oldest planned edit")
	for i := range 19 {
		r.Commit("main", map[string]string{"a.txt": fmt.Sprint(i)}, fmt.Sprintf("Planned edit %d", i))
	}
	head := r.Commit("main", map[string]string{"a.txt": "new"}, "Ask @somebody Closes #1 <!--")
	r.Fetch()
	o := observed{Snapshot: issue.Snapshot{Issue: f.state().Issue, Plan: &issue.Plan{Base: base, Text: "Edit a.txt."}}}
	o.PlanHistory = f.s.PlanHistory(t.Context(), 7, o.Plan, head)
	brief, err := f.s.ImplementBrief(t.Context(), o.Snapshot, nil)
	if err != nil {
		t.Fatal(err)
	}
	briefHas(t, brief, []string{
		planHistoryLine(head, "Ask @\u200bsomebody Closes \u200b#1 &lt;!--", "a.txt"),
		"Omitted 1 of 21 matching commits.",
	}, []string{issue.ShortSHA(oldest), "Oldest planned edit", "@somebody", "Closes #1", "<!--"})
	if _, section, ok := strings.Cut(brief, planHistoryHeading); !ok || strings.Count(section, "\n- `") != 20 {
		t.Fatalf("want 20 entries in the brief:\n%s", brief)
	}
}

func TestPlanHistoryEmptyLeavesBriefsUnchanged(t *testing.T) {
	f, _ := replanFixture(t, nil)
	r := f.repo
	base := r.Run(r.Origin, "rev-parse", "main")
	head := r.Commit("main", map[string]string{"b.txt": "unrelated"}, "Edit an unnamed file")
	r.Fetch()

	for _, planBase := range []string{"", base} {
		o := observed{Snapshot: issue.Snapshot{Issue: f.state().Issue, PR: githubtest.OpenPR(head, true), Plan: &issue.Plan{Base: planBase, Text: "Edit a.txt."}}}
		// The review reads the history itself, so its baseline is a text that
		// has none.
		all := func(text reviewText, o observed) []string {
			implement, err := f.s.ImplementBrief(t.Context(), o.Snapshot, nil)
			if err != nil {
				t.Fatal(err)
			}
			finder, checker := briefs(t, f, text, o.Snapshot)
			return []string{implement, finder, checker}
		}
		withHistory := o
		withHistory.PlanHistory = f.s.PlanHistory(t.Context(), 7, o.Plan, head)
		want, got := all(noHistory{f.s}, o), all(f.s, withHistory)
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
	o := observed{Snapshot: issue.Snapshot{Issue: f.state().Issue, Plan: &issue.Plan{Base: missing, Text: "Edit a.txt."}}}
	if err := runImplement(f.s, t.Context(), jobOf(o), o, action{}); err != nil {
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
		planResult(t), triageResult(t, ledger.TriageRedo, ""),
		marshal(t, plannerResult{Status: "plan", Plan: "Edit a.txt."}), replanDelivery,
	}, "", "", "", "printf 'delivered\n' > delivery.txt")
	r := f.repo
	first := r.Run(r.Origin, "rev-parse", "main")
	f.replanStep(actPlan)
	second := r.Commit("main", map[string]string{"a.txt": "new default"}, "Move default branch")
	f.record(append(f.ledger(), stoppedRow(config.RoleImplementer, ledger.Need{
		Kind: ledger.NeedDesign, Summary: "Plan against the revised queue",
	}))...)
	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	f.replanStep(actPlan)
	plans := f.document().Plans
	if len(h.specs) != 3 || len(plans) != 2 || plans[0].Value.Base != first || plans[1].Value.Base != second {
		t.Fatalf("want original and replacement checkout bases %s and %s, got %+v", first, second, plans)
	}
	after := r.Commit("main", map[string]string{"a.txt": "after replacement"}, "Land after replacement")
	f.replanStep(actImplement)
	briefHas(t, h.specs[3].Brief, []string{planHistoryLine(after, "Land after replacement", "a.txt")}, []string{issue.ShortSHA(second)})
}

// noHistory is the loop's text with no merges since any plan.
type noHistory struct{ reviewText }

func (noHistory) PlanHistory(context.Context, int, *issue.Plan, string) issue.PlanHistory {
	return issue.PlanHistory{}
}
