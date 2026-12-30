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
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const prerequisiteFinding = "The design decision is needed to settle this behaviour."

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
	f.seedReview(issue.Review{
		Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/d/low",
		Findings: []issue.Finding{{Severity: issue.SeverityBlocking, Body: prerequisiteFinding}},
	})
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head), decidetest.WithProfile("two/c/low")),
		decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeChanges, head))
	f.add(github.Issue{
		Number: 41, Title: "Settle the design", Body: "Decide the behaviour.",
		Labels: []github.Label{{Name: f.s.config().Issues.DesignLabel}},
	})
	return f, h, head
}

func deferOnDesign(t *testing.T, f *fixture, head string) {
	t.Helper()
	stop := decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedDesign, Summary: "The design needs a decision", What: prerequisiteFinding}, decidetest.WithHead(head))
	f.record(append(f.ledger(), stop)...)
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	f.replanStep(decide.ActWait)
}

func mergePrerequisite(f *fixture, files map[string]string) string {
	f.t.Helper()
	head := f.repo.Commit(issue.BranchName(41), files, "settle the design")
	f.repo.Run(f.repo.Origin, "merge", "--squash", issue.BranchName(41))
	f.repo.Run(f.repo.Origin, "commit", "-m", "merge design")
	merged := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.edit(func(st *githubtest.State) {
		st.Update(41, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
		pr := githubtest.OpenPR(head, false)
		pr.Number, pr.Head.Ref, pr.State = 81, issue.BranchName(41), "closed"
		pr.Merged, pr.MergeCommitSHA = true, merged
		st.OtherPRs = append(st.OtherPRs, *pr)
	})
	return merged
}

func designDeferralResult(t *testing.T) string {
	return marshal(t, ledger.Triage{Action: ledger.TriageExisting, Reason: "The design settles the finding.", BlockedBy: []int{41}})
}

// Reject sending the author back to the stale reviewed head or spending a
// fresh review before the author can answer the outstanding findings.
func TestResumeRejectedPRWithMergedPrerequisite(t *testing.T) {
	f, h, head := rejectedPrerequisite(t, []string{designDeferralResult(t), replanDelivery},
		"", "test -f old-pr.txt; test -f design.md; touch answer.txt")
	deferOnDesign(t, f, head)
	merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n"})
	f.replanStep(decide.ActRebase)
	f.replanStep(decide.ActImplement)
	if len(h.specs) != 2 || f.document().Ledger.SpentAttempts(config.RoleImplementer) != 3 {
		t.Fatalf("unexpected attempts: %q, %d launches", f.outcomes(), len(h.specs))
	}
	briefHas(t, h.specs[1].Brief, []string{prerequisiteFinding, "#41 closed", merged, "## Review findings"}, nil)
	final := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	f.repo.Run(f.repo.Origin, "merge-base", "--is-ancestor", merged, final)
	f.repo.Run(f.repo.Origin, "show", final+":answer.txt")
	assertNotHeld(t, f)
	assertNoStatements(t, f)
}

// Reject retrying on the stale head, rebasing again when the base moves, or
// sending the conflict to the author before the resolver has tried it.
func TestRebaseRejectedPRAfterFailedCheck(t *testing.T) {
	need := ledger.Need{
		Kind: ledger.NeedHandover, Summary: "Retry when the base has the fixture",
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
			results := []string{replanDelivery, mustTemplated(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: need})}
			scripts := []string{"printf 'unfinished answer\n' > partial.txt", ""}
			files := map[string]string{"fixture.txt": "available\n"}
			answer := "test -f fixture.txt; test -f old-pr.txt; touch answer.txt"
			if tc.conflict {
				results = append(results, marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
					Kind: ledger.NeedDesign, Summary: "Requires judgment", What: "The edits conflict.", Why: "The author must reconcile their meaning.",
				}}))
				scripts = append(scripts, "")
				files["a.txt"] = "one\nTWO from default\nthree\n"
				answer += "; printf 'resolved\n' > a.txt"
			}
			f, h, head := rejectedPrerequisite(t, append(results, replanDelivery), append(scripts, answer)...)
			f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			f.s.config().Commands.Check = []string{"bash", "-ec", "test -f fixture.txt"}
			f.replanStep(decide.ActImplement)
			last := f.document().Ledger.Last()
			if last.Outcome != ledger.OutcomeStopped || last.Need == nil || last.Need.Suggest != "retry" ||
				last.Head != "" || last.FixRounds == nil || *last.FixRounds != 1 {
				t.Fatalf("expected an undelivered handover after a failed check, got %+v", last)
			}
			base := f.repo.Commit("main", files, "add the check fixture")
			f.edit(func(st *githubtest.State) { st.Behind = 1 })
			f.replanStep(decide.ActRebase)

			author := 2
			if tc.conflict {
				if next := f.next(); next.Kind != decide.ActRebase || !next.Escalated {
					t.Fatalf("next = %+v, want escalated rebase after the resolver; ledger %q", next, f.outcomes())
				}
				if len(h.specs) != 3 {
					t.Fatalf("expected the resolver to launch after the two author turns, got %d launches", len(h.specs))
				}
				briefHas(t, h.specs[2].Brief, []string{"These files hold conflict markers:", "- a.txt"}, []string{prerequisiteFinding})
				author++
				f.replanStep(decide.ActRebase)
			} else {
				rebased := f.issueBranchHead()
				if rebased == head {
					t.Fatal("rebase did not move the pull request")
				}
				f.repo.Commit("main", map[string]string{"later.txt": "another change\n"}, "move the base again")
				f.edit(func(st *githubtest.State) { st.Behind = 1 })
				if next := f.next(); next.Kind != decide.ActImplement || decidetest.FixOf(next.Job) == nil || decidetest.FixOf(next.Job).Head != rebased {
					t.Fatalf("next = %+v, want author on rebased head %s", next, rebased)
				}
				f.replanStep(decide.ActImplement)
			}
			if len(h.specs) != author+1 || f.document().Ledger.Last().Outcome != ledger.OutcomeDone {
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
			f.edit(func(st *githubtest.State) {
				st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
			})
			f.replanStep(decide.ActRecordHold)
			f.removeLabel(issue.LabelActionNeeded)
			f.replanStep(decide.ActRelease)

			o, err := f.s.reader.Read(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			const role = config.RoleImplementer
			limit := f.s.config().Limits.Attempts
			spent := o.Ledger.SpentAttempts(role)
			allowance := decide.AttemptAllowance(o.Ledger, role, limit, o.BlockedBy)
			rejections, _ := o.Ledger.Rejections(o.PlanScope(), role)
			if spent != 0 || allowance != limit || rejections != 0 {
				t.Fatalf("after release: spent %d, allowance %d, rejections %d, want 0, %d, 0", spent, allowance, rejections, limit)
			}

			if restart {
				f.restartReplan()
			}
			f.replanStep(decide.ActRebase)
			f.replanStep(decide.ActImplement)
			if len(h.specs) != 2 || f.document().Ledger.SpentAttempts(role) != 1 {
				t.Fatalf("unexpected attempts: %q, %d launches", f.outcomes(), len(h.specs))
			}
			briefHas(t, h.specs[1].Brief, []string{prerequisiteFinding, "## Review findings", "#41 closed", merged}, nil)
			final := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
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
	f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 1, "failure" })
	f.replanStep(decide.ActRebase)
	if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome != ledger.OutcomeChecksFailed {
		t.Fatalf("fixer = %+v, want failed repair", fixer)
	}
	f.add(github.Issue{Number: 41})
	f.record(append(f.ledger(), decidetest.KindlingRow(ledger.OutcomeDeferred, func(a *ledger.Attempt) { a.Blockers = []int{41} }))...)
	f.replanStep(decide.ActWait)
	merged := mergePrerequisite(f, map[string]string{"dependency.txt": "ready\n"})
	f.restartReplan()
	f.replanStep(decide.ActRebase)
	f.edit(func(st *githubtest.State) { st.Behind = 0 })
	f.replanStep(decide.ActImplement)
	if len(h.specs) != 2 || f.lastAttempt(config.RoleImplementer).Outcome != ledger.OutcomeDone {
		t.Fatalf("calls %d, ledger %q, want one fixer and one author", len(h.specs), f.outcomes())
	}
	briefHas(t, h.specs[1].Brief, []string{"#41 closed", merged}, []string{"Its edits were discarded"})
	final := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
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
	raw := jobstest.ReviewResultJSON(ledger.OutcomeApprove)
	results := []string{designDeferralResult(t), marshal(t, ledger.Triage{
		Action: ledger.TriageRetry, Reason: "Read the now-merged decision.",
	})}
	scripts := []string{"", ""}
	switch variant {
	case "failed fixer":
		results = append(results, marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
			Kind: ledger.NeedDesign, Summary: "Needs judgment", What: "The combined change fails checks.", Why: "The fixer cannot settle it.",
		}}))
		scripts = append(scripts, "")
	case "risk judge":
		results = append(results, ordinaryVerdict)
		scripts = append(scripts, "test -f design.md")
	case "architecture":
		results = append(results,
			marshal(t, author.ImplementerResult{Status: ledger.OutcomeDone}),
			marshal(t, scoutResult{Searched: []string{"name"}, Candidates: []issue.Candidate{duplicateCandidate()}}),
			marshal(t, archResult{Status: "judged", Summary: "The names serve different callers.", Instances: []ledger.Instance{}}))
		scripts = append(scripts, "printf 'resolved\\n' > a.txt", "test -f design.md", "test -f design.md")
	}
	results = append(results, raw, jobstest.ConfirmReview(raw))
	scripts = append(scripts, "test -f old-pr.txt; test -f design.md")
	f, h, head := rejectedPrerequisite(t, results, scripts...)
	rejection := f.postedReviews()[0]
	f.clearReviews()
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Profile: "two/d/low", Summary: "Earlier approval"})
	f.seedReview(rejection)
	files := map[string]string{"design.md": "settled\n"}
	if variant == "architecture" {
		files["a.txt"] = "one\nTWO from design\nthree\n"
		f.s.config().Architecture = config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1}
		f.s.config().Roles[config.RoleScout] = config.RoleSpec{Profiles: []string{"two/c/low"}}
		f.s.config().Roles[config.RoleArchitecture] = config.RoleSpec{Profiles: []string{"two/d/low"}}
		f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
		// The original head already passed an empty scout before its review.
		scout := decidetest.DoneRow(config.RoleScout, decidetest.WithHead(head), decidetest.WithStarted(time.Now().Add(-time.Minute)))
		scout.Trigger = issue.ScoutAdded
		history := f.ledger()
		f.record(slices.Insert(history, len(history)-1, scout)...)
	}
	deferOnDesign(t, f, head)
	merged := mergePrerequisite(f, files)
	// The previous build sent the author to the stale head. Reproduce that
	// stop and the completed triage that sends it to diagnosis.
	f.record(append(f.ledger(), decidetest.StoppedRow(config.RoleImplementer,
		ledger.Need{Kind: ledger.NeedDesign, Summary: "Still missing the decision", What: prerequisiteFinding}, decidetest.WithHead(head)),
		decidetest.TriageRow(ledger.Triage{Action: ledger.TriageMaintainer, Reason: "The author still cannot see the design."}))...)
	f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.replanStep(decide.ActEscalate) // diagnosis precedes the hold
	f.replanStep(decide.ActUnblock)
	f.restartReplan()
	switch variant {
	case "failed fixer":
		f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
		f.s.config().Commands.Check = []string{"false"}
		f.edit(func(st *githubtest.State) { st.CIConclusion = "failure" })
	case "risk judge":
		f.s.config().Roles[config.RoleRiskJudge] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	}
	f.replanStep(decide.ActRebase)
	f.restartReplan()
	if reviews := f.postedReviews(); len(reviews) != 2 {
		t.Fatalf("rebase carried a review during recovery: %+v", reviews)
	}
	if variant == "failed fixer" {
		if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome != ledger.OutcomeNotMechanical {
			t.Fatalf("fixer = %+v, want failed mechanical fix", fixer)
		}
	}
	if variant == "risk judge" {
		f.replanStep(decide.ActJudgeRisk)
		f.restartReplan()
	}
	if variant == "architecture" {
		f.replanStep(decide.ActScout)
		f.restartReplan()
		f.replanStep(decide.ActArchReview)
		f.restartReplan()
	}
	f.replanStep(decide.ActReview)
	if len(h.specs) != len(results)-1 {
		t.Fatalf("got %d launches, want %d including full reviewer; ledger %q", len(h.specs), len(results)-1, f.outcomes())
	}
	reviews := f.postedReviews()
	if len(reviews) != 3 || reviews[2].Verdict != ledger.OutcomeApprove || reviews[2].Head == head {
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
		marshal(t, author.ImplementerResult{Status: ledger.OutcomeDone}),
		replanDelivery,
	}, "", "printf 'resolved\\n' > a.txt", "test -f design.md; test -f old-pr.txt; touch answer.txt")
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	deferOnDesign(t, f, head)
	merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n", "a.txt": "one\nTWO from design\nthree\n"})
	f.replanStep(decide.ActRebase)
	if len(f.postedReviews()) != 1 {
		t.Fatal("resolver rewrite should not carry the review")
	}
	rebased := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	f.repo.Run(f.repo.Origin, "merge-base", "--is-ancestor", merged, rebased)
	f.edit(func(st *githubtest.State) { st.CIConclusion = "failure" })
	f.replanStep(decide.ActImplement)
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
			f.record(append(f.ledger(), decidetest.KindlingRow(ledger.OutcomeDeferred, func(a *ledger.Attempt) { a.Blockers = []int{41} }))...)
			base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
			merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n"})
			f.repo.Run(f.repo.Origin, "branch", "other", merged)
			f.repo.Run(f.repo.Origin, "reset", "--hard", base)
			f.edit(func(st *githubtest.State) { st.OtherPRs[0].Base.Ref = "other" })
			if !available {
				merged = strings.Repeat("a", len(merged))
				f.edit(func(st *githubtest.State) { st.OtherPRs[0].MergeCommitSHA = merged })
			}
			o, err := f.s.reader.Read(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if len(o.Prerequisites) != 0 || f.s.ws.HasCommit(context.Background(), merged) != available {
				t.Fatalf("observed prerequisites = %+v, want none (merge available: %t)", o.Prerequisites, available)
			}
			if next := deriveUnder(f.s, o, f.s.config().Limits); next.Kind != decide.ActImplement || decidetest.FixOf(next.Job) == nil || decidetest.FixOf(next.Job).Head != head {
				t.Fatalf("next = %+v, want implementation on %s", next, head)
			}
			f.replanStep(decide.ActImplement)
			if len(h.specs) != 1 || f.lastAttempt(config.RoleImplementer).Outcome != ledger.OutcomeDone {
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
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: f.s.config().Issues.SpikeLabel})
	})
	f.record(decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead(head), decidetest.WithProfile("two/c/low")),
		decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeChanges, head),
		decidetest.KindlingRow(ledger.OutcomeDeferred, func(a *ledger.Attempt) { a.Blockers = []int{41} }))
	mergePrerequisite(f, map[string]string{"design.md": "settled\n"})
	o, err := f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if !o.Spike() || len(o.Prerequisites) != 0 {
		t.Fatalf("spike = %t, prerequisites = %+v", o.Spike(), o.Prerequisites)
	}
	if next := deriveUnder(f.s, o, f.s.config().Limits); next.Kind != decide.ActImplement || decidetest.FixOf(next.Job) == nil || decidetest.FixOf(next.Job).Head != head {
		t.Fatalf("next = %+v, want investigation on %s", next, head)
	}
	f.replanStep(decide.ActImplement)
	if len(h.specs) != 1 || f.lastAttempt(config.RoleInvestigator).Outcome != ledger.OutcomeDone {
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
				f.repo.Run(f.repo.Origin, "checkout", issue.BranchName(7))
				f.repo.Run(f.repo.Origin, "rebase", "main")
				head = f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
				f.repo.Run(f.repo.Origin, "checkout", "main")
				f.clearReviews()
				f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/d/low"})
			}
			if tc.inHead || tc.blockerGone {
				deferral := decidetest.KindlingRow(ledger.OutcomeDeferred, func(a *ledger.Attempt) {
					a.Blockers = []int{41}
					if tc.blockerGone {
						a.ReleasedBlockers = []int{41}
					}
				})
				history := append(f.ledger(), deferral)
				if tc.inHead {
					history = append(history, decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeChanges, head))
				}
				if tc.released {
					history = append(history, decidetest.KindlingRow(ledger.OutcomeEscalated), decidetest.KindlingRow(ledger.OutcomeReleased))
				}
				f.record(history...)
			}
			f.repo.Commit("main", map[string]string{"unrelated.txt": "later\n"}, "unrelated merge")
			o, err := f.s.reader.Read(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			var want []issue.MergedPrerequisite
			if tc.inHead {
				want = []issue.MergedPrerequisite{{Issue: 41, Commit: merged, InHead: true}}
			}
			if !slices.Equal(o.Prerequisites, want) {
				t.Errorf("observed prerequisites = %+v, want %+v", o.Prerequisites, want)
			}
			next := deriveUnder(f.s, o, f.s.config().Limits)
			if next.Kind != decide.ActImplement || decidetest.FixOf(next.Job) == nil || decidetest.FixOf(next.Job).Head != head {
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
		marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: ledger.Need{
			Kind: ledger.NeedDesign, Summary: "Requires judgment", What: "The edits conflict.", Why: "The author must reconcile their meaning.",
		}}),
		replanDelivery,
	}, "", "", "test -f design.md; test -f old-pr.txt; printf 'resolved\\n' > a.txt")
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	deferOnDesign(t, f, head)
	merged := mergePrerequisite(f, map[string]string{"design.md": "settled\n", "a.txt": "one\nTWO from design\nthree\n"})
	f.replanStep(decide.ActRebase)
	if next := f.next(); next.Kind != decide.ActRebase || !next.Escalated {
		t.Fatalf("next = %+v, want escalated rebase; ledger %q, %d launches", next, f.outcomes(), len(h.specs))
	}
	f.replanStep(decide.ActRebase)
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

