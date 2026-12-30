package control

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	closureSource      = "Keep the queue observable.\n\n**Done when:**\n\n- Reports start time.\n- Reports elapsed time.\n- Reports retries."
	closureDestination = "Report queue metrics.\n\n**Done when:** Reports queue length."
	closureIntegrated  = "Report queue metrics and timing.\n\n**Done when:**\n\n- Reports queue length.\n- Reports start time.\n- Reports elapsed time."
)

func closeFinding(t *testing.T) string {
	t.Helper()
	return marshal(t, issue.Triage{Action: issue.TriageClose, Reason: "The other queue serves this purpose.", Evidence: "The default branch now uses the shared queue.", Defect: issue.DefectNone})
}

func moveQueueRequirements() issue.ClosureResult {
	return issue.ClosureResult{
		Verdict: issue.ClosureClose, Reason: "The shared queue superseded this issue.",
		Account: []issue.RequirementDisposition{
			{Quote: "Keep the queue observable.", Disposition: "met", Evidence: "The shared queue publishes health on the default branch."},
			{Quote: "Reports start time.", Disposition: "moved", Issue: 30},
			{Quote: "Reports elapsed time.", Disposition: "moved", Issue: 30},
			{Quote: "Reports retries.", Disposition: "draft", Draft: "report-retries"},
		},
		Replacements: []issue.ClosureReplacement{{Issue: 30, Revision: tracker.BodyRevision(closureDestination), Body: closureIntegrated}},
		Drafts:       []issue.Draft{{Key: "report-retries", Kind: issue.DraftTask, Title: "Report retries", Body: formBody("Add a retry count.", "Reports retries.")}},
	}
}

func closureFixture(t *testing.T, result issue.ClosureResult, withPR bool, continuation ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	results := append([]string{closeFinding(t), marshal(t, result)}, continuation...)
	f, h := replanFixture(t, results, "test \"$KINDLING_TEST_WORK_MOUNT\" = --ro-bind",
		"test \"$KINDLING_TEST_WORK_MOUNT\" = --ro-bind")
	priorVerdict := ""
	if withPR {
		priorVerdict = issue.OutcomeDesign
	}
	f.seedReplan(priorVerdict, stoppedRow(config.RoleImplementer, issue.Need{Kind: issue.NeedPrerequisite, Summary: "The queue contract changed.", What: "The queue contract changed."}))
	f.edit(func(st *ghState) { st.Issue.Body = closureSource })
	f.add(github.Issue{Number: 30, Body: closureDestination})
	return f, h
}

// Rejects a brief assembled from a list of admitted open issues, regex
// matching code references, or reporting a merged PR as merely closed.
func TestTriageBriefShowsCurrentLinkedWork(t *testing.T) {
	f, h := closureFixture(t, moveQueueRequirements(), true)
	f.add(github.Issue{Number: 8, Title: "Open prerequisite"})
	f.add(github.Issue{Number: 9, Title: "Withheld dependant", User: github.User{Login: "outsider"}})
	f.add(github.Issue{Number: 10, State: "closed", Title: "Closed predecessor"})
	f.add(github.Issue{Number: 11, State: "closed", Title: "Landed replacement", PullRequest: &github.IssuePR{MergedAt: new("2026-12-05")}})
	f.edit(func(st *ghState) {
		st.Edges = map[int][]int{7: {8}, 9: {7}}
		st.RenderedWork = map[string]any{
			"author":   map[string]string{"login": "me"},
			"bodyHTML": `<a href="https://github.com/o/r/issues/10">#10</a> <code>#12</code>`,
			"comments": map[string]any{"nodes": []any{
				map[string]any{"author": map[string]string{"login": "outsider"}, "bodyHTML": `<a href="/o/r/issues/13">#13</a>`},
			}},
			"timelineItems": map[string]any{"nodes": []any{
				map[string]any{"source": map[string]any{"number": 11, "repository": map[string]string{"nameWithOwner": "O/R"}}},
			}},
			"closedByPullRequestsReferences": map[string]any{"nodes": []any{
				map[string]any{"number": 11, "repository": map[string]string{"nameWithOwner": "o/r"}},
			}},
		}
	})
	f.replanStep(actTriage)
	if len(h.specs) != 1 {
		t.Fatalf("triage calls = %d", len(h.specs))
	}
	briefHas(t, h.specs[0].Brief, []string{
		"o/r#8 (issue, open; blocker)", "o/r#9 (issue, open; dependant)",
		"o/r#10 (issue, closed; outbound reference)", "o/r#11 (pull, merged; backlink, linked pull request)",
	}, []string{"Withheld dependant", "o/r#12", "o/r#13"})
}

