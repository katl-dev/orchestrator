package unblock_test

import (
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/unblock"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// ceilEditTransport edits GitHub's state once, before the request of a route.
type ceilEditTransport struct {
	g     githubtest.GitHub
	route string
	edit  func(*githubtest.State)
	once  sync.Once
}

func (c *ceilEditTransport) on(route string, edit func(*githubtest.State)) {
	c.route, c.edit, c.once = route, edit, sync.Once{}
}

func (c *ceilEditTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	route := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/repos/o/r/")
	if state := r.URL.Query().Get("state"); state != "" {
		route += "?state=" + state
	}
	if route == c.route {
		c.once.Do(func() { c.g.Edit(c.edit) })
	}
	return c.g.RoundTrip(r)
}

// ceilSplitHarness is issue 7 with an open pull request and a ceiling triage
// that decided to split it, not yet applied.
func ceilSplitHarness(t *testing.T) (*movedHarness, *ceilEditTransport) {
	t.Helper()
	tr := &ceilEditTransport{}
	h := newMovedHarnessOver(t, func(g githubtest.GitHub) http.RoundTripper {
		tr.g = g
		return tr
	})
	decision := replanDecision(ledger.TriageSplit, ledger.PrClose)
	decision.MovedOutcome = "malformed leases are rejected."
	h.edit(func(st *githubtest.State) {
		st.Issue.Body = filingtest.FormBody("Read leases and expire them.", decision.MovedOutcome+" the queue expires leases.")
	})
	head := h.pullRequest()
	triage := decidetest.TriageRow(decision, decidetest.WithStarted(decidetest.PlanStarted))
	triage.Purpose = ledger.PurposeCeilingTriage
	triage.TriageTarget = &ledger.TriageTarget{SourceScope: issue.ClosureScope(h.facts().Issue), PR: 70, Head: head, AllowFiling: true}
	replacement := h.facts().Issue
	replacement.Body = issue.ReplacementBody(replacement, decision.ReplacementBody)
	triage.TriageTarget.ReplacementScope = issue.ClosureScope(replacement)
	h.record(decidetest.Planned(), triage)
	return h, tr
}

// ceilApply is apply over the facts of an implementer's issue.
func ceilApply(h *movedHarness) error {
	o := h.facts()
	o.Author = config.RoleImplementer
	return h.u.Apply(h.t.Context(), o, decidetest.Limits)
}

func ceilLedger(h *movedHarness) []ledger.Attempt {
	return controltest.Load(h.t, h.store, 7).Ledger.Attempts
}

func ceilCreated(h *movedHarness) []github.Issue { return h.g.Created() }

// Rejects a replay that files the part twice, disposes of the pull request
// twice, or records other than one completion, whichever response was lost.
func TestCeilingSplitLostWrites(t *testing.T) {
	for _, tc := range []struct {
		name      string
		failures  []string
		lastLost  bool
		completed bool // the split is recorded before the last failure
	}{
		{name: "marker", failures: []string{"PATCH issues/7"}, lastLost: true},
		{name: "part", failures: []string{"POST issues"}, lastLost: true},
		{name: "link", failures: []string{linkWrite}, lastLost: true},
		{name: "pull request", failures: []string{"PATCH pulls/70"}, lastLost: true},
		{name: "rewrite", failures: []string{linkWrite, "PATCH issues/7"}, lastLost: true},
		{name: "after branch deletion", failures: []string{"POST issues/7/comments"}, lastLost: true},
		{name: "marker cleanup", failures: []string{linkWrite, "PATCH issues/7", "PATCH issues/7"}, completed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := ceilSplitHarness(t)
			before := ceilLedger(h)
			for i, failure := range tc.failures {
				last := i == len(tc.failures)-1
				h.edit(func(st *githubtest.State) { st.Lost, st.FailOn = !last || tc.lastLost, failure })
				if err := ceilApply(h); err == nil || h.state().FailOn != "" {
					t.Fatalf("expected an error from %s: %v, writes %v", failure, err, h.state().Writes)
				}
			}
			if tc.completed {
				if !strings.Contains(h.state().Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
					t.Fatal("the failed cleanup removed the split marker")
				}
				if err := h.u.ClearSplitMarker(t.Context(), 7); err != nil {
					t.Fatal(err)
				}
			} else if err := ceilApply(h); err != nil {
				t.Fatal(err)
			}

			st, created := h.state(), ceilCreated(h)
			if len(created) != 1 || h.writes("POST issues") != 1 {
				t.Fatalf("expected one part created, got %d, writes %v", len(created), st.Writes)
			}
			part := created[0].Number
			if !slices.Equal(st.Edges[7], []int{part}) {
				t.Fatalf("source dependencies %v, want only #%d", st.Edges[7], part)
			}
			if !strings.Contains(created[0].Body, "malformed leases are rejected.") {
				t.Fatalf("part body = %q", created[0].Body)
			}
			attempts := ceilLedger(h)
			if len(attempts) != len(before)+1 || !reflect.DeepEqual(before, attempts[:len(before)]) {
				t.Fatalf("expected the original ledger plus one completion, got %+v", attempts)
			}
			completion := attempts[len(before)]
			if completion.Outcome != ledger.OutcomeReplanned || completion.Purpose != ledger.PurposeCeilingTriage || completion.Replan == nil ||
				completion.Replan.SplitPart != part || !completion.Replan.TriageStarted.Equal(before[len(before)-1].Started) {
				t.Fatalf("completion = %+v, want the ceiling split of #%d", completion, part)
			}
			if st.PR.State != "closed" || h.writes("PATCH pulls/70") != 1 || h.branchExists() {
				t.Fatalf("expected one closure and branch deletion: writes %v", st.Writes)
			}
			for n, kind := range map[int]string{70: issue.KindPRClose, 7: issue.KindBlocked} {
				count := 0
				for _, c := range st.Comments[n] {
					if strings.Contains(c.Body, issue.MarkerPrefix(kind)) {
						count++
					}
				}
				if count != 1 {
					t.Errorf("got %d %s comments on #%d, want one", count, kind, n)
				}
			}
			if strings.Contains(st.Issue.Body, issue.MarkerPrefix(issue.KindSplit)) {
				t.Fatalf("split marker remains after completion: %q", st.Issue.Body)
			}
		})
	}
}

