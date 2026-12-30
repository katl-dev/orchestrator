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
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/roles"
)

// newImplementer is a fixture for issue 7, which is not a design, whose
// implementer is the fake harness.
func newImplementer(t *testing.T, results ...string) (*fixture, *designerHarness) {
	t.Helper()
	f := newFiling(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Limits.AuthorFollowUps = 3
	h := &designerHarness{dir: t.TempDir(), results: results}
	f.fakeDelivery(h)
	return f, h
}

func (f *fixture) lastAttempt(role string) ledger.Attempt {
	f.t.Helper()
	for _, a := range slices.Backward(f.ledger()) {
		if a.Role == role {
			return a
		}
	}
	f.t.Fatalf("no %s attempt in %q", role, f.outcomes())
	return decidetest.AttemptRow("")
}

// Wrong implementations: follow-ups that are not recorded, keyed to anything
// but the attempt, a comment posted for an attempt with none, and a pull
// request that closes the issue or uses its title or a squash suffix.
func TestImplementerResultRecordsItsFollowUps(t *testing.T) {
	want := []issue.Draft{filingtest.LeaseDraft(), filingtest.TableDraft()}

	t.Run("with follow-ups", func(t *testing.T) {
		f, _ := newImplementer(t, doneResult(t, want...))
		f.edit(func(st *githubtest.State) { st.Issue.Title = "Lease expiry fails" })

		if err := f.runAuthor(); err != nil {
			t.Fatal(err)
		}

		attempt := f.lastAttempt(config.RoleImplementer)
		if attempt.Outcome != ledger.OutcomeDone || attempt.Head == "" {
			t.Fatalf("ledger %q, want a done implementer attempt that pushed a head", f.outcomes())
		}
		comments := f.draftComments()
		if len(comments) != 1 || !comments[0].Started.Equal(attempt.Started) {
			t.Fatalf("drafts comments %+v, want one keyed to the attempt started %v", comments, attempt.Started)
		}
		if got, w := marshal(t, comments[0].Drafts), marshal(t, listed(want)); got != w {
			t.Errorf("recorded drafts\n%s\nwant\n%s", got, w)
		}
		st := f.state()
		if st.PRTitle != "Change the leases" {
			t.Errorf("pull request title = %q, want the commit subject", st.PRTitle)
		}
		if body := st.PRBody; !strings.HasSuffix(body, "\n\nKindling-Refs: #7\n") || strings.Contains(body, "Closes #7") {
			t.Errorf("pull request body %q, want a reference that does not close", body)
		}
	})

	t.Run("without follow-ups", func(t *testing.T) {
		f, _ := newImplementer(t, doneResult(t))

		if err := f.runAuthor(); err != nil {
			t.Fatal(err)
		}

		if f.lastAttempt(config.RoleImplementer).Head == "" || len(f.draftComments()) != 0 {
			t.Errorf("ledger %q, %d drafts comments; want a head and no comment", f.outcomes(), len(f.draftComments()))
		}
		if body := f.state().PRBody; !strings.HasSuffix(body, "\n\nKindling-Refs: #7\n") || strings.Contains(body, "Closes #7") {
			t.Errorf("pull request body %q, want a reference that does not close", body)
		}
	})
}

// Reject losing the commit subject when a later pass opens the pull request.
func TestDeliveryRecoversPROpenWithCommitSubject(t *testing.T) {
	f, h := newImplementer(t, doneResult(t))
	f.edit(func(st *githubtest.State) {
		st.Issue.Title, st.TrackPR, st.FailOn = "Lease expiry fails", true, "POST pulls"
	})
	if err := f.runAuthor(); err == nil || !strings.Contains(err.Error(), "POST repos/o/r/pulls: HTTP 500") {
		t.Fatalf("author error = %v, want the failed pull request creation", err)
	}
	if !branchPushed(f) || f.state().PR != nil {
		t.Fatal("the delivery must be pushed without a pull request")
	}

	f.replanStep(decide.ActOpenPR)
	st := f.state()
	if st.PR == nil || st.PRTitle != "Change the leases" || h.calls != 1 {
		t.Fatalf("recovered pull request = %+v, title = %q, author calls = %d", st.PR, st.PRTitle, h.calls)
	}
}

// Reject using the subject only on creation and leaving the old title after a fix.
func TestLaterDeliveryUpdatesPRTitle(t *testing.T) {
	const subject = "queue: Correct lease expiry"
	fix := templated(t, author.ImplementerResult{Status: ledger.OutcomeDone, Summary: "Corrected expiry.", CommitSubject: subject})
	review := reviewResultJSON(ledger.OutcomeChanges, blockingAt("lease.txt", 1, issue.GroundDoneWhen, 0))
	f, _ := replanFixture(t, []string{doneResult(t), review, confirmReview(review), fix},
		"printf 'initial\n' > lease.txt", "", "", "printf 'fixed\n' > lease.txt")
	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}
	f.replanStep(decide.ActReview)
	f.replanStep(decide.ActImplement)
	if st := f.state(); st.PRTitle != subject || f.writes("POST pulls") != 1 || f.writes("PATCH pulls/70") != 1 {
		t.Fatalf("pull request title = %q, writes = %q", st.PRTitle, st.Writes)
	}
}

