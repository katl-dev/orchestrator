package control

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
)

// Reject resuming the stale rejection after a diagnosed fix lands, relaxing
// the head's pending CI gate, rewriting the head before its recovery review,
// spending the recovery on an attempt without a verdict, or granting another
// recovery review after a reviewer has returned a verdict.
func TestDiagnosedReviewRejectionResumesWithEarlierApproval(t *testing.T) {
	raw := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("a.go", 9, issue.GroundRule, 1))
	invalid := strings.Replace(raw, `"trigger":"ordinary"`, `"trigger":null`, 1)
	h := &scriptedReviewer{results: []string{invalid, invalid, raw, jobstest.ConfirmReview(raw)}}
	f, _ := reviewFixture(t, h, false, "")
	// The PR already includes the prerequisite. The running build still
	// lacks it, so recovery must wait for that build as before.
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.setBuildCommit(f.repo.Run(f.repo.Origin, "rev-parse", "main"))
	merged := f.repo.Commit("main", map[string]string{"kindling/fix.go": "package main\n"}, "correct the cap")
	f.repo.Run(f.repo.Origin, "checkout", issue.BranchName(7))
	f.repo.Run(f.repo.Origin, "rebase", "main")
	head := f.repo.Run(f.repo.Origin, "rev-parse", "HEAD")
	f.repo.Run(f.repo.Origin, "checkout", "main")
	f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
	f.edit(func(st *githubtest.State) {
		st.PR.Head.SHA = head
		fix := githubtest.OpenPR(merged, false)
		fix.Head.Ref, fix.State = issue.BranchName(41), "closed"
		fix.Merged, fix.MergeCommitSHA = true, merged
		st.OtherPRs = []github.PR{*fix}
	})
	prior := jobstest.FollowUpAt("a.go", 9, filingtest.TableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	approval := issue.Review{
		Head:     head,
		Verdict:  ledger.OutcomeApprove,
		Profile:  "two/c/low",
		Summary:  "Carried approval with a capped follow-up.",
		Findings: []issue.Finding{prior},
		Carried:  &issue.CarriedReview{From: "earlier", Origin: "earlier"},
	}
	block := jobstest.BlockingAt("a.go", 9, issue.GroundRule, 1)
	block.Disposition = reviewpolicy.Block
	rejection := issue.Review{
		Head:     head,
		Verdict:  ledger.OutcomeChanges,
		Profile:  "two/c/low",
		Summary:  "Erroneous promotion.",
		Findings: []issue.Finding{block},
	}
	f.seedReview(approval)
	f.seedReview(rejection)
	history := f.postedReviews()

	rejected := ledger.Attempt{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeChanges}
	var exhausted []ledger.Attempt
	for range decidetest.Limits.ReviewRounds {
		exhausted = append(exhausted, decidetest.Impl(ledger.OutcomeDone, head, 1), rejected)
	}
	if count, _ := (ledger.Ledger{Attempts: exhausted}).Rejections(time.Time{}, config.RoleImplementer); count != decidetest.Limits.ReviewRounds {
		t.Fatalf("fixture has %d rejections, want exhausted review rounds", count)
	}
	diagnosis := ledger.Attempt{
		Role:    config.RoleDiagnoser,
		Outcome: ledger.OutcomeDone,
		Triage:  &ledger.Triage{Action: ledger.TriageExisting, Reason: "The cap rule promotes a follow-up.", BlockedBy: []int{41}},
	}
	grant := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{41}}
	deferred := append(slices.Clone(exhausted), diagnosis, grant)
	f.record(deferred...)

	if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Waiting for build" {
		t.Fatalf("before rebuild = %s (%s), want to wait for the corrected build", next.Kind, next.Reason)
	}
	f.s.setBuildCommit(merged)

	f.record(append(slices.Clone(exhausted), grant)...)
	if next := f.next(); next.Kind != decide.ActImplement {
		t.Errorf("ordinary deferral = %s (%s), want to fix the rejection", next.Kind, next.Reason)
	}
	f.record(append(slices.Clone(deferred), rejected)...)
	if next := f.next(); next.Kind != decide.ActImplement {
		t.Errorf("after spending a fresh review = %s (%s), want to fix the rejection", next.Kind, next.Reason)
	}
	failed := ledger.Attempt{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeFailed}
	for _, tc := range []struct {
		name     string
		attempts []ledger.Attempt
	}{
		{"timeout", []ledger.Attempt{{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeTimeout}}},
		{"abandoned", []ledger.Attempt{{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeAbandoned}}},
		{"low-risk handoff", []ledger.Attempt{{Role: config.RoleRiskyReviewer, Head: head, Outcome: ledger.OutcomeLowRisk}}},
		{
			"checker failure",
			[]ledger.Attempt{
				{Role: config.RoleReviewer, Head: head, Outcome: ledger.OutcomeFailed, Detail: ledger.CheckerFailedDetail},
				{Role: config.RoleChecker, Head: head, Outcome: ledger.OutcomeFailed},
			},
		},
	} {
		f.record(append(slices.Clone(deferred), tc.attempts...)...)
		if next := f.next(); next.Kind != decide.ActReview {
			t.Errorf("after %s = %s (%s), want to retry the recovery review", tc.name, next.Kind, next.Reason)
		}
	}
	f.record(append(slices.Clone(deferred), failed, failed)...)
	if next := f.next(); next.Kind != decide.ActEscalate || next.Statement.Cause != ledger.CauseHarness {
		t.Errorf("after repeated harness failures = %s (%s), want the harness failure limit", next.Kind, next.Reason)
	}
	f.record(deferred...)
	o, err := f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	if next := derive(o, decidetest.Limits); next.Kind != decide.ActReview {
		t.Fatalf("after rebuild = %s (%s), want a recovery review", next.Kind, next.Reason)
	}
	if o.Review == nil || o.Review.Summary != approval.Summary || !reflect.DeepEqual(o.Reviews, history) {
		t.Fatalf("review = %+v, history = %+v, want the approval in force with history intact", o.Review, o.Reviews)
	}
	for _, tc := range []struct {
		name     string
		conflict bool
		ci       issue.CIState
		behind   bool
	}{
		{"conflicting head", true, issue.CISuccess, true},
		{"failed CI behind main", false, issue.CIFailure, true},
		{"failed CI up to date", false, issue.CIFailure, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recovery := o
			recovery.Conflict, recovery.CI, recovery.Behind = tc.conflict, tc.ci, tc.behind
			if tc.ci == issue.CIFailure {
				recovery.CIFailed = []github.Job{{Name: "Checks", Conclusion: "failure"}}
			}
			if next := derive(recovery, decidetest.Limits); next.Kind != decide.ActReview {
				t.Errorf("derive = %s (%s), want a recovery review", next.Kind, next.Reason)
			}
			if recovery.Review == nil || recovery.Review.Summary != approval.Summary {
				t.Errorf("review = %+v, want the earlier approval", recovery.Review)
			}
		})
	}
	o.CI = issue.CIPending
	if next := derive(o, decidetest.Limits); next.Kind != decide.ActWait {
		t.Errorf("with CI pending = %s (%s), want to wait", next.Kind, next.Reason)
	}

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if last := f.document().Ledger.Last(); last == nil || last.Outcome != ledger.OutcomeFailed {
		t.Fatalf("first recovery attempt = %+v, want a failed reviewer without a verdict", last)
	}
	if reviews := f.postedReviews(); !reflect.DeepEqual(reviews, history) {
		t.Fatalf("failed recovery changed review history: %+v", reviews)
	}
	if next := f.next(); next.Kind != decide.ActReview {
		t.Fatalf("after a failed recovery attempt = %s (%s), want to retry the recovery review", next.Kind, next.Reason)
	}
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 4 {
		t.Fatalf("got %d launches, want failed review and repair, then review and checker", len(h.specs))
	}
	for _, i := range []int{0, 2} {
		briefHas(t, h.specs[i].Brief, []string{approval.Summary, "[1] follow-up"}, []string{"[1] block"})
	}
	reviews := f.postedReviews()
	if len(reviews) != 3 || !reflect.DeepEqual(reviews[:2], history) || reviews[2].Head != head ||
		reviews[2].Verdict != ledger.OutcomeApprove || len(reviews[2].Findings) != 1 ||
		!reviews[2].Findings[0].Capped || reviews[2].Findings[0].Draft == nil {
		t.Fatalf("after recovery = %+v, want the history and corrected approval", reviews)
	}
	if f.state().Issue.HasLabel(issue.LabelActionNeeded) || len(f.statements()) != 0 {
		t.Error("recovery required a maintainer release")
	}
	o, err = f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	o.Conflict = true
	if next := derive(o, decidetest.Limits); next.Kind != decide.ActRebase {
		t.Errorf("conflict after recovery approval = %s (%s), want a rebase", next.Kind, next.Reason)
	}
}

