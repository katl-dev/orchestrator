package control

import (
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
		Head:     head,
		Verdict:  ledger.OutcomeChanges,
		Profile:  "two/d/low",
		Findings: []issue.Finding{{Severity: issue.SeverityBlocking, Body: prerequisiteFinding}},
	})
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head), decidetest.WithProfile("two/c/low")),
		decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeChanges, head))
	f.add(github.Issue{
		Number: 41,
		Title:  "Settle the design",
		Body:   "Decide the behaviour.",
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
		Kind:    ledger.NeedHandover,
		Summary: "Retry when the base has the fixture",
		What:    "Wrote a partial answer.",
		Why:     "The check still needs the fixture.",
		State:   "The fixture check fails.",
		Suggest: "retry",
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
				results = append(results, marshal(t, author.ImplementerResult{
					Status: ledger.OutcomeStopped,
					Need: ledger.Need{
						Kind:    ledger.NeedDesign,
						Summary: "Requires judgment",
						What:    "The edits conflict.",
						Why:     "The author must reconcile their meaning.",
					},
				}))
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
	results := []string{
		designDeferralResult(t),
		`{
			"action": "retry",
			"reason": "Read the now-merged decision.",
			"guidance": "Review the change with the design decision in the checkout.",
			"affected_attempts": [],
			"scope_verdict": "keep",
			"scope_reason": "The diff and rejection concern one behaviour. The recorded spend gives no evidence of another outcome.",
			"scope_outcomes": null,
			"scope_findings": null,
			"scope_diff": null,
			"fix_action": null,
			"component": null
		}`,
	}
	scripts := []string{"", ""}
	switch variant {
	case "failed fixer":
		results = append(results, marshal(t, author.ImplementerResult{
			Status: ledger.OutcomeStopped,
			Need: ledger.Need{
				Kind:    ledger.NeedDesign,
				Summary: "Needs judgment",
				What:    "The combined change fails checks.",
				Why:     "The fixer cannot settle it.",
			},
		}))
		scripts = append(scripts, "")
	case "risk judge":
		results = append(results, ordinaryVerdict)
		scripts = append(scripts, "test -f design.md")
	case "architecture":
		results = append(results,
			marshal(t, author.ImplementerResult{AuthorOwnership: mechanicalAccount, Status: ledger.OutcomeDone}),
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
	if d := f.lastAttempt(config.RoleDiagnoser); d.CeilingDiagnosis == nil || d.CeilingDiagnosis.ScopeVerdict != "keep" {
		t.Fatalf("diagnosis did not record a separate scope verdict: %+v", d)
	}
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

// A conflict the resolver cannot settle goes to the author with the review,
// and the completed prerequisite is in the replayed checkout.
func TestPrerequisiteRebaseConflictKeepsFindings(t *testing.T) {
	f, h, head := rejectedPrerequisite(t, []string{
		designDeferralResult(t),
		marshal(t, author.ImplementerResult{
			Status: ledger.OutcomeStopped,
			Need: ledger.Need{
				Kind:    ledger.NeedDesign,
				Summary: "Requires judgment",
				What:    "The edits conflict.",
				Why:     "The author must reconcile their meaning.",
			},
		}),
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

// Reject resync treating a stop whose link is not yet made as an idle blocked
// issue.
func TestPrerequisiteLinkSurvivesRestart(t *testing.T) {
	f, h := replanFixture(t, []string{prerequisiteResult(t, config.RolePlanner, decidetest.PrerequisiteNeed(30))})
	f.edit(func(st *githubtest.State) { st.ListGraph = true })
	f.add(github.Issue{Number: 30})
	f.replanStep(decide.ActPlan)
	// The edge can remain invisible after a successful POST.
	f.edit(func(st *githubtest.State) { st.HideEdges = 7 })

	f.restartReplan()
	if err := f.reconcileRecovery(); err != nil {
		t.Fatal(err)
	}
	f.s.inflight.Wait()
	f.restartReplan()
	f.replanStep(decide.ActWait)

	if st := f.state(); !slices.Equal(st.Hidden[7], []int{30}) || len(h.specs) != 1 || f.writes(postPrerequisite) != 1 {
		t.Fatalf("links = %v, calls = %d, writes = %d", st.Hidden[7], len(h.specs), f.writes(postPrerequisite))
	}
}
