package control

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	priorPlanText   = "Build the obsolete scheduler"
	priorReviewText = "The obsolete scheduler has no expiry rule"
	newPlanText     = "Extend the existing queue"
	scopeChange     = "Remove scheduling from this issue"
	replanReason    = "The scope exceeds a single change"
)

func replanFixture(t *testing.T, results []string, scripts ...string) (*fixture, *scriptedReviewer) {
	t.Helper()
	f := newFiling(t, "kindling", "area/queue")
	f.s.cfg.Slots = 1
	f.s.cfg.Limits.Triages = 2
	f.s.cfg.Models, f.s.cfg.Roles = independenceConfig()
	for _, role := range []string{config.RolePlanner, config.RoleImplementer, config.RoleTriager} {
		f.s.cfg.Roles[role] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	}
	f.s.cfg.Roles[config.RoleReviewer] = config.RoleSpec{Profiles: []string{"two/d/low", "two/c/low"}}
	h := &scriptedReviewer{results: results, scripts: scripts}
	f.fakeDelivery(h)
	f.edit(func(st *ghState) {
		st.Issue.Title, st.Issue.Body = "Change issue scope", "Original scope"
		st.Issue.User.Login = "me"
		st.TrackPR = true
	})
	return f, h
}

func triageResult(t *testing.T, action, disposition string) string {
	t.Helper()
	decision := Triage{
		Action: action, Reason: replanReason, Guidance: scopeChange, PRDisposition: disposition,
		ReplacementBody: formBody("The issue now covers the queue.", "the queue expires leases."),
		Defect:          defectNone,
	}
	if action == triageSplit {
		decision.Title, decision.Body = "Extract the lease parser", formBody("Read lease files.", "malformed leases are rejected.")
	}
	return marshal(t, decision)
}

func planResult(t *testing.T) string {
	t.Helper()
	return marshal(t, plannerResult{Status: "plan", Plan: newPlanText})
}

const replanDelivery = `{"status":"done","summary":"The replacement scope is delivered.","commit_subject":"Extend the queue","commit_body":"","question":"","drafts":[]}`

func (f *fixture) seedReplan(priorVerdict string, stop Attempt) string {
	f.t.Helper()
	var head string
	if priorVerdict != "" {
		head = f.approvedPR(write(f.t, "old-pr.txt"))
	}
	p := planned()
	body, err := renderPlan(Plan{Started: p.Started, Text: priorPlanText})
	if err != nil {
		f.t.Fatal(err)
	}
	f.edit(func(st *ghState) {
		st.Comments[7] = nil
		st.comment(7, "me", body)
		if head != "" {
			review, err := renderReview(Review{Head: head, Verdict: priorVerdict, Profile: "two/d/low", Summary: priorReviewText})
			if err != nil {
				f.t.Fatal(err)
			}
			st.Comments[70] = nil
			st.comment(70, "me", review)
		}
	})
	attempts := []Attempt{p}
	if head != "" {
		attempts = append(attempts, Attempt{
			Role: config.RoleImplementer, Profile: "two/c/low", Session: "old-session", Outcome: outcomeDone, Head: head,
		}, Attempt{Role: config.RoleReviewer, Outcome: priorVerdict, Head: head})
	}
	if stop.Role != "" {
		attempts = append(attempts, stop)
	}
	f.record(attempts...)
	return head
}

func (f *fixture) replanStep(want actionKind) {
	f.t.Helper()
	if next := f.next(); next.kind != want {
		f.t.Fatalf("next = %s (%s), want %s, ledger %q", next.kind, next.reason, want, f.outcomes())
	}
	f.must()
	f.s.jobs.Wait()
}

func (f *fixture) restartReplan() {
	f.t.Helper()
	old := f.s
	f.s = New(old.cfg, old.gh, old.harnesses, old.log)
	f.s.ws, f.s.self, f.s.authors, f.s.defaultBranch, f.s.tracker =
		old.ws, old.self, old.authors, old.defaultBranch, old.tracker
}

func briefHas(t *testing.T, brief string, present, absent []string) {
	t.Helper()
	for _, text := range present {
		if !strings.Contains(brief, text) {
			t.Errorf("brief missing %q:\n%s", text, brief)
		}
	}
	for _, text := range absent {
		if strings.Contains(brief, text) {
			t.Errorf("brief includes old material %q:\n%s", text, brief)
		}
	}
}