// Wrong implementations: truncating the result to the cap, accepting four, or
// checking the cap only at merge.
func TestFollowUpsOverTheCapGoBackInTheTurn(t *testing.T) {
	four := []issue.Draft{filingtest.LeaseDraft(), filingtest.TableDraft(), filingtest.BudgetDraft(), named(filingtest.LeaseDraft(), "extra-thing", "Extra")}
	three := four[:3]
	f, h := newImplementer(t, doneResult(t, four...), doneResult(t, three...))

	if err := f.runAuthor(); err != nil {
		t.Fatal(err)
	}

	if second := h.readBrief(t, 2); !strings.Contains(second, "Your result's drafts cannot be filed") || !strings.Contains(second, "the limit is 3") {
		t.Errorf("the second brief does not name the limit:\n%s", second)
	}
	comments := f.draftComments()
	if len(comments) != 1 || len(comments[0].Drafts) != 3 {
		t.Errorf("drafts comments %+v, want one holding three", comments)
	}
	var heads int
	for _, a := range f.ledger() {
		if a.Head != "" {
			heads++
		}
	}
	if heads != 1 || !branchPushed(f) {
		t.Errorf("%d heads pushed, branch pushed %v; want one", heads, branchPushed(f))
	}
}

// Wrong implementations: filing before the merge, filing under the issue or under
// no parent, keying the origin to the issue, filing twice, and leaving the issue
// open.
func TestFollowUpsAreFiledOnceAtMerge(t *testing.T) {
	f := newFiling(t)
	head := f.approvedPR(write(t, "docs/change.md"))
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	f.addEpic(40)
	f.edit(func(st *githubtest.State) { st.Parent = 40 })
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("claude/sonnet/medium"), decidetest.WithHead(head), decidetest.WithStarted(started)))
	lease := filingtest.LeaseDraft()
	lease.Workflow = &roles.OperatorWorkflow{
		Start: "A runner with leases on disk", Commands: "seter-runner --check-leases",
		Progress: "Each malformed lease is named.", Errors: "Remove the named lease and rerun.", End: "Every lease parses.",
	}
	f.postDrafts(started, lease, filingtest.TableDraft())

	f.must() // the open pull request is merged by the queue, not filed from
	if f.writes("POST issues") != 0 || !githubtest.MergeRequested(f.state()) {
		t.Fatalf("filed before the merge: %q", f.state().Writes)
	}

	// The first pass files the issues, then fails reading the parents back, so the
	// repeats must find what it filed instead of filing again.
	f.edit(func(st *githubtest.State) { st.PR.State, st.PR.Merged, st.HideParent = "closed", true, 40 })
	if err := f.reconcile(); err == nil {
		t.Fatal("reconcile succeeded though no parent could be read back")
	}
	if f.state().Issue.State != "open" {
		t.Fatal("the issue closed before the follow-ups were read back")
	}
	f.edit(func(st *githubtest.State) { st.HideParent = 0 })
	f.must()
	f.must()
	f.must()

	if got := f.writes("POST issues"); got != 2 {
		t.Errorf("%d issues created, want 2", got)
	}
	if got := f.writes("PATCH issues/7"); got != 1 {
		t.Errorf("%d close writes, want 1", got)
	}

	created := f.created()
	if len(created) != 2 {
		t.Fatalf("%d issues filed: %+v", len(created), created)
	}
	// The task with a workflow is filed with it; the one without has none.
	for _, i := range created {
		has := strings.Contains(i.Body, "**Intended operator workflow**")
		switch i.Title {
		case lease.Title:
			if !has || !strings.Contains(i.Body, "seter-runner --check-leases") || !strings.Contains(i.Body, "Every lease parses.") {
				t.Errorf("#%d body lacks its workflow:\n%s", i.Number, i.Body)
			}
		default:
			if has {
				t.Errorf("#%d body has a workflow it was not given:\n%s", i.Number, i.Body)
			}
		}
	}
	for _, i := range created {
		o, err := issue.OriginOf(i, f.s.id.trusts)
		if err != nil || o == nil || o.For != 70 {
			t.Errorf("#%d origin %+v, %v; want one for the pull request, 70", i.Number, o, err)
		}
		if p := f.parentOf(i.Number); p != 40 {
			t.Errorf("#%d has parent %d, want the issue's parent 40", i.Number, p)
		}
	}
	if st := f.state(); st.Issue.State != "closed" || st.Issue.StateReason != "completed" {
		t.Errorf("issue is %s (%s), want closed as completed", st.Issue.State, st.Issue.StateReason)
	}
	closing := f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))
	if len(closing) != 1 {
		t.Fatalf("%d closing comments, want 1", len(closing))
	}
	for _, i := range created {
		if !strings.Contains(closing[0], fmt.Sprintf("#%d", i.Number)) {
			t.Errorf("closing comment does not name #%d:\n%s", i.Number, closing[0])
		}
	}
}