func prerequisiteResult(t *testing.T, role string, need ledger.Need) string {
	t.Helper()
	switch role {
	case config.RolePlanner:
		return marshal(t, plannerResult{Status: ledger.OutcomeStopped, Need: need})
	case config.RoleImplementer:
		return mustTemplated(author.ImplementerResult{Status: ledger.OutcomeStopped, Need: need})
	default:
		return marshal(t, author.ImplementerResult{Status: ledger.OutcomeStopped, Need: need})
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
		{name: "generation bound", generation: decide.MaxTriageGeneration, role: config.RolePlanner, open: []int{30}},
		{name: "multiple", role: config.RolePlanner, open: []int{30, 31}},
		{name: "mixed", role: config.RolePlanner, open: []int{30}, closed: []int{31}},
		{name: "implementer", spent: 2, role: config.RoleImplementer, open: []int{30, 31}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			need := decidetest.PrerequisiteNeed(slices.Concat(tc.open, tc.closed)...)
			next, resumed := decide.ActPlan, planResult(t)
			if tc.role == config.RoleImplementer {
				next, resumed = decide.ActImplement, replanDelivery
			}
			f, h := replanFixture(t, []string{prerequisiteResult(t, tc.role, need), resumed}, "", "touch delivery.txt")
			f.s.config().Roles[config.RoleDiagnoser] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			if tc.role == config.RoleImplementer {
				f.seedReplan("", decidetest.AttemptRow(""))
			}
			f.markOrigin(issue.Origin{For: 9, Key: "prerequisite-test", Generation: tc.generation})
			history := f.ledger()
			for range tc.spent {
				history = append(history, decidetest.DoneRow(config.RoleTriager),
					decidetest.KindlingRow(ledger.OutcomeDeferred))
			}
			f.record(append(history, decidetest.DoneRow(config.RoleDiagnoser, func(a *ledger.Attempt) { a.Triage = &ledger.Triage{Action: ledger.TriageRetry} }),
				decidetest.KindlingRow(ledger.OutcomeDeferred))...)
			for _, n := range tc.open {
				f.add(github.Issue{Number: n})
			}
			for _, n := range tc.closed {
				f.add(github.Issue{Number: n, State: "closed"})
			}

			f.replanStep(next)
			f.replanStep(decide.ActUnblock)
			f.replanStep(decide.ActWait)
			if got := f.state().Edges[7]; !slices.Equal(got, tc.open) {
				t.Fatalf("blockers = %v, want %v", got, tc.open)
			}
			assertNotHeld(t, f)
			if len(h.specs) != 1 {
				t.Fatal("linking should neither run another agent nor raise Action needed")
			}
			for i, n := range tc.open {
				f.edit(func(st *githubtest.State) { st.Update(n, func(i *github.Issue) { i.State = "closed" }) })
				if i+1 < len(tc.open) {
					f.replanStep(decide.ActWait)
				}
			}
			f.replanStep(next)
			l := f.document().Ledger
			assertNotHeld(t, f)
			assertNoStatements(t, f)
			if len(h.specs) != 2 || l.Triages() != tc.spent || l.RunsSinceRelease(config.RoleDiagnoser) != 1 {
				t.Fatalf("calls = %d, triages = %d, diagnoses = %d, labels = %v", len(h.specs), l.Triages(),
					l.RunsSinceRelease(config.RoleDiagnoser), f.labels())
			}
		})
	}
}

