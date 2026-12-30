package control

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// An earlier issue filed under the same slug must not consume the new
// investigation's follow-up. A retry must keep the new dependant link.
func TestGroomFilesFollowupFromReopenedSpike(t *testing.T) {
	f := newFiling(t, "kind/spike")
	f.add(github.Issue{Number: 10, Title: "Write an installer"})
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{10: {7}} })
	mergeReport := func(number int, head string, followup ledger.Followup) {
		pr := githubtest.OpenPR(head, false)
		pr.Number, pr.Merged, pr.State, pr.Head.Ref = number, true, "closed", issue.BranchName(7)
		f.edit(func(st *githubtest.State) { st.PR = pr })
		inv := decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead(head), decidetest.WithStarted(time.Now()))
		inv.Answer, inv.Report = "answered", "docs/spikes/7-registry.md"
		inv.Dependants, inv.Followups = []int{10}, []ledger.Followup{followup}
		f.seed(func(d *issue.Document) { d.Ledger.Attempts = append(d.Ledger.Attempts, inv) })
	}
	followup := spikeFollowups()[0]
	mergeReport(70, "first-report", followup)
	f.must()
	if st := f.state(); st.Issue.State != "closed" || !slices.Contains(st.Edges[10], 100) {
		t.Fatalf("first report did not file and link: edges %v, writes %v", st.Edges, st.Writes)
	}
	f.edit(func(st *githubtest.State) { st.SetIssueState(100, "closed", "completed") })
	f.reopenIssue()
	followup.Title = "Add DNS support to the installer"
	followup.Body = "**Done when:** The installer resolves internal names."
	mergeReport(71, "second-report", followup)
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/10/dependencies/blocked_by" })
	if err := f.reconcile(); err == nil || f.writes("POST issues") != 2 || f.state().Issue.State != "open" {
		t.Fatalf("new work was not filed before the link failure: %v, writes %v", err, f.state().Writes)
	}
	f.restartReplan()
	f.must()
	filed, st := f.created(), f.state()
	if len(filed) != 2 || filed[1].Title != followup.Title || !slices.Contains(st.Edges[10], filed[1].Number) ||
		st.Issue.State != "closed" || len(f.closings()) != 2 {
		t.Fatalf("second report did not file and link once: filed %v, edges %v, writes %v", filed, st.Edges, st.Writes)
	}
}

// Reject closing on an accepted but unobserved link, filing duplicates after
// an interrupted write, and overlooking a dependant added after the brief.
func TestGroomVerifiesLinksAndRecoversFiling(t *testing.T) {
	for _, failure := range []string{"hidden link", "interrupted link"} {
		t.Run(failure, func(t *testing.T) {
			f := newFiling(t, "kind/spike", "area/runner")
			f.add(github.Issue{Number: 10, Title: "Write an installer"})
			f.add(github.Issue{Number: 11, Title: "Package a CLI"})
			f.edit(func(st *githubtest.State) {
				st.Edges = map[int][]int{10: {7}, 11: {7}}
				if failure == "hidden link" {
					st.HideEdges = 10
				} else {
					st.FailOn = "POST issues/10/dependencies/blocked_by"
				}
			})

			pr := githubtest.OpenPR("report-head", true)
			pr.Merged, pr.State = true, "closed"
			pr.Head.Ref = issue.BranchName(7)
			f.edit(func(st *githubtest.State) { st.PR = pr })
			investigation := decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead(pr.Head.SHA))
			investigation.Answer = "answered"
			investigation.Followups = spikeFollowups()
			investigation.Dependants = []int{10}
			investigation.Report = "docs/spikes/7-registry.md"
			f.record(investigation)

			if err := f.reconcile(); err == nil {
				t.Fatal("grooming unexpectedly succeeded")
			}
			created := f.created()
			last := f.document().Ledger.Last()
			if len(created) != 2 || f.state().Issue.State != "open" || last.Outcome == ledger.OutcomeGroomed ||
				len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))) != 0 {
				t.Fatalf("after failure, created = %v, issue = %s, outcome = %s", created, f.state().Issue.State, last.Outcome)
			}
			f.edit(func(st *githubtest.State) { st.HideEdges = 0 })
			f.must()

			a, b := created[0].Number, created[1].Number
			st := f.state()
			for n, want := range map[int][]int{10: {7, a}, 11: {7, a, b}} {
				if got := slices.Sorted(slices.Values(st.Edges[n])); !slices.Equal(got, want) {
					t.Errorf("#%d blockers = %v, want %v", n, got, want)
				}
			}
			if f.writes("POST issues") != 2 || st.Issue.State != "closed" || st.Writes[len(st.Writes)-1] != "PATCH issues/7" {
				t.Errorf("grooming should reuse both filings and close last, state = %s, writes = %v", st.Issue.State, st.Writes)
			}
			if !slices.ContainsFunc(f.ledger(), func(row ledger.Attempt) bool {
				return row.Outcome == ledger.OutcomeGroomed && slices.Equal(row.Filed, []int{a, b})
			}) {
				t.Errorf("ledger = %s, want grooming of #%d and #%d", f.outcomes(), a, b)
			}
			for _, i := range f.created() {
				if !i.HasLabel("area/runner") {
					t.Errorf("follow-up #%d lost the spike's area", i.Number)
				}
			}
		})
	}
}

