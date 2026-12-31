package control

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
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
	return setupReplanFixture(newFiling(t), results, scripts...)
}

func setupReplanFixture(f *fixture, results []string, scripts ...string) (*fixture, *scriptedReviewer) {
	f.s.setSlots(1)
	f.s.config().Limits.Triages = 2
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	for _, role := range []string{config.RolePlanner, config.RoleImplementer, config.RoleTriager, config.RoleDesigner} {
		f.s.config().Roles[role] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	}
	f.s.config().Roles[config.RoleReviewer] = config.RoleSpec{Profiles: []string{"two/d/low", "two/c/low"}}
	h := &scriptedReviewer{results: results, scripts: scripts}
	f.fakeDelivery(h)
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = labelsNamed("kindling", "area/queue")
		st.Issue.Title, st.Issue.Body = "Change issue scope", "Original scope"
		st.Issue.User.Login = "me"
		st.TrackPR = true
	})
	f.initStore()
	return f, h
}

func triageResult(t *testing.T, action, disposition string) string {
	t.Helper()
	return marshal(t, replanDecision(action, disposition))
}

func replanDecision(action, disposition string) ledger.Triage {
	decision := ledger.Triage{
		Action:          action,
		Reason:          replanReason,
		Guidance:        scopeChange,
		PRDisposition:   disposition,
		ReplacementBody: filingtest.FormBody("The issue now covers the queue.", "the queue expires leases."),
		Defect:          issue.DefectNone,
	}
	if action == ledger.TriageSplit {
		decision.Title, decision.Body = "Extract the lease parser", filingtest.FormBody("Read lease files.", "malformed leases are rejected.")
	}
	return decision
}

func planResult(t *testing.T) string {
	t.Helper()
	return marshal(t, plannerResult{DecisionOwners: mechanicalOwners, Status: "plan", Plan: newPlanText})
}

var replanDelivery = mustTemplated(author.ImplementerResult{Status: ledger.OutcomeDone, Summary: "The replacement scope is delivered.", CommitSubject: "Extend the queue"})

func (f *fixture) seedReplan(priorVerdict string, stop ledger.Attempt) string {
	f.t.Helper()
	var head string
	if priorVerdict != "" {
		head = f.approvedPR(write(f.t, "old-pr.txt"))
	}
	p := decidetest.Planned()
	value := issue.Plan{Started: p.Started, Text: priorPlanText}
	if err := f.s.publisher.Record(context.Background(), 7, func(d *issue.Document) {
		issue.AddRecord(&d.Plans, value, 7, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(p.Started)), renderPlan(value))
	}); err != nil {
		f.t.Fatal(err)
	}
	if head != "" {
		f.clearReviews()
		f.seedReview(issue.Review{Head: head, Verdict: priorVerdict, Profile: "two/d/low", Summary: priorReviewText})
	}
	attempts := []ledger.Attempt{p}
	if head != "" {
		attempts = append(attempts, decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("two/c/low"), decidetest.WithHead(head), func(a *ledger.Attempt) { a.Session = "old-session" }), decidetest.ReviewRow(config.RoleReviewer, priorVerdict, head))
	}
	if stop.Role != "" {
		attempts = append(attempts, stop)
	}
	f.record(attempts...)
	return head
}

func (f *fixture) replanStep(want decide.ActionKind) {
	f.t.Helper()
	if next := f.next(); next.Kind != want {
		f.t.Fatalf("next = %s (%s), want %s, ledger %q", next.Kind, next.Reason, want, f.outcomes())
	}
	f.must()
	f.s.inflight.Wait()
}

func (f *fixture) restartReplan() {
	f.t.Helper()
	f.restart()
	f.reopenStore()
}

