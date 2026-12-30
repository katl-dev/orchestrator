package control

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/plan"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Both jobs must record the evidence and let reconcile close the issue
// directly. The implementer writes a file to expose accidental delivery.
func TestMetClosesWithEvidence(t *testing.T) {
	for _, tc := range []struct {
		name      string
		role      string
		failClose bool
	}{
		{name: "planner", role: config.RolePlanner},
		{name: "retry close", role: config.RolePlanner, failClose: true},
		{name: "implementer", role: config.RoleImplementer},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			f := newFixture(t)
			f.s.config().Limits.Triages = 2
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			profile := "two/c/low"
			f.s.config().Roles[tc.role] = config.RoleSpec{Profiles: []string{profile}}

			head := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			claim := author.MetClaim{Account: "The default branch covers both criteria. See @maintainer.", Refs: []string{head, "a.txt"}}
			h := &scriptedReviewer{}
			if tc.role == config.RolePlanner {
				h.results = []string{mustJSON(plannerResult{Status: "met", Met: claim})}
			} else {
				h.results = []string{templated(t, author.ImplementerResult{Status: ledger.OutcomeMet, Met: claim})}

				h.scripts = []string{"printf 'local change\\n' > a.txt"}
			}
			f.fakeDelivery(h)
			// fakeDelivery commits a lock file, moving the default branch.
			tip := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if tc.role == config.RolePlanner {
				if err := runPlan(f.s, ctx, jobOf(o), o); err != nil {
					t.Fatal(err)
				}
				if f.document().LatestPlan() != nil {
					t.Fatal("met created a plan")
				}
			} else {
				if err := runImplement(f.s, ctx, jobOf(o), o, action{kind: actImplement}); err != nil {
					t.Fatal(err)
				}
				work := filepath.Join(f.s.ws.IssueDir(7), "src")
				if got := f.repo.Run(work, "rev-parse", "HEAD"); got != tip {
					t.Errorf("worktree HEAD = %q, want original %q", got, tip)
				}
				if got := f.repo.Run(f.repo.Origin, "for-each-ref", "refs/heads/"+issue.BranchName(7)); got != "" {
					t.Errorf("implementer pushed a branch: %s", got)
				}
				if got := f.repo.Run(work, "for-each-ref", gitws.KeptRef(7)); got != "" {
					t.Errorf("implementer changes were kept for the next attempt: %s", got)
				}
				checks, err := filepath.Glob(filepath.Join(f.s.ws.IssueDir(7), "reports", "check-*.log"))
				if err != nil || len(checks) != 0 {
					t.Errorf("check reports = %v, error = %v, want none", checks, err)
				}
			}

			requireNext(t, f, actCloseMet)
			if tc.failClose {
				// The first new write publishes the comment. Fail the close.
				f.edit(func(st *githubtest.State) { st.FailAt = len(st.Writes) + 2 })
				if err := f.reconcile(); err == nil {
					t.Fatal("failed close was not reported")
				}
				if st := f.state(); st.Issue.State != "open" || len(f.closings()) != 1 {
					t.Fatalf("after failed close, issue = %s, comments = %q", st.Issue.State, f.closings())
				}
				f.reopenStore()
			}
			f.must()
			requireNext(t, f, actNone)
			f.must()

			st := f.state()
			if st.Issue.State != "closed" || st.Issue.StateReason != "completed" {
				t.Errorf("issue is %s as %q, want closed as completed", st.Issue.State, st.Issue.StateReason)
			}
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			if st.PR != nil {
				t.Errorf("closed issue has labels %v, statements %v, PR %v", f.labels(), f.statements(), st.PR)
			}
			comments := f.closings()
			if len(comments) != 1 {
				t.Fatalf("closing comments = %q, want one", comments)
			}
			for _, want := range []string{"The " + tc.role + " found", "The default branch covers both criteria. See @\u200bmaintainer.", "`" + head + "`", "`a.txt`"} {
				if !strings.Contains(comments[0], want) {
					t.Errorf("closing comment omits %q: %s", want, comments[0])
				}
			}
			attempts := f.ledger()
			if len(attempts) != 2 || attempts[0].Role != tc.role || attempts[0].Outcome != ledger.OutcomeMet ||
				attempts[0].Met == nil || attempts[0].Met.Closed || attempts[1].Outcome != ledger.OutcomeCompleted ||
				attempts[1].Completion == nil || !attempts[1].Completion.Decision.Equal(attempts[0].Started) || len(h.specs) != 1 {
				t.Errorf("attempts = %+v, harness calls = %d, want one met attempt and its completion", attempts, len(h.specs))
			}
		})
	}
}

