package control

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const postPrerequisite = "POST issues/7/dependencies/blocked_by"

func prerequisiteNeed(numbers ...int) Need {
	n := Need{
		Kind: needPrerequisite, Summary: "A prerequisite must land first",
		What: "The code needs its result.", Why: "The change belongs in a separate issue.",
	}
	if len(numbers) > 0 {
		n.Issue = numbers[0]
		n.Summary = "Blocked by " + issueRefs(numbers) + ": the code needs these changes"
	}
	return n
}

func prerequisiteResult(t *testing.T, role string, need Need) string {
	t.Helper()
	switch role {
	case config.RolePlanner:
		return marshal(t, plannerResult{Status: outcomeStopped, Need: need})
	case config.RoleImplementer:
		return mustTemplated(implementerResult{Status: outcomeStopped, Need: need})
	default:
		return marshal(t, implementerResult{Status: outcomeStopped, Need: need})
	}
}

// Raising the triage allowance or running a diagnoser cannot satisfy this
// test. Only the authoring role may run, and the budgets must stay spent.
func TestLinkNamedPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name       string
		spent      int
		generation int
		role       string
		open       []int
		closed     []int
	}{
		{name: "spent budgets", spent: 2, role: config.RolePlanner, open: []int{30}},
		{name: "remaining allowance", spent: 1, role: config.RolePlanner, open: []int{30}},
		{name: "generation bound", generation: maxTriageGeneration, role: config.RolePlanner, open: []int{30}},
		{name: "multiple", role: config.RolePlanner, open: []int{30, 31}},
		{name: "mixed", role: config.RolePlanner, open: []int{30}, closed: []int{31}},
		{name: "implementer", spent: 2, role: config.RoleImplementer, open: []int{30, 31}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			need := prerequisiteNeed(slices.Concat(tc.open, tc.closed)...)
			next, resumed := actPlan, planResult(t)
			if tc.role == config.RoleImplementer {
				next, resumed = actImplement, replanDelivery
			}
			f, h := replanFixture(t, []string{prerequisiteResult(t, tc.role, need), resumed}, "", "touch delivery.txt")
			f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			if tc.role == config.RoleImplementer {
				f.seedReplan("", attemptRow(""))
			}
			f.markOrigin(origin{For: 9, Key: "prerequisite-test", Generation: tc.generation})
			history := f.ledger()
			for range tc.spent {
				history = append(history, doneRow(config.RoleTriager),
					kindlingRow(outcomeDeferred))
			}
			f.record(append(history, doneRow(config.RoleDiagnoser, func(a *Attempt) { a.Triage = &Triage{Action: triageRetry} }),
				kindlingRow(outcomeDeferred))...)
			for _, n := range tc.open {
				f.add(github.Issue{Number: n})
			}
			for _, n := range tc.closed {
				f.add(github.Issue{Number: n, State: "closed"})
			}

			f.replanStep(next)
			f.replanStep(actUnblock)
			f.replanStep(actWait)
			if got := f.state().Edges[7]; !slices.Equal(got, tc.open) {
				t.Fatalf("blockers = %v, want %v", got, tc.open)
			}
			assertNotHeld(t, f)
			if len(h.specs) != 1 {
				t.Fatal("linking should neither run another agent nor raise Action needed")
			}
			for i, n := range tc.open {
				f.edit(func(st *ghState) { st.update(n, func(i *github.Issue) { i.State = "closed" }) })
				if i+1 < len(tc.open) {
					f.replanStep(actWait)
				}
			}
			f.replanStep(next)
			l := f.document().Ledger
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			if len(h.specs) != 2 || l.triages() != tc.spent || l.runsSinceRelease(config.RoleDiagnoser) != 1 {
				t.Fatalf("calls = %d, triages = %d, diagnoses = %d, labels = %v", len(h.specs), l.triages(),
					l.runsSinceRelease(config.RoleDiagnoser), f.labels())
			}
		})
	}
}