// Rejects a split that goes ahead over a head, a scope or a stacked pull
// request that changed after triage.
func TestCeilingSplitRefusesChangedTarget(t *testing.T) {
	for _, tc := range []struct {
		name, refusal string
		change        func(*movedHarness)
	}{
		{
			"head",
			"The pull request or its head changed after triage.",
			func(h *movedHarness) {
				h.repo.Commit(issue.BranchName(7), map[string]string{"elsewhere.txt": "updated"}, "another push")
				h.repo.Run(h.repo.Origin, "checkout", "-q", "main")
			},
		},
		{
			"scope",
			"The source scope changed after ceiling triage.",
			func(h *movedHarness) {
				h.edit(func(st *githubtest.State) {
					st.Issue.Body = filingtest.FormBody("Third version.", "A different outcome.")
				})
			},
		},
		{
			"stacked PR",
			"Open PR #71 still uses the issue's branch as its base. Restack it before continuing.",
			func(h *movedHarness) {
				h.edit(func(st *githubtest.State) {
					p := github.PR{Number: 71, State: "open"}
					p.Base.Ref = issue.BranchName(7)
					st.OtherPRs = []github.PR{p}
				})
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := ceilSplitHarness(t)
			tc.change(h)

			err := ceilApply(h)

			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("Apply = %v, want the refusal %q", err, tc.refusal)
			}
			h.requireRefusal(err)
			if len(ceilCreated(h)) != 0 || h.state().PR.State != "open" || !h.branchExists() {
				t.Fatalf("refused split changed work: %v", h.state().Writes)
			}
		})
	}
}

