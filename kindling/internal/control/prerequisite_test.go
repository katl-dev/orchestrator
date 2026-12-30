package control

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const prerequisiteFinding = "The design decision is needed to settle this behaviour."

// Reject dropping prerequisite evidence at a hold boundary or retaining an
// older record after a later entry releases the blocker.
func TestRecordedPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     []int
	}{
		{
			name: "links and deferrals across release",
			attempts: []Attempt{
				{Outcome: outcomeDeferred, Blocker: 30},
				{Outcome: outcomeReleased},
				{Outcome: outcomeLinked, Blockers: []int{31, 32}, ReleasedBlockers: []int{32}},
				{Outcome: outcomeDeferred, Blocker: 31, Blockers: []int{33}},
				{Outcome: outcomeReplanned, Blockers: []int{34}},
				{Outcome: outcomeLinked, Blockers: []int{35}},
				{Outcome: outcomeDeferred},
			},
			want: []int{30, 31, 33, 35},
		},
		{
			name: "recorded again after blocker release",
			attempts: []Attempt{
				{Outcome: outcomeDeferred, Blocker: 30},
				{Outcome: outcomeReplanned, Blockers: []int{30}, ReleasedBlockers: []int{30}},
				{Outcome: outcomeLinked, Blockers: []int{30}},
			},
			want: []int{30},
		},
		{
			name: "later deferral releases earlier blocker",
			attempts: []Attempt{
				{Outcome: outcomeDeferred, Blocker: 30},
				{Outcome: outcomeReleased},
				{Outcome: outcomeDeferred, Blocker: 30, ReleasedBlockers: []int{30}},
			},
		},
		{
			name: "replan releases earlier blocker",
			attempts: []Attempt{
				{Outcome: outcomeDeferred, Blocker: 30},
				{Outcome: outcomeReplanned, Blockers: []int{30}, ReleasedBlockers: []int{30}},
			},
		},
		{
			name: "legacy stuck hold",
			attempts: []Attempt{
				{Outcome: outcomeDeferred, Blocker: 30},
				{Outcome: outcomeStuck},
			},
			want: []int{30},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Ledger{Attempts: tc.attempts}
			if got := l.recordedPrerequisites(); !slices.Equal(got, tc.want) {
				t.Fatalf("recorded prerequisites = %v, want %v", got, tc.want)
			}
		})
	}
}