// Wrong implementations: leaving the issue open now that the merge does not
// close it, or escalating as for a design's missing comment.
func TestMergedPullRequestWithoutFollowUpsClosesItsIssue(t *testing.T) {
	f := newFiling(t)
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	mergedDesign(f, decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("claude/sonnet/medium"), decidetest.WithHead("h1"), decidetest.WithStarted(started)))

	f.must()
	f.must()

	if st := f.state(); st.Issue.State != "closed" || st.Issue.StateReason != "completed" {
		t.Errorf("issue is %s (%s), want closed as completed", st.Issue.State, st.Issue.StateReason)
	}
	assertNoStatements(t, f)
	if len(f.created()) != 0 || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))) != 1 {
		t.Errorf("%d filed, %d closing comments, %d statements; want 0, 1, 0", len(f.created()), len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))), len(f.statements()))
	}
}

// Wrong implementation: filing on any closed pull request.
func TestClosedUnmergedPullRequestFilesNothing(t *testing.T) {
	f := newFiling(t)
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("claude/sonnet/medium"), decidetest.WithHead("h1"), decidetest.WithStarted(started)))
	f.postDrafts(started, filingtest.LeaseDraft())
	f.edit(func(st *githubtest.State) {
		pr := &github.PR{Number: 70, State: "closed"}
		pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), "h1"
		st.PR = pr
	})

	if got := f.next(); got.Kind == decide.ActFileDrafts {
		t.Fatalf("next = %v (%s) for a pull request closed unmerged", got.Kind, got.Reason)
	}
	f.must()

	if len(f.created()) != 0 || f.state().Issue.State != "open" || len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))) != 0 {
		t.Errorf("%d filed, issue %s, %d closing comments; want none filed, open, no closing comment", len(f.created()), f.state().Issue.State, len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))))
	}
}