// Rejects a split that rewrites a third body, skips the live body check on
// replay, or cleans up from the old body after a refusal or completion.
func TestCeilingSplitPreservesEditsDuringWrites(t *testing.T) {
	for _, tc := range []struct {
		name, trigger string
		parts         int
		replay        bool
		completed     bool
	}{
		{name: "before marker", trigger: "GET issues?state=all"},
		{name: "before replacement", trigger: "POST issues", parts: 1},
		{name: "replaying replacement", trigger: "GET issues?state=all", parts: 1, replay: true},
		{name: "before cleanup", trigger: "POST issues/7/comments", parts: 1, completed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, tr := ceilSplitHarness(t)
			attempts := ceilLedger(h)
			pending := attempts[len(attempts)-1]
			marker, err := issue.EncodeMarker(issue.KindSplit, pending.Started)
			if err != nil {
				t.Fatal(err)
			}
			if tc.replay {
				// Arm the failure after the marker write so the response
				// lost is the replacement's.
				tr.on("POST issues", func(st *githubtest.State) { st.Lost, st.FailOn = true, "PATCH issues/7" })
				if err := ceilApply(h); err == nil {
					t.Fatal("expected a lost replacement response")
				}
				want := issue.ReplacementScope(pending.Triage.ReplacementBody) + "\n\n" + marker
				if st := h.state(); st.Issue.Body != want || st.PR.State != "open" {
					t.Fatalf("lost response did not leave the replacement and open PR: %v", st.Writes)
				}
			}
			edited := filingtest.FormBody("Third version.", "A different outcome.")
			tr.on(tc.trigger, func(st *githubtest.State) {
				hasMarker := strings.Contains(st.Issue.Body, marker)
				if hasMarker != (tc.parts > 0) {
					t.Errorf("split marker present at edit = %t", hasMarker)
				}
				st.Issue.Body = edited
				if hasMarker {
					st.Issue.Body += "\n\n" + marker
				}
			})

			err = ceilApply(h)

			if tc.completed && err != nil {
				t.Fatal(err)
			}
			if !tc.completed {
				h.requireRefusal(err)
			}
			if got := h.state().Issue.Body; strings.TrimSpace(issue.StripMarkers(got)) != strings.TrimSpace(edited) {
				t.Fatalf("source body = %q, want %q", got, edited)
			}
			parts := ceilCreated(h)
			if len(parts) != tc.parts || h.writes("POST issues") != tc.parts {
				t.Fatalf("filed %v, want %d parts filed once", parts, tc.parts)
			}
			if len(parts) > 0 && !slices.Contains(h.state().Edges[7], parts[0].Number) {
				t.Fatal("filed part does not block the source")
			}
			completions := 0
			for _, a := range ceilLedger(h) {
				if a.Replan != nil {
					completions++
				}
			}
			if tc.completed {
				if completions != 1 || h.state().PR.State != "closed" || h.branchExists() {
					t.Fatalf("split did not settle: %v", h.state().Writes)
				}
			} else if completions != 0 || h.state().PR.State != "open" || !h.branchExists() {
				t.Fatalf("refused split disposed of work: %v", h.state().Writes)
			}
		})
	}
}

// Rejects accepting an edited replacement on replay, including a title change
// missed by the body check or an extra marker missed by the scope check.
func TestCeilingSplitRefusesEditedReplacement(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*github.Issue)
	}{
		{
			"body text",
			func(i *github.Issue) {
				i.Body = strings.Replace(i.Body, "The issue now covers the queue.", "Third version.", 1)
			},
		},
		{"title only", func(i *github.Issue) { i.Title += " (edited)" }},
		{"marker only", func(i *github.Issue) { i.Body += "\n\n" + issue.KeyMarker(issue.KindStatement, "unrelated") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, _ := ceilSplitHarness(t)
			h.edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, "PATCH pulls/70" })
			if err := ceilApply(h); err == nil {
				t.Fatal("expected a lost write response")
			}
			if body := h.state().Issue.Body; !strings.Contains(body, "The issue now covers the queue.") {
				t.Fatalf("issue was not rewritten: %q", body)
			}
			h.edit(func(st *githubtest.State) { tc.edit(&st.Issue) })

			err := ceilApply(h)

			if err == nil || !strings.Contains(err.Error(), "The source scope changed after ceiling triage.") {
				t.Fatalf("Apply = %v, want a changed-scope refusal", err)
			}
			h.requireRefusal(err)
		})
	}
}

// requireRefusal fails the test unless err is a refusal.
func (h *movedHarness) requireRefusal(err error) {
	h.t.Helper()
	if _, ok := errors.AsType[unblock.Refusal](err); !ok {
		h.t.Fatalf("Apply = %v, want a refusal", err)
	}
}