// Reject rechecking instead of reviewing during recovery, or restoring the
// erroneous rejection after a recheck attempt, including an interrupted carry.
func TestDiagnosedReviewRecoveryOnRebasedHead(t *testing.T) {
	raw := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("a.go", 9, issue.GroundRule, 1))
	h := &scriptedReviewer{results: []string{raw, jobstest.ConfirmReview(raw)}}
	f, earlier := reviewFixture(t, h, false, "")
	lines := f.repo.Run(f.repo.Origin, "show", earlier+":a.go") + "\n"
	head := f.repo.Commit(issue.BranchName(7), map[string]string{"a.go": strings.Replace(lines, "\nline 5\n", "\nline five\n", 1)}, "resolved rebase")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })
	prior := jobstest.FollowUpAt("a.go", 9, filingtest.TableDraft())
	prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
	approval := issue.Review{
		Head:     earlier,
		Verdict:  ledger.OutcomeApprove,
		Profile:  "two/c/low",
		Summary:  "Earlier capped follow-up.",
		Findings: []issue.Finding{prior},
	}
	block := jobstest.BlockingAt("a.go", 9, issue.GroundRule, 1)
	block.Disposition = reviewpolicy.Block
	f.seedReview(approval)
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/c/low", Findings: []issue.Finding{block}})
	history := f.postedReviews()

	deferred := []ledger.Attempt{
		decidetest.Impl(ledger.OutcomeDone, earlier, 1),
		{Role: config.RoleResolver, Outcome: ledger.OutcomeDone, From: earlier, Head: head},
		{Role: config.RoleRechecker, Outcome: ledger.OutcomeStale, Head: head},
		{Role: config.RoleReviewer, Outcome: ledger.OutcomeChanges, Head: head},
		{Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone, Triage: &ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{41}}},
		{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{41}},
	}
	f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
	for _, outcome := range []string{ledger.OutcomeHolds, ledger.OutcomeStale, ledger.OutcomeFailed, ledger.OutcomeTimeout, ledger.OutcomeAbandoned} {
		f.record(append(slices.Clone(deferred), ledger.Attempt{Role: config.RoleRechecker, Head: head, Outcome: outcome})...)
		o, err := f.s.reader.Read(context.Background(), 7)
		if err != nil {
			t.Fatal(err)
		}
		if next := derive(o, decidetest.Limits); next.Kind != decide.ActReview {
			t.Errorf("after recheck %s = %s (%s), want a full recovery review", outcome, next.Kind, next.Reason)
		}
		if !o.Rereview || o.Review == nil || o.Review.Head != earlier || o.Review.Verdict != ledger.OutcomeApprove || o.Review.Summary != approval.Summary {
			t.Errorf("after recheck %s: review = %+v, rereview = %t, want recovery with the earlier approval", outcome, o.Review, o.Rereview)
		}
	}
	f.record(append(slices.Clone(deferred), ledger.Attempt{Role: config.RoleRechecker, Head: earlier, Outcome: ledger.OutcomeHolds})...)
	if next := f.next(); next.Kind != decide.ActReview {
		t.Fatalf("after recheck on the ancestor head = %s (%s), want a full recovery review", next.Kind, next.Reason)
	}
	for _, attempt := range []ledger.Attempt{
		{Role: config.RoleRechecker, Head: "unrelated", Outcome: ledger.OutcomeHolds},
		{Role: config.RoleRechecker, Head: head, PlanStarted: time.Unix(1, 0), Outcome: ledger.OutcomeHolds},
	} {
		f.record(append(slices.Clone(deferred), attempt)...)
		if next := f.next(); next.Kind != decide.ActImplement {
			t.Errorf("after recheck on head %s with plan %v = %s (%s), want to fix the rejection", attempt.Head, attempt.PlanStarted, next.Kind, next.Reason)
		}
	}
	f.record(deferred...)
	if next := f.next(); next.Kind != decide.ActReview {
		t.Fatalf("after deferral = %s (%s), want a full recovery review", next.Kind, next.Reason)
	}
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	briefHas(t, h.specs[0].Brief, []string{approval.Summary, "[1] follow-up"}, []string{"[1] block"})
	reviews := f.postedReviews()
	if len(reviews) != 3 || !reflect.DeepEqual(reviews[:2], history) || reviews[2].Head != head ||
		reviews[2].Verdict != ledger.OutcomeApprove || len(reviews[2].Findings) != 1 ||
		!reviews[2].Findings[0].Capped || reviews[2].Findings[0].Draft == nil {
		t.Fatalf("after recovery = %+v, want the history and corrected approval", reviews)
	}
}