// Reopening after the last permitted attempt must replan and then reach final
// triage with the full history, without granting another author attempt.
func TestReopenedMetKeepsSpentAuthorBudget(t *testing.T) {
	const oldGuidance = "Use the old lease format while changing the queue."
	claim := author.MetClaim{Account: "The default branch now meets the requirements."}
	f, h := replanFixture(t, nil)
	ancestor := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	f.repo.Commit("main", map[string]string{"later.txt": "later change\n"}, "advance main")
	claim.Refs = []string{ancestor}
	h.results = []string{
		mustTemplated(author.ImplementerResult{Status: ledger.OutcomeMet, Met: claim}),
		planResult(t),
		mustJSON(ledger.Triage{Action: ledger.TriageMaintainer, Summary: "Review the remaining work"}),
	}
	f.s.config().Limits.Attempts, f.s.config().Limits.Triages = 4, 2
	f.seedReplan("", attemptRow(""))
	blockers := []github.Issue{{Number: 9, State: "closed"}, {Number: 10, State: "closed"}}
	for _, blocker := range blockers {
		f.add(blocker)
	}
	f.edit(func(st *githubtest.State) { st.Blockers = blockers })
	f.seed(func(d *issue.Document) {
		for i := 1; i <= 7; i++ {
			if i == 5 || i == 7 {
				blocker := blockers[(i-5)/2].Number
				d.Ledger.Attempts = append(d.Ledger.Attempts,
					triageRow(ledger.Triage{
						Action: ledger.TriageExisting, Issue: blocker, Guidance: oldGuidance,
					}),
					ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blocker: blocker})
			}
			d.Ledger.Attempts = append(d.Ledger.Attempts, endedRow(config.RoleImplementer, ledger.OutcomeChecksFailed, withDetail(fmt.Sprintf("check failed on attempt %d", i))))
		}
	})

	f.replanStep(actImplement)
	f.replanStep(actCloseMet)
	if last := f.document().Ledger.Last(); f.state().Issue.State != "closed" || last.Outcome != ledger.OutcomeCompleted {
		t.Fatalf("eighth attempt did not close the issue as met: %+v", last)
	}
	f.reopenIssue()
	f.replanStep(actPlan)
	briefHas(t, h.specs[1].Brief, nil, []string{oldGuidance})
	if next := f.next(); next.kind != actTriage || !triageOf(next).Final {
		t.Fatalf("after replanning, next = %+v, want final triage", next)
	}
	f.replanStep(actTriage)
	if len(h.specs) != 3 {
		t.Fatalf("got %d harness calls, want the eighth author attempt, planner and triager", len(h.specs))
	}
	brief := h.specs[2].Brief
	_, history, found := strings.Cut(brief, "\n## History\n\n")
	if !found {
		t.Fatalf("final triage brief has no History section:\n%s", brief)
	}
	history, _, _ = strings.Cut(history, "\n\n")
	for i := 1; i <= 7; i++ {
		briefHas(t, history, []string{fmt.Sprintf("checks_failed: check failed on attempt %d\n", i)}, nil)
	}
	briefHas(t, history, []string{" met: " + claim.Account}, nil)
	f.replanStep(actEscalate)
	f.replanStep(actNone)
}

