package control

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

const (
	originalScope   = "Original scope sentinel"
	remainderScope  = "Replacement scope sentinel"
	oldPlanText     = "Superseded plan sentinel"
	revisedPlanText = "Replacement plan sentinel"
	oldReviewText   = "Predecessor review sentinel"
	replanGuidance  = "Revision guidance sentinel"
	replanReason    = "Replan reason sentinel"
)

type scriptedReplan struct {
	f        *fixture
	decision Triage
	blocked  bool
	calls    []replanCall
}

type replanCall struct {
	model, brief, base, resume string
}

func (*scriptedReplan) Name() string { return "two" }

func (*scriptedReplan) Capabilities() agent.Capabilities { return agent.Capabilities{Resume: true} }

func (h *scriptedReplan) Prepare(spec agent.Spec) (agent.Launch, error) {
	base := h.f.repo.run(h.f.repo.ws.issueDir(7)+"/src", "rev-parse", "HEAD")
	h.calls = append(h.calls, replanCall{spec.Profile.Model, spec.Brief, base, spec.Resume})
	var result any
	cmd := ""
	switch spec.Profile.Model {
	case "t":
		result = h.decision
	case "p":
		result = map[string]string{"status": "plan", "plan": revisedPlanText}
	case "c":
		if h.blocked {
			result = map[string]string{"status": "blocked", "question": "Which option remains?"}
		} else {
			result = map[string]string{"status": "done", "summary": "Deliver the rewritten issue", "commit_subject": "Deliver the rewritten issue"}
			cmd = "printf 'replacement\\n' > replacement.txt\n"
		}
	case "d":
		result = map[string]string{"verdict": "changes", "summary": "Current review finding"}
	default:
		return agent.Launch{}, fmt.Errorf("unexpected profile %s", spec.Profile)
	}
	data, err := json.Marshal(result)
	if err != nil {
		return agent.Launch{}, err
	}
	return agent.Launch{Argv: []string{"bash", "-ec", cmd + "printf '%s' \"$1\"", "attempt", string(data)}}, nil
}

func (*scriptedReplan) Decode(r io.Reader, emit func(agent.Event) error) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	for _, event := range []agent.Event{
		{Kind: agent.EventSession, Session: "attempt-session"},
		{Kind: agent.EventResult, Result: data},
		{Kind: agent.EventEnd},
	} {
		if err := emit(event); err != nil {
			return err
		}
	}
	return nil
}

func newReplanFixture(t *testing.T, decision Triage, withPR, rejected bool) (*fixture, *scriptedReplan, string) {
	t.Helper()
	f := newFixture(t)
	h := &scriptedReplan{f: f, decision: decision}
	f.s.cfg.Limits = withTriage
	f.s.cfg.Models = map[string]config.Model{}
	f.s.cfg.Roles = map[string]config.RoleSpec{}
	for role, model := range map[string]string{
		config.RoleTriager: "t", config.RolePlanner: "p", config.RoleImplementer: "c", config.RoleReviewer: "d",
	} {
		f.s.cfg.Models["two/"+model] = config.Model{Family: model}
		f.s.cfg.Roles[role] = config.RoleSpec{Profiles: []string{"two/" + model + "/low"}}
	}
	f.fakeDelivery(h)
	var head string
	if withPR {
		head = f.repo.commit(branchName(7), map[string]string{"old.txt": "old work\n"}, "old change")
	}
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	previousPlan, err := renderPlan(Plan{Started: started, Text: oldPlanText, Profile: "two/p/low"})
	if err != nil {
		t.Fatal(err)
	}
	f.edit(func(st *ghState) {
		st.Issue.ID, st.Issue.Title, st.Issue.Body = 700, "Original task", originalScope
		st.Issue.User.Login = "me"
		st.FollowBranch = true
		st.comment(7, "me", previousPlan)
		if withPR {
			pr := openPR(head, false)
			pr.Head.Ref = branchName(7)
			st.PR = pr
			verdict := outcomeApprove
			if rejected {
				verdict = outcomeChanges
			}
			review, err := renderReview(Review{Head: head, Verdict: verdict, Summary: oldReviewText, Profile: "two/d/low"})
			if err != nil {
				t.Fatal(err)
			}
			st.comment(70, "me", review)
		}
	})
	attempts := []Attempt{{Role: config.RolePlanner, Outcome: outcomePlanned, Started: started}}
	for range f.s.cfg.Limits.Attempts - 1 {
		attempts = append(attempts, Attempt{Role: config.RolePlanner, Outcome: outcomeFailed})
	}
	for range f.s.cfg.Limits.Attempts {
		attempts = append(attempts, Attempt{
			Role: config.RoleImplementer, Outcome: outcomeDone, Head: head, Session: "old-session", Profile: "two/c/low",
		})
	}
	if rejected {
		for range f.s.cfg.Limits.ReviewRounds {
			attempts = append(attempts, Attempt{Role: config.RoleReviewer, Outcome: outcomeChanges, Head: head})
		}
	} else if withPR {
		// Also exercise an approved green head when triage was triggered by a stop.
		attempts = append(attempts, Attempt{Role: config.RoleImplementer, Outcome: outcomeBlocked, Detail: "Unresolved scope"})
	}
	f.record(attempts...)
	return f, h, head
}