// Rejects a controller that writes on the triager's closure recommendation
// or sends the original stop straight to an author after disagreement.
func TestDesignerDisagreementReturnsToTriage(t *testing.T) {
	f, h := closureFixture(t, issue.ClosureResult{Verdict: issue.ClosureStands, Reason: "The shared queue is only used for reads."}, true,
		marshal(t, issue.Triage{Action: issue.TriageMaintainer, Reason: "Resolve which queue owns writes."}))
	f.replanStep(actTriage)
	f.replanStep(actAssessClosure)
	f.replanStep(actTriage)

	if len(h.specs) != 3 {
		t.Fatalf("attempts = %d, ledger = %s", len(h.specs), f.outcomes())
	}
	briefHas(t, h.specs[1].Brief, []string{"closure mode", closureSource, "default branch now uses the shared queue"}, nil)
	briefHas(t, h.specs[2].Brief, []string{"The queue contract changed.", "The shared queue is only used for reads.", "close_issue is unavailable"}, nil)
	st := f.state()
	if st.Issue.State != "open" || st.Issue.Body != closureSource || st.PR.State != "open" ||
		!branchPushed(f) || len(st.Edges) != 0 || len(f.created()) != 0 {
		t.Fatalf("disagreement changed the tracker or branch: %v", st.Writes)
	}
}

// Each failure loses the response to a real write. After restarting, the
// tracker itself must show one transfer and one close, with the remaining
// work still gating the dependant and the parent.
func TestClosureRecoversAfterEachTransferWrite(t *testing.T) {
	for _, failure := range []string{
		"PATCH issues/30", "POST issues", "POST issues/40/dependencies/blocked_by",
		"PATCH pulls/70", "close issues/7",
	} {
		t.Run(failure, func(t *testing.T) {
			f, h := closureFixture(t, moveQueueRequirements(), true)
			f.add(github.Issue{Number: 8, Title: "Open prerequisite"})
			f.add(github.Issue{Number: 40, Title: "Waits on reports"})
			f.addEpic(20)
			f.edit(func(st *ghState) {
				st.Parent = 20
				st.update(20, func(i *github.Issue) { i.Labels = []github.Label{{Name: labelEpic}} })
				st.Edges = map[int][]int{7: {8}, 40: {7}}
				st.SubIssues = map[int][]github.Issue{20: {st.Issue}}
			})
			f.replanStep(actTriage)
			f.replanStep(actAssessClosure)
			f.edit(func(st *ghState) { st.FailOn, st.Lost = failure, true })
			if err := f.reconcile(); err == nil {
				t.Fatal("the reconcile did not observe the lost response")
			}
			if failure != "close issues/7" && f.state().Issue.State != "open" {
				t.Fatal("the source closed before the transfer was confirmed")
			}

			f.restartReplan()
			f.edit(func(st *ghState) { st.ListIssues = true })
			f.s.resync(context.Background())
			scheduled := f.s.queued(7)
			if !scheduled {
				t.Fatal("resync dropped the pending closure")
			}
			f.must()
			f.must()

			st := f.state()
			if len(h.specs) != 2 || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosure))) != 1 || len(f.created()) != 1 {
				t.Fatalf("closure reran the designer or refiled a draft: %s, writes %v", f.outcomes(), st.Writes)
			}
			if i, _ := st.find(30); i.Body != closureIntegrated || f.writes("PATCH issues/30") != 1 {
				t.Fatalf("destination did not contain one integrated body: %s", i.Body)
			}
			if !slices.Equal(st.Edges[30], []int{8}) || !slices.Equal(st.Edges[100], []int{8}) ||
				!slices.Equal(st.Edges[40], []int{7, 30, 100}) || st.Parents[100] != 20 {
				t.Fatalf("lost a prerequisite, dependant or parent: edges %v, parents %v", st.Edges, st.Parents)
			}
			if st.Issue.State != "closed" || st.Issue.StateReason != "not_planned" ||
				st.PR.State != "closed" || f.writes("PATCH pulls/70") != 1 || branchPushed(f) ||
				len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))) != 1 || f.writes("PATCH issues/7") != 2 ||
				st.Writes[len(st.Writes)-1] != "PATCH issues/7" {
				t.Fatalf("closure did not settle once as the final write: issue %+v, writes %v", st.Issue, st.Writes)
			}

			// Once the sibling draft closes, all direct members are closed.
			// The independent destination does not hold the parent.
			f.edit(func(st *ghState) {
				st.update(100, func(i *github.Issue) { i.State, i.StateReason = "closed", "completed" })
				closedDraft, _ := st.find(100)
				st.SubIssues[20] = []github.Issue{st.Issue, closedDraft}
				st.Comments[7] = slices.DeleteFunc(st.Comments[7], func(c github.Comment) bool {
					return strings.Contains(c.Body, issue.MarkerPrefix(issue.KindClosing))
				})
			})
			parentObservation := observed{Snapshot: issue.Snapshot{Issue: st.view(20)}}
			if err := f.s.observeSubIssues(context.Background(), &parentObservation); err != nil {
				t.Fatal(err)
			}
			if action := parent(parentObservation); action.kind != actCloseParent {
				t.Errorf("the parent did not close after all direct members closed: %+v", action)
			}
		})
	}
}

