package control

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/roles"
)

// scoutResult is what a scout answers with.
type scoutResult struct {
	Searched   []string          `json:"searched"`
	Candidates []issue.Candidate `json:"candidates"`
}

// scouted stores a report as the scout's update does.
//
// Deliberate duplication: scouted in jobs/scout and in jobs/architecture's
// tests stores the same. Join them if these tests can run the scout instead.
type scouted struct {
	pr     int
	report issue.ScoutReport
	rec    ledger.Attempt
}

func (r scouted) Apply(n int, d *issue.Document) error {
	d.CompleteAttempt(n, r.rec)
	d.EditPR(r.pr, func(p *issue.PullRequestRecords) {
		issue.AddRecord(&p.Scouts, r.report, r.pr, issue.KeyMarker(issue.KindScout, ledger.TimeKey(r.report.Started)), "scout report")
	})
	return nil
}

func duplicateCandidate() issue.Candidate {
	return issue.Candidate{
		Added: issue.Range{Path: "b.go", Line: 3, Lines: 1},
		Does:  "resolve the repository name",
		Sites: []issue.Site{{
			At:      issue.Range{Path: "a.go", Line: 3, Lines: 1},
			Does:    "resolve the repository name",
			Used:    "used by status",
			Differs: "same name from the same input",
		}},
	}
}

// Reject a missing scout handoff, a consolidation sent back for a fix, and a
// leave decision that still requires markers in the files.
func TestArchitecturalReviewOfDuplicate(t *testing.T) {
	const added = "func projectName() string { return \"repo\" }\n"
	const existing = "func repoName() string { return \"repo\" }\n"

	for _, decision := range []string{ledger.DecisionConsolidate, ledger.DecisionLeave} {
		t.Run(decision, func(t *testing.T) {
			valid := duplicateCandidate()
			invalid := duplicateCandidate()
			invalid.Sites[0].At.Line = 40
			in := decidetest.DuplicateInstance()
			in.Decision, in.Revisit = decision, "A third implementation of the same contract appears."
			if decision == ledger.DecisionConsolidate {
				in.Repair = &roles.OwnershipRepair{
					Question:      "Which repository name is current?",
					OwnerPath:     "a.go",
					Definition:    "func repoName(",
					Retire:        []roles.RepairRetirement{{Path: "b.go", Literal: "func projectName("}},
					Callers:       []roles.RepairCaller{{Path: "b.go", Name: "projectName"}},
					Preserve:      "Display the current repository name.",
					Compatibility: "none",
				}
			} else {
				in.Relation, in.Reason = "similar", "The project label and repository name can vary independently."
			}
			h := &scriptedReviewer{results: []string{
				jobstest.JSON(scoutResult{Searched: []string{"name"}, Candidates: []issue.Candidate{invalid}}),
				jobstest.JSON(scoutResult{Searched: []string{"name"}, Candidates: []issue.Candidate{valid}}),
				jobstest.JSON(archResult{Status: "judged", Summary: "The two name resolvers overlap.", Instances: []ledger.Instance{in}}),
				jobstest.ReviewResultJSON(ledger.OutcomeApprove),
			}}
			f := newFixture(t)
			f.fakeDelivery(h)
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, Comments: []string{"//"}, MinAdded: 1, Marker: "Deliberate duplication:"}
			})
			f.configure(func(c *config.Config) {
				c.Roles = map[string]config.RoleSpec{
					config.RoleScout:        {Profiles: []string{"two/c/low"}},
					config.RoleArchitecture: {Profiles: []string{"two/author/low", "two/c/low"}},
				}
				c.Models = map[string]config.Model{
					"two/author": {ID: "author", Family: "author"},
					"two/c":      {ID: "review", Family: "independent"},
				}
			})
			f.repo.Commit("main", map[string]string{"a.go": "package example\n\n" + existing}, "existing responsibility")
			head := f.repo.Commit("kindling/issue-7", map[string]string{"b.go": "package example\n\n" + added}, "duplicate responsibility")
			f.edit(func(st *githubtest.State) {
				st.PR = githubtest.OpenPR(head, true)
				st.PR.Head.Ref = "kindling/issue-7"
			})
			author := decidetest.Implemented(head, 0)
			author.Profile = "two/author/low"
			f.record(author)

			ctx := context.Background()
			observe := func() observe.Observation {
				t.Helper()
				o, err := f.s.reader.Read(ctx, 7)
				if err != nil {
					t.Fatal(err)
				}
				return o
			}
			o := observe()
			act := deriveUnder(f.s, o, f.s.config().Limits)
			if act.Kind != decide.ActScout {
				t.Fatalf("first action = %v, want scout", act)
			}
			if err := f.s.perform(f.s.jobs.Scout.With(*decidetest.ScoutOf(act.Job)), o)(ctx, jobOf(o)); err != nil {
				t.Fatal(err)
			}
			o = observe()
			if o.Scout == nil || o.Scout.Candidates != 1 || o.ScoutReport == nil {
				t.Fatalf("scouted attempt = %+v, report = %+v", o.Scout, o.ScoutReport)
			}
			if len(h.specs) != 2 || h.specs[1].Resume != "s1" || !strings.Contains(h.specs[1].Brief, "candidates[0].sites[0].at") {
				t.Fatalf("scout did not resume to repair the out-of-file range: %+v", h.specs)
			}
			if act = deriveUnder(f.s, o, f.s.config().Limits); act.Kind != decide.ActArchReview {
				t.Fatalf("second action = %v, want architecture review", act)
			}
			profile, err := judges.New(f.s.config).Profile(o.Snapshot, config.RoleArchitecture, "")
			if err != nil || profile != "two/c/low" {
				t.Fatalf("architecture profile = %q, %v", profile, err)
			}
			if err := runArchReview(f.s, ctx, jobOf(o), o, profile); err != nil {
				t.Fatal(err)
			}

			brief := h.specs[2].Brief
			for _, excerpt := range []string{added, existing} {
				fenced := "```\n" + excerpt + "```"
				if !strings.Contains(brief, fenced) {
					t.Errorf("brief lacks exact excerpt %q", excerpt)
				}
			}
			for _, kind := range []string{issue.KindScout, issue.KindArchitecture} {
				if !slices.ContainsFunc(f.state().Comments[70], func(c github.Comment) bool {
					return strings.Contains(c.Body, issue.MarkerPrefix(kind))
				}) {
					t.Errorf("PR lacks the %s comment", kind)
				}
			}

			o = observe()
			act = deriveUnder(f.s, o, f.s.config().Limits)
			if o.Arch == nil || o.Arch.Outcome != ledger.OutcomeStructured || act.Kind != decide.ActReview {
				t.Fatalf("architecture = %+v, next action = %+v, want recorded judgment and correctness review", o.Arch, act)
			}
			if !slices.Equal(o.Arch.JudgedLines, []string{strings.TrimSpace(added)}) {
				t.Errorf("stored added lines = %q, want the judged line for filing after a rebase", o.Arch.JudgedLines)
			}
			if len(f.commentsOn(70, "**"+decision+"**")) != 1 {
				t.Errorf("PR lacks the published %s decision", decision)
			}
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			requireNext(t, f, decide.ActMerge)
			f.must()
			if f.mergedHead() != head || len(h.specs) != 4 {
				t.Fatalf("merged %s after %d launches, want %s after the correctness review", f.mergedHead(), len(h.specs), head)
			}
		})
	}
}