// A kept pull request may have a new head or the same head. Neither its old
// approval nor its old design rejection can decide the new plan's delivery.
func TestReplanKeepStartsFullReview(t *testing.T) {
	for _, verdict := range []string{outcomeApprove, outcomeDesign} {
		t.Run(verdict, func(t *testing.T) {
			change := "test -e old-pr.txt"
			stop := Attempt{Role: config.RoleImplementer, Outcome: outcomeBlocked, Detail: "scope needs triage"}
			if verdict == outcomeDesign {
				stop = Attempt{}
				change += "\nprintf replacement > replacement.txt"
			}
			f, h := replanFixture(t, []string{
				triageResult(t, triageChange, prKeep), planResult(t), replanDelivery, reviewResultJSON(outcomeApprove),
			}, "", "", change)
			f.s.cfg.Limits.Attempts = 1
			if verdict == outcomeApprove {
				f.s.cfg.Limits.Attempts = 2
				// Using a different profile on the same head must leave
				// independence tied to the writer in the original ledger.
				f.s.cfg.Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			}
			head := f.seedReplan(verdict, stop)

			f.replanStep(actTriage)
			f.replanStep(actUnblock)
			f.replanStep(actPlan)
			if verdict == outcomeDesign {
				// Leave the checked delivery recorded but fail the PR edit.
				f.edit(func(st *ghState) { st.FailOn = "PATCH pulls/70" })
			}
			f.replanStep(actImplement)
			if verdict == outcomeDesign {
				f.restartReplan()
				f.replanStep(actOpenPR)
			}
			f.replanStep(actReview)

			if len(h.specs) != 4 {
				t.Fatalf("got %d model calls with ledger %s", len(h.specs), f.outcomes())
			}
			briefHas(t, h.specs[0].Brief, []string{priorPlanText, priorReviewText, head}, nil)
			briefHas(t, h.specs[1].Brief, []string{priorPlanText, priorReviewText, scopeChange, "queue expires leases"}, nil)
			briefHas(t, h.specs[2].Brief, []string{newPlanText, "pull request #70"}, []string{priorPlanText, priorReviewText, scopeChange})
			briefHas(t, h.specs[3].Brief, []string{newPlanText, "full review"}, []string{priorReviewText, "Earlier review"})
			if h.specs[2].Resume != "" || h.specs[3].Profile.Model != "d" {
				t.Errorf("author resumed %q, reviewer profile %s", h.specs[2].Resume, h.specs[3].Profile)
			}
			st := f.state()
			if st.PR.Number != 70 || f.writes("POST pulls") != 0 || !strings.Contains(st.PRBody, "replacement scope is delivered") {
				t.Errorf("kept PR not updated: %+v, writes %v", st.PR, st.Writes)
			}
			if got := f.repo.run(f.repo.origin, "rev-parse", branchName(7)); (got == head) != (verdict == outcomeApprove) {
				t.Errorf("%s kept PR head %s, prior head %s", verdict, got, head)
			}
			if len(f.commentsOn(7, priorPlanText)) != 1 || len(f.commentsOn(7, newPlanText)) != 1 {
				t.Error("both the prior plan and the replacement should remain readable")
			}
			if f.next().kind != actMerge {
				t.Errorf("fresh approval did not make PR mergeable: %q", f.outcomes())
			}
		})
	}
}

// A lost close response must leave one closure, one explanation and no
// branch. The next author must start on the default branch and open a new PR.
func TestReplanCloseRecoversLostResponse(t *testing.T) {
	f, h := replanFixture(t, []string{triageResult(t, triageChange, prClose), planResult(t), replanDelivery},
		"", "", "test ! -e old-pr.txt\nprintf replacement > replacement.txt")
	f.seedReplan(outcomeDesign, Attempt{})
	f.replanStep(actTriage)
	f.edit(func(st *ghState) { st.Lost, st.FailOn = true, "PATCH pulls/70" })
	if err := f.reconcile(); err == nil || f.state().PR.State != "closed" || !branchPushed(f) {
		t.Fatalf("lost response did not leave a closed PR and the original branch: %v", err)
	}

	f.restartReplan()
	f.replanStep(actUnblock)
	if f.writes("PATCH pulls/70") != 1 || len(f.commentsOn(70, replanReason)) != 1 || branchPushed(f) {
		t.Fatalf("close did not settle exactly once: writes %q, branch present %v", f.state().Writes, branchPushed(f))
	}
	f.replanStep(actPlan)
	f.replanStep(actImplement)
	briefHas(t, h.specs[1].Brief, []string{priorReviewText, priorPlanText}, nil)
	briefHas(t, h.specs[2].Brief, []string{newPlanText, "default branch"}, []string{priorPlanText, priorReviewText})
	if st := f.state(); st.PR.Number == 70 || st.PR.State != "open" {
		t.Errorf("delivery did not open a different pull request: %+v", st.PR)
	}
}

