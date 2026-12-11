package control

import (
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// TestAcceptDesignIssueInOnePass accepts #171 through its last kept step, 12a
// (#195), whose Done-when is:
//
// “Kindling records every attempt under the role that ran it, as the steps
// state; `kindling/README.md` describes it.”
//
// With the fake harness, one pass through kindling's loop records the
// designer's attempt as `designer`, names the linked work in its brief, sends a
// CI failure to the fixer, merges the green head without a review, and fails a
// round whose change is outside the designer's paths, reporting them to the
// designer.
func TestAcceptDesignIssueInOnePass(t *testing.T) {
	t.Run("merges green without review", func(t *testing.T) {
		f, h := newDesign(t, designResult(t))
		f.s.config().Slots = 1
		f.add(github.Issue{Number: 9, Title: "Withheld dependant", User: github.User{Login: "outsider"}})
		f.add(github.Issue{Number: 10, State: "closed", Title: "Closed predecessor"})
		f.add(github.Issue{Number: 11, Title: "Open dependant"})
		f.edit(func(st *ghState) {
			st.TrackPR = true
			st.Edges = map[int][]int{9: {7}, 11: {7}}
			st.RenderedWork = map[string]any{
				"author":   map[string]string{"login": "me"},
				"bodyHTML": `<a href="https://github.com/o/r/issues/10">#10</a>`,
			}
		})

		// The designer, not the implementer, writes the change.
		if next := f.next(); next.kind != actImplement {
			t.Fatalf("next = %s (%s), want implement", next.kind, next.reason)
		}
		f.must()
		f.s.jobs.Wait()
		var roles []string
		for _, a := range f.ledger() {
			roles = append(roles, a.Role)
		}
		if !strings.Contains(strings.Join(roles, " "), config.RoleDesigner) || strings.Contains(strings.Join(roles, " "), config.RoleImplementer) {
			t.Fatalf("ledger roles %q, want the designer only", roles)
		}
		pr := f.state().PR
		if pr == nil || pr.State != "open" {
			t.Fatalf("designer's change has no open pull request: %+v", pr)
		}
		briefHas(t, h.readBrief(t, 1), []string{
			"## Linked work",
			"o/r#11 (issue, open; dependant) Open dependant",
			"o/r#10 (issue, closed; outbound reference) Closed predecessor",
		}, []string{"Withheld dependant"})

		// A failed CI run goes to the fixer, on that head, not back to the designer.
		f.edit(func(st *ghState) { st.CIConclusion = "failure" })
		next := f.next()
		if next.kind != actFix || next.fix == nil || next.fix.head != pr.Head.SHA {
			t.Fatalf("CI failure: next = %s (%s) %+v, want the fixer on head %s", next.kind, next.reason, next.fix, pr.Head.SHA)
		}

		// Once green, the head merges although the review on it rejects it, and
		// no model runs for the merge.
		f.edit(func(st *ghState) { st.CIConclusion = "success" })
		f.seedReview(Review{Head: pr.Head.SHA, Verdict: outcomeChanges, Profile: "codex/sol/medium"})
		if next := f.next(); next.kind != actMerge {
			t.Fatalf("green head: next = %s (%s), want merge", next.kind, next.reason)
		}
		calls := h.calls
		f.must()
		f.s.jobs.Wait()
		if st := f.state(); !merged(st) || st.MergedSHA != pr.Head.SHA {
			t.Errorf("design pull request was not merged at its head: merged sha %q, writes %q", st.MergedSHA, st.Writes)
		}
		if h.calls != calls {
			t.Errorf("the merge ran a model %d more times", h.calls-calls)
		}
	})

	t.Run("change outside paths fails the round", func(t *testing.T) {
		f, h := newDesign(t, designResult(t))
		f.s.config().Slots = 1
		// The designer always writes docs/design.md.
		f.s.config().Roles[config.RoleDesigner] = config.RoleSpec{Profiles: []string{"two/c/low"}, Paths: []string{"AGENTS.md"}}
		// The designer writes another file in its second round, so that the
		// reports differ and the attempt ends as failed checks, not no progress.
		f.s.harnesses = map[string]agent.Harness{"two": &straysHarness{h}}
		f.s.config().Limits.Attempts, f.s.config().Limits.Rounds = 1, 2

		if next := f.next(); next.kind != actImplement {
			t.Fatalf("next = %s (%s), want implement", next.kind, next.reason)
		}
		f.must()
		f.s.jobs.Wait()

		last := f.lastAttempt(config.RoleDesigner)
		if last.Outcome != outcomeChecksFailed || branchPushed(f) {
			t.Fatalf("ledger %q, pushed %v; want a designer attempt that failed its checks without a push", f.outcomes(), branchPushed(f))
		}
		if h.calls != 2 {
			t.Fatalf("designer ran %d times, want a second round", h.calls)
		}
		briefHas(t, h.readBrief(t, 2), []string{"docs/design.md"}, nil)

		next := f.next()
		if next.kind != actTriage || !next.final || !strings.Contains(next.reason, "designer attempt") {
			t.Errorf("after the limit: next = %s (%s), want a final triage naming designer attempts", next.kind, next.reason)
		}
	})
}

// straysHarness is the designer that writes docs/design.md and, from its
// second round, one more file, both outside the paths the test allows.
type straysHarness struct{ *designerHarness }

func (h *straysHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	launch, err := h.designerHarness.Prepare(spec)
	if err != nil {
		return launch, err
	}
	script := "mkdir -p docs && printf 'a design\\n' > docs/design.md\n"
	if h.calls > 1 {
		script += fmt.Sprintf("printf 'more\\n' > docs/round-%d.md\n", h.calls)
	}
	launch.Argv = []string{"bash", "-ec", script + "printf 'done\\n'"}
	return launch, nil
}