// Reject recovering a display only when a correctness review runs. An
// approved head may still need the architecture judgment or refusal record.
func TestArchitecturalRecordsRecoverOnApprovedHead(t *testing.T) {
	for _, refused := range []bool{false, true} {
		name := "judgment"
		if refused {
			name = "incomplete"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			head := f.approvedPR(write(t, "kindling/change.go"))
			attempts := f.ledger()
			in := decidetest.DuplicateInstance()
			in.Decision = ledger.DecisionLeave
			judgment := ledger.Attempt{Role: config.RoleArchitecture, Head: head, Started: decidetest.PlanStarted, Outcome: ledger.OutcomeStructured, Instances: []ledger.Instance{in}}
			want := "**leave**"
			if refused {
				first := decidetest.FailedRow(config.RoleScout, "result refused again after the repair turn", decidetest.WithHead(head), decidetest.WithStarted(decidetest.PlanStarted))
				first.Refused = true
				next := first
				next.Started = first.Started.Add(time.Minute)
				attempts = append(attempts, first, next)
				want = first.Detail
			} else {
				attempts = append(attempts, judgment)
			}
			f.record(attempts...)
			f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/70/comments" })
			if err := f.reconcile(); err == nil {
				t.Fatal("expected the first PR comment write to fail")
			}
			f.must()
			f.must()
			if comments := f.commentsOn(70, issue.MarkerPrefix(issue.KindArchitecture)); len(comments) != 1 || !strings.Contains(comments[0], want) {
				t.Errorf("architecture comments = %q, want one with %q", comments, want)
			}
			assertNoStatements(t, f)
			if len(f.postedReviews()) != 1 {
				t.Errorf("reviews = %+v, statements = %q", f.postedReviews(), f.statements())
			}
		})
	}
}