// A matching dependant may stand for the follow-up only if it need not wait
// on that follow-up. Reject grooming that loses work by matching a dependant
// that the report names or that was linked to the spike after the brief.
func TestGroomMatchesOnlyUnlinkedDependant(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dependants []int
		blocks     []int
		wantNew    bool
	}{
		{"named dependant", []int{10}, []int{10}, true},
		{"late dependant", nil, nil, true},
		{"unlinked dependant", []int{10}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t, "kind/spike")
			followup := spikeFollowups()[0]
			followup.Blocks = tc.blocks
			f.add(github.Issue{Number: 10, Title: followup.Title, Body: followup.Body})
			f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{10: {7}} })
			pr := githubtest.OpenPR("report-head", true)
			pr.Merged, pr.State = true, "closed"
			o := observe.Observation{
				Facts: decide.Facts{
					Snapshot: issue.Snapshot{
						Issue:  f.state().Issue,
						Author: config.RoleInvestigator,
						PR:     pr,
					},
					Investigation: &ledger.Attempt{Answer: "answered", Followups: []ledger.Followup{followup}, Dependants: tc.dependants},
				},
			}

			if err := f.s.groom(context.Background(), o, func(st ledger.Statement) error { return f.s.handOver(context.Background(), o, st) }); err != nil {
				t.Fatal(err)
			}
			st := f.state()
			if st.Issue.State != "closed" {
				t.Fatalf("spike state = %s, want closed", st.Issue.State)
			}
			created := f.created()
			comments := f.commentsOn(10, issue.MarkerPrefix(issue.KindDraft))
			wantBlockers := []int{7}
			if tc.wantNew {
				if len(created) != 1 || len(comments) != 0 {
					t.Fatalf("wanted a new follow-up, created = %v, comments = %v", created, comments)
				}
				wantBlockers = append(wantBlockers, created[0].Number)
			} else if len(created) != 0 || len(comments) != 1 {
				t.Fatalf("wanted a matched follow-up, created = %v, comments = %v", created, comments)
			}
			if got := slices.Sorted(slices.Values(st.Edges[10])); !slices.Equal(got, wantBlockers) {
				t.Errorf("#10 blockers = %v, want %v", got, wantBlockers)
			}
		})
	}
}

// A full dependant must keep waiting on the spike. Releasing its hold
// starts a new investigation even when the dependant has room again.
func TestGroomDependencyCapacity(t *testing.T) {
	for _, slotFreed := range []bool{false, true} {
		name := "still full"
		if slotFreed {
			name = "slot freed"
		}
		t.Run(name, func(t *testing.T) { testGroomDependencyCapacity(t, slotFreed) })
	}
}

func testGroomDependencyCapacity(t *testing.T, slotFreed bool) {
	f := newFiling(t, "kind/spike")
	f.add(github.Issue{Number: 10, Title: "Waiting issue"})
	f.fillBlockers(10, 16)
	pr := githubtest.OpenPR("report-head", true)
	pr.Merged, pr.State, pr.Head.Ref = true, "closed", issue.BranchName(7)
	f.edit(func(st *githubtest.State) {
		st.Edges[10] = append(st.Edges[10], 7)
		st.PR = pr
	})
	a := decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead(pr.Head.SHA))
	a.Answer, a.Report = "answered", "docs/spikes/7-registry.md"
	a.Followups, a.Dependants = spikeFollowups()[:1], []int{10}
	f.record(a)
	f.must()
	assertHeld(t, f)
	held := f.document().Ledger.Last()
	if held.Outcome != ledger.OutcomeEscalated || held.Statement == nil || held.Statement.Cause != ledger.CauseSpike ||
		len(f.statements()) != 1 || f.writes("POST issues/10/dependencies/blocked_by") != 0 {
		t.Fatalf("expected a spike hold without writing the refused link: last = %+v, statements = %v, writes = %v", held, f.statements(), f.state().Writes)
	}
	attemptsBeforeRelease := len(f.ledger())
	filedBeforeRelease := f.writes("POST issues")
	wantBlockers := 100
	if slotFreed {
		f.edit(func(st *githubtest.State) { st.Edges[10] = st.Edges[10][1:] })
		wantBlockers--
	}
	f.removeLabel(issue.LabelActionNeeded)
	f.must()
	f.reopenStore()
	f.must()
	f.must()
	requireNext(t, f, decide.ActImplement)
	for _, a := range f.ledger()[attemptsBeforeRelease:] {
		if a.Outcome == ledger.OutcomeFilingRefused || a.Outcome == ledger.OutcomeGroomed {
			t.Fatalf("grooming outcome after release: %+v", a)
		}
	}
	st := f.state()
	if st.Issue.State != "open" || len(st.Edges[10]) != wantBlockers || !slices.Contains(st.Edges[10], 7) ||
		f.writes("POST issues/10/dependencies/blocked_by") != 0 || len(f.statements()) != 1 ||
		f.writes("POST issues") != filedBeforeRelease {
		t.Fatalf("release lost the wait or repeated grooming: blockers = %v, statements = %v, writes = %v", st.Edges[10], f.statements(), st.Writes)
	}
	assertNotHeld(t, f)
}
