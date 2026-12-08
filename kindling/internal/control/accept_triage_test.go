package control

import (
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// TestAcceptTriageRevisesTheWork accepts #134.
//
// “with the fake harness and fake tracker, an issue whose plan no longer fits
// is triaged into a redone plan, and its pull request is kept or closed as
// triage decides. An issue that no longer makes sense is closed only after
// each of its requirements is met, dropped by a recorded decision, or carried
// by a named open issue. Neither needs the maintainer. This is shown by a test
// that `scripts/check` runs.”
func TestAcceptTriageRevisesTheWork(t *testing.T) {
	for _, tc := range []struct {
		name         string
		disposition  string
		authorScript string
	}{
		{"redo/keep", prKeep, "test -e old-pr.txt\nprintf replacement > replacement.txt"},
		{"redo/close", prClose, "test ! -e old-pr.txt\nprintf replacement > replacement.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := replanFixture(t, []string{
				triageResult(t, triageRedo, tc.disposition), planResult(t), replanDelivery, reviewResultJSON(outcomeApprove),
			}, "", "", tc.authorScript)
			f.seedReplan(outcomeDesign, Attempt{})

			f.replanStep(actTriage)
			f.replanStep(actUnblock)
			if tc.disposition == prClose {
				// The tracker holds only the latest PR once delivery opens a new one.
				st := f.state()
				if st.PR == nil || st.PR.Number != 70 || st.PR.State != "closed" ||
					f.writes("PATCH pulls/70") != 1 || len(f.commentsOn(70, replanReason)) != 1 || branchPushed(f) {
					t.Fatalf("redo did not close PR #70 once with its reason and delete its branch: PR %+v, writes %v", st.PR, st.Writes)
				}
			}
			f.replanStep(actPlan)
			f.replanStep(actImplement)
			f.replanStep(actReview)
			if next := f.next(); next.kind != actMerge {
				t.Errorf("approved replacement leads to %s (%s), want merge", next.kind, next.reason)
			}

			if len(h.specs) != 4 {
				t.Fatalf("got %d model calls, want triage, plan, delivery and review: %s", len(h.specs), f.outcomes())
			}
			briefHas(t, h.specs[1].Brief, []string{replanReason, scopeChange, "queue expires leases"}, []string{priorPlanText})
			briefHas(t, h.specs[2].Brief, []string{newPlanText}, []string{priorPlanText, priorReviewText})
			briefHas(t, h.specs[3].Brief, []string{newPlanText, "full review"}, []string{priorReviewText, "Earlier review"})

			st := f.state()
			if st.PR == nil || st.PR.State != "open" {
				t.Fatalf("replacement delivery has no open PR: %+v", st.PR)
			}
			if tc.disposition == prKeep && (st.PR.Number != 70 || f.writes("POST pulls") != 0) {
				t.Errorf("redo replaced the kept PR: got #%d, writes %v", st.PR.Number, st.Writes)
			}
			if tc.disposition == prClose && (st.PR.Number == 70 || f.writes("POST pulls") != 1) {
				t.Errorf("redo did not deliver a new PR after closing #70: got #%d, writes %v", st.PR.Number, st.Writes)
			}
			wantBody := strings.TrimSpace(replanDecision(triageRedo, tc.disposition).ReplacementBody)
			if st.Issue.Body != wantBody {
				t.Errorf("issue #7 body = %q, want %q", st.Issue.Body, wantBody)
			}
			if st.Issue.HasLabel(labelActionNeeded) {
				t.Error("redo asked the maintainer to intervene")
			}
		})
	}

	for _, tc := range []struct {
		name     string
		evidence string
	}{
		{"close/every disposition", "Decision on #50: backoff is no longer reported."},
		{"close/uncovered requirement stays open", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const backoffRequirement = "Reports retry backoff."
			result := moveQueueRequirements()
			result.Account = append(result.Account, requirementDisposition{
				Quote: backoffRequirement, Disposition: "dropped", Evidence: tc.evidence,
			})
			f, h := closureFixture(t, result, true)
			f.add(github.Issue{Number: 8, Title: "Open prerequisite"})
			f.add(github.Issue{Number: 40, Title: "Waits on reports"})
			f.add(github.Issue{Number: 50, State: "closed", Title: "Drop retry backoff reporting", Body: "Backoff is no longer reported."})
			f.edit(func(st *ghState) {
				st.Issue.Body = closureSource + "\n- " + backoffRequirement
				st.Edges = map[int][]int{7: {8}, 40: {7}}
			})

			f.replanStep(actTriage)
			f.replanStep(actAssessClosure)
			before := f.state()
			if before.Issue.State != "open" || slices.ContainsFunc(before.Writes, func(write string) bool {
				return write == "PATCH issues/30" || write == "POST issues" || strings.HasSuffix(write, "/dependencies/blocked_by")
			}) {
				t.Fatalf("closure assessment changed the source state or transferred requirements: %v", before.Writes)
			}
			f.replanStep(actApplyClosure)

			if len(h.specs) != 2 {
				t.Errorf("got %d model calls, want only triage and closure assessment: %s", len(h.specs), f.outcomes())
			}
			st := f.state()
			destination, _ := st.find(30)
			created := f.created()
			closing := f.commentsOn(7, markerPrefix(kindClosing))
			if tc.evidence == "" {
				if st.Issue.State != "open" || !st.Issue.HasLabel(labelActionNeeded) ||
					destination.Body != closureDestination || len(created) != 0 || len(closing) != 0 ||
					st.PR == nil || st.PR.Number != 70 || st.PR.State != "open" || !branchPushed(f) {
					t.Fatalf("a drop without a decision must preserve the work and ask the maintainer: issue %+v, writes %v", st.Issue, st.Writes)
				}
				return
			}

			if destination.State != "open" || destination.Body != closureIntegrated {
				t.Errorf("destination did not carry the moved requirements: %+v", destination)
			}
			if len(created) != 1 || created[0].State != "open" || !strings.Contains(created[0].Body, "Reports retries.") {
				t.Fatalf("want one open issue carrying the retry requirement, got %+v", created)
			}
			draftNumber := created[0].Number
			if !slices.Equal(st.Edges[30], []int{8}) || !slices.Equal(st.Edges[draftNumber], []int{8}) ||
				!slices.Equal(st.Edges[40], []int{7, 30, draftNumber}) {
				t.Errorf("closure lost a prerequisite or dependant: %v", st.Edges)
			}
			if st.Issue.State != "closed" || st.Issue.StateReason != "not_planned" ||
				f.writes("PATCH issues/30") != 1 || f.writes("POST issues") != 1 ||
				len(st.Writes) == 0 || st.Writes[len(st.Writes)-1] != "PATCH issues/7" {
				t.Errorf("source did not close as not planned after the transfers: issue %+v, writes %v", st.Issue, st.Writes)
			}
			if st.PR == nil || st.PR.Number != 70 || st.PR.State != "closed" || branchPushed(f) {
				t.Errorf("closure did not dispose of PR #70 and its branch: PR %+v, writes %v", st.PR, st.Writes)
			}
			if len(closing) != 1 || !strings.Contains(closing[0], "Decision on #50") {
				t.Errorf("want one closing comment citing the decision on #50, got %q", closing)
			}
			if st.Issue.HasLabel(labelActionNeeded) {
				t.Error("accounted closure asked the maintainer to intervene")
			}
		})
	}
}