// Wrong implementations: the union of every attempt's drafts, a fixer that
// replaces the set, and indexes that are not shifted past what precedes them.
func TestOnlyTheFollowUpsInForceAreFiled(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 5, h, 0, 0, 0, time.UTC) }
	impl := func(h int, head string) ledger.Attempt {
		return decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead(head), decidetest.WithStarted(at(h)))
	}
	fix := func(h int, head string) ledger.Attempt {
		return decidetest.DoneRow(config.RoleFixer, decidetest.WithHead(head), decidetest.WithStarted(at(h)))
	}
	a, b, c, d := named(filingtest.LeaseDraft(), "a", "A"), named(filingtest.TableDraft(), "b", "B"), named(filingtest.BudgetDraft(), "c", "C"), named(filingtest.LeaseDraft(), "d", "D")
	d.After = []int{1}
	b.After = []int{1}

	tests := []struct {
		name     string
		attempts []ledger.Attempt
		posted   map[int][]issue.Draft // by the hour the attempt started
		want     []string              // key and after, per draft
	}{
		{"a later implementer replaces the set", []ledger.Attempt{impl(9, "h0"), impl(10, "h1")}, map[int][]issue.Draft{9: {a}, 10: {c}}, []string{"c[]"}},
		{"a later implementer without a comment leaves nothing", []ledger.Attempt{impl(9, "h0"), impl(10, "h1")}, map[int][]issue.Draft{9: {a}}, nil},
		{"an implementer without a head is not in force", []ledger.Attempt{impl(9, "h0"), decidetest.EndedRow(config.RoleImplementer, ledger.OutcomeChecksFailed, decidetest.WithStarted(at(10)))}, map[int][]issue.Draft{9: {a}, 10: {c}}, []string{"a[]"}},
		{"a fixer adds to the set and its indexes are shifted", []ledger.Attempt{impl(9, "h0"), fix(10, "h1")}, map[int][]issue.Draft{9: {a, b}, 10: {c, d}}, []string{"a[]", "b[1]", "c[]", "d[3]"}},
		{"a fixer without a head is not filed", []ledger.Attempt{impl(9, "h0"), fix(10, "")}, map[int][]issue.Draft{9: {a}, 10: {c}}, []string{"a[]"}},
		{"a fixer before the implementer is dropped with the set it joined", []ledger.Attempt{fix(9, "h0"), impl(10, "h1")}, map[int][]issue.Draft{9: {a}, 10: {c}}, []string{"c[]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			for h, drafts := range tt.posted {
				f.postDrafts(at(h), drafts...)
			}

			f.record(tt.attempts...)
			got := f.document().FollowUpsInForce()

			var keys []string
			for _, d := range got {
				after, _ := json.Marshal(append([]int{}, d.After...))
				keys = append(keys, d.Key+string(after))
			}
			if !slices.Equal(keys, tt.want) {
				t.Errorf("follow-ups in force %q, want %q", keys, tt.want)
			}
		})
	}
}

// The merged head selects one rewrite chain. A newer implementer, a
// disconnected fixer, or an unchanged plan application cannot replace it.
func TestMergedFollowUpsFollowTheWriterAndConnectedFixers(t *testing.T) {
	f := newFiling(t)
	at := func(h int) time.Time { return time.Date(2026, 12, 5, h, 0, 0, 0, time.UTC) }
	mergedDesign(f,
		decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("authored"), decidetest.WithStarted(at(9))),
		decidetest.RebasedRow("authored", "rebased"),
		decidetest.DoneRow(config.RoleFixer, decidetest.WithFrom("rebased"), decidetest.WithHead("fixed"), decidetest.WithStarted(at(10))),
		decidetest.DoneRow(config.RoleFixer, decidetest.WithFrom("unrelated"), decidetest.WithHead("other-fix"), decidetest.WithStarted(at(11))),
		decidetest.DoneRow(config.RoleFixer, decidetest.WithFrom("fixed"), decidetest.WithHead("h1"), decidetest.WithStarted(at(12))),
		decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h1"), decidetest.WithStarted(at(13)), func(a *ledger.Attempt) { a.Unchanged = true }),
		decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("newer"), decidetest.WithStarted(at(14))),
	)
	a, b, c := filingtest.LeaseDraft(), filingtest.TableDraft(), filingtest.BudgetDraft()
	d := named(filingtest.LeaseDraft(), "renew-leases", "Renew expiring leases")
	d.Body = filingtest.FormBody("Extend leases that are still used.", "a used lease gets extended before it expires.")
	d.After = []int{1}
	f.postDrafts(at(9), a)
	f.postDrafts(at(10), b)
	f.postDrafts(at(11), named(a, "other-fix", "Disconnected fix"))
	f.postDrafts(at(12), c, d)
	f.postDrafts(at(13), named(b, "plan-only", "Unchanged plan application"))
	f.postDrafts(at(14), named(c, "later-change", "Later change"))

	f.must()
	f.must()

	var titles []string
	for _, ghIssue := range f.created() {
		titles = append(titles, ghIssue.Title)
	}
	if !slices.Equal(titles, []string{a.Title, b.Title, c.Title, d.Title}) ||
		!slices.Equal(f.state().Edges[103], []int{102}) || f.state().Issue.State != "closed" {
		t.Fatalf("filed %q, dependencies %v, source %s", titles, f.state().Edges, f.state().Issue.State)
	}
}