func rejectedPrerequisite(t *testing.T, results []string, scripts ...string) (*fixture, *scriptedReviewer, string) {
	t.Helper()
	f, h := replanFixture(t, results, scripts...)
	f.repo.Commit("main", map[string]string{"a.go": "package example\n\nfunc repoName() string { return \"repo\" }\n"}, "existing resolver")
	head := f.approvedPR(func(dir string) {
		write(t, "old-pr.txt")(dir)
		write(t, "a.txt")(dir)
		if err := os.WriteFile(filepath.Join(dir, "b.go"), []byte("package example\n\nfunc projectName() string { return \"project\" }\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	f.clearReviews()
	f.seedReview(Review{
		Head: head, Verdict: outcomeChanges, Profile: "two/d/low",
		Findings: []Finding{{Severity: severityBlocking, Body: prerequisiteFinding}},
	})
	f.record(doneRow(config.RoleImplementer, withHead(head), withProfile("two/c/low")),
		reviewRow(config.RoleReviewer, outcomeChanges, head))
	f.add(github.Issue{
		Number: 41, Title: "Settle the design", Body: "Decide the behaviour.",
		Labels: []github.Label{{Name: f.s.config().Issues.DesignLabel}},
	})
	return f, h, head
}

func deferOnDesign(t *testing.T, f *fixture, head string) {
	t.Helper()
	stop := stoppedRow(config.RoleImplementer, Need{Kind: needDesign, Summary: "The design needs a decision", What: prerequisiteFinding}, withHead(head))
	f.record(append(f.ledger(), stop)...)
	f.replanStep(actTriage)
	f.replanStep(actUnblock)
	f.replanStep(actWait)
}

func mergePrerequisite(f *fixture, files map[string]string) string {
	f.t.Helper()
	head := f.repo.Commit(branchName(41), files, "settle the design")
	f.repo.Run(f.repo.Origin, "merge", "--squash", branchName(41))
	f.repo.Run(f.repo.Origin, "commit", "-m", "merge design")
	merged := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.edit(func(st *ghState) {
		st.update(41, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
		pr := openPR(head, false)
		pr.Number, pr.Head.Ref, pr.State = 81, branchName(41), "closed"
		pr.Merged, pr.MergeCommitSHA = true, merged
		st.OtherPRs = append(st.OtherPRs, *pr)
	})
	return merged
}

func designDeferralResult(t *testing.T) string {
	return marshal(t, Triage{Action: triageExisting, Reason: "The design settles the finding.", BlockedBy: []int{41}})
}

// Reject sending the author back to the stale reviewed head or spending a
// fresh review before the author can answer the outstanding findings.
func TestResumeRejectedPRWithMergedPrerequisite(t *testing.T) {
	f, h, head := rejectedPrerequisite(t, []string{designDeferralResult(t), replanDelivery},
		"", "test -f old-pr.txt; test -f design.md; touch answer.txt")
	deferOnDesign(t, f, head)
	merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n"})
	f.replanStep(actRebase)
	f.replanStep(actImplement)
	if len(h.specs) != 2 || f.document().Ledger.spentAttempts(config.RoleImplementer) != 3 {
		t.Fatalf("unexpected attempts: %q, %d launches", f.outcomes(), len(h.specs))
	}
	briefHas(t, h.specs[1].Brief, []string{prerequisiteFinding, "#41 closed", merged, "## Review findings"}, nil)
	final := f.repo.Run(f.repo.Origin, "rev-parse", branchName(7))
	f.repo.Run(f.repo.Origin, "merge-base", "--is-ancestor", merged, final)
	f.repo.Run(f.repo.Origin, "show", final+":answer.txt")
	assertNotHeld(t, f)
	assertNoStatements(t, f)
}

// Reject retrying on the stale head, rebasing again when the base moves, or
// sending the conflict to the author before the resolver has tried it.
func TestRebaseRejectedPRAfterFailedCheck(t *testing.T) {
	need := Need{
		Kind: needHandover, Summary: "Retry when the base has the fixture",
		What: "Wrote a partial answer.", Why: "The check still needs the fixture.",
		State: "The fixture check fails.", Suggest: "retry",
	}
	for _, tc := range []struct {
		name     string
		conflict bool
	}{
		{name: "clean rebase"},
		{name: "conflict", conflict: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results := []string{replanDelivery, mustTemplated(implementerResult{Status: outcomeStopped, Need: need})}
			scripts := []string{"printf 'unfinished answer\n' > partial.txt", ""}
			files := map[string]string{"fixture.txt": "available\n"}
			answer := "test -f fixture.txt; test -f old-pr.txt; touch answer.txt"
			if tc.conflict {
				results = append(results, marshal(t, implementerResult{Status: outcomeStopped, Need: Need{
					Kind: needDesign, Summary: "Requires judgment", What: "The edits conflict.", Why: "The author must reconcile their meaning.",
				}}))
				scripts = append(scripts, "")
				files["a.txt"] = "one\nTWO from default\nthree\n"
				answer += "; printf 'resolved\n' > a.txt"
			}
			f, h, head := rejectedPrerequisite(t, append(results, replanDelivery), append(scripts, answer)...)
			f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			f.s.config().Commands.Check = []string{"bash", "-ec", "test -f fixture.txt"}
			f.replanStep(actImplement)
			last := f.document().Ledger.last()
			if last.Outcome != outcomeStopped || last.Need == nil || last.Need.Suggest != "retry" ||
				last.Head != "" || last.FixRounds == nil || *last.FixRounds != 1 {
				t.Fatalf("expected an undelivered handover after a failed check, got %+v", last)
			}
			base := f.repo.Commit("main", files, "add the check fixture")
			f.edit(func(st *ghState) { st.Behind = 1 })
			f.replanStep(actRebase)

			author := 2
			if tc.conflict {
				if next := f.next(); next.kind != actRebase || !next.escalated {
					t.Fatalf("next = %+v, want escalated rebase after the resolver; ledger %q", next, f.outcomes())
				}
				if len(h.specs) != 3 {
					t.Fatalf("expected the resolver to launch after the two author turns, got %d launches", len(h.specs))
				}
				briefHas(t, h.specs[2].Brief, []string{"These files hold conflict markers:", "- a.txt"}, []string{prerequisiteFinding})
				author++
				f.replanStep(actRebase)
			} else {
				rebased := f.issueBranchHead()
				if rebased == head {
					t.Fatal("rebase did not move the pull request")
				}
				f.repo.Commit("main", map[string]string{"later.txt": "another change\n"}, "move the base again")
				f.edit(func(st *ghState) { st.Behind = 1 })
				if next := f.next(); next.kind != actImplement || fixOf(next) == nil || fixOf(next).head != rebased {
					t.Fatalf("next = %+v, want author on rebased head %s", next, rebased)
				}
				f.replanStep(actImplement)
			}
			if len(h.specs) != author+1 || f.document().Ledger.last().Outcome != outcomeDone {
				t.Fatalf("author did not deliver from the new base: %d launches, ledger %q", len(h.specs), f.outcomes())
			}
			spec := h.specs[author]
			briefHas(t, spec.Brief, []string{"## Review findings", prerequisiteFinding, "## Handovers", need.What, need.State, "/launch/kept.patch"}, nil)
			patch, err := os.ReadFile(filepath.Join(spec.LaunchHostDir, "kept.patch"))
			if err != nil || !strings.Contains(string(patch), "+unfinished answer\n") {
				t.Fatalf("kept.patch = %q, err = %v", patch, err)
			}
			final := f.issueBranchHead()
			f.repo.Run(f.repo.Origin, "merge-base", "--is-ancestor", base, final)
		})
	}
}

// Reject resuming on the old head after a hold or carrying spent allowances
// into the renewed attempt window to preserve prerequisite evidence.
func TestResumeRejectedPRWithMergedPrerequisiteAfterRelease(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			f, h, head := rejectedPrerequisite(t, []string{designDeferralResult(t), replanDelivery},
				"", "test -f old-pr.txt; test -f design.md; touch answer.txt")
			deferOnDesign(t, f, head)
			merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n"})
			f.edit(func(st *ghState) {
				st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: labelActionNeeded})
			})
			f.replanStep(actRecordHold)
			f.removeLabel(labelActionNeeded)
			f.replanStep(actRelease)

			o, err := f.s.observe(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			const role = config.RoleImplementer
			limit := f.s.config().Limits.Attempts
			spent := o.ledger.spentAttempts(role)
			allowance := o.ledger.attemptAllowance(role, limit, o.blockedBy)
			rejections, _ := o.ledger.rejections(o.planScope(), role)
			if spent != 0 || allowance != limit || rejections != 0 {
				t.Fatalf("after release: spent %d, allowance %d, rejections %d, want 0, %d, 0", spent, allowance, rejections, limit)
			}

			if restart {
				f.restartReplan()
			}
			f.replanStep(actRebase)
			f.replanStep(actImplement)
			if len(h.specs) != 2 || f.document().Ledger.spentAttempts(role) != 1 {
				t.Fatalf("unexpected attempts: %q, %d launches", f.outcomes(), len(h.specs))
			}
			briefHas(t, h.specs[1].Brief, []string{prerequisiteFinding, "## Review findings", "#41 closed", merged}, nil)
			final := f.repo.Run(f.repo.Origin, "rev-parse", branchName(7))
			f.repo.Run(f.repo.Origin, "merge-base", "--is-ancestor", merged, final)
			f.repo.Run(f.repo.Origin, "show", final+":answer.txt")
		})
	}
}