// A fix round offers only surviving consolidations. The launch must accept
// their identifiers while leaving the worktree writable and recording the report.
func TestOptionalConsolidationsReachBlockingFixRound(t *testing.T) {
	f := newFixture(t)
	const reusable = "// Reuse the existing name resolver"
	in := decidetest.DuplicateInstance()
	id := consolidation.Key("b.go\x00"+reusable, in.What)
	result := strings.Replace(doneResult(t), "{", `{"consolidated":["`+id+`"],`, 1)
	h := &scriptedReviewer{results: []string{result}, scripts: []string{"printf '\\n// Fix the regression\\n' >> b.go"}}
	f.fakeDelivery(h)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.repo.Commit("main", map[string]string{"a.go": "package fixture\n\nfunc name() {}\n"}, "existing resolver")
	const branch = "kindling/issue-7"
	const retained = "package fixture\n\n" + reusable + "\n// Independent display\n// Large duplicate\n"
	earlier := f.repo.Commit(branch, map[string]string{"b.go": retained + "// Removed duplicate\n"}, "judged head")
	head := f.repo.Commit(branch, map[string]string{"b.go": retained, "c.txt": "fixture\n"}, "remove obsolete caller")
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.Head.Ref = branch
		st.TrackPR = true
	})
	instance := func(line int, what, decision string) ledger.Instance {
		other := decidetest.DuplicateInstance()
		other.Added.Line, other.What, other.Decision = line, what, decision
		return other
	}
	f.record(ledger.Attempt{
		Role:    config.RoleArchitecture,
		Head:    earlier,
		Started: decidetest.PlanStarted,
		Outcome: ledger.OutcomeStructured,
		PR:      70,
		Instances: []ledger.Instance{
			in,
			instance(4, "Keep display separate", ledger.DecisionLeave),
			instance(5, "Share the large duplicate", ledger.DecisionIssue),
			instance(6, "Join the removed duplicate", ledger.DecisionConsolidate),
		},
	}, decidetest.Implemented(head, 0))
	f.seedReview(issue.Review{
		Head:     head,
		Verdict:  ledger.OutcomeChanges,
		Findings: []issue.Finding{jobstest.BlockingAt("b.go", 3, issue.GroundRegression, 0)},
	})
	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	act := deriveUnder(f.s, o, f.s.config().Limits)
	if act.Kind != decide.ActImplement || decidetest.FixOf(act.Job) == nil {
		t.Fatalf("next action = %+v, want a blocking fix round", act)
	}
	if err := runImplement(f.s, ctx, jobOf(o), o, act); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 1 {
		t.Fatalf("got %d launches, want one fix round", len(h.specs))
	}
	spec := h.specs[0]
	if !strings.Contains(spec.Brief, "## Optional consolidations") || !strings.Contains(spec.Brief, id) {
		t.Fatalf("fix brief lacks the optional consolidation:\n%s", spec.Brief)
	}
	var schema struct {
		Required   []string
		Properties map[string]json.RawMessage
	}
	if err := json.Unmarshal(spec.ResultSchema, &schema); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(schema.Required, "consolidated") || !strings.Contains(string(schema.Properties["consolidated"]), `"items":{"type":"string"}`) {
		t.Errorf("launch schema lacks the required array of strings: %s", spec.ResultSchema)
	}
	a := f.lastAttempt(config.RoleImplementer)
	if a.Outcome != ledger.OutcomeDone || a.Head == head || !slices.Equal(a.Consolidated, []string{id}) {
		t.Fatalf("implementer = %+v, want the checked delivery with %s recorded", a, id)
	}
}

