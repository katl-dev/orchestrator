package control

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func spikeFollowups() []ledger.Followup {
	return []ledger.Followup{
		{Key: "measure-cache", Kind: issue.DraftTask, Title: "Measure registry cache eviction", Body: "**Done when:** The cache reports an eviction count.", Blocks: []int{10}},
		{Key: "state-retention", Kind: issue.DraftDesign, Title: "Define retention for journey logs", Body: "**Done when:** The design states how long logs are kept."},
	}
}

// Reject follow-ups outside the brief, forwards or zero positions, malformed
// Done-when lines, results over their bounds, and recursive filed spikes.
func TestValidateSpikeFollowups(t *testing.T) {
	for _, tc := range []struct {
		name, problem string
		spawned       bool
		edit          func([]ledger.Followup) []ledger.Followup
	}{
		{"unknown dependant", "#11", false, func(f []ledger.Followup) []ledger.Followup { f[0].Blocks = []int{11}; return f }},
		{"own position", "position 2", false, func(f []ledger.Followup) []ledger.Followup { f[1].After = []int{2}; return f }},
		{"zero position", "position 0", false, func(f []ledger.Followup) []ledger.Followup { f[1].After = []int{0}; return f }},
		{"earlier position", "", false, func(f []ledger.Followup) []ledger.Followup { f[1].After = []int{1}; return f }},
		{"missing criterion", issue.DoneWhenHeading, false, func(f []ledger.Followup) []ledger.Followup { f[0].Body = "No criterion."; return f }},
		{"six entries", "at most five", false, func(f []ledger.Followup) []ledger.Followup { return append(f, f[0], f[0], f[0], f[0]) }},
		{"long title", "120 characters", false, func(f []ledger.Followup) []ledger.Followup { f[0].Title = strings.Repeat("é", 121); return f }},
		{"filed spike", "another spike", true, func(f []ledger.Followup) []ledger.Followup { f[0].Kind = issue.DraftSpike; return f }},
		{"maintainer spike", "", false, func(f []ledger.Followup) []ledger.Followup { f[0].Kind = issue.DraftSpike; return f }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := validateFollowups(tc.spawned, []int{10}, tc.edit(spikeFollowups()))
			if tc.problem == "" {
				if len(got) != 0 {
					t.Fatalf("follow-ups refused: %v", got)
				}
			} else if len(got) != 1 || !strings.Contains(got[0], tc.problem) {
				t.Errorf("problems = %v, want %q", got, tc.problem)
			}
		})
	}
}

func spikeResult(f []ledger.Followup) string {
	return mustJSON(author.InvestigatorResult{
		Status: ledger.OutcomeDone, Answer: "answered", Summary: "The experiment established the limit.",
		CommitSubject: "Record the experiment", Followups: f,
	})
}