// Reject handing a stale failed repair to the author after its recorded
// prerequisite merges. The author must receive the prerequisite in /work.
func TestFailedRebaseRepairIncorporatesMergedPrerequisite(t *testing.T) {
	f, h := replanFixture(t, []string{`{"status":"done","commit_subject":"Repair"}`, replanDelivery},
		": > partial-repair", "test -f dependency.txt; touch answer.txt")
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.s.config().Commands.Check = []string{"bash", "-ec", "test -f dependency.txt"}
	f.approvedPR(write(t, "change.txt"))
	f.repo.Commit("main", map[string]string{"base.txt": "move base\n"}, "move base")
	f.edit(func(st *ghState) { st.Behind, st.CIConclusion = 1, "failure" })
	f.replanStep(actRebase)
	if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome != outcomeChecksFailed {
		t.Fatalf("fixer = %+v, want failed repair", fixer)
	}
	f.add(github.Issue{Number: 41})
	f.record(append(f.ledger(), kindlingRow(outcomeDeferred, func(a *Attempt) { a.Blockers = []int{41} }))...)
	f.replanStep(actWait)
	merged := mergePrerequisite(f, map[string]string{"dependency.txt": "ready\n"})
	f.restartReplan()
	f.replanStep(actRebase)
	f.edit(func(st *ghState) { st.Behind = 0 })
	f.replanStep(actImplement)
	if len(h.specs) != 2 || f.lastAttempt(config.RoleImplementer).Outcome != outcomeDone {
		t.Fatalf("calls %d, ledger %q, want one fixer and one author", len(h.specs), f.outcomes())
	}
	briefHas(t, h.specs[1].Brief, []string{"#41 closed", merged}, []string{"Its edits were discarded"})
	final := f.repo.Run(f.repo.Origin, "rev-parse", branchName(7))
	f.repo.Run(f.repo.Origin, "merge-base", "--is-ancestor", merged, final)
}

