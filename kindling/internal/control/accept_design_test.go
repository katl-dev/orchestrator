package control

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// The fake harness checks the designer's linked work and path limits, and
// rejects bypassing design review or choosing the writer's model family.
func TestAcceptReviewedDesignIssue(t *testing.T) {
	t.Run("merges after independent design review", designMergesGreen)

	// A fixer that leaves the link broken ends the attempt: the designer is not
	// given the failed check again, and nothing is pushed.
	t.Run("a fixer that leaves the link broken ends the attempt", func(t *testing.T) {
		f, launched := designFixture(t, false)
		if next := f.next(); next.Kind != decide.ActImplement {
			t.Fatalf("next = %s (%s), want implement", next.Kind, next.Reason)
		}
		f.must()
		f.s.inflight.Wait()

		designer, fixer := f.lastAttempt(config.RoleDesigner), f.lastAttempt(config.RoleFixer)
		if designer.Outcome != ledger.OutcomeChecksFailed || designer.Head != "" || fixer.Outcome == ledger.OutcomeDone {
			t.Fatalf("ledger %q, designer %+v, fixer %+v; want a designer attempt that failed its checks and a fixer that did not finish",
				f.outcomes(), designer, fixer)
		}
		if got := len(launches(*launched, designerText)); got != 1 {
			t.Errorf("the designer ran %d times, want once", got)
		}
		if got := len(launches(*launched, fixerText)); got != 1 {
			t.Errorf("the fixer ran %d times, want once", got)
		}
		if branchPushed(f) || f.writes("POST pulls") != 0 {
			t.Errorf("a change that fails its checks was pushed: writes %q", f.state().Writes)
		}
	})

	t.Run("change outside paths fails the round", func(t *testing.T) {
		f, h := newDesign(t, designResult(t))
		f.s.setSlots(1)
		// The designer always writes docs/design.md.
		f.s.config().Roles[config.RoleDesigner] = config.RoleSpec{Profiles: []string{"two/c/low"}, Paths: []string{"AGENTS.md"}}
		// The designer writes another file in its second round, so that the
		// reports differ and the attempt ends as failed checks, not no progress.
		f.useHarnesses(map[string]agent.Harness{"two": &straysHarness{h}})
		f.s.config().Limits.Attempts, f.s.config().Limits.Rounds = 1, 2

		if next := f.next(); next.Kind != decide.ActImplement {
			t.Fatalf("next = %s (%s), want implement", next.Kind, next.Reason)
		}
		f.must()
		f.s.inflight.Wait()

		last := f.lastAttempt(config.RoleDesigner)
		if last.Outcome != ledger.OutcomeChecksFailed || branchPushed(f) {
			t.Fatalf("ledger %q, pushed %v; want a designer attempt that failed its checks without a push", f.outcomes(), branchPushed(f))
		}
		if h.calls != 2 {
			t.Fatalf("designer ran %d times, want a second round", h.calls)
		}
		briefHas(t, h.readBrief(t, 2), []string{"docs/design.md"}, nil)

		next := f.next()
		if next.Kind != decide.ActTriage || !decidetest.TriageOf(next.Job).Final || !strings.Contains(next.Reason, "designer attempt") {
			t.Errorf("after the limit: next = %s (%s), want a final triage naming designer attempts", next.Kind, next.Reason)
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

// Instructions that tell the roles apart in a launch.
const (
	designerText = "designer instructions"
	fixerText    = "fixer instructions"
	reviewerText = "reviewer instructions"
)

// roleHarness is every harness of the fixture. It keeps each launch it is
// given and writes what its role's instructions name: the designer's file has
// a broken link, which the fixer repairs and marks.
type roleHarness struct {
	name   string
	result string
	specs  *[]agent.Spec
	// leavesBroken makes the fixer change the file without repairing the link.
	leavesBroken bool
}

func (h roleHarness) Name() string                   { return h.name }
func (roleHarness) Capabilities() agent.Capabilities { return agent.Capabilities{} }

func (h roleHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	*h.specs = append(*h.specs, spec)
	script := "printf 'done\\n'"
	switch spec.Instructions {
	case designerText:
		script = "mkdir -p docs && printf 'a design\\nBROKEN link\\n' > docs/design.md\n" + script
	case fixerText:
		replacement := "repaired"
		if h.leavesBroken {
			replacement = "BROKEN"
		}
		script = "content=$(<docs/design.md)\nprintf '%s\\nfixed\\n' \"${content//BROKEN/" + replacement + "}\" > docs/design.md\n" + script
	}
	return agent.Launch{Argv: []string{"bash", "-ec", script}}, nil
}

func (h roleHarness) Decode(stream io.Reader, emit func(agent.Event) error) error {
	out, err := io.ReadAll(stream)
	if err != nil {
		return err
	}
	if string(out) != "done\n" {
		return fmt.Errorf("fake attempt did not finish: %q", out)
	}
	if err := emit(agent.Event{Kind: agent.EventResult, Result: json.RawMessage(h.result)}); err != nil {
		return err
	}
	return emit(agent.Event{Kind: agent.EventEnd})
}

// launches returns the launches that were given a role's instructions.
func launches(specs []agent.Spec, instructions string) []agent.Spec {
	var found []agent.Spec
	for _, spec := range specs {
		if spec.Instructions == instructions {
			found = append(found, spec)
		}
	}
	return found
}

// designFixture is design issue 7 with a designer whose file breaks a link, a
// check that fails on it and a fixer that repairs it unless repairs is false.
// The returned slice gathers every launch the harness is given. The tracker is
// a running server, as in kindling, so that its URL and token are real.
func designFixture(t *testing.T, repairs bool) (*fixture, *[]agent.Spec) {
	t.Parallel()
	f := buildFixture(t, true, "kind/design")
	t.Cleanup(func() { _ = f.tracker.Close() })
	setupDesign(setupFiling(f), designResult(t))
	specs := new([]agent.Spec)
	h := roleHarness{name: "two", result: designResult(t), specs: specs, leavesBroken: !repairs}
	f.useHarnesses(map[string]agent.Harness{"two": h, "one": roleHarness{name: "one", result: h.result, specs: specs}})
	cfg := f.s.config()
	f.s.setSlots(1)
	cfg.Instructions = map[string]string{
		config.RoleDesigner:       designerText,
		config.RoleFixer:          fixerText,
		config.RoleDesignReviewer: reviewerText,
	}
	cfg.Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	// The check finds the link that the designer's file breaks until the fixer
	// repairs it.
	cfg.Commands.Check = []string{"bash", "-ec", "if grep -q BROKEN docs/design.md; then echo 'broken link in docs/design.md' >&2; exit 1; fi"}
	f.add(github.Issue{Number: 9, Title: "Withheld dependant", User: github.User{Login: "outsider"}})
	f.add(github.Issue{Number: 10, State: "closed", Title: "Closed predecessor"})
	f.add(github.Issue{Number: 11, Title: "Open dependant"})
	f.edit(func(st *githubtest.State) {
		st.TrackPR = true
		st.Edges = map[int][]int{9: {7}, 11: {7}}
		st.RenderedWork = map[string]any{
			"author":   map[string]string{"login": "me"},
			"bodyHTML": `<a href="https://github.com/o/r/issues/10">#10</a>`,
		}
	})
	return f, specs
}

// designMergesGreen runs a design issue to its merge: a local check that finds
// a broken link goes to the fixer without another designer turn, a CI failure
// goes to the fixer on its head, and a green head needs design review.
func designMergesGreen(t *testing.T) {
	f, launched := designFixture(t, true)
	f.harnesses["one"] = roleHarness{name: "one", result: jobstest.ReviewResultJSON(ledger.OutcomeApprove), specs: launched}
	head := func() string { return f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)) }
	step := func(want decide.ActionKind) {
		t.Helper()
		if next := f.next(); next.Kind != want {
			t.Fatalf("next = %s (%s), want %s; ledger %q", next.Kind, next.Reason, want, f.outcomes())
		}
		f.must()
		f.s.inflight.Wait()
	}

	// The designer writes a broken link, so the failed check goes to the fixer.
	step(decide.ActImplement)
	if got := len(launches(*launched, designerText)); got != 1 {
		t.Fatalf("the designer ran %d times, want once: the failed check goes to the fixer", got)
	}
	repair := launches(*launched, fixerText)
	if len(repair) != 1 || !strings.Contains(repair[0].Brief, "broken link in docs/design.md") {
		t.Fatalf("fixer launches %d, want one given the failed check", len(repair))
	}
	// Each attempt is recorded under the role that ran it: the local repair is
	// the fixer's, and the designer's change is not the implementer's.
	var roles []string
	for _, a := range f.ledger() {
		roles = append(roles, a.Role)
	}
	if got := strings.Join(roles, " "); got != config.RoleFixer+" "+config.RoleDesigner {
		t.Fatalf("ledger roles %q, outcomes %q; want the local fixer's attempt and then the designer's", roles, f.outcomes())
	}
	if repaired, designed := f.lastAttempt(config.RoleFixer), f.lastAttempt(config.RoleDesigner); repaired.Outcome != ledger.OutcomeDone ||
		designed.Outcome != ledger.OutcomeDone || designed.Head == "" {
		t.Fatalf("fixer %+v, designer %+v; want both done and the designer's head pushed", repaired, designed)
	}
	if pr := f.state().PR; pr == nil || pr.State != "open" || !branchPushed(f) {
		t.Fatalf("the repaired change has no open pull request: %+v", pr)
	}
	briefHas(t, launches(*launched, designerText)[0].Brief, []string{
		"## Linked work",
		"o/r#11 (issue, open; dependant) Open dependant",
		"o/r#10 (issue, closed; outbound reference) Closed predecessor",
	}, []string{"Withheld dependant"})

	// Even a green design with a risk mark uses the independent design reviewer.
	f.s.config().Risk.Label = "risk"
	f.edit(func(st *githubtest.State) {
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: "risk"})
	})
	approved := head()
	step(decide.ActReview)
	reviewers := launches(*launched, reviewerText)
	if len(reviewers) != 1 || reviewers[0].Profile.String() != "one/b/low" || reviewers[0].Web {
		t.Fatalf("reviewer launches = %+v, want independent reviewer with web disabled", reviewers)
	}
	if last := f.lastAttempt(config.RoleDesignReviewer); last.Head != approved || last.Outcome != ledger.OutcomeApprove {
		t.Fatalf("design reviewer attempt = %+v, want approval of %s", last, approved)
	}
	briefHas(t, reviewers[0].Brief, []string{"The designer has no drafts in force"}, []string{"## Risk"})

	// An approved design that fails CI goes to the fixer and then to recheck.
	f.edit(func(st *githubtest.State) { st.CIConclusion = "failure" })
	step(decide.ActFix)
	last := f.lastAttempt(config.RoleFixer)
	green := head()
	if len(launches(*launched, fixerText)) != 2 || len(launches(*launched, designerText)) != 1 || last.From != approved ||
		last.Outcome != ledger.OutcomeDone || last.Head != green || green == approved {
		t.Fatalf("fixer launches %d, designer launches %d, fixer %+v on head %s; want one fixer attempt that pushed a new head",
			len(launches(*launched, fixerText)), len(launches(*launched, designerText)), last, approved)
	}
	f.edit(func(st *githubtest.State) { st.CIConclusion = "success" })
	f.harnesses["one"] = roleHarness{name: "one", result: `{"verdict":"holds","summary":"The link repair keeps the design."}`, specs: launched}
	step(decide.ActRecheck)
	if last := f.lastAttempt(config.RoleRechecker); last.Head != green || last.Outcome != ledger.OutcomeHolds {
		t.Fatalf("recheck attempt = %+v, want approval carried to %s", last, green)
	}
	step(decide.ActMerge)
	if st := f.state(); !githubtest.MergeRequested(st) || st.MergedSHA != green {
		t.Errorf("design pull request was not merged at its head %s: merged sha %q, writes %q", green, st.MergedSHA, st.Writes)
	}

	// Every launch is given the running tracker's endpoint and token, to look up
	// the linked issues.
	if f.s.tracker.URL() == "" || f.s.tracker.Token() == "" {
		t.Fatal("the fixture's tracker has no endpoint or token")
	}
	for i, spec := range *launched {
		if spec.MCP == nil || spec.MCP.Name != "tracker" || spec.MCP.URL != f.s.tracker.URL() || spec.MCP.Token != f.s.tracker.Token() {
			t.Errorf("launch %d (%q) has MCP %+v, want the tracker at %s with its token", i+1, spec.Instructions, spec.MCP, f.s.tracker.URL())
		}
	}
}