// Reject passing an invalid result, dropping the session during the repair,
// and delivering a report change with zero or two matching paths.
func TestSpikeDeliveryRepairsReportAndFollowups(t *testing.T) {
	const report = "docs/spikes/7-registry.md"
	const writeReport = "mkdir -p docs/spikes && printf 'Evidence\n' > " + report
	followups := spikeFollowups()[:1]
	invalid := spikeFollowups()[:1]
	invalid[0].Blocks = []int{11}
	for _, tc := range []struct {
		name, script, repair, problem string
		first                         []ledger.Followup
	}{
		{"invalid follow-up", writeReport, "", "outside the brief's dependants", invalid},
		{"no report", "touch elsewhere.md", writeReport, "Found 0 matching files", followups},
		{"two reports", writeReport + " && touch docs/spikes/7-extra.md", "rm docs/spikes/7-extra.md", "Found 2 matching files", followups},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t, "kind/spike")
			f.add(github.Issue{Number: 10, Title: "Release image"})
			f.s.config().Models, _ = independenceConfig()
			f.s.config().Roles = map[string]config.RoleSpec{
				config.RoleInvestigator: {Web: true, Profiles: []string{"two/c/low"}, Paths: []string{"**/*.md"}},
			}
			h := &scriptedReviewer{
				results: []string{spikeResult(tc.first), spikeResult(followups)},
				scripts: []string{tc.script, tc.repair},
			}
			f.fakeDelivery(h)
			ctx := context.Background()
			f.repo.Fetch()
			work, err := f.s.ws.Checkout(ctx, 7, "origin/main")
			if err != nil {
				t.Fatal(err)
			}
			if err := runDelivery(f.s, ctx, &attempt.Job{Issue: 7}, observed{Snapshot: issue.Snapshot{Issue: f.state().Issue, Author: config.RoleInvestigator}},
				work, author.Delivery{Profile: "two/c/low", Dependants: []int{10}}); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 2 || h.specs[1].Resume != "s1" || !h.specs[0].Web || !strings.Contains(h.specs[1].Brief, tc.problem) {
				t.Fatalf("launches = %+v, want a web-enabled attempt and same-session repair for %q", h.specs, tc.problem)
			}
			got := f.document().Ledger.Last()
			if got == nil || got.Outcome != ledger.OutcomeDone || got.Report != report || got.Answer != "answered" ||
				!slices.Equal(got.Dependants, []int{10}) || len(got.Followups) != 1 || !slices.Equal(got.Followups[0].Blocks, []int{10}) {
				t.Fatalf("attempt = %+v, want the repaired investigation", got)
			}
			if content := f.repo.Run(f.repo.Origin, "show", issue.BranchName(7)+":"+report); content != "Evidence" {
				t.Errorf("pushed report = %q", content)
			}
		})
	}
}

// Reject discarding a blocks-only correction as no_changes or accepting it
// without a new report commit for the reviewer.
func TestSpikeDeliveryRepairsBlocksOnReviewedReport(t *testing.T) {
	const report = "docs/spikes/7-registry.md"
	f := newFiling(t, "kind/spike")
	f.add(github.Issue{Number: 10, Title: "Release image"})
	f.add(github.Issue{Number: 11, Title: "Publish cache metrics"})
	f.s.config().Models, _ = independenceConfig()
	f.s.config().Roles = map[string]config.RoleSpec{
		config.RoleInvestigator: {Profiles: []string{"two/c/low"}, Paths: []string{"docs/**"}},
	}
	corrected := spikeFollowups()[:1]
	corrected[0].Blocks = []int{10, 11}
	result := spikeResult(corrected)
	h := &scriptedReviewer{
		results: []string{result, result},
		scripts: []string{"", "printf '## Follow-ups\n\nMeasure cache eviction. Blocks #10 and #11.\n' > " + report},
	}
	f.fakeDelivery(h)

	head := f.repo.Commit(issue.BranchName(7), map[string]string{report: "## Follow-ups\n\nMeasure cache eviction. Blocks #10.\n"}, "Record the experiment")
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.Head.Ref = issue.BranchName(7)
		st.TrackPR = true
		st.Edges = map[int][]int{10: {7}, 11: {7}}
	})
	f.record(ledger.Attempt{
		Role: config.RoleInvestigator, Outcome: ledger.OutcomeDone, Profile: "two/c/low", Head: head,
		Answer: "answered", Followups: spikeFollowups()[:1], Dependants: []int{10, 11}, Report: report,
	})
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Findings: []issue.Finding{{
		Path: report, Line: 3, Severity: issue.SeverityBlocking, Ground: issue.GroundDoneWhen,
		Body: "Follow-up 1 must also block #11.",
	}}})
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	act := derive(o, f.s.config().Limits)
	if act.kind != actImplement || fixOf(act) == nil {
		t.Fatalf("action = %+v, want a review fix", act)
	}
	if err := runImplement(f.s, ctx, jobOf(o), o, act); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || !strings.Contains(h.specs[0].Brief, "Follow-up 1 must also block #11") ||
		!strings.Contains(h.specs[0].Brief, "Update the report's Follow-ups section") ||
		h.specs[1].Resume != "s1" || !strings.Contains(h.specs[1].Brief, "Update the report's Follow-ups section") {
		t.Fatalf("launches = %+v, want the report update in the fix brief and a same-session repair", h.specs)
	}
	newHead := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if newHead == head || !strings.Contains(f.repo.Run(f.repo.Origin, "show", newHead+":"+report), "Blocks #10 and #11.") {
		t.Fatal("the corrected dependency did not reach a new report commit")
	}
	got := f.document().Ledger.Author(newHead, config.RoleInvestigator)
	if got == nil || len(got.Followups) != 1 || !slices.Equal(got.Followups[0].Blocks, []int{10, 11}) {
		t.Fatalf("recorded investigation = %+v, want one follow-up blocking #10 and #11", got)
	}
	if got := f.next(); got.kind != actReview {
		t.Fatalf("action = %+v, want review of the corrected head", got)
	}
}