// A linked prerequisite must not buy another attempt as a deferral would.
func TestPrerequisiteLinksPreserveAuthorAttemptLimits(t *testing.T) {
	for _, role := range []string{config.RolePlanner, config.RoleImplementer} {
		t.Run(role, func(t *testing.T) {
			f, h := replanFixture(t, nil)
			run := actPlan
			if role == config.RoleImplementer {
				f.seedReplan("", attemptRow(""))
				run = actImplement
			}
			limit := f.s.config().Limits.Attempts
			for i := range limit {
				n := 30 + i
				f.add(github.Issue{Number: n})
				h.results = append(h.results, prerequisiteResult(t, role, prerequisiteNeed(n)))
			}
			for i := range limit {
				f.replanStep(run)
				f.replanStep(actUnblock)
				f.replanStep(actWait)
				f.edit(func(st *ghState) { st.update(30+i, func(i *github.Issue) { i.State = "closed" }) })
				f.restartReplan()
			}
			requireNext(t, f, actTriage)
			if len(h.specs) != limit || f.writes(postPrerequisite) != limit {
				t.Fatalf("calls = %d, links = %d, want %d each", len(h.specs), f.writes(postPrerequisite), limit)
			}
		})
	}
}

// Reject resync treating a partially applied stop as an idle blocked issue.
func TestPrerequisiteLinkSurvivesRestart(t *testing.T) {
	for _, tc := range []struct {
		name, fail string
		lost       bool
		partial    bool
		released   bool
	}{
		{name: "after the stop"},
		{name: "lost link response", fail: postPrerequisite, lost: true},
		{name: "before the ledger write", fail: "POST issues/7/comments"},
		{name: "partially linked set", fail: postPrerequisite, lost: true, partial: true},
		{name: "partially linked release", fail: postPrerequisite, lost: true, partial: true, released: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			numbers := []int{30}
			if tc.partial {
				numbers = append(numbers, 31)
			}
			f, h := replanFixture(t, []string{prerequisiteResult(t, config.RolePlanner, prerequisiteNeed(numbers...))})
			f.edit(func(st *ghState) { st.ListGraph = true })
			for _, n := range numbers {
				f.add(github.Issue{Number: n})
			}
			f.replanStep(actPlan)
			pending := outcomeStopped
			if tc.released {
				f.edit(func(st *ghState) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: labelActionNeeded})
				})
				f.replanStep(actRecordHold)
				f.edit(func(st *ghState) {
					st.Issue.Labels = slices.DeleteFunc(st.Issue.Labels, func(l github.Label) bool {
						return l.Name == labelActionNeeded
					})
				})
				f.replanStep(actRelease)
				pending = outcomeReleased
			}
			if tc.fail != "" {
				f.edit(func(st *ghState) { st.FailOn, st.Lost = tc.fail, tc.lost })
				if err := f.reconcile(); err == nil {
					t.Fatal("expected an interrupted link")
				}
				if !slices.Equal(f.state().Edges[7], []int{30}) || f.document().Ledger.last().Outcome != pending {
					t.Fatalf("need one edge and an unprocessed stop, got %v and %q", f.state().Edges[7], f.outcomes())
				}
			} else {
				// The edge can remain invisible after a successful POST.
				f.edit(func(st *ghState) { st.HideEdges = 7 })
			}
			f.restartReplan()
			if err := f.reconcileRecovery(); err != nil {
				t.Fatal(err)
			}
			f.s.jobs.Wait()
			f.restartReplan()
			f.replanStep(actWait)
			var linked []Attempt
			for _, a := range f.ledger() {
				if a.Outcome == outcomeLinked {
					linked = append(linked, a)
				}
			}
			st := f.state()
			if !slices.Equal(slices.Concat(st.Edges[7], st.Hidden[7]), numbers) ||
				len(linked) != 1 || !slices.Equal(linked[0].Blockers, numbers) ||
				len(h.specs) != 1 || f.writes(postPrerequisite) != len(numbers) {
				t.Fatalf("links = %+v, calls = %d, writes = %d", linked, len(h.specs), f.writes(postPrerequisite))
			}
		})
	}
}