// A retry granted by diagnosis must survive restart and the rebase, and get
// a full review on the new head instead of carrying the erroneous rejection.
// A scout and architectural judgment required by a resolver's rewrite must
// also leave the review pending.
func TestDiagnosedResumeWithMergedPrerequisite(t *testing.T) {
	for _, variant := range []string{"clean", "failed fixer", "risk judge", "architecture"} {
		t.Run(variant, func(t *testing.T) {
			testDiagnosedResumeWithMergedPrerequisite(t, variant)
		})
	}
}

func testDiagnosedResumeWithMergedPrerequisite(t *testing.T, variant string) {
	t.Helper()
	raw := reviewResultJSON(outcomeApprove)
	results := []string{designDeferralResult(t), marshal(t, Triage{
		Action: triageRetry, Reason: "Read the now-merged decision.",
	})}
	scripts := []string{"", ""}
	switch variant {
	case "failed fixer":
		results = append(results, marshal(t, implementerResult{Status: outcomeStopped, Need: Need{
			Kind: needDesign, Summary: "Needs judgment", What: "The combined change fails checks.", Why: "The fixer cannot settle it.",
		}}))
		scripts = append(scripts, "")
	case "risk judge":
		results = append(results, ordinaryVerdict)
		scripts = append(scripts, "test -f design.md")
	case "architecture":
		results = append(results,
			marshal(t, implementerResult{Status: outcomeDone}),
			marshal(t, scoutResult{Searched: []string{"name"}, Candidates: []Candidate{duplicateCandidate()}}),
			marshal(t, archResult{Status: "judged", Summary: "The names serve different callers.", Instances: []Instance{}}))
		scripts = append(scripts, "printf 'resolved\\n' > a.txt", "test -f design.md", "test -f design.md")
	}
	results = append(results, raw, confirmReview(raw))
	scripts = append(scripts, "test -f old-pr.txt; test -f design.md")
	f, h, head := rejectedPrerequisite(t, results, scripts...)
	rejection := f.postedReviews()[0]
	f.clearReviews()
	f.seedReview(Review{Head: head, Verdict: outcomeApprove, Profile: "two/d/low", Summary: "Earlier approval"})
	f.seedReview(rejection)
	files := map[string]string{"design.md": "settled\n"}
	if variant == "architecture" {
		files["a.txt"] = "one\nTWO from design\nthree\n"
		f.s.config().Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1}
		f.s.config().Roles[config.RoleScout] = config.RoleSpec{Profiles: []string{"two/c/low"}}
		f.s.config().Roles[config.RoleArchitecture] = config.RoleSpec{Profiles: []string{"two/d/low"}}
		f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
		// The original head already passed an empty scout before its review.
		scout := doneRow(config.RoleScout, withHead(head), withStarted(time.Now().Add(-time.Minute)))
		scout.Trigger = scoutAdded
		history := f.ledger()
		f.record(slices.Insert(history, len(history)-1, scout)...)
	}
	deferOnDesign(t, f, head)
	merged := mergePrerequisite(f, files)
	// The previous build sent the author to the stale head. Reproduce that
	// stop and the completed triage that sends it to diagnosis.
	f.record(append(f.ledger(), stoppedRow(config.RoleImplementer,
		Need{Kind: needDesign, Summary: "Still missing the decision", What: prerequisiteFinding}, withHead(head)),
		triageRow(Triage{Action: triageMaintainer, Reason: "The author still cannot see the design."}))...)
	f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.replanStep(actEscalate) // diagnosis precedes the hold
	f.replanStep(actUnblock)
	f.restartReplan()
	switch variant {
	case "failed fixer":
		f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
		f.s.config().Commands.Check = []string{"false"}
		f.edit(func(st *ghState) { st.CIConclusion = "failure" })
	case "risk judge":
		f.s.config().Roles[config.RoleRiskJudge] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	}
	f.replanStep(actRebase)
	f.restartReplan()
	if reviews := f.postedReviews(); len(reviews) != 2 {
		t.Fatalf("rebase carried a review during recovery: %+v", reviews)
	}
	if variant == "failed fixer" {
		if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome != outcomeNotMechanical {
			t.Fatalf("fixer = %+v, want failed mechanical fix", fixer)
		}
	}
	if variant == "risk judge" {
		f.replanStep(actJudgeRisk)
		f.restartReplan()
	}
	if variant == "architecture" {
		f.replanStep(actScout)
		f.restartReplan()
		f.replanStep(actArchReview)
		f.restartReplan()
	}
	f.replanStep(actReview)
	if len(h.specs) != len(results)-1 {
		t.Fatalf("got %d launches, want %d including full reviewer; ledger %q", len(h.specs), len(results)-1, f.outcomes())
	}
	reviews := f.postedReviews()
	if len(reviews) != 3 || reviews[2].Verdict != outcomeApprove || reviews[2].Head == head {
		t.Fatalf("recovery reviews = %+v", reviews)
	}
	briefHas(t, h.specs[len(h.specs)-1].Brief, []string{"Earlier approval"}, []string{prerequisiteFinding})
	f.repo.Run(f.repo.Origin, "merge-base", "--is-ancestor", merged, reviews[2].Head)
	assertNotHeld(t, f)
	assertNoStatements(t, f)
}