// An unrecorded ordinary head can file its own review even while a
// replacement plan is pending. A release only acknowledges unassigned drafts
// for that head and cannot file them or file the review a second time.
// Reject repeated escalation or filing of earlier drafts when the issue closes early.
func TestUnrecordedMergedHeadFilesItsReviewBeforeAnyHandoff(t *testing.T) {
	for _, tc := range []struct {
		name, state string
		hasDrafts   bool
	}{
		{"no earlier follow-ups", "open", false},
		{"earlier follow-ups", "open", true},
		{"closed early with earlier follow-ups", "closed", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t)
			started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
			mergedDesign(f,
				decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("older"), decidetest.WithStarted(started)),
				decidetest.TriageRow(ledger.Triage{Action: ledger.TriageRedo}),
				ledger.Attempt{Role: "kindling", Outcome: ledger.OutcomeReplanned, Replan: &ledger.ReplanCompletion{}},
			)
			f.postReview("h1", followUpAt("a.go", 1, filingtest.TableDraft()))
			f.postReview("later", followUpAt("b.go", 1, filingtest.BudgetDraft()))
			if tc.hasDrafts {
				f.postDrafts(started, filingtest.LeaseDraft())
			}

			pass := f.must
			if tc.state == "closed" {
				f.closeBeforeFiling()
				pass = func() {
					if err := f.reconcileRecovery(); err != nil {
						t.Fatal(err)
					}
				}
			}
			pass()
			before := len(f.state().Writes)
			pass()
			if filed := f.created(); len(filed) != 1 || filed[0].Title != filingtest.TableDraft().Title {
				t.Fatalf("filed %+v, want only the review of the merged head", filed)
			}
			if tc.hasDrafts {
				st := f.state()
				statements := f.statements()
				assertHeld(t, f)
				if st.Issue.State != tc.state || len(st.Writes) != before ||
					len(statements) != 1 || !strings.Contains(statements[0], filingtest.LeaseDraft().Key) ||
					!strings.Contains(statements[0], "Pull request: #70") ||
					!strings.Contains(statements[0], "No recorded author wrote the merged head") {
					t.Fatalf("unassigned follow-up was not handed over: %q", st.Writes)
				}
				f.removeLabel(issue.LabelActionNeeded)
				f.must()
				f.must()
				f.must()
			}
			assertNotHeld(t, f)
			if st := f.state(); st.Issue.State != "closed" || f.writes("POST issues") != 1 || f.writes("PATCH issues/7") != 1 {
				t.Fatalf("issue did not close after filing the review once: %q", st.Writes)
			}
		})
	}
}

