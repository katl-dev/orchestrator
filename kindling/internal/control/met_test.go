package control

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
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

			head := f.repo.run(f.repo.origin, "rev-parse", "main")
			claim := metClaim{Account: "The default branch covers both criteria. See @maintainer.", Refs: []string{head, "a.txt"}}
			h := &scriptedReviewer{}
			if tc.role == config.RolePlanner {
				h.results = []string{mustJSON(plannerResult{Status: "met", Risk: []riskMark{}, Met: claim})}
			} else {
				h.results = []string{mustJSON(map[string]any{
					"status": "met", "summary": "", "commit_subject": "", "commit_body": "",
					"need": map[string]any{
						"kind": "", "summary": "", "what": "", "why": "", "issue": 0,
						"tools": []string{}, "state": "", "suggest": "", "category": "", "do": "",
					},
					"drafts": []draft{}, "met": claim,
				})}
				h.scripts = []string{"printf 'local change\\n' > a.txt"}
			}
			f.fakeDelivery(h)
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if tc.role == config.RolePlanner {
				if err := f.s.planJob(ctx, o); err != nil {
					t.Fatal(err)
				}
				if f.document().latestPlan() != nil {
					t.Fatal("met created a plan")
				}
			} else {
				if err := f.s.implementJob(ctx, o, action{kind: actImplement}); err != nil {
					t.Fatal(err)
				}
				work := filepath.Join(f.s.ws.issueDir(7), "src")
				if got := f.repo.run(work, "rev-parse", "HEAD"); got != head {
					t.Errorf("worktree HEAD = %q, want original %q", got, head)
				}
				if got := f.repo.run(f.repo.origin, "for-each-ref", "refs/heads/"+branchName(7)); got != "" {
					t.Errorf("implementer pushed a branch: %s", got)
				}
				if got := f.repo.run(work, "for-each-ref", keptRef(7)); got != "" {
					t.Errorf("implementer changes were kept for the next attempt: %s", got)
				}
				checks, err := filepath.Glob(filepath.Join(f.s.ws.issueDir(7), "reports", "check-*.log"))
				if err != nil || len(checks) != 0 {
					t.Errorf("check reports = %v, error = %v, want none", checks, err)
				}
			}

			requireNext(t, f, actCloseMet)
			if tc.failClose {
				// The first new write publishes the comment. Fail the close.
				f.edit(func(st *ghState) { st.FailAt = len(st.Writes) + 2 })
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
			if slices.Contains(f.labels(), labelActionNeeded) || len(f.statements()) != 0 || st.PR != nil {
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
			if len(attempts) != 1 || attempts[0].Role != tc.role || attempts[0].Outcome != outcomeMet ||
				attempts[0].Met == nil || !attempts[0].Met.Closed || len(h.specs) != 1 {
				t.Errorf("attempts = %+v, harness calls = %d, want one met attempt marked closed", attempts, len(h.specs))
			}
		})
	}
}

// Object existence alone must not accept a side-branch commit, and invalid
// path syntax must be refused before Git looks up the argument.
func TestUncheckedMetGoesToTriage(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	side := f.repo.commit("side", map[string]string{"side.txt": "side only\n"}, "side branch")
	f.repo.fetch()
	work, err := f.s.ws.checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name   string
		refs   []string
		reason string
	}{
		{name: "side branch commit", refs: []string{side}, reason: "could not verify commit"},
		{name: "missing path", refs: []string{"a.txt", "side.txt"}, reason: "could not verify path"},
		{name: "empty list", reason: "1 to 10 references"},
		{name: "parent traversal", refs: []string{"../etc/passwd"}, reason: "invalid reference"},
		{name: "nested parent traversal", refs: []string{"sub/../a.txt"}, reason: "invalid reference"},
		{name: "option", refs: []string{"--upload-pack=x"}, reason: "invalid reference"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claim := metClaim{Account: "The code covers the criterion.", Refs: tc.refs}
			rec := Attempt{Role: config.RolePlanner}
			if err := f.s.checkMet(ctx, work, claim, &rec); err != nil {
				t.Fatal(err)
			}
			if rec.Outcome != outcomeMetUnchecked || rec.Met == nil || !strings.Contains(rec.Met.Unchecked, tc.reason) {
				t.Fatalf("attempt = %+v, evidence = %+v, want unchecked for %q", rec, rec.Met, tc.reason)
			}
			o := observed{issue: openIssue(), ledger: Ledger{Attempts: []Attempt{rec}}}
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
		{name: "open PR", pr: openPR("h1", true), want: actTriage},
		{name: "reopened", closed: true, want: actPlan},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := Attempt{
				Role: config.RoleImplementer, Outcome: outcomeMet, Started: planStarted.Add(time.Minute),
				Met: &MetEvidence{Account: "Evidence for the criterion.", Refs: []string{"a.txt"}, Closed: tc.closed},
			}
			o := observed{issue: openIssue(), pr: tc.pr, plan: inForce, ledger: Ledger{Attempts: []Attempt{planned(), a}}}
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
		want   bool
	}{
		{name: "planner", schema: plannerSchema, want: true},
		{name: "implementer", schema: implementerSchema, want: true},
		{name: "designer and fixer", schema: draftingSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var schema struct {
				Required   []string
				Properties struct {
					Status struct{ Enum []string }
					Met    *struct{ Required []string }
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
			if m := schema.Properties.Met; m != nil && !slices.Equal(m.Required, []string{"account", "refs"}) {
				t.Errorf("met requires %v, want account and refs", m.Required)
			}
		})
	}
}