func (f *fixture) resyncReplanScheduled() bool {
	f.edit(func(st *githubtest.State) { st.ListIssues = true })
	f.s.resync(context.Background())
	scheduled := f.s.queued(7)
	f.edit(func(st *githubtest.State) { st.ListIssues = false })
	f.s.resetScheduler()
	return scheduled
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

func plannerSplitNeed() ledger.Need {
	return ledger.Need{
		Kind:    ledger.NeedSplit,
		Summary: "Extract the lease parser",
		What:    filingtest.FormBody("Read lease files.", "malformed leases are rejected."),
		State:   "Use the parser in the queue and expire leases.",
		Why:     "The parser can be tested and merged before the queue calls it.",
		Tools:   []string{},
	}
}

// The planner's request must reach triage before filing or implementation.
// The source waits for the filed part and a fresh plan before delivery.
func TestPlannerSplitWaitsForPartAndFreshPlan(t *testing.T) {
	need := plannerSplitNeed()
	f, h := replanFixture(t, []string{
		marshal(t, plannerResult{Status: "stopped", Need: need}),
		triageResult(t, ledger.TriageSplit, ""),
		planResult(t),
	})

	f.replanStep(decide.ActPlan)
	f.replanStep(decide.ActTriage)
	if len(h.specs) != 2 || len(f.created()) != 0 {
		t.Fatalf("calls %d, filed %d, want planner and triager before filing", len(h.specs), len(f.created()))
	}
	briefHas(t, h.specs[1].Brief, []string{need.Summary, need.What, need.Why, "**Remains.** " + need.State}, nil)
	f.replanStep(decide.ActUnblock)

	filed := f.created()
	st := f.state()
	if len(filed) != 1 || filed[0].Title != need.Summary || !slices.Equal(st.Edges[7], []int{filed[0].Number}) {
		t.Fatalf("filed %+v, blockers %v, want the first part blocking the source", filed, st.Edges[7])
	}
	if !strings.Contains(st.Issue.Body, "the queue expires leases.") {
		t.Fatalf("the source was not rewritten for the remainder: %q", st.Issue.Body)
	}
	f.replanStep(decide.ActWait)
	if len(h.specs) != 2 {
		t.Fatalf("a role ran while the part was open, got %d calls", len(h.specs))
	}

	f.edit(func(st *githubtest.State) { st.Update(filed[0].Number, func(i *github.Issue) { i.State = "closed" }) })
	f.replanStep(decide.ActPlan)
	briefHas(t, h.specs[2].Brief, []string{"the queue expires leases.", scopeChange}, nil)
	if next := f.next(); next.Kind != decide.ActImplement {
		t.Fatalf("next = %s (%s), want implementation after planning the remainder", next.Kind, next.Reason)
	}
	d := f.document()
	if plan := d.LatestPlan(); plan == nil || plan.Text != newPlanText || d.Ledger.Last().Outcome != ledger.OutcomeDone {
		t.Fatalf("the fresh plan was not recorded: %+v, ledger %q", plan, f.outcomes())
	}
}

// A kept pull request may have a new head or the same head. Neither its old
// approval nor its old design rejection can decide the new plan's delivery.
// Reject skipping title-only edits, losing them on restart, or using an
// unchanged attempt's proposed subject instead of the existing head's subject.
func TestReplanKeepStartsFullReview(t *testing.T) {
	for _, tc := range []struct {
		name, verdict string
		failEdit      bool
	}{
		{name: "unchanged head", verdict: ledger.OutcomeApprove},
		{name: "retry unchanged head edit", verdict: ledger.OutcomeApprove, failEdit: true},
		{name: "title-only edit", verdict: ledger.OutcomeDesign},
		{name: "retry title-only edit", verdict: ledger.OutcomeDesign, failEdit: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			verdict := tc.verdict
			change := "test -e old-pr.txt"
			stop := decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "scope needs triage", What: "scope needs triage"})
			if verdict == ledger.OutcomeDesign {
				stop = decidetest.AttemptRow("")
				change += "\nprintf replacement > replacement.txt"
			}
			f, h := replanFixture(t, []string{
				triageResult(t, ledger.TriageChange, ledger.PrKeep),
				planResult(t),
				replanDelivery,
				jobstest.ReviewResultJSON(ledger.OutcomeApprove),
			}, "", "", change)
			f.s.config().Limits.Attempts = 1
			if verdict == ledger.OutcomeApprove {
				f.s.config().Limits.Attempts = 2
				// Using a different profile on the same head must leave
				// independence tied to the writer in the original ledger.
				f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			}
			head := f.seedReplan(verdict, stop)

			f.replanStep(decide.ActTriage)
			f.replanStep(decide.ActUnblock)
			f.replanStep(decide.ActPlan)
			const priorTitle = "Previous pull request title"
			wantTitle := f.repo.Run(f.repo.Origin, "log", "-1", "--format=%s", head)
			if verdict == ledger.OutcomeDesign {
				wantTitle = "Extend the queue"
			}
			f.edit(func(st *githubtest.State) {
				st.PRTitle = priorTitle
				if verdict == ledger.OutcomeDesign {
					st.PRBody = issue.DeliveryPRBody(7, "The replacement scope is delivered.")
				}
				if tc.failEdit {
					st.FailOn = "PATCH pulls/70"
				}
			})
			f.replanStep(decide.ActImplement)
			if tc.failEdit {
				if got := f.state().PRTitle; got != priorTitle {
					t.Fatalf("title after failed edit = %q, want %q", got, priorTitle)
				}
				f.restartReplan()
				f.replanStep(decide.ActOpenPR)
			}
			if got := f.state().PRTitle; got != wantTitle {
				t.Fatalf("kept pull request title = %q, want %q", got, wantTitle)
			}
			f.replanStep(decide.ActReview)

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
			if got := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); (got == head) != (verdict == ledger.OutcomeApprove) {
				t.Errorf("%s kept PR head %s, prior head %s", verdict, got, head)
			}
			if len(f.commentsOn(7, priorPlanText)) != 1 || len(f.commentsOn(7, newPlanText)) != 1 {
				t.Error("both the prior plan and the replacement should remain readable")
			}
			if f.next().Kind != decide.ActMerge {
				t.Errorf("fresh approval did not make PR mergeable: %q", f.outcomes())
			}
		})
	}
}