// Object existence alone must not accept a side-branch commit, and invalid
// path syntax must be refused before Git looks up the argument.
func TestUncheckedMetGoesToTriage(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	side := f.repo.Commit("side", map[string]string{"side.txt": "side only\n"}, "side branch")
	f.repo.Fetch()
	work, err := f.s.ws.Checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		refs   []string
		reason string
	}{
		{name: "side branch commit", refs: []string{side}, reason: "could not verify commit"},
		{name: "unknown commit", refs: []string{strings.Repeat("0", 40)}, reason: "could not verify commit"},
		{name: "missing path", refs: []string{"a.txt", "side.txt"}, reason: "could not verify path"},
		{name: "empty list", reason: "1 to 10 references"},
		{name: "parent traversal", refs: []string{"../etc/passwd"}, reason: "invalid reference"},
		{name: "nested parent traversal", refs: []string{"sub/../a.txt"}, reason: "invalid reference"},
		{name: "option", refs: []string{"--upload-pack=x"}, reason: "invalid reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := author.MetClaim{Account: "The code covers the criterion.", Refs: tc.refs}
			rec := attemptRow(config.RolePlanner)
			if err := f.s.met.Check(ctx, work, claim, &rec); err != nil {
				t.Fatal(err)
			}
			if rec.Outcome != ledger.OutcomeMetUnchecked || rec.Met == nil || !strings.Contains(rec.Met.Unchecked, tc.reason) {
				t.Fatalf("attempt = %+v, evidence = %+v, want unchecked for %q", rec, rec.Met, tc.reason)
			}
			o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), Ledger: ledger.Ledger{Attempts: []ledger.Attempt{rec}}}}
			act := derive(o, withTriage)
			if act.kind != actTriage || !strings.Contains(act.reason, tc.reason) || !strings.Contains(act.reason, claim.Account) {
				t.Errorf("next = %s (%s), want triage with evidence", act.kind, act.reason)
			}
		})
	}
}

// An open PR needs triage and reopening a closed issue needs a new plan,
// even if the implementer had worked from a saved plan.
func TestDeriveMet(t *testing.T) {
	for _, tc := range []struct {
		name   string
		pr     *github.PR
		closed bool
		want   actionKind
	}{
		{name: "close", want: actCloseMet},
		{name: "open PR", pr: githubtest.OpenPR("h1", true), want: actTriage},
		{name: "reopened", closed: true, want: actPlan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := ledger.Attempt{
				Role: config.RoleImplementer, Outcome: ledger.OutcomeMet, Started: planStarted.Add(time.Minute),
				Met: &ledger.MetEvidence{Account: "Evidence for the criterion.", Refs: []string{"a.txt"}, Closed: tc.closed},
			}
			o := observed{Snapshot: issue.Snapshot{Issue: openIssue(), PR: tc.pr, Plan: inForce, Ledger: ledger.Ledger{Attempts: []ledger.Attempt{planned(), a}}}}
			if act := derive(o, withTriage); act.kind != tc.want {
				t.Errorf("next = %s (%s), want %s", act.kind, act.reason, tc.want)
			}
		})
	}
}

// Giving the shared drafting schema met would let the designer and fixer
// return a result that the controller only handles for the implementer.
func TestMetResultSchemas(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema json.RawMessage
		refs   string
		want   bool
	}{
		{name: "planner", schema: plan.Schema, refs: "refs", want: true},
		{name: "implementer", schema: implementerTemplate(t).Schema(), refs: "references", want: true},
		{name: "designer and fixer", schema: author.DraftingSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var schema struct {
				Required   []string
				Properties struct {
					Status struct{ Enum []string }
					Met    *struct {
						Required []string
						// The template's met is null unless its status is met.
						AnyOf []struct{ Required []string }
					}
				}
			}
			if err := json.Unmarshal(tc.schema, &schema); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(schema.Properties.Status.Enum, "met") != tc.want ||
				slices.Contains(schema.Required, "met") != tc.want ||
				(schema.Properties.Met != nil) != tc.want {
				t.Errorf("schema has the wrong met fields: %s", tc.schema)
			}
			if m := schema.Properties.Met; m != nil {
				required := m.Required
				if len(m.AnyOf) > 0 {
					required = m.AnyOf[0].Required
				}
				if !slices.Equal(required, []string{"account", tc.refs}) {
					t.Errorf("met requires %v, want account and %s", required, tc.refs)
				}
			}
		})
	}
}