// Rejects closure based on an incomplete assessment or a stale snapshot.
func TestClosureRefusesUnverifiedAssessmentOrTarget(t *testing.T) {
	for _, name := range []string{"unsure", "missing disposition", "drop without decision", "edited body", "changed head", "stacked PR"} {
		t.Run(name, func(t *testing.T) {
			r := moveQueueRequirements()
			switch name {
			case "unsure":
				r = issue.ClosureResult{Verdict: issue.ClosureUnsure, Reason: "The queue contract is unresolved."}
			case "missing disposition":
				r.Account[0].Disposition = ""
			case "drop without decision":
				r.Account[0].Disposition, r.Account[0].Evidence = "dropped", ""
			}
			// An answer that cannot be used gets a repair turn, and the run that
			// still has none is asked again up to the failure bound.
			unusable := name == "missing disposition" || name == "drop without decision"
			var again []string
			if unusable {
				again = []string{marshal(t, r), marshal(t, r), marshal(t, r)}
			}
			f, h := closureFixture(t, r, true, again...)
			f.replanStep(actTriage)
			f.replanStep(actAssessClosure)
			expected := closureDestination
			switch name {
			case "edited body":
				expected += "\nKeep the history visible."
				f.edit(func(st *ghState) { st.update(30, func(i *github.Issue) { i.Body = expected }) })
			case "changed head":
				f.repo.Commit(issue.BranchName(7), map[string]string{"unrelated.txt": "new head"}, "Change head")
				f.repo.Run(f.repo.Origin, "checkout", "-q", "main")
			case "stacked PR":
				f.edit(func(st *ghState) {
					p := github.PR{Number: 71, State: "open"}
					p.Base.Ref = issue.BranchName(7)
					st.OtherPRs = []github.PR{p}
				})
			}
			if unusable {
				f.replanStep(actAssessClosure)
				f.replanStep(actEscalate)
				if len(h.specs) != 5 {
					t.Errorf("runs = %d, want triage and two repaired assessments", len(h.specs))
				}
			} else {
				f.replanStep(actApplyClosure)
			}
			st := f.state()
			assertHeld(t, f)
			if i, _ := st.find(30); i.Body != expected ||
				st.Issue.State != "open" || st.PR.State != "open" || !branchPushed(f) ||
				len(f.created()) != 0 || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))) != 0 {
				t.Errorf("refusal did not preserve the issue, destination and PR: %v", st.Writes)
			}
		})
	}
}