// An unrecorded head cannot raise a hold for drafts already filed before
// reopening. Its own review still files and the issue closes.
func TestUnrecordedMergedHeadIgnoresCompletedFollowups(t *testing.T) {
	f := newFiling(t)
	started := time.Now()
	mergedDesign(f, decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h1"), decidetest.WithStarted(started)))
	f.postDrafts(started, filingtest.LeaseDraft())
	f.must()
	f.reopenIssue()
	f.edit(func(st *githubtest.State) {
		st.PR.Number, st.PR.Head.SHA = 71, "unrecorded"
	})
	rec := decidetest.ReviewRow(config.RoleReviewer, ledger.OutcomeApprove, "unrecorded", decidetest.WithStarted(time.Now()))
	if err := f.s.storeUpdate(t.Context(), &attempt.Job{Issue: 7}, publishedReview{pr: 71, rec: rec, review: issue.Review{
		Head: "unrecorded", Verdict: ledger.OutcomeApprove, Findings: []issue.Finding{followUpAt("a.go", 1, filingtest.TableDraft())},
	}}); err != nil {
		t.Fatal(err)
	}
	f.must()
	f.must()

	assertNotHeld(t, f)
	filed := f.created()
	if len(filed) != 2 || filed[0].Title != filingtest.LeaseDraft().Title || filed[1].Title != filingtest.TableDraft().Title ||
		f.state().Issue.State != "closed" || len(f.closings()) != 2 {
		t.Fatalf("second merge did not file and close independently: filed %v, writes %v", filed, f.state().Writes)
	}
}

// followUpDelivery is deliveryHarness whose agents end their turn with a result
// that carries one follow-up.
type followUpDelivery struct{ deliveryHarness }

func (h followUpDelivery) Decode(stream io.Reader, emit func(agent.Event) error) error {
	inner := h.deliveryHarness
	return inner.Decode(stream, func(e agent.Event) error {
		if e.Kind == agent.EventResult {
			drafts, err := json.Marshal([]issue.Draft{filingtest.LeaseDraft()})
			if err != nil {
				return err
			}
			e.Result = json.RawMessage(`{"status":"done","commit_subject":"Revise the change","drafts":` + string(drafts) + `}`)
		}
		return emit(e)
	})
}

// Wrong implementations: not recording a fixer's follow-ups, or recording them
// for a fixer whose change was not pushed.
func TestRebaseFixerRecordsFollowUpsOnlyWhenItsChangeIsPushed(t *testing.T) {
	for _, tc := range []struct {
		name, fix string
		recorded  bool
	}{
		{"fixer leaves files alone", ":", false},
		{"fixer adds a file", "printf 'repair\n' > repair.txt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t)
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			f.s.config().Limits.AuthorFollowUps = 3
			f.fakeDelivery(followUpDelivery{deliveryHarness{
				"c": "printf 'resolved\n' > a.txt",
				"d": tc.fix,
			}})
			f.s.setSlots(1)
			f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
			f.approvedPR(write(t, "a.txt"))
			f.repo.Commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")

			ctx := context.Background()
			o, err := f.s.reader.Read(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if err := runRebase(f.s, ctx, jobOf(o), o, decide.Action{}); err != nil {
				t.Fatal(err)
			}

			fixer := f.lastAttempt(config.RoleFixer)
			if fixer.Outcome != ledger.OutcomeDone {
				t.Fatalf("ledger %q, want a done fixer", f.outcomes())
			}
			comments := f.draftComments()
			if !tc.recorded {
				if len(comments) != 0 {
					t.Errorf("%d drafts comments for a fixer that pushed nothing, want none", len(comments))
				}
				return
			}
			if fixer.Head == "" || len(comments) != 1 || !comments[0].Started.Equal(fixer.Started) || len(comments[0].Drafts) != 1 {
				t.Errorf("fixer %+v, drafts comments %+v; want one comment with one draft keyed to the fixer", fixer, comments)
			}
		})
	}
}

// postReview posts a review of head by the fixture's reviewer on the pull request.
func (f *fixture) postReview(head string, findings ...issue.Finding) {
	f.t.Helper()
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Profile: "codex/sol/medium", Findings: findings})
}

func (f *fixture) seedReview(value issue.Review) {
	shown := issue.Display{Destination: 70, Marker: issue.KeyMarker(issue.KindReview, fmt.Sprintf("seed-%d", len(f.postedReviews()))), Body: issue.RenderReview(value)}
	f.edit(func(st *githubtest.State) { shown.SetAddress(st.AddComment(70, "me", shown.Text())) })
	f.seed(func(d *issue.Document) {
		d.EditPR(70, func(p *issue.PullRequestRecords) {
			p.Reviews = append(p.Reviews, issue.DisplayRecord[issue.Review]{Value: value, Display: shown})
		})
	})
}