// A resolver's rewrite requires rechecking the review. If CI fails first,
// the author must still answer the outstanding rejection on the new head.
func TestPrerequisiteRebaseCIFailureKeepsFindings(t *testing.T) {
	f, h, head := rejectedPrerequisite(t, []string{
		designDeferralResult(t),
		marshal(t, implementerResult{Status: outcomeDone}),
		replanDelivery,
	}, "", "printf 'resolved\\n' > a.txt", "test -f design.md; test -f old-pr.txt; touch answer.txt")
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	deferOnDesign(t, f, head)
	merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n", "a.txt": "one\nTWO from design\nthree\n"})
	f.replanStep(actRebase)
	if len(f.postedReviews()) != 1 {
		t.Fatal("resolver rewrite should not carry the review")
	}
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", branchName(7))
	f.repo.Run(f.repo.Origin, "merge-base", "--is-ancestor", merged, rebased)
	f.edit(func(st *ghState) { st.CIConclusion = "failure" })
	f.replanStep(actImplement)
	if len(h.specs) != 3 {
		t.Fatalf("got %d launches, want triage, resolver and author", len(h.specs))
	}
	briefHas(t, h.specs[2].Brief, []string{"## CI failures", "## Review findings", prerequisiteFinding, "#41 closed", merged}, nil)
	assertNotHeld(t, f)
}