// Reject validation that mistakes a heading-form Done-when for the draft's
// scope, or refuses a heading-form body even when it has a separate scope.
func TestClosureDraftNeedsScopeAndDoneWhen(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		refused    bool
	}{
		{"heading without scope", "## Done when\n\n- Reports retries.", true},
		{"heading with scope", "Add a retry count.\n\n## Done when\n\n- Reports retries.", false},
		{"indented heading without scope", "\n  ### done WHEN ###\n- Reports retries.", true},
		{"bold without scope", "**Done when:** Reports retries.", true},
		{"bold with scope", formBody("Add a retry count.", "Reports retries."), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := moveQueueRequirements()
			r.Drafts[0].Body = tc.body
			err := validateClosure(r, github.Issue{Number: 7, Body: closureSource})
			if tc.refused {
				if !isRefusal(err) || !strings.Contains(err.Error(), "needs its own scope") {
					t.Fatalf("got %v, want a scope refusal", err)
				}
			} else if err != nil {
				t.Fatalf("valid draft refused: %v", err)
			}
		})
	}
}

// A destination may already wait on the source. That endpoint needs no
// self-edge, but a genuine cycle and an unseen link must keep the source open.
func TestClosureVerifiesDependencyTransfer(t *testing.T) {
	for _, name := range []string{"self edge", "cycle", "unseen link"} {
		t.Run(name, func(t *testing.T) {
			f, _ := closureFixture(t, moveQueueRequirements(), false)
			f.add(github.Issue{Number: 40, Title: "Downstream"})
			f.edit(func(st *ghState) {
				st.Edges = map[int][]int{40: {7}}
				switch name {
				case "self edge":
					st.Edges[30] = []int{7}
				case "cycle":
					st.Edges[30] = []int{40}
				case "unseen link":
					st.HideEdges = 40
				}
			})
			f.replanStep(actTriage)
			f.replanStep(actAssessClosure)
			switch name {
			case "self edge":
				f.replanStep(actApplyClosure)
				if st := f.state(); st.Issue.State != "closed" || slices.Contains(st.Edges[30], 30) {
					t.Fatalf("closure did not omit the self-edge: %v", st.Edges)
				}
			case "cycle":
				f.replanStep(actApplyClosure)
				assertHeld(t, f)
				if st := f.state(); st.Issue.State != "open" {
					t.Fatalf("a dependency cycle did not hold the source: %v", st.Edges)
				}
			case "unseen link":
				if err := f.reconcile(); err == nil || f.state().Issue.State != "open" {
					t.Fatalf("an acknowledged but unseen dependency released the source: %v", err)
				}
			}
		})
	}
}

// A lost publication response must not rerun the designer or duplicate its display.
func TestClosureRecoversAssessmentAfterLostPublicationResponse(t *testing.T) {
	f, h := closureFixture(t, moveQueueRequirements(), true)
	f.replanStep(actTriage)
	f.edit(func(st *ghState) { st.FailOn, st.Lost = "POST issues/7/comments", true })
	f.replanStep(actAssessClosure)
	f.restartReplan()
	f.replanStep(actApplyClosure)
	if len(h.specs) != 2 || f.state().Issue.State != "closed" || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosure))) != 1 {
		t.Fatalf("the saved result did not settle the interrupted publication: %s", f.outcomes())
	}
	l := issue.Ledger{Attempts: f.ledger()}
	// The ledger also recognizes implementer entries as legacy design authors.
	if a := issue.LastAuthorIn(l.SinceRelease(), config.RoleDesigner); a == nil || a.Role != config.RoleImplementer || a.Outcome != issue.OutcomeStopped || a.Need == nil || a.Need.Kind != issue.NeedPrerequisite {
		t.Errorf("last design author = %+v, want the original blocked author", a)
	}
}