// runReplanJob drives one derived model step synchronously so the fixture can
// observe lost responses before another reconcile.
func (f *fixture) runReplanJob(want actionKind) error {
	f.t.Helper()
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		f.t.Fatal(err)
	}
	act := derive(o, f.s.cfg.Limits)
	if act.kind != want {
		f.t.Fatalf("next = %s (%s), want %s", act.kind, act.reason, want)
	}
	switch want {
	case actTriage:
		return f.s.triageJob(ctx, o, act)
	case actPlan:
		return f.s.planJob(ctx, o)
	case actImplement:
		return f.s.implementJob(ctx, o, act)
	case actReview:
		return f.s.reviewJob(ctx, o, "two/d/low")
	default:
		f.t.Fatalf("unexpected model step %s", want)
		return nil
	}
}

func (f *fixture) mustReplanJob(want actionKind) {
	f.t.Helper()
	if err := f.runReplanJob(want); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) restartReplan() {
	f.t.Helper()
	old := f.s
	f.s = New(old.cfg, old.gh, old.harnesses, old.log)
	f.s.ws, f.s.self, f.s.authors, f.s.defaultBranch = old.ws, old.self, old.authors, old.defaultBranch
	f.s.tracker = old.tracker
}

func (f *fixture) loseWrite(offset int) {
	f.edit(func(st *ghState) { st.FailAt, st.Lost = len(st.Writes)+offset, true })
}

func (f *fixture) writeCount(write string) int {
	count := 0
	for _, w := range f.state().Writes {
		if w == write {
			count++
		}
	}
	return count
}

func (f *fixture) verifyReplacement() {
	f.t.Helper()
	st := f.state()
	if st.Issue.Number != 7 || !strings.Contains(st.Issue.Body, remainderScope) || strings.Contains(st.Issue.Body, originalScope) {
		f.t.Fatalf("original issue after replan = %+v", st.Issue)
	}
	found := slices.ContainsFunc(st.Comments[7], func(c github.Comment) bool { return strings.Contains(c.Body, oldPlanText) })
	if !found {
		f.t.Fatal("superseded plan was removed")
	}
}

func requireBrief(t *testing.T, brief string, present, absent []string) {
	t.Helper()
	for _, phrase := range present {
		if !strings.Contains(brief, phrase) {
			t.Errorf("brief is missing %q:\n%s", phrase, brief)
		}
	}
	for _, phrase := range absent {
		if strings.Contains(brief, phrase) {
			t.Errorf("brief contains old context %q:\n%s", phrase, brief)
		}
	}
}