// mergedWithAuthorFollowUp makes issue 7 a task under epic 40 whose pull request
// merged at head h1 after an implementer attempt with one follow-up.
func mergedWithAuthorFollowUp(t *testing.T) *fixture {
	t.Helper()
	f := newFiling(t)
	f.addEpic(40)
	f.edit(func(st *githubtest.State) {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), "h1"
		st.PR, st.Parent = pr, 40
	})
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("claude/sonnet/medium"), decidetest.WithHead("h1"), decidetest.WithStarted(started)))
	f.postDrafts(started, filingtest.LeaseDraft())
	return f
}

// Wrong implementations: filing the nit, filing the review's follow-ups apart
// from the author's or twice, and filing on an unmerged close.
func TestReviewFollowUpsAreFiledOnceAtMergeWithTheAuthors(t *testing.T) {
	t.Run("merged", func(t *testing.T) {
		f := mergedWithAuthorFollowUp(t)
		f.postReview("h1", nitAt("a.go", 4), followUpAt("a.go", 3, filingtest.TableDraft()))

		// The first pass files the issues, then fails reading the parents back, so
		// the repeats must find what it filed instead of filing again.
		f.edit(func(st *githubtest.State) { st.HideParent = 40 })
		if err := f.reconcile(); err == nil {
			t.Fatal("reconcile succeeded though no parent could be read back")
		}
		f.edit(func(st *githubtest.State) { st.HideParent = 0 })
		f.must()
		f.must()

		created := f.created()
		if len(created) != 2 {
			t.Fatalf("%d issues filed: %+v, want the author's and the review's", len(created), created)
		}
		for _, i := range created {
			if o, err := issue.OriginOf(i, f.s.id.trusts); err != nil || o == nil || o.For != 70 {
				t.Errorf("#%d origin %+v, %v; want one for the pull request, 70", i.Number, o, err)
			}
			if p := f.parentOf(i.Number); p != 40 {
				t.Errorf("#%d has parent %d, want 40", i.Number, p)
			}
			// A pass that did not find the issue it filed matches it as a duplicate and
			// comments there.
			if c := f.commentsOn(i.Number, ""); len(c) != 0 {
				t.Errorf("#%d has %d comments, want none from repeated passes", i.Number, len(c))
			}
		}
		if titles := []string{created[0].Title, created[1].Title}; !slices.Contains(titles, "Parse the lease file") || !slices.Contains(titles, "Render the status table") {
			t.Errorf("filed %q, want the author's follow-up and the review's", titles)
		}
		if got := f.writes("PATCH issues/7"); got != 1 {
			t.Errorf("%d close writes, want 1", got)
		}
		if got := len(f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))); got != 1 {
			t.Errorf("%d closing comments, want 1", got)
		}
	})

	t.Run("closed unmerged", func(t *testing.T) {
		f := mergedWithAuthorFollowUp(t)
		f.postReview("h1", followUpAt("a.go", 3, filingtest.TableDraft()))
		f.edit(func(st *githubtest.State) { st.PR.Merged = false })

		f.must()

		if len(f.created()) != 0 || f.state().Issue.State != "open" {
			t.Errorf("%d filed, issue %s; want none filed and the issue open", len(f.created()), f.state().Issue.State)
		}
	})
}

// The filing of a merged pull request takes the follow-ups of the merged head's
// last review from its comments.
func TestOnlyTheLastReviewOfTheMergedHeadIsFiled(t *testing.T) {
	x, y, z := named(filingtest.LeaseDraft(), "x", "X"), named(filingtest.TableDraft(), "y", "Y"), named(filingtest.BudgetDraft(), "z", "Z")

	t.Run("filed from the comments of a merged pull request", func(t *testing.T) {
		f := mergedWithAuthorFollowUp(t)
		f.postReview("h0", followUpAt("a.go", 1, x))
		f.postReview("h1", followUpAt("a.go", 1, y))
		f.postReview("h1", followUpAt("a.go", 1, z))

		f.must()

		var got []string
		for _, i := range f.created() {
			got = append(got, i.Title)
		}
		slices.Sort(got)
		if want := []string{"Parse the lease file", "Z"}; !slices.Equal(got, want) {
			t.Errorf("filed %q, want %q", got, want)
		}
	})
}