// The current plan gets its own round limit and retains the PR's previous
// reviewer if that profile is still independent of the replacement writer.
func TestReplanKeepStartsWithFreshReviewAllowance(t *testing.T) {
	raw := jobstest.ReviewResultJSON(ledger.OutcomeChanges, jobstest.BlockingAt("replacement.txt", 1, issue.GroundDoneWhen, 0))
	f, h := replanFixture(t, []string{
		triageResult(t, ledger.TriageChange, ledger.PrKeep),
		planResult(t),
		replanDelivery,
		raw,
		jobstest.ConfirmReview(raw),
		replanDelivery,
	}, "", "", "printf 'replacement\\n' > replacement.txt", "", "", "printf 'fixed\\n' > replacement.txt")
	f.s.config().Limits.ReviewRounds = 2
	f.s.config().Roles[config.RoleReviewer] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.s.config().Models["two/e"] = config.Model{Family: "z"}
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/e/low"}}
	f.seedReplan(ledger.OutcomeChanges, decidetest.AttemptRow(""))
	head := f.repo.Commit(issue.BranchName(7), map[string]string{"old-pr.txt": "Answer the first review.\n"}, "Answer the first review")
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeChanges, Profile: "two/d/low", Summary: priorReviewText})
	f.record(append(f.ledger(),
		decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("two/c/low"), decidetest.WithHead(head)),
		decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeChanges, head, decidetest.WithProfile("two/d/low")),
	)...)

	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	f.replanStep(decide.ActPlan)
	f.replanStep(decide.ActImplement)
	f.replanStep(decide.ActReview)
	f.replanStep(decide.ActImplement)

	if len(h.specs) != 6 {
		t.Fatalf("got %d model calls, ledger %q", len(h.specs), f.outcomes())
	}
	if got := h.specs[3].Profile.String(); got != "two/d/low" {
		t.Errorf("first review of the replacement used %s, want the PR's previous independent reviewer", got)
	}
	briefHas(t, h.specs[5].Brief, []string{"Review findings", "defect at replacement.txt:1"}, []string{priorReviewText})
}

// A lost successful push must deliver the checked head even when the next
// attempt would be outside the author allowance.
func TestReplanKeepRecoversLostPushResponse(t *testing.T) {
	f, h := setupReplanFixture(newSerialFiling(t), []string{
		triageResult(t, ledger.TriageChange, ledger.PrKeep),
		planResult(t),
		replanDelivery,
		jobstest.ReviewResultJSON(ledger.OutcomeApprove),
	}, "", "", "printf 'replacement\\n' > replacement.txt")
	f.s.config().Limits.Attempts = 1
	before := f.seedReplan(ledger.OutcomeDesign, decidetest.AttemptRow(""))
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	f.replanStep(decide.ActPlan)

	f.interruptPush(true)
	f.replanStep(decide.ActImplement)
	if got := f.lastAttempt(config.RoleImplementer).Outcome; got != ledger.OutcomePushing {
		t.Fatalf("outcome after lost response = %s, want pushing", got)
	}

	after := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if after == before || f.repo.Run(f.repo.Origin, "show", after+":replacement.txt") != "replacement" {
		t.Fatal("the push did not persist the replacement")
	}
	f.must() // settle in the same process and update the kept pull request
	if f.writes("PATCH pulls/70") != 1 || !strings.Contains(f.state().PRBody, "The replacement scope is delivered.") {
		t.Fatalf("kept PR was not updated with the replacement: %q", f.state().Writes)
	}
	f.replanStep(decide.ActReview)
	if len(h.specs) != 4 || f.state().PR.Number != 70 || f.next().Kind != decide.ActMerge {
		t.Fatalf("checked delivery on the kept PR did not reach fresh approval: %q", f.outcomes())
	}
}