// A reported merge is not a completed prerequisite unless it is reachable
// from the default branch. Unavailable merge objects must also be ignored.
func TestRejectedPRPrerequisiteOutsideDefaultBranch(t *testing.T) {
	for _, available := range []bool{true, false} {
		t.Run(fmt.Sprintf("available=%v", available), func(t *testing.T) {
			f, h, head := rejectedPrerequisite(t, []string{replanDelivery}, "test ! -e design.md; touch answer.txt")
			f.record(append(f.ledger(), kindlingRow(outcomeDeferred, func(a *Attempt) { a.Blockers = []int{41} }))...)
			base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n"})
			f.repo.Run(f.repo.Origin, "branch", "other", merged)
			f.repo.Run(f.repo.Origin, "reset", "--hard", base)
			f.edit(func(st *ghState) { st.OtherPRs[0].Base.Ref = "other" })
			if !available {
				merged = strings.Repeat("a", len(merged))
				f.edit(func(st *ghState) { st.OtherPRs[0].MergeCommitSHA = merged })
			}
			o, err := f.s.observe(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if len(o.prerequisites) != 0 || f.s.ws.HasCommit(context.Background(), merged) != available {
				t.Fatalf("observed prerequisites = %+v, want none (merge available: %t)", o.prerequisites, available)
			}
			if next := derive(o, f.s.config().Limits); next.kind != actImplement || fixOf(next) == nil || fixOf(next).head != head {
				t.Fatalf("next = %+v, want implementation on %s", next, head)
			}
			f.replanStep(actImplement)
			if len(h.specs) != 1 || f.lastAttempt(config.RoleImplementer).Outcome != outcomeDone {
				t.Fatalf("got %d launches, ledger %q, want only author delivery", len(h.specs), f.outcomes())
			}
			briefHas(t, h.specs[0].Brief, []string{prerequisiteFinding}, []string{"#41 closed"})
		})
	}
}

// Rejected spikes retain the reviewed checkout, even after a recorded
// prerequisite merges into the default branch.
func TestRejectedSpikeWithMergedPrerequisite(t *testing.T) {
	f, h, head := rejectedPrerequisite(t, []string{spikeResult(nil)},
		"test ! -e design.md; mkdir -p docs/spikes; printf 'Evidence\\n' > docs/spikes/7-prerequisite.md")
	f.s.config().Roles[config.RoleInvestigator] = config.RoleSpec{Profiles: []string{"two/c/low"}, Paths: []string{"docs/**"}}
	f.s.config().Roles[config.RoleRechecker] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: f.s.config().Issues.SpikeLabel})
	})
	f.record(doneRow(config.RoleInvestigator, withHead(head), withProfile("two/c/low")),
		reviewRow(config.RoleReviewer, outcomeChanges, head),
		kindlingRow(outcomeDeferred, func(a *Attempt) { a.Blockers = []int{41} }))
	mergePrerequisite(f, map[string]string{"design.md": "settled\n"})
	o, err := f.s.observe(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !o.spike() || len(o.prerequisites) != 0 {
		t.Fatalf("spike = %t, prerequisites = %+v", o.spike(), o.prerequisites)
	}
	if next := derive(o, f.s.config().Limits); next.kind != actImplement || fixOf(next) == nil || fixOf(next).head != head {
		t.Fatalf("next = %+v, want investigation on %s", next, head)
	}
	f.replanStep(actImplement)
	if len(h.specs) != 1 || f.lastAttempt(config.RoleInvestigator).Outcome != outcomeDone {
		t.Fatalf("got %d launches, ledger %q, want only investigator delivery", len(h.specs), f.outcomes())
	}
	briefHas(t, h.specs[0].Brief, []string{prerequisiteFinding}, []string{"#41 closed"})
}