// Reject reusing the superseded plan, merging its approved head or reopening
// its exhausted review rounds. Also reject rerunning the author after a
// metadata write whose response was lost.
func TestChangePlanKeepsPRAndStartsFullReview(t *testing.T) {
	for _, tc := range []struct {
		name     string
		rejected bool
	}{{"approved old head", false}, {"exhausted review rounds", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f, h, head := newReplanFixture(t, Triage{
				Action: triageChangePlan, Reason: replanReason, RevisedBody: remainderScope,
				Guidance: replanGuidance, PRDisposition: dispositionKeep,
			}, true, tc.rejected)
			f.mustReplanJob(actTriage)
			requireBrief(t, h.calls[0].brief, []string{originalScope, oldPlanText, oldReviewText, "#70", head}, nil)
			f.must()
			f.restartReplan()
			f.verifyReplacement()
			f.mustReplanJob(actPlan)
			requireBrief(t, h.calls[1].brief, []string{remainderScope, oldPlanText, oldReviewText, replanGuidance}, []string{originalScope})

			// A conflicting old head would ordinarily rebase before review.
			f.edit(func(st *ghState) { st.PR.Mergeable, st.PR.MergeableState = new(false), "dirty" })
			f.loseWrite(3) // writer, author attempt, PR metadata
			if err := f.runReplanJob(actImplement); err == nil {
				t.Fatal("expected the PR metadata response to be lost")
			}
			call := h.calls[2]
			requireBrief(t, call.brief, []string{remainderScope, revisedPlanText, "retained pull request #70"}, []string{oldPlanText, oldReviewText, replanGuidance, originalScope})
			if call.base != head || call.resume != "" {
				t.Fatalf("author base = %s and resume = %q, want %s and a fresh session", call.base, call.resume, head)
			}
			f.restartReplan()
			if act := f.next(); act.kind != actOpenPR {
				t.Fatalf("before metadata reconciliation, next = %s (%s)", act.kind, act.reason)
			}
			f.must()
			if st := f.state(); st.PR.Number != 70 || st.PR.Head.SHA == head || !strings.Contains(st.PR.Body, "Deliver the rewritten issue") {
				t.Fatalf("retained pull request = %+v", st.PR)
			}
			if got := f.writeCount("PATCH pulls/70"); got != 1 {
				t.Fatalf("metadata PATCHes = %d, want 1", got)
			}
			f.edit(func(st *ghState) { st.PR.Mergeable, st.PR.MergeableState = new(true), "clean" })
			f.mustReplanJob(actReview)
			requireBrief(t, h.calls[3].brief, []string{revisedPlanText, "first review under the current plan"}, []string{oldReviewText, oldPlanText})
			if act := f.next(); act.kind != actImplement || act.fix == nil {
				t.Fatalf("first rejection in new cycle = %s (%s), want fix attempt", act.kind, act.reason)
			}
		})
	}
}

func TestRedoPlanRecoversClosedPRAndStartsAtDefaultBranch(t *testing.T) {
	f, h, old := newReplanFixture(t, Triage{
		Action: triageRedoPlan, Reason: replanReason, RevisedBody: remainderScope, PRDisposition: dispositionClose,
	}, true, true)
	f.mustReplanJob(actTriage)
	f.loseWrite(3) // issue body, closure reason, close PATCH
	if err := f.reconcile(); err == nil {
		t.Fatal("expected the close response to be lost")
	}
	if f.state().PR.State != "closed" || f.repo.run(f.repo.origin, "rev-parse", branchName(7)) != old {
		t.Fatal("fixture did not stop between closure and branch deletion")
	}
	f.restartReplan()
	f.must()
	if f.repo.run(f.repo.origin, "branch", "--list", branchName(7)) != "" {
		t.Fatal("the old branch survived closure")
	}
	if f.writeCount("PATCH pulls/70") != 1 || f.writeCount("POST issues/70/comments") != 1 {
		t.Fatalf("closure writes = %v", f.state().Writes)
	}
	if !slices.ContainsFunc(f.state().Comments[70], func(c github.Comment) bool { return strings.Contains(c.Body, replanReason) }) {
		t.Fatal("closed PR lacks the triager's reason")
	}
	f.verifyReplacement()
	base := f.repo.commit("main", map[string]string{"main.txt": "base moved"}, "advance default branch")
	f.mustReplanJob(actPlan)
	f.mustReplanJob(actImplement)
	for _, call := range h.calls[1:] {
		requireBrief(t, call.brief, []string{remainderScope}, []string{oldPlanText, oldReviewText, originalScope})
		if call.base != base {
			t.Errorf("%s base = %s, want default branch %s", call.model, call.base, base)
		}
	}
	requireBrief(t, h.calls[1].brief, []string{replanReason}, nil)
	requireBrief(t, h.calls[2].brief, []string{revisedPlanText}, nil)
	if p := f.state().PR; p.Number == 70 || p.State != "open" {
		t.Fatalf("replacement PR = %+v", p)
	}
}