// A bad second name must leave the first one untouched. Triage sees the
// reason once, and its decision supersedes the refused stop.
func TestPrerequisiteLinkRefusals(t *testing.T) {
	epic := github.Issue{Number: 40, Type: &github.IssueType{Name: typeEpic}, SubIssues: github.SubIssuesSummary{Total: 1}}
	for _, tc := range []struct {
		name     string
		numbers  []int
		issues   []github.Issue
		reason   string
		edges    map[int][]int
		parents  map[int]int
		final    bool
		recorded bool
		released bool
	}{
		{name: "unnamed", reason: "named no prerequisite issue to link"},
		{name: "closed", numbers: []int{31}, issues: []github.Issue{{Number: 31, State: "closed"}}, reason: "None of the named prerequisites (#31) is open"},
		{name: "missing", numbers: []int{30, 31}, reason: "#31 does not exist", final: true},
		{name: "pull request", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31, State: "closed", PullRequest: &github.IssuePR{}}}, reason: "#31 is a pull request"},
		{
			name: "direct cycle", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31}},
			edges: map[int][]int{31: {7}},
		},
		{
			name: "cycle through an inherited blocker", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31}, epic},
			edges: map[int][]int{40: {7}}, parents: map[int]int{31: 40},
		},
		{
			name: "sub-issue names its own epic", numbers: []int{30, 40}, issues: []github.Issue{epic},
			parents: map[int]int{7: 40},
		},
		{
			name: "inherited wait one level down", numbers: []int{30}, issues: []github.Issue{{Number: 32}, epic},
			edges: map[int][]int{30: {32}, 40: {7}}, parents: map[int]int{32: 40},
		},
		{name: "recorded cycle", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31}}, reason: "would close a cycle", recorded: true},
		{name: "released recorded wait", numbers: []int{30, 31}, issues: []github.Issue{{Number: 31}}, recorded: true, released: true},
	} {
		run := func(t *testing.T, triage bool) {
			decision := triageRetry
			if tc.final {
				decision = triageMaintainer
			}
			f, h := replanFixture(t, []string{marshal(t, Triage{Action: decision, Reason: "Inspected the prerequisite.", Defect: defectNone})})
			if tc.final {
				f.markOrigin(origin{For: 9, Key: "triage", Generation: maxTriageGeneration})
			}
			f.add(github.Issue{Number: 30})
			for _, i := range tc.issues {
				f.add(i)
			}
			f.edit(func(st *ghState) {
				st.Edges = tc.edges
				st.Parents = tc.parents
				if st.Parents[7] == 40 {
					st.SubIssues = map[int][]github.Issue{40: {st.Issue}}
				}
			})
			if tc.recorded {
				wait := Attempt{Role: roleKindling, Outcome: outcomeLinked, Blockers: []int{7}, Started: time.Now()}
				if tc.released {
					wait.ReleasedBlockers = []int{7}
				}
				if err := f.s.store.edit(31, func(d *issueDocument) {
					d.Ledger.Attempts = []Attempt{wait}
				}); err != nil {
					t.Fatal(err)
				}
			}
			need := prerequisiteNeed(tc.numbers...)
			history := []Attempt{stoppedRow(config.RolePlanner, need, withDetail(""))}
			if triage {
				history = append(history, triageRow(Triage{
					Action: triageExisting, BlockedBy: tc.numbers,
				}))
			}
			f.record(history...)
			if len(tc.numbers) > 0 {
				f.replanStep(actUnblock)
				f.restartReplan()
			}
			if tc.released {
				requireNext(t, f, actWait)
				if got := f.writes(postPrerequisite); got != 2 {
					t.Fatalf("wrote %d links, want both prerequisites linked", got)
				}
				return
			}
			if next := f.next(); next.kind != actTriage || next.final != tc.final {
				t.Fatalf("next = %+v, want triage with final=%v", next, tc.final)
			}
			f.replanStep(actTriage)
			if len(h.specs) != 1 {
				t.Fatalf("calls = %d, want one triage", len(h.specs))
			}
			reason := tc.reason
			if reason == "" {
				reason = "would close a cycle"
			}
			briefHas(t, h.specs[0].Brief, []string{reason}, nil)
			if !tc.final {
				f.replanStep(actUnblock)
				requireNext(t, f, actPlan)
			}
			if f.writes(postPrerequisite) != 0 {
				t.Fatalf("wrote links for a refused stop or decision: %v", f.state().Edges[7])
			}
		}
		if tc.reason == "" {
			t.Run(tc.name+"/planner", func(t *testing.T) { run(t, false) })
			t.Run(tc.name+"/triage", func(t *testing.T) { run(t, true) })
		} else {
			t.Run(tc.name, func(t *testing.T) { run(t, false) })
		}
	}
}

