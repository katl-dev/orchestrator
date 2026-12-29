package control

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/roles"
)

// Reject delivering before the normal result repair, losing an account on
// restart or rebase, appending it to public text, and retaining a removed group
// from an earlier implementer.
func TestImplementerDecisionAccountSurvivesDeliveryAndRebase(t *testing.T) {
	account := []roles.DecisionGroup{{
		Decision: "Accept the new lease kind",
		Sites: []roles.DecisionSite{
			{Path: "dispatch.go", Line: 1},
			{Path: "validate.go", Line: 1},
			{Path: "lease_test.go", Line: 1},
		},
	}}
	result := implementerResult{Status: outcomeDone, Summary: "Support the new lease.", CommitSubject: "Support the new lease", CommitBody: "The lease is needed.", Decisions: account}
	valid := templated(t, result)
	repeated := strings.Replace(valid, `"path":"validate.go","line":1`, `"path":"dispatch.go","line":1`, 1)
	result.Decisions = nil
	empty := templated(t, result)

	f := newFiling(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.s.config().Slots = 1
	h := &scriptedReviewer{
		results: []string{repeated, valid, empty},
		scripts: []string{
			"printf 'dispatch(newLease)\n' > dispatch.go\nprintf 'case newLease:\n' > validate.go\nprintf 'testLease()\n' > lease_test.go",
			"",
			"printf 'dispatch(otherLease)\n' > dispatch.go",
		},
	}
	f.fakeDelivery(h)
	f.edit(func(st *ghState) { st.TrackPR = true })
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 || !strings.Contains(h.specs[1].Brief, "decisions[0].sites[1]") {
		t.Fatalf("expected a repair for the repeated site, got %d launches", len(h.specs))
	}
	first := f.lastAttempt(config.RoleImplementer)
	requireAccount := func(head string, want []roles.DecisionGroup) {
		t.Helper()
		if got := f.document().Ledger.authorDecisions(head); !reflect.DeepEqual(got, want) {
			t.Fatalf("account for %s = %+v, want %+v", head, got, want)
		}
		if strings.Contains(f.state().PRBody, account[0].Decision) ||
			strings.Contains(f.repo.Run(f.repo.Origin, "show", "-s", "--format=%B", head), account[0].Decision) {
			t.Fatal("decision account leaked into public delivery text")
		}
	}
	if first.Outcome != outcomeDone || first.Head == "" {
		t.Fatalf("expected checked delivery, got %q", f.outcomes())
	}
	f.reopenStore()
	requireAccount(first.Head, account)

	rebase := func(file string) string {
		t.Helper()
		f.repo.Commit("main", map[string]string{file: "base change\n"}, "Move base")
		o, err := f.s.observe(t.Context(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if err := runRebase(f.s, t.Context(), jobOf(o), o, action{}); err != nil {
			t.Fatal(err)
		}
		head := f.repo.Run(f.repo.Origin, "rev-parse", branchName(7))
		if head == o.pr.Head.SHA {
			t.Fatal("rebase did not rewrite the head")
		}
		f.reopenStore()
		return head
	}
	rebased := rebase("base-one.txt")
	requireAccount(rebased, account)

	o, err := f.s.observe(t.Context(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := runImplement(f.s, t.Context(), jobOf(o), o, action{kind: actImplement, fix: &fixInput{head: rebased}}); err != nil {
		t.Fatal(err)
	}
	latest := f.lastAttempt(config.RoleImplementer)
	if latest.Outcome != outcomeDone || latest.Head == rebased || latest.Head == "" {
		t.Fatalf("expected replacement delivery, got %+v", latest)
	}
	f.reopenStore()
	requireAccount(latest.Head, []roles.DecisionGroup{})
	requireAccount(rebase("base-two.txt"), []roles.DecisionGroup{})
}

// A missing account in an old ledger must decode and never revive an account
// from an earlier head. Unsuccessful attempts cannot replace a delivered one.
func TestLegacyImplementerDecisionAccount(t *testing.T) {
	var legacy Attempt
	if err := json.Unmarshal([]byte(`{"role":"implementer","outcome":"done","head":"legacy"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	l := Ledger{Attempts: []Attempt{
		{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "old", Decisions: []roles.DecisionGroup{{Decision: "Superseded account"}}},
		legacy,
		{Role: config.RoleImplementer, Outcome: outcomeFailed, Head: "legacy", Decisions: []roles.DecisionGroup{{Decision: "Failed account"}}},
		{Role: roleKindling, Outcome: outcomeRebased, From: "legacy", Head: "rebased"},
	}}
	if author := l.author("rebased", config.RoleImplementer); author == nil || author.Head != "legacy" {
		t.Fatalf("legacy author = %+v", author)
	}
	if got := l.authorDecisions("rebased"); got != nil {
		t.Fatalf("legacy decisions = %+v, want nil", got)
	}
}

// Incorrect shape and status combinations must use the same result repair
// as repeated sites, without running the checks for a refused result.
func TestImplementerDecisionAccountRepair(t *testing.T) {
	good := doneResult(t)
	for _, tc := range []struct {
		name, raw, problem string
	}{
		{"bad site", strings.Replace(good, `"decisions":[]`, `"decisions":[{"decision":"Repeat choice","sites":[{"path":"../a.go","line":1},{"path":"b.go","line":2},{"path":"c.go","line":3}]}]`, 1), "decisions[0].sites[0]"},
		{"null on done", strings.Replace(good, `"decisions":[]`, `"decisions":null`, 1), "decisions"},
		{"non-null on met", strings.Replace(templated(t, implementerResult{Status: outcomeMet, Met: metClaim{Account: "Already met.", Refs: []string{"a.go"}}}), `"decisions":null`, `"decisions":[]`, 1), "decisions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := newImplementer(t, tc.raw, good)
			if err := f.runAuthor(); err != nil {
				t.Fatal(err)
			}
			if h.calls != 2 || !strings.Contains(h.readBrief(t, 2), tc.problem+":") {
				t.Fatalf("expected a result repair naming %s after the first launch", tc.problem)
			}
			if attempt := f.lastAttempt(config.RoleImplementer); attempt.Outcome != outcomeDone || attempt.Decisions == nil || len(attempt.Decisions) != 0 {
				t.Fatalf("expected a delivered empty account, got %+v", attempt)
			}
		})
	}
}

// The formatter changes a cited addition before the check. A switch that
// adopts the decoded result must reuse the text captured before that change.
func TestDecisionSpreadFormatterAcrossSwitch(t *testing.T) {
	sites := []roles.DecisionSite{{Path: "a.go", Line: 1}, {Path: "b.go", Line: 1}, {Path: "c.go", Line: 1}}
	result := implementerResult{
		Status: outcomeDone, Summary: "Register a role.", CommitSubject: "Register a role",
		CommitBody: "Extend the role lists.", Decisions: []roles.DecisionGroup{{Decision: "Extend role registration", Sites: sites}},
	}
	for _, name := range []string{"plain check", "adopted check"} {
		t.Run(name, func(t *testing.T) {
			f, h := switchAuthorFixture(t, []string{templated(t, result)},
				"printf 'registerRole()\n' > a.go\nprintf 'validateRole()\n' > b.go\nprintf 'dispatchRole()\n' > c.go")
			f.edit(func(st *ghState) { st.TrackPR = true })
			f.s.config().Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 100}
			f.s.config().Commands.Fix = [][]string{{"bash", "-ec", "printf 'otherRegistration()\n' > a.go"}}
			if name == "adopted check" {
				f.s.config().Commands.Check = []string{"bash", "-ec", holdChild + "\nprintf 'first check failed\n'\nexit 1"}
				before := f.document().Ledger
				work := f.s.ws.IssueWorktree(7)
				if err := f.s.reconcile(t.Context(), 7); err != nil {
					t.Fatal(err)
				}
				waitSwitchMarker(t, work, "ready")
				f.s.drainForSwitch()
				releaseSwitchChild(t, work)
				f.s.jobs.Wait()
				assertSuspended(t, f, before)
				f.restartReplan()
				t.Cleanup(f.s.jobs.Wait)
			}
			f.s.config().Commands.Check = []string{"bash", "-ec", `test "$(cat a.go)" = 'otherRegistration()'`}
			f.replanStep(actImplement)
			if got := f.lastAttempt(config.RoleImplementer); got.Outcome != outcomeDone || len(h.specs) != 1 {
				t.Fatalf("expected one passing delivery, got %+v and %d launches", got, len(h.specs))
			}
			o := spreadObserve(t, f)
			if len(o.spreadHead.Candidates) != 0 || len(o.spreadHead.Discarded) != 1 || o.spreadHead.Discarded[0] != sites[0] {
				t.Fatalf("formatter-invalidated account = %+v", o.spreadHead)
			}
		})
	}
}