// A block on a line main added, verified with origin main, is capped when the
// unchanged head is reviewed after a diagnosed deferral, so the approval stands.
func TestDiagnosedReviewRecoveryCapsMainFinding(t *testing.T) {
	block := jobstest.BlockingAt("b.txt", 1, issue.GroundDoneWhen, 0)
	block.Disposition = reviewpolicy.Block
	raw := jobstest.ReviewResultJSON(ledger.OutcomeChanges, block)
	checks := jobstest.ReviewChecks(raw)
	checks[0].Origin = reviewpolicy.Main
	h := &scriptedReviewer{results: []string{raw, jobstest.CheckResultJSON(checks...)}}
	f, earlier := reviewFixture(t, h, false, "")
	r, branch := f.repo, issue.BranchName(7)
	r.Fetch()
	r.Commit("main", map[string]string{"b.txt": "new line on main\nb\n"}, "move main")
	r.Run(r.Origin, "checkout", "-q", branch)
	r.Run(r.Origin, "rebase", "-q", "main")
	head := r.Run(r.Origin, "rev-parse", "HEAD")
	r.Run(r.Origin, "checkout", "-q", "main")
	f.edit(func(st *githubtest.State) { st.PR.Head.SHA = head })

	approval := issue.Review{Head: earlier, Verdict: ledger.OutcomeApprove, Profile: "two/c/low", Summary: "Approved before main moved."}
	f.seedReview(approval)
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/c/low", Summary: "Rejected after main moved.", Findings: []issue.Finding{block}})
	f.record(
		decidetest.Impl(ledger.OutcomeDone, earlier, 1),
		ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeRebased, From: earlier, Head: head},
		ledger.Attempt{Role: config.RoleRechecker, Outcome: ledger.OutcomeStale, Head: head},
		ledger.Attempt{Role: config.RoleReviewer, Outcome: ledger.OutcomeChanges, Head: head},
		ledger.Attempt{Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone, Triage: &ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{41}}},
		ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{41}},
	)
	f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
	if next := f.next(); next.Kind != decide.ActReview {
		t.Fatalf("after the blocker closes = %s (%s), want a recovery review", next.Kind, next.Reason)
	}

	before, history := f.ledger(), f.postedReviews()
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 2 {
		t.Fatalf("got %d launches, want the reviewer and checker", len(h.specs))
	}
	briefHas(t, h.specs[0].Brief, []string{approval.Summary}, []string{"Rejected after main moved."})
	reviews := f.postedReviews()
	if len(reviews) != 3 || !reflect.DeepEqual(reviews[:2], history) || reviews[2].Head != head ||
		reviews[2].Verdict != ledger.OutcomeApprove || len(reviews[2].Findings) != 1 {
		t.Fatalf("after recovery = %+v, want the history and approval of the unchanged head", reviews)
	}
	if fd := reviews[2].Findings[0]; fd.Disposition != reviewpolicy.FollowUp || !fd.Capped || !fd.CappedOutsideChange || fd.Draft == nil {
		t.Errorf("recovery finding = %+v, want a capped follow-up with a draft", fd)
	}
	attempts := f.ledger()
	if len(attempts) != len(before)+2 || !reflect.DeepEqual(attempts[:len(before)], before) ||
		attempts[len(before)].Role != config.RoleReviewer || attempts[len(before)+1].Role != config.RoleChecker {
		t.Errorf("ledger after recovery = %+v, want only the reviewer and checker added", attempts)
	}
	if st := f.state(); st.Issue.HasLabel(issue.LabelActionNeeded) || st.PR.HasLabel(issue.LabelActionNeeded) || len(f.statements()) != 0 {
		t.Error("recovery required a maintainer release")
	}
}

