package control

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/tracker"
)

// TestAcceptDesignIssueInOnePass accepts #171 through its last kept step, 12a
// (#195), whose Done-when is:
//
// “Kindling records every attempt under the role that ran it, as the steps
// state; `kindling/README.md` describes it.”
//
// With the fake harness, one pass through kindling's loop records the
// designer's attempt as `designer`, names the linked work in its brief, sends a
// failed check and a CI failure to the fixer, merges the green head without a
// review, and fails a round whose change is outside the designer's paths,
// reporting them to the designer.
func TestAcceptDesignIssueInOnePass(t *testing.T) {
	for _, tc := range []struct {
		name string
		// review is the review the green head already holds, if any.
		review *Review
	}{
		{name: "merges green without review"},
		{name: "merges green despite a rejecting review", review: &Review{Verdict: outcomeChanges, Profile: "codex/sol/medium"}},
	} {
		t.Run(tc.name, func(t *testing.T) { designMergesGreen(t, tc.review) })
	}

	// A fixer that leaves the link broken ends the attempt: the designer is not
	// given the failed check again, and nothing is pushed.
	t.Run("a fixer that leaves the link broken ends the attempt", func(t *testing.T) {
		f, launched := designFixture(t, false)
		if next := f.next(); next.kind != actImplement {
			t.Fatalf("next = %s (%s), want implement", next.kind, next.reason)
		}
		f.must()
		f.s.jobs.Wait()

		designer, fixer := f.lastAttempt(config.RoleDesigner), f.lastAttempt(config.RoleFixer)
		if designer.Outcome != outcomeChecksFailed || designer.Head != "" || fixer.Outcome == outcomeDone {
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
	f, _ := newDesign(t, designResult(t))
	specs := new([]agent.Spec)
	h := roleHarness{name: "two", result: designResult(t), specs: specs, leavesBroken: !repairs}
	f.s.harnesses = map[string]agent.Harness{"two": h, "one": roleHarness{name: "one", result: h.result, specs: specs}}
	srv, err := tracker.Start(f.s.gh, f.s.render, f.s.log)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	f.s.tracker = srv

	cfg := f.s.config()
	cfg.Slots = 1
	cfg.Instructions = map[string]string{
		config.RoleDesigner: designerText, config.RoleFixer: fixerText, config.RoleReviewer: reviewerText,
		config.RoleRiskyReviewer: reviewerText, config.RoleChecker: reviewerText, config.RoleRechecker: reviewerText,
	}
	cfg.Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	// The check finds the link that the designer's file breaks until the fixer
	// repairs it.
	cfg.Commands.Check = []string{"bash", "-ec", "if grep -q BROKEN docs/design.md; then echo 'broken link in docs/design.md' >&2; exit 1; fi"}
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
	return f, specs
}

// designMergesGreen runs a design issue to its merge: a local check that finds
// a broken link goes to the fixer without another designer turn, a CI failure
// goes to the fixer on its head, and a green head merges without a reviewer,
// whether or not a review is already on it.
func designMergesGreen(t *testing.T, review *Review) {
	f, launched := designFixture(t, true)
	head := func() string { return f.repo.run(f.repo.origin, "rev-parse", branchName(7)) }
	step := func(want actionKind) {
		t.Helper()
		if next := f.next(); next.kind != want {
			t.Fatalf("next = %s (%s), want %s; ledger %q", next.kind, next.reason, want, f.outcomes())
		}
		f.must()
		f.s.jobs.Wait()
	}

	// The designer writes a broken link, so the failed check goes to the fixer.
	step(actImplement)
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
	if repaired, designed := f.lastAttempt(config.RoleFixer), f.lastAttempt(config.RoleDesigner); repaired.Outcome != outcomeDone ||
		designed.Outcome != outcomeDone || designed.Head == "" {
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

	// A failed CI run goes to the fixer on that head, not to the designer, while
	// CI is still failing.
	failing := head()
	f.edit(func(st *ghState) { st.CIConclusion = "failure" })
	step(actFix)
	last := f.lastAttempt(config.RoleFixer)
	if len(launches(*launched, fixerText)) != 2 || len(launches(*launched, designerText)) != 1 || last.From != failing ||
		last.Outcome != outcomeDone || last.Head == "" || last.Head == failing || head() != last.Head {
		t.Fatalf("fixer launches %d, designer launches %d, fixer %+v on head %s; want one fixer attempt that pushed a new head",
			len(launches(*launched, fixerText)), len(launches(*launched, designerText)), last, failing)
	}

	// Once green, the head merges without a reviewer, with or without the
	// review the pull request already holds.
	f.edit(func(st *ghState) { st.CIConclusion = "success" })
	green := head()
	if review != nil {
		held := *review
		held.Head = green
		f.seedReview(held)
	}
	before := len(*launched)
	step(actMerge)
	if st := f.state(); !merged(st) || st.MergedSHA != green {
		t.Errorf("design pull request was not merged at its head %s: merged sha %q, writes %q", green, st.MergedSHA, st.Writes)
	}
	if len(*launched) != before || len(launches(*launched, reviewerText)) != 0 || f.hasReviewerEntry() {
		t.Errorf("the merge launched %d models, ledger %q; want none", len(*launched)-before, f.outcomes())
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

// hasReviewerEntry reports whether the ledger holds an entry of a reviewing role.
func (f *fixture) hasReviewerEntry() bool {
	for _, a := range f.ledger() {
		switch a.Role {
		case config.RoleReviewer, config.RoleRiskyReviewer, config.RoleChecker, config.RoleRechecker:
			return true
		}
	}
	return false
}