func TestReplanRefusesInvalidOrChangedPullRequest(t *testing.T) {
	for _, changed := range []bool{false, true} {
		name := "missing disposition"
		disposition := ""
		if changed {
			name, disposition = "changed head", prClose
		}
		t.Run(name, func(t *testing.T) {
			f, _ := replanFixture(t, []string{triageResult(t, triageRedo, disposition)})
			f.seedReplan(outcomeDesign, Attempt{})
			f.replanStep(actTriage)
			if changed {
				f.repo.commit(branchName(7), map[string]string{"elsewhere.txt": "updated"}, "another push")
				f.repo.run(f.repo.origin, "checkout", "-q", "main")
			}
			f.replanStep(actUnblock)
			st := f.state()
			if !st.Issue.HasLabel(labelActionNeeded) || st.Issue.Body != "Original scope" ||
				st.PR.State != "open" || f.writes("PATCH pulls/70") != 0 || !branchPushed(f) {
				t.Errorf("invalid decision did not leave the work intact: issue %+v, PR %+v, writes %v", st.Issue, st.PR, st.Writes)
			}
		})
	}
}

// A split must find its own issue after a lost response even if a similar
// issue exists or the issue it filed has already closed.
func TestReplanSplitRecoversFilingAndWaits(t *testing.T) {
	for _, tc := range []struct {
		name, failure      string
		epic, closed, keep bool
	}{
		{"standalone after create", "POST issues", false, false, false},
		{"sibling after link", "POST issues/7/dependencies/blocked_by", true, false, false},
		{"closed after create", "POST issues", false, true, false},
		{"kept pull request after link", "POST issues/7/dependencies/blocked_by", false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			disposition, verdict := "", ""
			authorScript := "test ! -e old-pr.txt"
			if tc.keep {
				disposition, verdict = prKeep, outcomeDesign
				authorScript = "test -e old-pr.txt"
			}
			f, h := replanFixture(t, []string{triageResult(t, triageSplit, disposition), planResult(t), replanDelivery},
				"", "test ! -e old-pr.txt", authorScript+"\nprintf replacement > replacement.txt")
			f.seedReplan(verdict, Attempt{Role: config.RoleImplementer, Outcome: outcomeBlocked, Detail: "split the work"})
			f.add(github.Issue{Number: 30, Title: "Extract the lease parser", Body: formBody("Read lease files.", "malformed leases are rejected.")})
			if tc.epic {
				f.addEpic(20)
				acceptance := github.Issue{ID: 21000, Number: 21, State: "open", Body: "**Accepts:** #20"}
				f.add(acceptance)
				f.edit(func(st *ghState) {
					st.Parent, st.Parents = 20, map[int]int{21: 20}
					st.SubIssues = map[int][]github.Issue{20: {st.Issue, acceptance}}
				})
			}
			f.replanStep(actTriage)
			f.edit(func(st *ghState) { st.Lost, st.FailOn = true, tc.failure })
			if err := f.reconcile(); err == nil || len(f.created()) != 1 {
				t.Fatalf("failure did not persist the first filing: %v, writes %q", err, f.state().Writes)
			}
			part := f.created()[0].Number
			if tc.closed {
				f.edit(func(st *ghState) { st.update(part, func(i *github.Issue) { i.State = "closed" }) })
			}

			f.restartReplan()
			f.edit(func(st *ghState) { st.ListIssues = true })
			f.s.resync(context.Background())
			f.s.queue.mu.Lock()
			scheduled := f.s.queue.set[7]
			f.s.queue.mu.Unlock()
			f.edit(func(st *ghState) { st.ListIssues = false })
			f.s.queue = newQueue(f.s.before)
			if !scheduled {
				t.Fatal("resync dropped the source before finishing the split")
			}
			f.replanStep(actUnblock)

			st := f.state()
			if len(f.created()) != 1 || f.writes("POST issues") != 1 ||
				!strings.Contains(st.Issue.Body, "queue expires leases") || strings.Contains(st.Issue.Body, markerPrefix(kindSplit)) {
				t.Fatalf("split did not settle: %+v, writes %v", st.Issue, st.Writes)
			}
			if tc.epic && (st.Parents[part] != 20 || !slices.Equal(st.Edges[21], []int{part})) {
				t.Errorf("split did not become a sibling and block acceptance: parents %v, edges %v", st.Parents, st.Edges)
			}
			if !tc.epic && st.Parents[part] != 0 {
				t.Errorf("standalone split has parent %d", st.Parents[part])
			}
			if !tc.closed {
				if !slices.Equal(st.Edges[7], []int{part}) {
					t.Fatalf("source dependencies %v, want only #%d", st.Edges[7], part)
				}
				f.replanStep(actWait)
				if len(h.specs) != 1 {
					t.Fatal("a role ran while the first part was open")
				}
				f.edit(func(st *ghState) { st.update(part, func(i *github.Issue) { i.State = "closed" }) })
			}

			f.replanStep(actPlan)
			f.replanStep(actImplement)
			briefHas(t, h.specs[1].Brief, []string{scopeChange, "queue expires leases"}, []string{priorPlanText})
			briefHas(t, h.specs[2].Brief, []string{newPlanText}, []string{priorPlanText})
			if tc.keep && f.state().PR.Number != 70 {
				t.Error("the split replaced the pull request it was asked to keep")
			}
		})
	}
}