// Reject blocking an unchanged failure because its code moved, and reject
// capping every carry to a new path without evidence and a comparison.
func TestDiagnosedReviewRecoveryCapsMovedFinding(t *testing.T) {
	const oldPath, newPath = "delivery/delivery.go", "delivery/push/push.go"
	const title = "Restore updates to existing pull requests"
	const doneWhen = "The existing pull request is updated with the current head."
	const oldFile = `package delivery

func (d *delivery) push() error {
	if d.skipUpdate() {
		return nil
	}
	return d.ensurePR()
}
`
	const newFile = `package push

func (p *publisher) deliver(existing bool) error {
	if existing && p.skipUpdate() {
		return nil
	}
	return p.ensurePR(p.head)
}
`
	for _, tc := range []struct {
		name, comparison      string
		keepOld, earlierBlock bool
	}{
		{name: "same failure with narrower impact", comparison: "same"},
		{name: "new trigger", comparison: "worse"},
		{name: "unclear comparison", comparison: "unclear"},
		{name: "earlier block", earlierBlock: true},
		{name: "old line survives", keepOld: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := jobstest.BlockingAt(newPath, 7, issue.GroundDoneWhen, 1)
			block.Disposition = reviewpolicy.Block
			block.Body = "The pull request's skip setting leaves an existing PR without its update."
			raw := jobstest.ReviewResultJSON(ledger.OutcomeChanges, block)
			raw = strings.Replace(raw, "Address the finding", title, 1)
			raw = strings.Replace(raw, "The cited case works.", doneWhen, 1)
			checks := jobstest.CheckResultJSON(jobstest.ReviewChecks(raw)...)
			if tc.comparison != "" {
				checks = strings.TrimSuffix(checks, "}") + `,"moved_failures":[{"finding":"1","comparison":"` + tc.comparison + `"}]}`
			}
			h := &scriptedReviewer{results: []string{raw, checks}}
			f, _ := reviewFixture(t, h, false, "")
			r, branch := f.repo, issue.BranchName(7)
			base := r.Commit("main", map[string]string{oldPath: oldFile, "settings.txt": "skip_update=false\n"}, "add delivery")
			r.Run(r.Origin, "checkout", "-q", branch)
			r.Run(r.Origin, "rebase", "-q", "main")
			r.Run(r.Origin, "checkout", "-q", "main")
			earlier := r.Commit(branch, map[string]string{"settings.txt": "skip_update=true\n"}, "turn on skipping updates")
			r.Fetch() // keep the reviewed head in the mirror across the rebase
			ported := newFile
			if tc.comparison == "worse" {
				ported = strings.Replace(ported, "existing && p.skipUpdate()", "existing && p.skipUpdate() || p.head == \"\"", 1)
			}
			if !tc.keepOld {
				r.Run(r.Origin, "rm", "--", oldPath)
			}
			r.Commit("main", map[string]string{newPath: ported}, "split delivery package")
			installed := r.Commit("main", map[string]string{"kindling/fix.go": "package main\n"}, "correct the later-round cap")
			r.Run(r.Origin, "checkout", "-q", branch)
			r.Run(r.Origin, "rebase", "-q", "main")
			head := r.Run(r.Origin, "rev-parse", "HEAD")
			r.Run(r.Origin, "checkout", "-q", "main")
			f.edit(func(st *githubtest.State) {
				st.PR.Head.SHA = head
				fix := githubtest.OpenPR(installed, false)
				fix.Head.Ref, fix.State = issue.BranchName(41), "closed"
				fix.Merged, fix.MergeCommitSHA = true, installed
				st.OtherPRs = []github.PR{*fix}
			})
			f.add(github.Issue{Number: 41, State: "closed", StateReason: "completed"})
			f.s.config().Self.Sources = []string{"kindling/"}
			f.s.setBuildCommit(base)

			prior := jobstest.FollowUpAt(oldPath, 7, issue.Draft{
				Key:   "review-finding-1",
				Title: title,
				Body:  issue.DoneWhenHeading + "\n- " + doneWhen + " (Sites: " + oldPath + ":7)",
				Kind:  issue.DraftTask,
			})
			prior.Disposition, prior.Capped = reviewpolicy.FollowUp, true
			prior.Body = block.Body
			prior.Verified = &issue.VerifiedFinding{
				Question:    reviewpolicy.DoneWhen,
				Origin:      reviewpolicy.Change,
				Trigger:     reviewpolicy.Ordinary,
				Consequence: reviewpolicy.WrongResult,
				Title:       title,
				DoneWhen:    doneWhen,
			}
			earlierVerdict := ledger.OutcomeApprove
			if tc.earlierBlock {
				prior = jobstest.BlockingAt(oldPath, 7, issue.GroundDoneWhen, 0)
				prior.Disposition, earlierVerdict = reviewpolicy.Block, ledger.OutcomeChanges
			}
			f.seedReview(issue.Review{Head: earlier, Verdict: earlierVerdict, Profile: "two/c/low", Summary: "Before the package split.", Findings: []issue.Finding{prior}})
			f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/c/low", Summary: "Rejected after the package split.", Findings: []issue.Finding{block}})
			f.record(
				decidetest.Impl(ledger.OutcomeDone, earlier, 1),
				ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeRebased, From: earlier, Head: head},
				ledger.Attempt{Role: config.RoleRechecker, Outcome: ledger.OutcomeStale, Head: head},
				ledger.Attempt{Role: config.RoleReviewer, Outcome: ledger.OutcomeChanges, Head: head},
				ledger.Attempt{Role: config.RoleDiagnoser, Outcome: ledger.OutcomeDone, Triage: &ledger.Triage{Action: ledger.TriageExisting, BlockedBy: []int{41}}},
				ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeDeferred, Blockers: []int{41}},
			)
			if next := f.next(); next.Kind != decide.ActWait || next.WaitStage != "Waiting for build" {
				t.Fatalf("before installation = %s (%s), want to wait for the corrected build", next.Kind, next.Reason)
			}
			f.s.setBuildCommit(installed)
			if next := f.next(); next.Kind != decide.ActReview {
				t.Fatalf("after installation = %s (%s), want the recovery review", next.Kind, next.Reason)
			}
			before, history := f.ledger(), f.postedReviews()
			if err := f.runReview(); err != nil {
				t.Fatal(err)
			}
			if len(h.specs) != 2 {
				t.Fatalf("got %d launches, want the reviewer and checker", len(h.specs))
			}
			briefHas(t, h.specs[0].Brief, []string{"Before the package split."}, []string{"Rejected after the package split."})
			if tc.comparison != "" {
				briefHas(t, h.specs[1].Brief, []string{"`moved_failures`", oldPath + ":7", newPath + ":7", "/launch/moved-1.txt"}, nil)
			} else {
				briefHas(t, h.specs[1].Brief, nil, []string{"`moved_failures`", "/launch/moved-1.txt"})
			}
			if asked := strings.Contains(string(h.specs[1].ResultSchema), `"moved_failures"`); asked != (tc.comparison != "") {
				t.Errorf("checker schema asks for a move comparison = %t, want %t", asked, tc.comparison != "")
			}
			reviews := f.postedReviews()
			if len(reviews) != 3 || !reflect.DeepEqual(reviews[:2], history) || reviews[2].Head != head || len(reviews[2].Findings) != 1 {
				t.Fatalf("after recovery = %+v, want the history and a new verdict on the unchanged head", reviews)
			}
			got, fd := reviews[2], reviews[2].Findings[0]
			if tc.comparison != "same" {
				if got.Verdict != ledger.OutcomeChanges || fd.Disposition != reviewpolicy.Block || fd.Capped || fd.CappedMovedFrom != nil || fd.Draft != nil {
					t.Errorf("recovery verdict = %s, finding = %+v, want a block", got.Verdict, fd)
				}
				return
			}
			old := ledger.Location{Path: oldPath, Line: 7}
			if got.Verdict != ledger.OutcomeApprove || fd.Disposition != reviewpolicy.FollowUp || !fd.Capped || fd.CappedOutsideChange || fd.Carries != 1 ||
				fd.CappedMovedFrom == nil || *fd.CappedMovedFrom != old || fd.Draft == nil {
				t.Fatalf("recovery verdict = %s, finding = %+v, want a capped follow-up with its draft and earlier location", got.Verdict, fd)
			}
			if fd.Draft.Key != prior.Draft.Key || fd.Draft.Title != title || !strings.Contains(fd.Draft.Body, doneWhen+" (Sites: "+newPath+":7)") {
				t.Errorf("draft = %+v, want the same follow-up with the new site", fd.Draft)
			}
			notes := f.commentsOn(70, "its code moved here from")
			if len(notes) != 1 {
				t.Fatalf("posted move explanations = %q, want one", notes)
			}
			briefHas(t, notes[0], []string{"earlier follow-up 1", oldPath + ":7", "checker verified the same failure", "Files the issue"}, nil)
			attempts := f.ledger()
			if len(attempts) != len(before)+2 || !reflect.DeepEqual(attempts[:len(before)], before) ||
				attempts[len(before)].Role != config.RoleReviewer || attempts[len(before)+1].Role != config.RoleChecker {
				t.Errorf("ledger after recovery = %+v, want only the reviewer and checker added", attempts)
			}
			if next := f.next(); next.Kind != decide.ActMerge {
				t.Errorf("after recovery = %s (%s), want merge without author action", next.Kind, next.Reason)
			}
			if st := f.state(); st.Issue.HasLabel(issue.LabelActionNeeded) || st.PR.HasLabel(issue.LabelActionNeeded) || len(f.statements()) != 0 {
				t.Error("recovery required a maintainer release")
			}
		})
	}
}