func TestRebaseFixerPrerequisiteLinksAreBounded(t *testing.T) {
	f, h := replanFixture(t, nil)
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Commands.Check = []string{"false"}
	f.approvedPR(write(t, "change.txt"))
	f.edit(func(st *ghState) { st.Behind, st.CIConclusion = 1, "failure" })
	limit := f.s.config().Limits.Attempts
	for i := range limit + 1 {
		h.results = append(h.results, prerequisiteResult(t, config.RoleFixer, prerequisiteNeed(30+i)))
		f.add(github.Issue{Number: 30 + i})
	}
	for i := range limit + 1 {
		f.repo.commit("main", map[string]string{"base.txt": fmt.Sprintf("base %d\n", i)}, "merge a prerequisite")
		f.replanStep(actRebase)
		fixer := f.lastAttempt(config.RoleFixer)
		if fixer.Outcome != outcomeNotMechanical || fixer.Need == nil {
			t.Fatalf("last fixer = %+v, want a recorded prerequisite stop", fixer)
		}
		if i == limit {
			break
		}
		f.replanStep(actUnblock)
		f.replanStep(actWait)
		f.edit(func(st *ghState) { st.update(30+i, func(i *github.Issue) { i.State = "closed" }) })
		f.restartReplan()
	}
	f.edit(func(st *ghState) { st.Behind = 0 })
	requireNext(t, f, actImplement)
	if len(h.specs) != limit+1 || f.writes(postPrerequisite) != limit {
		t.Fatalf("calls = %d, links = %d, want %d and %d", len(h.specs), f.writes(postPrerequisite), limit+1, limit)
	}
}

func TestResolverPrerequisitePreservesConflictFallback(t *testing.T) {
	for _, cycle := range []bool{false, true} {
		t.Run(fmt.Sprintf("cycle=%v", cycle), func(t *testing.T) {
			f, h := replanFixture(t, []string{prerequisiteResult(t, config.RoleResolver, prerequisiteNeed(30))})
			f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			head := f.approvedPR(write(t, "change.txt"))
			f.repo.commit("main", map[string]string{"change.txt": "conflicting change\n"}, "move base")
			f.add(github.Issue{Number: 30})
			f.edit(func(st *ghState) {
				st.PR.Mergeable, st.PR.MergeableState = new(false), "dirty"
				if cycle {
					st.Edges = map[int][]int{30: {7}}
				}
			})
			f.replanStep(actRebase)
			f.replanStep(actUnblock)
			if !cycle {
				f.replanStep(actWait)
				f.edit(func(st *ghState) { st.update(30, func(i *github.Issue) { i.State = "closed" }) })
			}
			f.restartReplan()
			l := f.document().Ledger
			if next := f.next(); !l.resolverGaveUp(head) || next.kind != actRebase || !next.escalated || len(h.specs) != 1 {
				t.Fatalf("next = %+v, calls = %d, ledger = %q", next, len(h.specs), f.outcomes())
			}
		})
	}
}

func TestResolverPrerequisiteLinkLimitAcrossHeads(t *testing.T) {
	l := Ledger{}
	for i := range testLimits.Attempts + 1 {
		need := prerequisiteNeed(30 + i)
		l.Attempts = append(l.Attempts, endedRow(config.RoleResolver, outcomeNotMechanical, withFrom(fmt.Sprint(i)), func(a *Attempt) { a.Need = &need }))
		o := observed{issue: openIssue(), ledger: l, pr: openPR(fmt.Sprint(i), true), conflict: true}
		next := derive(o, testLimits)
		if i == testLimits.Attempts {
			if next.kind != actRebase || !next.escalated {
				t.Fatalf("at the bound, next = %+v, want the author rebase", next)
			}
			break
		}
		if next.kind != actUnblock {
			t.Fatalf("before the bound, next = %+v, want to link the prerequisite", next)
		}
		l.Attempts = append(l.Attempts, Attempt{Role: roleKindling, Outcome: outcomeLinked, Blockers: []int{30 + i}})
	}
}