// Reject another architectural retry or escalation after the repair limit, and
// an incomplete review that goes unrecorded or publishes again on a retry.
func TestArchitecturalRefusalsProceedToCorrectnessReview(t *testing.T) {
	for _, role := range []string{config.RoleScout, config.RoleArchitecture} {
		t.Run(role, func(t *testing.T) {
			valid := duplicateCandidate()
			valid.Added.Path = "a.go"
			valid.Sites[0].At = issue.Range{Path: "b.txt", Line: 1, Lines: 1}
			invalid := valid
			invalid.Added.Line = 40
			judgment := decidetest.DuplicateInstance()
			judgment.Added = ledger.Location{Path: "a.go", Line: 40}
			judgment.Existing = []ledger.Location{{Path: "b.txt", Line: 1}}
			bad := jobstest.JSON(scoutResult{Searched: []string{"name"}, Candidates: []issue.Candidate{invalid}})
			h := &scriptedReviewer{}
			var actions []decide.ActionKind
			refusedAction := decide.ActScout
			if role == config.RoleArchitecture {
				h.results = append(h.results, jobstest.JSON(scoutResult{Searched: []string{"name"}, Candidates: []issue.Candidate{valid}}))
				actions = append(actions, decide.ActScout)
				bad = jobstest.JSON(archResult{Status: "judged", Instances: []ledger.Instance{judgment}})
				refusedAction = decide.ActArchReview
			}
			for range ledger.MaxHarnessFailures {
				h.results = append(h.results, bad, bad)
				actions = append(actions, refusedAction)
			}
			approval := jobstest.ReviewResultJSON(ledger.OutcomeApprove)
			h.results = append(h.results, approval, approval)
			f, _ := reviewFixture(t, h, false, "")
			f.configure(func(c *config.Config) {
				c.Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1, Marker: "Deliberate duplication:"}
				c.Roles = map[string]config.RoleSpec{config.RoleScout: {Profiles: []string{"two/c/low"}}}
			})
			ctx := context.Background()
			for _, want := range actions {
				o, err := f.s.reader.Read(ctx, 7)
				if err != nil {
					t.Fatal(err)
				}
				act := deriveUnder(f.s, o, f.s.config().Limits)
				if act.Kind != want {
					t.Fatalf("action = %+v, want %v", act, want)
				}
				if act.Kind == decide.ActScout {
					err = f.s.perform(f.s.jobs.Scout.With(*decidetest.ScoutOf(act.Job)), o)(ctx, jobOf(o))
				} else {
					err = runArchReview(f.s, ctx, jobOf(o), o, "two/c/low")
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if last := f.lastAttempt(role); !last.Refused || !strings.Contains(last.Detail, "after the repair turn") {
				t.Fatalf("attempt = %+v, want result refused after repair", last)
			}
			if act := f.next(); act.Kind != decide.ActReview {
				t.Fatalf("action = %+v, want correctness review", act)
			}

			// The pass shows the incomplete judgment before it can start the
			// review, which with no slot it does not.
			f.s.setSlots(0)
			f.must()
			if comments := f.commentsOn(70, "did not complete"); len(comments) != 1 {
				t.Fatalf("incomplete architecture comments after the pass = %q", comments)
			}
			for range 2 {
				if err := f.runReview(); err != nil {
					t.Fatal(err)
				}
			}
			comments := f.commentsOn(70, "did not complete")
			if len(comments) != 1 || !strings.Contains(comments[0], role) ||
				!strings.Contains(comments[0], "result refused again after the repair turn") ||
				!strings.Contains(comments[0], "The head goes to the correctness review") {
				t.Errorf("incomplete architecture comments = %q", comments)
			}
			assertNoStatements(t, f)
			assertNotHeld(t, f)
			if len(f.postedReviews()) != 2 {
				t.Errorf("reviews = %+v, statements = %q, labels = %q", f.postedReviews(), f.statements(), f.labels())
			}
		})
	}
}

// configure edits a copy of the configuration in force and stores it, as a
// reload would.
func (f *fixture) configure(edit func(*config.Config)) {
	next := *f.s.config()
	edit(&next)
	f.s.cfg.Store(&next)
	f.s.sched.SetSlots(next.Slots)
}

// Reject dropping the settled review from the correctness brief when it
// answered none of the scout's candidates.
func TestArchitectureSettledReviewReachesCorrectness(t *testing.T) {
	const summary = "The review considered both callers."
	h := &scriptedReviewer{results: []string{
		jobstest.JSON(archResult{Status: "judged", Summary: summary, Instances: []ledger.Instance{}}),
		jobstest.ReviewResultJSON(ledger.OutcomeApprove),
	}}
	f := newFixture(t)
	f.fakeDelivery(h)
	f.s.config().Models = map[string]config.Model{"two/c": {ID: "review"}}
	f.repo.Commit("main", map[string]string{"a.go": "package fixture\n\nfunc name() {}\n"}, "name lookup")
	const branch = "kindling/issue-7"
	head := f.repo.Commit(branch, map[string]string{"b.go": "package fixture\n\nfunc appName() {}\n"}, "add a caller")
	f.edit(func(st *githubtest.State) {
		st.PR = githubtest.OpenPR(head, true)
		st.PR.Head.Ref = branch
	})
	f.record(decidetest.Implemented(head, 0))
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	o.ScoutReport = &issue.ScoutReport{Head: head, Candidates: []issue.Candidate{duplicateCandidate()}}

	if err := runArchReview(f.s, t.Context(), jobOf(o), o, "two/c/low"); err != nil {
		t.Fatal(err)
	}
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}

	brief := h.specs[1].Brief
	if !strings.Contains(brief, "## Architectural review") || !strings.Contains(brief, "are settled") || !strings.Contains(brief, summary) {
		t.Fatalf("correctness brief lacks the settled architectural review:\n%s", brief)
	}
}