type mountHarness struct {
	*scriptedReviewer
	name  string
	mount agent.Mount
	store string
}

func (h mountHarness) Name() string { return h.name }

func (h mountHarness) Prepare(spec agent.Spec) (agent.Launch, error) {
	if h.scriptedReviewer == nil {
		return agent.Launch{
			Executable: h.store + "/bin/harness",
			Needs:      agent.Needs{Mounts: []agent.Mount{h.mount}, Closure: []string{h.store}},
		}, nil
	}
	launch, err := h.scriptedReviewer.Prepare(spec)
	launch.Needs.Mounts = []agent.Mount{h.mount}
	return launch, err
}

// Reject dropping the secondary runtime, mounting its sign-in writable,
// or exposing its runtime or sign-in to ordinary authors.
func TestInvestigatorMountsAreRoleScoped(t *testing.T) {
	const secondary = "/nix/store/fixture-investigator-secondary"
	f := newFiling(t)
	f.s.config().Models, _ = independenceConfig()
	f.s.config().Roles = map[string]config.RoleSpec{
		config.RoleInvestigator: {Profiles: []string{"two/c/low", "one/a/low"}},
		config.RoleImplementer:  {Profiles: []string{"two/c/low"}},
	}
	root := t.TempDir()
	f.s.config().Scratch = config.Scratch{Repo: "o/scratch", Tokens: map[string]string{"a": root + "/a", "b": root + "/b"}}
	active := mountHarness{
		name: "two", mount: agent.Mount{Host: root + "/two", Sandbox: "/sign-in/two", Write: true},
		scriptedReviewer: &scriptedReviewer{
			results: []string{spikeResult(nil), replanDelivery},
			scripts: []string{
				`[[ "$KINDLING_TEST_MOUNTS" == "--bind:/sign-in/two --ro-bind:/scratch/a.token --ro-bind:/scratch/b.token --ro-bind:/sign-in/one" &&
				   "$KINDLING_TEST_STORE_BINDS" == *" --ro-bind:` + secondary + ` "* ]]`,
				`[[ "$KINDLING_TEST_MOUNTS" == "--bind:/sign-in/two" &&
				   "$KINDLING_TEST_STORE_BINDS" != *":` + secondary + ` "* ]]`,
			},
		},
	}
	f.fakeDelivery(active)
	f.s.setSlots(1)
	f.harnesses["one"] = mountHarness{
		name: "one", mount: agent.Mount{Host: root + "/one", Sandbox: "/sign-in/one", Write: true},
		store: secondary,
	}

	ctx := context.Background()
	f.repo.Fetch()
	work, err := f.s.ws.Checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	brief, _, err := f.s.InvestigateBrief(ctx, issue.Snapshot{Issue: f.state().Issue}, nil, "two/c/low")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(brief, secondary+"/bin/harness") {
		t.Fatal("investigator brief omits the secondary executable")
	}
	if err := f.s.sched.WithSlot(ctx, 7, func() error {
		for _, role := range []string{config.RoleInvestigator, config.RoleImplementer} {
			env, _, err := f.s.attempts.LoadEnv(ctx, &attempt.Job{Issue: 7}, work, false)
			if err != nil {
				return err
			}
			rec := attemptRow(role, withProfile("two/c/low"))
			run, err := f.s.attempts.RunAgent(ctx, &attempt.Job{Issue: 7}, &rec, env, work, jobs.Turn{})
			if err != nil {
				return err
			}
			if run.Outcome != "" {
				t.Errorf("%s launch failed: %s", role, run.Detail)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