// interruptPush captures the durable issue document at the boundary and
// returns an error either before the remote write or after it has landed.
func (f *fixture) interruptPush(land bool) string {
	t := f.t
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin := t.TempDir()
	snapshot := filepath.Join(t.TempDir(), "before-push.db")
	// The snapshot is copied at the push boundary after the write commits.
	const losePushResponse = `#!/bin/sh
for arg do
	if [ "$arg" = push ]; then
		cp "$KINDLING_TEST_STORE" "$KINDLING_TEST_PUSH_SNAPSHOT" || exit $?
		if [ -f "$KINDLING_TEST_STORE-wal" ]; then
			cp "$KINDLING_TEST_STORE-wal" "$KINDLING_TEST_PUSH_SNAPSHOT-wal" || exit $?
		fi
		if [ "$KINDLING_TEST_LAND_PUSH" = yes ]; then
			"$KINDLING_TEST_GIT" "$@" || exit $?
		fi
		exit 1
	fi
done
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(losePushResponse), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_STORE", f.s.store.Path())
	t.Setenv("KINDLING_TEST_PUSH_SNAPSHOT", snapshot)
	t.Setenv("KINDLING_TEST_LAND_PUSH", "")
	if land {
		t.Setenv("KINDLING_TEST_LAND_PUSH", "yes")
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return snapshot
}

// stallPush logs each offered refspec and stalls until the caller cancels Git.
// Unsetting the stall marker lets later pushes go through while still logging.
func (f *fixture) stallPush(land bool) (marker, log string) {
	t := f.t
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	bin, state := t.TempDir(), t.TempDir()
	marker = filepath.Join(state, "push-stalled")
	log = filepath.Join(state, "push-log")
	const stall = `#!/bin/sh
log_push() {
	while [ "$#" -gt 0 ] && [ "$1" != push ]; do
		shift
	done
	[ "$#" -gt 0 ] || return 1
	printf '%s\n' "$3" >> "$KINDLING_TEST_PUSH_LOG" || exit 1
}
if log_push "$@" && [ -n "$KINDLING_TEST_PUSH_STALL" ]; then
	if [ "$KINDLING_TEST_PUSH_LAND" = yes ]; then
		"$KINDLING_TEST_GIT" "$@" || exit $?
	fi
	: > "$KINDLING_TEST_PUSH_STALL" || exit 1
	exec sleep 30
fi
exec "$KINDLING_TEST_GIT" "$@"
`
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(stall), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KINDLING_TEST_GIT", git)
	t.Setenv("KINDLING_TEST_PUSH_STALL", marker)
	t.Setenv("KINDLING_TEST_PUSH_LOG", log)
	t.Setenv("KINDLING_TEST_PUSH_LAND", "")
	if land {
		t.Setenv("KINDLING_TEST_PUSH_LAND", "yes")
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return marker, log
}

// A split whose filing was interrupted must stay selected after a restart, so
// that a later pass can finish it.
func TestPendingSplitIsResumedByResync(t *testing.T) {
	f, _ := replanFixture(t, []string{triageResult(t, ledger.TriageSplit, "")})
	f.seedReplan("", decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "split the work", What: "split the work"}))
	f.replanStep(decide.ActTriage)
	f.edit(func(st *githubtest.State) { st.Lost, st.FailOn = true, "POST issues" })
	if err := f.reconcile(); err == nil || len(f.created()) != 1 {
		t.Fatalf("failure did not persist the filing: %v", err)
	}

	f.restartReplan()
	if !f.resyncReplanScheduled() {
		t.Fatal("resync dropped the source before finishing the split")
	}
	f.replanStep(decide.ActUnblock)
	f.replanStep(decide.ActWait)
}

// The plan is stored before it is published, so a lost comment must not ask the
// planner again.
func TestRecordedPlanSurvivesLostComment(t *testing.T) {
	f, h := replanFixture(t, []string{triageResult(t, ledger.TriageRedo, ""), planResult(t), replanDelivery},
		"", "", "printf replacement > replacement.txt")
	f.seedReplan("", decidetest.StoppedRow(config.RoleImplementer, ledger.Need{Kind: ledger.NeedPrerequisite, Summary: "scope needs triage", What: "scope needs triage"}))
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActUnblock)
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/7/comments" })
	f.replanStep(decide.ActPlan)
	if len(f.commentsOn(7, newPlanText)) != 0 {
		t.Fatal("replacement plan was posted despite the injected failure")
	}

	f.restartReplan()
	f.replanStep(decide.ActImplement)

	if len(h.specs) != 3 || len(f.commentsOn(7, newPlanText)) != 1 {
		t.Fatalf("recorded plan did not recover: %d model calls, writes %v", len(h.specs), f.state().Writes)
	}
	briefHas(t, h.specs[2].Brief, []string{newPlanText}, []string{priorPlanText})
}