func TestNitFixerPrerequisiteDoesNotBlockMerge(t *testing.T) {
	need := prerequisiteNeed(30)
	h := &scriptedReviewer{results: []string{prerequisiteResult(t, config.RoleImplementer, need)}}
	f, head := nitFixture(t, h)
	f.add(github.Issue{Number: 30})
	f.seedPendingNit(head)
	f.replanStep(actNits)
	requireDroppedNit(t, f, head, need.Summary)
	f.replanStep(actMerge)
	if f.mergedHead() != head || f.writes(postPrerequisite) != 0 || len(h.specs) != 1 {
		t.Fatalf("merged %s, wrote %d links and ran %d agents", f.mergedHead(), f.writes(postPrerequisite), len(h.specs))
	}
}

// Reject retrying a refused stop or triage decision on each pass, and losing
// a dependant's explicitly released wait when the new dependency is refused.
func TestPrerequisiteAndTriageDependencyCapacity(t *testing.T) {
	for _, tc := range []struct {
		name   string
		triage bool
		refuse bool
	}{
		{"prerequisite capacity", false, false},
		{"triage capacity", true, false},
		{"prerequisite 422", false, true},
		{"triage 422", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t)
			open, writes, detail := 17, 0, "#30: 100 blockers, limit 100"
			if tc.refuse {
				open, writes, detail = 16, 1, "injected dependency validation refusal"
				f.edit(func(st *ghState) { st.RefuseLink = postPrerequisite })
			}
			f.fillBlockers(7, open)
			f.add(github.Issue{Number: 30})
			f.add(github.Issue{Number: 8})
			f.edit(func(st *ghState) { st.Edges[8] = []int{7} })
			if err := f.s.store.edit(8, func(d *issueDocument) {
				d.Ledger.Attempts = []Attempt{{Role: roleKindling, Outcome: outcomeLinked, Blockers: []int{7}, Started: time.Now()}}
			}); err != nil {
				t.Fatal(err)
			}
			stop := stoppedRow(config.RolePlanner, prerequisiteNeed(30))
			f.record(stop)
			if tc.triage {
				f.record(stop, triageRow(Triage{Action: triageExisting, BlockedBy: []int{30}, ReleaseDependants: []int{8}}))
			}
			f.must()
			f.reopenStore()
			f.must()
			f.must()
			last := f.document().Ledger.last()
			if last.Outcome != outcomeRefused || f.writes(postPrerequisite) != writes || len(f.state().Edges[7]) != 83+open ||
				!strings.Contains(last.Detail, detail) {
				t.Fatalf("refusal = %+v, writes %v", last, f.state().Writes)
			}
			dependant, err := f.s.store.load(8)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(f.state().Edges[8]); (got == 0) != tc.triage || (len(dependant.Ledger.heldBlockers()) == 0) != tc.triage {
				t.Fatalf("dependant links = %d, recorded waits = %v, triage = %t", got, dependant.Ledger.heldBlockers(), tc.triage)
			}
		})
	}
}

// A closed blocker stops consuming a wait but still occupies its relation.
// Reopening restores the wait without another link write.
func TestCapacityLinkWaitRestoredOnReopen(t *testing.T) {
	f := newFiling(t)
	f.fillBlockers(7, 16)
	f.add(github.Issue{Number: 30})
	f.record(stoppedRow(config.RolePlanner, prerequisiteNeed(30)))
	f.must()
	requireNext(t, f, actWait)
	f.edit(func(st *ghState) {
		for _, n := range st.Edges[7] {
			st.update(n, func(i *github.Issue) { i.State = "closed" })
		}
	})
	if got := f.next(); got.kind == actWait {
		t.Fatalf("closed blockers still held the source: %+v", got)
	}
	f.edit(func(st *ghState) { st.update(30, func(i *github.Issue) { i.State = "open" }) })
	f.reopenStore()
	requireNext(t, f, actWait)
	if len(f.state().Edges[7]) != 100 || f.writes(postPrerequisite) != 1 {
		t.Fatalf("reopening changed dependency links: %v", f.state().Writes)
	}
}