// Wrong implementation: recording a rebase fixer's follow-ups when they take
// the set in force over the cap, which leaves an implementer that must return
// the set whole unable to.
func TestRebaseFixerCannotTakeTheSetInForceOverTheCap(t *testing.T) {
	f := newFiling(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.s.config().Limits.AuthorFollowUps = 3
	f.fakeDelivery(followUpDelivery{deliveryHarness{
		"c": "printf 'resolved\n' > a.txt",
		"d": "printf 'repair\n' > repair.txt",
	}})
	f.s.setSlots(1)
	f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
	f.approvedPR(write(t, "a.txt"))
	f.repo.Commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")

	ctx := context.Background()
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	if err := f.s.appendAttempt(ctx, nil, 7, decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h0"), decidetest.WithStarted(started))); err != nil {
		t.Fatal(err)
	}
	f.postDrafts(started, named(filingtest.TableDraft(), "one", "One"), named(filingtest.BudgetDraft(), "two", "Two"), named(filingtest.TableDraft(), "three", "Three"))

	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.FollowUps) != 3 {
		t.Fatalf("%d follow-ups in force, want the 3 seeded", len(o.FollowUps))
	}
	if err := runRebase(f.s, ctx, jobOf(o), o, decide.Action{}); err != nil {
		t.Fatal(err)
	}

	if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome == ledger.OutcomeDone || fixer.Head != "" {
		t.Errorf("fixer %+v; want it not done and not pushed, as its follow-up takes the set over the cap", fixer)
	}
	if n := len(f.draftComments()); n != 1 {
		t.Errorf("%d drafts comments, want only the seeded one", n)
	}
}

// refusedThenCleanDelivery returns an over-cap follow-up from its second result
// on the first time only, and none otherwise. The rebase conflict's resolver
// ends its turn first, so the second result is the fixer's first round.
type refusedThenCleanDelivery struct {
	deliveryHarness
	results *int
}

func (h refusedThenCleanDelivery) Decode(stream io.Reader, emit func(agent.Event) error) error {
	inner := h.deliveryHarness
	return inner.Decode(stream, func(e agent.Event) error {
		if e.Kind == agent.EventResult {
			*h.results++
			drafts := []issue.Draft{}
			if *h.results == 2 {
				drafts = append(drafts, filingtest.LeaseDraft())
			}
			raw, err := json.Marshal(drafts)
			if err != nil {
				return err
			}
			e.Result = json.RawMessage(`{"status":"done","commit_subject":"Revise the change","drafts":` + string(raw) + `}`)
		}
		return emit(e)
	})
}

// Wrong implementation: ending a rebase fixer's attempt, and discarding its
// fix, on the first refusal of its drafts.
func TestRebaseFixerCorrectsRefusedDraftsInASecondRound(t *testing.T) {
	f := newFiling(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.s.config().Limits.AuthorFollowUps = 3
	f.fakeDelivery(refusedThenCleanDelivery{deliveryHarness{
		"c": "printf 'resolved\n' > a.txt",
		"d": "printf 'repair\n' > repair.txt",
	}, new(int)})
	f.s.setSlots(1)
	f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
	f.approvedPR(write(t, "a.txt"))
	f.repo.Commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")

	ctx := context.Background()
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	if err := f.s.appendAttempt(ctx, nil, 7, decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h0"), decidetest.WithStarted(started))); err != nil {
		t.Fatal(err)
	}
	f.postDrafts(started, named(filingtest.TableDraft(), "one", "One"), named(filingtest.BudgetDraft(), "two", "Two"), named(filingtest.TableDraft(), "three", "Three"))
	o, err := f.s.reader.Read(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}

	if err := runRebase(f.s, ctx, jobOf(o), o, decide.Action{}); err != nil {
		t.Fatal(err)
	}

	if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome != ledger.OutcomeDone || fixer.Rounds != 2 || fixer.Head == "" {
		t.Errorf("fixer %+v; want done in 2 rounds with its fix pushed", fixer)
	}
}