// Reject duplicate filing and missing dependencies across lost responses.
// Resync must queue the original even when it appears blocked and has no PR.
func TestSplitRecoversFilingAndLinkAfterRestart(t *testing.T) {
	f, h, _ := newReplanFixture(t, Triage{
		Action: triageSplit, Reason: replanReason, Title: "Land the first part", Body: "First part Done when",
		RevisedBody: remainderScope, PRDisposition: dispositionClose,
	}, true, true)
	f.mustReplanJob(actTriage)
	f.loseWrite(1)
	if err := f.reconcile(); err == nil || len(f.state().Filed) != 1 {
		t.Fatalf("creation recovery setup: filed = %v, err = %v", f.state().Filed, err)
	}
	f.restartReplan()
	f.loseWrite(4) // rewrite, close comment, close PATCH, dependency
	if err := f.reconcile(); err == nil || len(f.state().Blockers) != 1 || f.state().PR.State != "closed" {
		t.Fatalf("link recovery setup: state = %+v, err = %v", f.state(), err)
	}
	f.restartReplan()
	f.s.resync(context.Background())
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	for {
		n, ok := f.s.queue.get(ctx)
		if !ok {
			t.Fatal("resync did not queue the blocked original")
		}
		if n == 7 {
			break
		}
	}
	f.must()
	f.must()
	if act := f.next(); act.kind != actWait {
		t.Fatalf("open blocker did not gate replanning: %s (%s)", act.kind, act.reason)
	}
	f.verifySplit()
	f.edit(func(st *ghState) { st.Filed[0].State = "closed" })
	f.mustReplanJob(actPlan)
	f.mustReplanJob(actImplement)
	for _, call := range h.calls[1:] {
		requireBrief(t, call.brief, []string{remainderScope, "#8"}, []string{originalScope, oldPlanText, oldReviewText})
	}
	requireBrief(t, h.calls[2].brief, []string{revisedPlanText}, nil)
}

// A closed first issue still owns the split's origin. A kept PR must wait
// for an open first issue even if its old head could otherwise advance.
func TestSplitWithRetainedPR(t *testing.T) {
	for _, closeBeforeReplay := range []bool{false, true} {
		t.Run(fmt.Sprint(closeBeforeReplay), func(t *testing.T) {
			f, h, old := newReplanFixture(t, Triage{
				Action: triageSplit, Reason: replanReason, Title: "Land the first part", Body: "First part Done when",
				RevisedBody: remainderScope, PRDisposition: dispositionKeep,
			}, true, false)
			f.mustReplanJob(actTriage)
			f.loseWrite(1)
			if err := f.reconcile(); err == nil || len(f.state().Filed) != 1 {
				t.Fatalf("expected a lost creation response: %v", err)
			}
			if closeBeforeReplay {
				f.edit(func(st *ghState) { st.Filed[0].State = "closed" })
			}
			f.restartReplan()
			f.must()
			f.verifySplit()
			if !closeBeforeReplay {
				f.must()
				if act := f.next(); act.kind != actWait || len(h.calls) != 1 || f.state().PR.Head.SHA != old {
					t.Fatalf("kept PR did not wait for its blocker: %s (%s)", act.kind, act.reason)
				}
				f.edit(func(st *ghState) { st.Filed[0].State = "closed" })
			}
			f.mustReplanJob(actPlan)
			requireBrief(t, h.calls[1].brief, []string{remainderScope}, []string{oldPlanText})
		})
	}
}

func (f *fixture) verifySplit() {
	f.t.Helper()
	f.verifyReplacement()
	st := f.state()
	if len(st.Filed) != 1 || st.Filed[0].Title != "Land the first part" ||
		!slices.Equal(st.Blockers, []int64{st.Filed[0].ID}) || !strings.Contains(st.Issue.Body, "#8") {
		f.t.Fatalf("split did not file and link a single blocker: %+v", st)
	}
	if f.writeCount("POST issues") != 1 || f.writeCount("POST issues/7/dependencies/blocked_by") != 1 {
		f.t.Fatalf("split repeated its writes: %v", st.Writes)
	}
	if got := strings.Count(f.outcomes(), outcomeDeferred); got != 1 {
		f.t.Fatalf("deferrals = %d, want 1", got)
	}
}