// Only a missing recorded merge warrants rebasing a rejected head first.
// Reject rebasing on an unrelated merge, on an already incorporated
// prerequisite, or on a blocker the issue was released from.
func TestRejectedPROrdinaryOrderingWithPrerequisites(t *testing.T) {
	for _, tc := range []struct {
		name                          string
		inHead, released, blockerGone bool
	}{
		{name: "no recorded prerequisite"},
		{name: "prerequisite already incorporated", inHead: true},
		{name: "prerequisite already incorporated before release", inHead: true, released: true},
		{name: "blocker removed before release", released: true, blockerGone: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, head := rejectedPrerequisite(t, nil)
			merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n"})
			if tc.inHead {
				// Move the branch onto the design merge and review that head.
				f.repo.Run(f.repo.Origin, "checkout", branchName(7))
				f.repo.Run(f.repo.Origin, "rebase", "main")
				head = f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
				f.repo.Run(f.repo.Origin, "checkout", "main")
				f.clearReviews()
				f.seedReview(Review{Head: head, Verdict: outcomeChanges, Profile: "two/d/low"})
			}
			if tc.inHead || tc.blockerGone {
				deferral := kindlingRow(outcomeDeferred, func(a *Attempt) {
					a.Blockers = []int{41}
					if tc.blockerGone {
						a.ReleasedBlockers = []int{41}
					}
				})
				ledger := append(f.ledger(), deferral)
				if tc.inHead {
					ledger = append(ledger, reviewRow(config.RoleReviewer, outcomeChanges, head))
				}
				if tc.released {
					ledger = append(ledger, kindlingRow(outcomeEscalated), kindlingRow(outcomeReleased))
				}
				f.record(ledger...)
			}
			f.repo.Commit("main", map[string]string{"unrelated.txt": "later\n"}, "unrelated merge")
			o, err := f.s.observe(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			var want []mergedPrerequisite
			if tc.inHead {
				want = []mergedPrerequisite{{issue: 41, commit: merged, inHead: true}}
			}
			if !slices.Equal(o.prerequisites, want) {
				t.Errorf("observed prerequisites = %+v, want %+v", o.prerequisites, want)
			}
			next := derive(o, f.s.config().Limits)
			if next.kind != actImplement || fixOf(next) == nil || fixOf(next).head != head {
				t.Fatalf("after %s, next = %+v, want implementation on %s", merged, next, head)
			}
		})
	}
}

// A conflict the resolver cannot settle goes to the author with the review,
// and the completed prerequisite is in the replayed checkout.
func TestPrerequisiteRebaseConflictKeepsFindings(t *testing.T) {
	f, h, head := rejectedPrerequisite(t, []string{
		designDeferralResult(t),
		marshal(t, implementerResult{Status: outcomeStopped, Need: Need{
			Kind: needDesign, Summary: "Requires judgment", What: "The edits conflict.", Why: "The author must reconcile their meaning.",
		}}),
		replanDelivery,
	}, "", "", "test -f design.md; test -f old-pr.txt; printf 'resolved\\n' > a.txt")
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	deferOnDesign(t, f, head)
	merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n", "a.txt": "one\nTWO from design\nthree\n"})
	f.replanStep(actRebase)
	if next := f.next(); next.kind != actRebase || !next.escalated {
		t.Fatalf("next = %+v, want escalated rebase; ledger %q, %d launches", next, f.outcomes(), len(h.specs))
	}
	f.replanStep(actRebase)
	if len(h.specs) != 3 {
		t.Fatalf("got %d launches, want triage, resolver and author; ledger %q", len(h.specs), f.outcomes())
	}
	briefHas(t, h.specs[2].Brief, []string{prerequisiteFinding, "#41 closed", merged, "## Review findings"}, nil)
	if strings.Contains(h.specs[1].Brief, prerequisiteFinding) {
		t.Error("resolver received the review findings")
	}
	assertNotHeld(t, f)
}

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
			if next := f.next(); next.kind != actTriage || triageOf(next).final != tc.final {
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
		f.repo.Commit("main", map[string]string{"base.txt": fmt.Sprintf("base %d\n", i)}, "merge a prerequisite")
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
		requireNext(t, f, actImplement)
		// Each new author head can need its own rebase repair. The limit
		// on mechanical links must still hold across those deliveries.
		f.repo.Commit(branchName(7), map[string]string{"author.txt": fmt.Sprintf("repair %d\n", i)}, "author repair")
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
			f.repo.Commit("main", map[string]string{"change.txt": "conflicting change\n"}, "move base")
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