// A linked prerequisite must not buy another attempt as a deferral would.
func TestPrerequisiteLinksPreserveAuthorAttemptLimits(t *testing.T) {
	for _, role := range []string{config.RolePlanner, config.RoleImplementer} {
		t.Run(role, func(t *testing.T) {
			f, h := replanFixture(t, nil)
			run := decide.ActPlan
			if role == config.RoleImplementer {
				f.seedReplan("", decidetest.AttemptRow(""))
				run = decide.ActImplement
			}
			limit := f.s.config().Limits.Attempts
			for i := range limit {
				n := 30 + i
				f.add(github.Issue{Number: n})
				h.results = append(h.results, prerequisiteResult(t, role, decidetest.PrerequisiteNeed(n)))
			}
			for i := range limit {
				f.replanStep(run)
				f.replanStep(decide.ActUnblock)
				f.replanStep(decide.ActWait)
				f.edit(func(st *githubtest.State) { st.Update(30+i, func(i *github.Issue) { i.State = "closed" }) })
				f.restartReplan()
			}
			requireNext(t, f, decide.ActTriage)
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
			f, h := replanFixture(t, []string{prerequisiteResult(t, config.RolePlanner, decidetest.PrerequisiteNeed(numbers...))})
			f.edit(func(st *githubtest.State) { st.ListGraph = true })
			for _, n := range numbers {
				f.add(github.Issue{Number: n})
			}
			f.replanStep(decide.ActPlan)
			pending := ledger.OutcomeStopped
			if tc.released {
				f.edit(func(st *githubtest.State) {
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				})
				f.replanStep(decide.ActRecordHold)
				f.edit(func(st *githubtest.State) {
					st.Issue.Labels = slices.DeleteFunc(st.Issue.Labels, func(l github.Label) bool {
						return l.Name == issue.LabelActionNeeded
					})
				})
				f.replanStep(decide.ActRelease)
				pending = ledger.OutcomeReleased
			}
			if tc.fail != "" {
				f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = tc.fail, tc.lost })
				if err := f.reconcile(); err == nil {
					t.Fatal("expected an interrupted link")
				}
				if !slices.Equal(f.state().Edges[7], []int{30}) || f.document().Ledger.Last().Outcome != pending {
					t.Fatalf("need one edge and an unprocessed stop, got %v and %q", f.state().Edges[7], f.outcomes())
				}
			} else {
				// The edge can remain invisible after a successful POST.
				f.edit(func(st *githubtest.State) { st.HideEdges = 7 })
			}
			f.restartReplan()
			if err := f.reconcileRecovery(); err != nil {
				t.Fatal(err)
			}
			f.s.inflight.Wait()
			f.restartReplan()
			f.replanStep(decide.ActWait)
			var linked []ledger.Attempt
			for _, a := range f.ledger() {
				if a.Outcome == ledger.OutcomeLinked {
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
	epic := github.Issue{Number: 40, Type: &github.IssueType{Name: issue.TypeEpic}, SubIssues: github.SubIssuesSummary{Total: 1}}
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
			decision := ledger.TriageRetry
			if tc.final {
				decision = ledger.TriageMaintainer
			}
			f, h := replanFixture(t, []string{marshal(t, ledger.Triage{Action: decision, Reason: "Inspected the prerequisite.", Defect: issue.DefectNone})})
			if tc.final {
				f.markOrigin(issue.Origin{For: 9, Key: "triage", Generation: decide.MaxTriageGeneration})
			}
			f.add(github.Issue{Number: 30})
			for _, i := range tc.issues {
				f.add(i)
			}
			f.edit(func(st *githubtest.State) {
				st.Edges = tc.edges
				st.Parents = tc.parents
				if st.Parents[7] == 40 {
					st.SubIssues = map[int][]github.Issue{40: {st.Issue}}
				}
			})
			if tc.recorded {
				wait := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{7}, Started: time.Now()}
				if tc.released {
					wait.ReleasedBlockers = []int{7}
				}
				if err := f.s.store.Edit(31, func(d *issue.Document) {
					d.Ledger.Attempts = []ledger.Attempt{wait}
				}); err != nil {
					t.Fatal(err)
				}
			}
			need := decidetest.PrerequisiteNeed(tc.numbers...)
			history := []ledger.Attempt{decidetest.StoppedRow(config.RolePlanner, need, decidetest.WithDetail(""))}
			if triage {
				history = append(history, decidetest.TriageRow(ledger.Triage{
					Action: ledger.TriageExisting, BlockedBy: tc.numbers,
				}))
			}
			f.record(history...)
			if len(tc.numbers) > 0 {
				f.replanStep(decide.ActUnblock)
				f.restartReplan()
			}
			if tc.released {
				requireNext(t, f, decide.ActWait)
				if got := f.writes(postPrerequisite); got != 2 {
					t.Fatalf("wrote %d links, want both prerequisites linked", got)
				}
				return
			}
			if next := f.next(); next.Kind != decide.ActTriage || decidetest.TriageOf(next.Job).Final != tc.final {
				t.Fatalf("next = %+v, want triage with final=%v", next, tc.final)
			}
			f.replanStep(decide.ActTriage)
			if len(h.specs) != 1 {
				t.Fatalf("calls = %d, want one triage", len(h.specs))
			}
			reason := tc.reason
			if reason == "" {
				reason = "would close a cycle"
			}
			briefHas(t, h.specs[0].Brief, []string{reason}, nil)
			if !tc.final {
				f.replanStep(decide.ActUnblock)
				requireNext(t, f, decide.ActPlan)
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
	f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 1, "failure" })
	limit := f.s.config().Limits.Attempts
	for i := range limit + 1 {
		h.results = append(h.results, prerequisiteResult(t, config.RoleFixer, decidetest.PrerequisiteNeed(30+i)))
		f.add(github.Issue{Number: 30 + i})
	}
	for i := range limit + 1 {
		f.repo.Commit("main", map[string]string{"base.txt": fmt.Sprintf("base %d\n", i)}, "merge a prerequisite")
		f.replanStep(decide.ActRebase)
		fixer := f.lastAttempt(config.RoleFixer)
		if fixer.Outcome != ledger.OutcomeNotMechanical || fixer.Need == nil {
			t.Fatalf("last fixer = %+v, want a recorded prerequisite stop", fixer)
		}
		if i == limit {
			break
		}
		f.replanStep(decide.ActUnblock)
		f.replanStep(decide.ActWait)
		f.edit(func(st *githubtest.State) { st.Update(30+i, func(i *github.Issue) { i.State = "closed" }) })
		f.restartReplan()
		requireNext(t, f, decide.ActImplement)
		// Each new author head can need its own rebase repair. The limit
		// on mechanical links must still hold across those deliveries.
		f.repo.Commit(issue.BranchName(7), map[string]string{"author.txt": fmt.Sprintf("repair %d\n", i)}, "author repair")
	}
	f.edit(func(st *githubtest.State) { st.Behind = 0 })
	requireNext(t, f, decide.ActImplement)
	if len(h.specs) != limit+1 || f.writes(postPrerequisite) != limit {
		t.Fatalf("calls = %d, links = %d, want %d and %d", len(h.specs), f.writes(postPrerequisite), limit+1, limit)
	}
}

func TestResolverPrerequisitePreservesConflictFallback(t *testing.T) {
	for _, cycle := range []bool{false, true} {
		t.Run(fmt.Sprintf("cycle=%v", cycle), func(t *testing.T) {
			f, h := replanFixture(t, []string{prerequisiteResult(t, config.RoleResolver, decidetest.PrerequisiteNeed(30))})
			f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			head := f.approvedPR(write(t, "change.txt"))
			f.repo.Commit("main", map[string]string{"change.txt": "conflicting change\n"}, "move base")
			f.add(github.Issue{Number: 30})
			f.edit(func(st *githubtest.State) {
				st.PR.Mergeable, st.PR.MergeableState = new(false), "dirty"
				if cycle {
					st.Edges = map[int][]int{30: {7}}
				}
			})
			f.replanStep(decide.ActRebase)
			f.replanStep(decide.ActUnblock)
			if !cycle {
				f.replanStep(decide.ActWait)
				f.edit(func(st *githubtest.State) { st.Update(30, func(i *github.Issue) { i.State = "closed" }) })
			}
			f.restartReplan()
			l := f.document().Ledger
			if next := f.next(); !l.ResolverGaveUp(head) || next.Kind != decide.ActRebase || !next.Escalated || len(h.specs) != 1 {
				t.Fatalf("next = %+v, calls = %d, ledger = %q", next, len(h.specs), f.outcomes())
			}
		})
	}
}

func TestNitFixerPrerequisiteDoesNotBlockMerge(t *testing.T) {
	need := decidetest.PrerequisiteNeed(30)
	h := &scriptedReviewer{results: []string{prerequisiteResult(t, config.RoleImplementer, need)}}
	f, head := nitFixture(t, h)
	f.add(github.Issue{Number: 30})
	f.seedPendingNit(head)
	f.replanStep(decide.ActNits)
	requireDroppedNit(t, f, head, need.Summary)
	f.replanStep(decide.ActMerge)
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
				f.edit(func(st *githubtest.State) { st.RefuseLink = postPrerequisite })
			}
			f.fillBlockers(7, open)
			f.add(github.Issue{Number: 30})
			f.add(github.Issue{Number: 8})
			f.edit(func(st *githubtest.State) { st.Edges[8] = []int{7} })
			if err := f.s.store.Edit(8, func(d *issue.Document) {
				d.Ledger.Attempts = []ledger.Attempt{{Role: ledger.RoleKindling, Outcome: ledger.OutcomeLinked, Blockers: []int{7}, Started: time.Now()}}
			}); err != nil {
				t.Fatal(err)
			}
			stop := decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(30))
			f.record(stop)
			if tc.triage {
				f.record(stop, decidetest.TriageRow(ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{30}, ReleaseDependants: []int{8}}))
			}
			f.must()
			f.reopenStore()
			f.must()
			f.must()
			last := f.document().Ledger.Last()
			if last.Outcome != ledger.OutcomeRefused || f.writes(postPrerequisite) != writes || len(f.state().Edges[7]) != 83+open ||
				!strings.Contains(last.Detail, detail) {
				t.Fatalf("refusal = %+v, writes %v", last, f.state().Writes)
			}
			dependant, err := f.s.store.Load(8)
			if err != nil {
				t.Fatal(err)
			}
			if got := len(f.state().Edges[8]); (got == 0) != tc.triage || (len(dependant.Ledger.HeldBlockers()) == 0) != tc.triage {
				t.Fatalf("dependant links = %d, recorded waits = %v, triage = %t", got, dependant.Ledger.HeldBlockers(), tc.triage)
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
	f.record(decidetest.StoppedRow(config.RolePlanner, decidetest.PrerequisiteNeed(30)))
	f.must()
	requireNext(t, f, decide.ActWait)
	f.edit(func(st *githubtest.State) {
		for _, n := range st.Edges[7] {
			st.Update(n, func(i *github.Issue) { i.State = "closed" })
		}
	})
	if got := f.next(); got.Kind == decide.ActWait {
		t.Fatalf("closed blockers still held the source: %+v", got)
	}
	f.edit(func(st *githubtest.State) { st.Update(30, func(i *github.Issue) { i.State = "open" }) })
	f.reopenStore()
	requireNext(t, f, decide.ActWait)
	if len(f.state().Edges[7]) != 100 || f.writes(postPrerequisite) != 1 {
		t.Fatalf("reopening changed dependency links: %v", f.state().Writes)
	}
}