// A plan whose publication succeeded survives a lost response. The old
// attempt exhaustion must not block the new planner or author, and repeated
// replanning must still reach the triage limit.
func TestReplanPublicationRecoveryAndTriageLimit(t *testing.T) {
	f, h, _ := newReplanFixture(t, Triage{
		Action: triageRedoPlan, Reason: replanReason, RevisedBody: remainderScope,
	}, false, false)
	h.blocked = true
	for i := range f.s.cfg.Limits.Triages {
		f.mustReplanJob(actTriage)
		f.must()
		if i == 0 {
			f.loseWrite(1)
			if err := f.runReplanJob(actPlan); err == nil {
				t.Fatal("expected the plan publication response to be lost")
			}
			f.restartReplan()
			f.must()
			if len(h.calls) != 2 || strings.Count(f.outcomes(), outcomePlanned) != 2 {
				t.Fatalf("publication replay reran or lost the planner: %v", f.outcomes())
			}
		} else {
			f.mustReplanJob(actPlan)
		}
		f.mustReplanJob(actImplement)
		requireBrief(t, h.calls[len(h.calls)-1].brief, []string{revisedPlanText}, []string{oldPlanText})
	}
	if act := f.next(); act.kind != actEscalate {
		t.Fatalf("triage cap reached, next = %s (%s)", act.kind, act.reason)
	}
	f.must()
	if !f.state().Issue.HasLabel(labelActionNeeded) || len(h.calls) != 3*f.s.cfg.Limits.Triages {
		t.Fatalf("triage cap did not result in Action needed: %s", f.outcomes())
	}
}

// A changed target must reach Action needed before any replan effects.
func TestSplitRefusesBodyEditedAfterTriage(t *testing.T) {
	f, _, _ := newReplanFixture(t, Triage{
		Action: triageSplit, Reason: replanReason, Title: "Land the first part", Body: "First part Done when",
		RevisedBody: remainderScope,
	}, false, false)
	f.mustReplanJob(actTriage)
	f.edit(func(st *ghState) { st.Issue.Body = "Maintainer edit" })
	f.must()
	st := f.state()
	if st.Issue.Body != "Maintainer edit" || len(st.Filed) != 0 || !st.Issue.HasLabel(labelActionNeeded) {
		t.Fatalf("stale decision changed the original work: %+v", st)
	}
	if !strings.Contains(strings.Join(f.statements(), "\n"), "body changed after triage") {
		t.Fatal("the escalation omitted the target mismatch")
	}
}

// If the retained PR closes after delivery pushes, reconciliation must
// refuse the metadata update without opening a different PR.
func TestRetainedPRDisappearsBeforeMetadataUpdate(t *testing.T) {
	f, _, _ := newReplanFixture(t, Triage{
		Action: triageRedoPlan, Reason: replanReason, RevisedBody: remainderScope, PRDisposition: dispositionKeep,
	}, true, true)
	f.mustReplanJob(actTriage)
	f.must()
	f.mustReplanJob(actPlan)
	f.edit(func(st *ghState) { st.FailAt = len(st.Writes) + 3 })
	if err := f.runReplanJob(actImplement); err == nil {
		t.Fatal("expected the metadata update to fail")
	}
	f.edit(func(st *ghState) { st.PR.State = "closed" })
	f.restartReplan()
	f.must()
	if !f.state().Issue.HasLabel(labelActionNeeded) || f.writeCount("POST pulls") != 0 {
		t.Fatalf("missing retained PR was replaced or ignored: %v", f.state().Writes)
	}
}

func TestReplanBranchDeletionLease(t *testing.T) {
	f, _, old := newReplanFixture(t, Triage{
		Action: triageRedoPlan, Reason: replanReason, RevisedBody: remainderScope, PRDisposition: dispositionClose,
	}, true, true)
	f.mustReplanJob(actTriage)
	var moved string
	client, err := github.New("o/r", fakeGitHub{
		file: f.file, origin: f.repo.origin,
		afterObserve: func(st *ghState) {
			if st.PR.State == "closed" && moved == "" {
				// Move the branch after the deletion observation has read old.
				moved = f.repo.commit(branchName(7), map[string]string{"external.txt": "owner update"}, "update from outside kindling")
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.s.gh = client
	if err := f.reconcile(); err == nil || moved == "" || moved == old {
		t.Fatalf("deletion did not encounter a changed lease: moved %q, err %v", moved, err)
	}
	f.restartReplan()
	f.must()
	if head := f.repo.run(f.repo.origin, "rev-parse", branchName(7)); head != moved {
		t.Errorf("replacement ref = %s, want %s", head, moved)
	}
	if !f.state().Issue.HasLabel(labelActionNeeded) {
		t.Fatal("moved branch did not cause Action needed")
	}
}