// Reject filing through the generic delivery close, losing the author on a
// rebase, grooming a released report, and closing an inconclusive spike.
func TestMergedSpikeObservation(t *testing.T) {
	for _, tc := range []struct {
		name, answer string
		releaseCause string
		want         decide.ActionKind
	}{
		{"rebased", "answered", "", decide.ActGroom},
		{"released", "answered", ledger.CauseSpike, decide.ActImplement},
		{"released legacy filing hold", "answered", ledger.CauseDrafts, decide.ActImplement},
		{"inconclusive", "inconclusive", "", decide.ActEscalate},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t, "kind/spike")
			pr := githubtest.OpenPR("rebased-head", true)
			pr.State, pr.Merged = "closed", true
			pr.Head.Ref = issue.BranchName(7)
			f.edit(func(st *githubtest.State) { st.PR = pr })
			attempts := []ledger.Attempt{
				decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead("author-head"), func(a *ledger.Attempt) { a.Answer = tc.answer }),
				decidetest.RebasedRow("author-head", "rebased-head"),
			}
			if tc.releaseCause != "" {
				hold := decidetest.KindlingRow(ledger.OutcomeEscalated, decidetest.WithHead(pr.Head.SHA))
				hold.Statement = &ledger.Statement{Cause: tc.releaseCause}
				attempts = append(attempts, hold, decidetest.KindlingRow(ledger.OutcomeReleased))
			}
			f.record(attempts...)

			got := f.next()
			if tc.want == decide.ActEscalate {
				f.must()
				assertHeld(t, f)
				if f.state().Issue.State != "open" {
					t.Fatal("an inconclusive spike with no follow-ups must stay open")
				}
			}
			if got.Kind != tc.want || tc.want == decide.ActEscalate && (got.Statement == nil || got.Statement.Cause != ledger.CauseSpike) {
				t.Fatalf("action = %+v, want %s", got, tc.want)
			}
		})
	}
}