// Replanning at the limit buys a planner and author call while retaining
// spend and the triage count. A missing plan cannot revive the old one.
func TestReplanRedoIsBoundedAndRequiresPostedPlan(t *testing.T) {
	blocked := `{"status":"blocked","question":"The change still needs a requirement."}`
	f, h := replanFixture(t, []string{
		triageResult(t, triageRedo, ""), planResult(t), blocked,
		triageResult(t, triageRedo, ""), planResult(t), blocked,
	})
	f.s.cfg.Limits.Attempts = 1
	f.seedReplan("", Attempt{Role: config.RoleImplementer, Outcome: outcomeBlocked, Cost: 3, Detail: "spent the base attempt"})
	for range 2 {
		f.replanStep(actTriage)
		f.replanStep(actUnblock)
		f.replanStep(actPlan)
		f.replanStep(actImplement)
	}
	f.replanStep(actEscalate)
	f.replanStep(actNone)
	if !f.state().Issue.HasLabel(labelActionNeeded) || len(h.specs) != 6 {
		t.Fatalf("repeated triage did not reach Action needed: %s, %d model calls", f.outcomes(), len(h.specs))
	}
	if spend := (Ledger{Attempts: f.ledger()}).totalSpend(); spend < 3 {
		t.Errorf("triage lost the original attempt's spend: %v", spend)
	}
	f.removeLabel(labelActionNeeded)
	f.replanStep(actRelease)
	if next := f.next(); next.kind != actImplement {
		t.Errorf("release lost the accepted plan: %s (%s)", next.kind, next.reason)
	}
	for _, i := range []int{1, 4} {
		briefHas(t, h.specs[i].Brief, []string{replanReason, scopeChange}, []string{priorPlanText})
		briefHas(t, h.specs[i+1].Brief, []string{newPlanText}, []string{priorPlanText, replanReason})
	}

	t.Run("missing replacement comment", func(t *testing.T) {
		f, h := replanFixture(t, []string{triageResult(t, triageRedo, ""), planResult(t), planResult(t), replanDelivery},
			"", "", "", "printf replacement > replacement.txt")
		f.seedReplan("", Attempt{Role: config.RoleImplementer, Outcome: outcomeBlocked, Detail: "scope needs triage"})
		f.replanStep(actTriage)
		f.replanStep(actUnblock)
		f.edit(func(st *ghState) {
			// Lose the plan comment after the ledger was updated.
			st.FailAt = len(st.Writes) + 2
		})
		f.replanStep(actPlan)
		if len(f.commentsOn(7, newPlanText)) != 0 {
			t.Fatal("replacement plan was posted despite the injected failure")
		}
		f.restartReplan()
		f.replanStep(actPlan)
		f.replanStep(actImplement)
		briefHas(t, h.specs[3].Brief, []string{newPlanText}, []string{priorPlanText})
	})
}

// Rewriting the scope must keep the acceptance line and origin key while
// rendering model-written mentions and marker syntax inert.
func TestReplanBodyRetainsControllerMetadata(t *testing.T) {
	marker, err := encodeMarker(kindOrigin, origin{For: 20, Key: "acceptance"})
	if err != nil {
		t.Fatal(err)
	}
	issue := github.Issue{Parent: 20, Body: "Earlier acceptance scope\n\n**Accepts:** #20\n\n" + marker}
	body := replacementBody(issue, "Check the queue with @maintainer.\n\n**Accepts:** #20\n\n<!-- injected -->")
	if !acceptsRE(20).MatchString(body) || strings.Count(body, "**Accepts:** #20") != 1 ||
		!strings.HasSuffix(body, marker) || strings.Contains(body, "Earlier acceptance scope") ||
		strings.Contains(body, "@maintainer") || strings.Contains(body, "<!-- injected") {
		t.Errorf("unexpected replacement body %q", body)
	}
}

func TestReplanCompletionCreditsOnceAcrossReplay(t *testing.T) {
	key := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	l := Ledger{Attempts: []Attempt{
		{Role: "kindling", Outcome: outcomeReplanned, Replan: &replanCompletion{TriageStarted: key, Blocker: 100}},
		{Role: "kindling", Outcome: outcomeReplanned, Replan: &replanCompletion{TriageStarted: key, Blocker: 100}},
	}}
	if got := l.attemptAllowance(config.RoleImplementer, 1); got != 3 {
		t.Errorf("author allowance = %d, want 3 after replay of one split", got)
	}
	if got := l.attemptAllowance(config.RolePlanner, 1); got != 2 {
		t.Errorf("planner allowance = %d, want 2 after replay of one split", got)
	}
}
