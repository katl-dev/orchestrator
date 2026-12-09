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

func (f *fixture) lastAttempt(role string) Attempt {
	f.t.Helper()
	for _, a := range slices.Backward(f.ledger()) {
		if a.Role == role {
			return a
		}
	}
	f.t.Fatalf("no %s attempt in %q", role, f.outcomes())
	return Attempt{}
}

// Wrong implementations: follow-ups that are not recorded, keyed to anything
// but the attempt, a comment posted for an attempt with none, and a pull
// request that closes the issue.
func TestImplementerResultRecordsItsFollowUps(t *testing.T) {
	want := []draft{leaseDraft(), tableDraft()}

	t.Run("with follow-ups", func(t *testing.T) {
		f, _ := newImplementer(t, mustJSON(implementerDone("Update the leases", templateDraftsForTest(want))))

		if err := f.runAuthor(); err != nil {
			t.Fatal(err)
		}

		attempt := f.lastAttempt(config.RoleImplementer)
		if attempt.Outcome != outcomeDone || attempt.Head == "" {
			t.Fatalf("ledger %q, want a done implementer attempt that pushed a head", f.outcomes())
		}
		comments := f.draftComments()
		if len(comments) != 1 || !comments[0].Started.Equal(attempt.Started) {
			t.Fatalf("drafts comments %+v, want one keyed to the attempt started %v", comments, attempt.Started)
		}
		for i := range want {
			want[i].Areas, want[i].BlockedBy, want[i].Blocks = []string{}, []int{}, []int{}
		}
		if got, w := marshal(t, comments[0].Drafts), marshal(t, want); got != w {
			t.Errorf("recorded drafts\n%s\nwant\n%s", got, w)
		}
		if body := f.state().PRBody; !strings.HasSuffix(body, "\n\nKindling-Refs: #7\n") || strings.Contains(body, "Closes #7") {
			t.Errorf("pull request body %q, want a reference that does not close", body)
		}
	})

	t.Run("without follow-ups", func(t *testing.T) {
		f, _ := newImplementer(t, mustJSON(implementerDone("Update the leases", nil)))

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

// Wrong implementations: truncating the result to the cap, accepting four, or
// checking the cap only at merge.
func TestFollowUpsOverTheCapGoBackInTheTurn(t *testing.T) {
	four := []draft{leaseDraft(), tableDraft(), budgetDraft(), named(leaseDraft(), "extra-thing", "Extra")}
	three := four[:3]
	f, h := newImplementer(t, mustJSON(implementerDone("Update the leases", templateDraftsForTest(four))),
		mustJSON(implementerDone("Update the leases", templateDraftsForTest(three))))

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
	f.edit(func(st *ghState) { st.Parent = 40 })
	f.record(Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcomeDone, Head: head, Started: started})
	f.postDrafts(started, leaseDraft(), tableDraft())

	f.must() // the open pull request is merged by the queue, not filed from
	if f.writes("POST issues") != 0 || !merged(f.state()) {
		t.Fatalf("filed before the merge: %q", f.state().Writes)
	}

	// The first pass files the issues, then fails reading the parents back, so the
	// repeats must find what it filed instead of filing again.
	f.edit(func(st *ghState) { st.PR.State, st.PR.Merged, st.HideParent = "closed", true, 40 })
	if err := f.reconcile(); err == nil {
		t.Fatal("reconcile succeeded though no parent could be read back")
	}
	if f.state().Issue.State != "open" {
		t.Fatal("the issue closed before the follow-ups were read back")
	}
	f.edit(func(st *ghState) { st.HideParent = 0 })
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
	for _, i := range created {
		o, err := f.s.originOf(i)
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
	closing := f.commentsOn(7, markerPrefix(kindClosing))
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
	mergedDesign(f, Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcomeDone, Head: "h1", Started: started})

	f.must()
	f.must()

	if st := f.state(); st.Issue.State != "closed" || st.Issue.StateReason != "completed" {
		t.Errorf("issue is %s (%s), want closed as completed", st.Issue.State, st.Issue.StateReason)
	}
	if len(f.created()) != 0 || len(f.commentsOn(7, markerPrefix(kindClosing))) != 1 || len(f.statements()) != 0 {
		t.Errorf("%d filed, %d closing comments, %d statements; want 0, 1, 0", len(f.created()), len(f.commentsOn(7, markerPrefix(kindClosing))), len(f.statements()))
	}
}

// Wrong implementation: filing on any closed pull request.
func TestClosedUnmergedPullRequestFilesNothing(t *testing.T) {
	f := newFiling(t)
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	f.record(Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcomeDone, Head: "h1", Started: started})
	f.postDrafts(started, leaseDraft())
	f.edit(func(st *ghState) {
		pr := &github.PR{Number: 70, State: "closed"}
		pr.Head.Ref, pr.Head.SHA = branchName(7), "h1"
		st.PR = pr
	})

	if got := f.next(); got.kind == actFileDrafts {
		t.Fatalf("next = %v (%s) for a pull request closed unmerged", got.kind, got.reason)
	}
	f.must()

	if len(f.created()) != 0 || f.state().Issue.State != "open" || len(f.commentsOn(7, markerPrefix(kindClosing))) != 0 {
		t.Errorf("%d filed, issue %s, %d closing comments; want none filed, open, no closing comment", len(f.created()), f.state().Issue.State, len(f.commentsOn(7, markerPrefix(kindClosing))))
	}
}

// Wrong implementations: the union of every attempt's drafts, a fixer that
// replaces the set, and indexes that are not shifted past what precedes them.
func TestOnlyTheFollowUpsInForceAreFiled(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 5, h, 0, 0, 0, time.UTC) }
	impl := func(h int, head string) Attempt {
		return Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: head, Started: at(h)}
	}
	fix := func(h int, head string) Attempt {
		return Attempt{Role: config.RoleFixer, Outcome: outcomeDone, Head: head, Started: at(h)}
	}
	a, b, c, d := named(leaseDraft(), "a", "A"), named(tableDraft(), "b", "B"), named(budgetDraft(), "c", "C"), named(leaseDraft(), "d", "D")
	d.After = []int{1}
	b.After = []int{1}

	tests := []struct {
		name     string
		attempts []Attempt
		posted   map[int][]draft // by the hour the attempt started
		want     []string        // key and after, per draft
	}{
		{"a later implementer replaces the set", []Attempt{impl(9, "h0"), impl(10, "h1")}, map[int][]draft{9: {a}, 10: {c}}, []string{"c[]"}},
		{"a later implementer without a comment leaves nothing", []Attempt{impl(9, "h0"), impl(10, "h1")}, map[int][]draft{9: {a}}, nil},
		{"an implementer without a head is not in force", []Attempt{impl(9, "h0"), {Role: config.RoleImplementer, Outcome: outcomeChecksFailed, Started: at(10)}}, map[int][]draft{9: {a}, 10: {c}}, []string{"a[]"}},
		{"a fixer adds to the set and its indexes are shifted", []Attempt{impl(9, "h0"), fix(10, "h1")}, map[int][]draft{9: {a, b}, 10: {c, d}}, []string{"a[]", "b[1]", "c[]", "d[3]"}},
		{"a fixer without a head is not filed", []Attempt{impl(9, "h0"), fix(10, "")}, map[int][]draft{9: {a}, 10: {c}}, []string{"a[]"}},
		{"a fixer before the implementer is dropped with the set it joined", []Attempt{fix(9, "h0"), impl(10, "h1")}, map[int][]draft{9: {a}, 10: {c}}, []string{"c[]"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			for h, drafts := range tt.posted {
				f.postDrafts(at(h), drafts...)
			}

			f.record(tt.attempts...)
			got := f.document().followUpsInForce()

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
		Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "authored", Started: at(9)},
		Attempt{Role: "kindling", Outcome: outcomeRebased, From: "authored", Head: "rebased"},
		Attempt{Role: config.RoleFixer, Outcome: outcomeDone, From: "rebased", Head: "fixed", Started: at(10)},
		Attempt{Role: config.RoleFixer, Outcome: outcomeDone, From: "unrelated", Head: "other-fix", Started: at(11)},
		Attempt{Role: config.RoleFixer, Outcome: outcomeDone, From: "fixed", Head: "h1", Started: at(12)},
		Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "h1", Unchanged: true, Started: at(13)},
		Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "newer", Started: at(14)},
	)
	a, b, c := leaseDraft(), tableDraft(), budgetDraft()
	d := named(leaseDraft(), "renew-leases", "Renew expiring leases")
	d.Body = formBody("Extend leases that are still used.", "a used lease gets extended before it expires.")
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
	for _, issue := range f.created() {
		titles = append(titles, issue.Title)
	}
	if !slices.Equal(titles, []string{a.Title, b.Title, c.Title, d.Title}) ||
		!slices.Equal(f.state().Edges[103], []int{102}) || f.state().Issue.State != "closed" {
		t.Fatalf("filed %q, dependencies %v, source %s", titles, f.state().Edges, f.state().Issue.State)
	}
}

// An unrecorded ordinary head can file its own review even while a
// replacement plan is pending. A release only acknowledges unassigned drafts
// for that head and cannot file them or file the review a second time.
func TestUnrecordedMergedHeadFilesItsReviewBeforeAnyHandoff(t *testing.T) {
	for _, name := range []string{"no earlier follow-ups", "earlier follow-ups"} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
			mergedDesign(f,
				Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "older", Started: started},
				Attempt{Role: config.RoleTriager, Outcome: outcomeTriaged, Triage: &Triage{Action: triageRedo}},
				Attempt{Role: "kindling", Outcome: outcomeReplanned, Replan: &replanCompletion{}},
			)
			f.postReview("h1", followUpAt("a.go", 1, tableDraft()))
			f.postReview("later", followUpAt("b.go", 1, budgetDraft()))
			hasDrafts := name == "earlier follow-ups"
			if hasDrafts {
				f.postDrafts(started, leaseDraft())
			}

			f.must()
			f.must()
			if filed := f.created(); len(filed) != 1 || filed[0].Title != tableDraft().Title {
				t.Fatalf("filed %+v, want only the review of the merged head", filed)
			}
			if hasDrafts {
				st := f.state()
				if !st.Issue.HasLabel(labelActionNeeded) || st.Issue.State != "open" ||
					len(f.statements()) != 1 || !strings.Contains(f.statements()[0], leaseDraft().Key) {
					t.Fatalf("unassigned follow-up was not handed over: %q", st.Writes)
				}
				f.removeLabel(labelActionNeeded)
				f.must()
				f.must()
				f.must()
			}
			if st := f.state(); st.Issue.State != "closed" || st.Issue.HasLabel(labelActionNeeded) ||
				f.writes("POST issues") != 1 || f.writes("PATCH issues/7") != 1 {
				t.Fatalf("issue did not close after filing the review once: %q", st.Writes)
			}
		})
	}
}

// Wrong implementation: validating a fixer's drafts without the set they join,
// which would be refused only at merge.
func TestFixerMayNotReuseAKeyInForce(t *testing.T) {
	f := newFiling(t)
	kept := []draft{leaseDraft()}

	report, err := f.s.checkResultDrafts(context.Background(), 7, config.RoleFixer, []draft{named(tableDraft(), "lease-parser", "Render")}, 3, kept)
	if err != nil || !strings.Contains(report, "lease-parser") {
		t.Errorf("reused key: report %q, err %v; want one naming the key", report, err)
	}
	if report, err := f.s.checkResultDrafts(context.Background(), 7, config.RoleFixer, []draft{tableDraft()}, 3, kept); report != "" || err != nil {
		t.Errorf("fresh key: report %q, err %v", report, err)
	}
}

// followUpDelivery is deliveryHarness whose agents end their turn with a result
// that carries one follow-up.
type followUpDelivery struct{ deliveryHarness }

func (h followUpDelivery) Decode(stream io.Reader, emit func(agent.Event) error) error {
	inner := h.deliveryHarness
	return inner.Decode(stream, func(e agent.Event) error {
		if e.Kind == agent.EventResult {
			drafts, err := json.Marshal([]draft{leaseDraft()})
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
			f.s.config().Slots = 1
			f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
			f.approvedPR(write(t, "a.txt"))
			f.repo.commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")

			ctx := context.Background()
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.s.rebaseJob(ctx, o, action{}); err != nil {
				t.Fatal(err)
			}

			fixer := f.lastAttempt(config.RoleFixer)
			if fixer.Outcome != outcomeDone {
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
func (f *fixture) postReview(head string, findings ...Finding) {
	f.t.Helper()
	f.seedReview(Review{Head: head, Verdict: outcomeApprove, Profile: "codex/sol/medium", Findings: findings})
}

func (f *fixture) seedReview(value Review) {
	shown := display{Destination: 70, Marker: keyMarker(kindReview, fmt.Sprintf("seed-%d", len(f.postedReviews()))), Body: renderReview(value)}
	f.edit(func(st *ghState) { shown.setAddress(st.comment(70, "me", shown.text())) })
	f.seed(func(d *issueDocument) {
		d.editPR(70, func(p *pullRequestRecords) {
			p.Reviews = append(p.Reviews, displayRecord[Review]{Value: value, Display: shown})
		})
	})
}

// mergedWithAuthorFollowUp makes issue 7 a task under epic 40 whose pull request
// merged at head h1 after an implementer attempt with one follow-up.
func mergedWithAuthorFollowUp(t *testing.T) *fixture {
	t.Helper()
	f := newFiling(t)
	f.addEpic(40)
	f.edit(func(st *ghState) {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.Ref, pr.Head.SHA = branchName(7), "h1"
		st.PR, st.Parent = pr, 40
	})
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	f.record(Attempt{Role: config.RoleImplementer, Profile: "claude/sonnet/medium", Outcome: outcomeDone, Head: "h1", Started: started})
	f.postDrafts(started, leaseDraft())
	return f
}

// Wrong implementations: filing the nit, filing the review's follow-ups apart
// from the author's or twice, and filing on an unmerged close.
func TestReviewFollowUpsAreFiledOnceAtMergeWithTheAuthors(t *testing.T) {
	t.Run("merged", func(t *testing.T) {
		f := mergedWithAuthorFollowUp(t)
		f.postReview("h1", followUpAt("a.go", 3, tableDraft()), nitAt("a.go", 4, budgetDraft()))

		// The first pass files the issues, then fails reading the parents back, so
		// the repeats must find what it filed instead of filing again.
		f.edit(func(st *ghState) { st.HideParent = 40 })
		if err := f.reconcile(); err == nil {
			t.Fatal("reconcile succeeded though no parent could be read back")
		}
		f.edit(func(st *ghState) { st.HideParent = 0 })
		f.must()
		f.must()

		created := f.created()
		if len(created) != 2 {
			t.Fatalf("%d issues filed: %+v, want the author's and the review's", len(created), created)
		}
		for _, i := range created {
			if o, err := f.s.originOf(i); err != nil || o == nil || o.For != 70 {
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
		if got := len(f.commentsOn(7, markerPrefix(kindClosing))); got != 1 {
			t.Errorf("%d closing comments, want 1", got)
		}
	})

	t.Run("closed unmerged", func(t *testing.T) {
		f := mergedWithAuthorFollowUp(t)
		f.postReview("h1", followUpAt("a.go", 3, tableDraft()))
		f.edit(func(st *ghState) { st.PR.Merged = false })

		f.must()

		if len(f.created()) != 0 || f.state().Issue.State != "open" {
			t.Errorf("%d filed, issue %s; want none filed and the issue open", len(f.created()), f.state().Issue.State)
		}
	})
}

// A reviewer's key references must become the filed parent, acceptance line
// and dependency links. This rejects filing by position in the merged batch
// when the author's drafts precede the reviewer's.
func TestReviewTemplateFollowUpsFileTheirEpicAndLinksAtMerge(t *testing.T) {
	ups := linkedTemplateFollowUps()
	h := &scriptedReviewer{results: []string{mustJSON(reviewerTemplateResult{
		Verdict: outcomeApprove, Summary: "The change passes review.",
		Findings: []templateFinding{}, FollowUps: ups,
	})}}
	f, head := followUpReviewFixture(t, h, false)
	f.edit(func(st *ghState) { st.Issue.ID = 7000 })
	f.add(github.Issue{Number: 8, Title: "Ship the release"})
	f.addEpic(9)
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	f.record(Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: head, Started: started})
	f.postDrafts(started, leaseDraft())

	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	if f.writes("POST issues") != 0 {
		t.Fatal("review filed issues before the merge")
	}
	f.edit(func(st *ghState) { st.PR.State, st.PR.Merged = "closed", true })
	f.must()

	filed := map[string]github.Issue{}
	for _, issue := range f.created() {
		o, err := f.s.originOf(issue)
		if err != nil || o == nil || o.For != 70 {
			t.Fatalf("issue #%d has origin %+v, %v, want a draft of PR #70", issue.Number, o, err)
		}
		filed[o.Key] = issue
	}
	epic, task, spike := filed["parent-epic"], filed["accept-it"], filed["under-issue"]
	if len(filed) != 4 || !isEpic(epic) || !task.HasLabel("area/x") || !acceptsRE(epic.Number).MatchString(task.Body) {
		t.Fatalf("filed %+v, want the author's task and the review's epic, acceptance task and spike", filed)
	}
	if f.parentOf(task.Number) != epic.Number || f.parentOf(spike.Number) != 9 {
		t.Error("filed task and spike did not inherit their specified parents")
	}
	state := f.state()
	if !slices.Contains(state.Edges[task.Number], epic.Number) || !slices.Contains(state.Edges[task.Number], 7) ||
		!slices.Contains(state.Edges[8], task.Number) {
		t.Errorf("filed links = %v, want #%d blocked by #%d and #7, and #8 blocked by #%d", state.Edges, task.Number, epic.Number, task.Number)
	}
	if state.Issue.State != "closed" {
		t.Error("the merged pull request's issue stayed open after filing")
	}
}

// Wrong implementations: the union of the reviews' follow-ups, and the last
// review whatever its head.
func TestOnlyTheLastReviewOfTheMergedHeadIsFiled(t *testing.T) {
	x, y, z := named(leaseDraft(), "x", "X"), named(tableDraft(), "y", "Y"), named(budgetDraft(), "z", "Z")
	review := func(head string, d draft) Review {
		return Review{Head: head, Findings: []Finding{followUpAt("a.go", 1, d)}}
	}
	merged := func(head string) observed {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.SHA = head
		return observed{pr: pr}
	}
	keys := func(o observed) []string {
		var k []string
		for _, d := range reviewFollowUps(o) {
			k = append(k, d.Key)
		}
		return k
	}

	tests := []struct {
		name    string
		reviews []Review
		head    string
		want    []string
	}{
		{"the last of the merged head", []Review{review("h0", x), review("h1", y), review("h1", z)}, "h1", []string{"z"}},
		{"reviews of an earlier head only", []Review{review("h1", y)}, "h2", nil},
		{"a review carried to the merged head", []Review{review("h0", x), review("h1", y)}, "h1", []string{"y"}},
		{"no review", nil, "h1", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			o := merged(tt.head)
			o.reviews = tt.reviews
			if got := keys(o); !slices.Equal(got, tt.want) {
				t.Errorf("filed %q, want %q", got, tt.want)
			}
		})
	}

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

// Wrong implementations: counting only a fixer's own drafts against the cap,
// which lets the set in force outgrow what an implementer may return whole, and
// counting the set in force against an implementer's replacement of it.
func TestFixerMayNotTakeTheSetInForceOverTheCap(t *testing.T) {
	f := newFiling(t)
	ctx := context.Background()
	kept := []draft{leaseDraft(), named(tableDraft(), "second", "Second"), named(tableDraft(), "third", "Third")}
	extra := named(tableDraft(), "fourth", "Fourth")

	report, err := f.s.checkResultDrafts(ctx, 7, config.RoleFixer, []draft{extra}, 3, kept)
	if err != nil || !strings.Contains(report, "the limit is 3") {
		t.Errorf("fixer over the cap: report %q, err %v; want a refusal naming the limit", report, err)
	}
	if report, err := f.s.checkResultDrafts(ctx, 7, config.RoleFixer, []draft{extra}, 3, kept[:2]); report != "" || err != nil {
		t.Errorf("fixer reaching the cap: report %q, err %v; want it accepted", report, err)
	}
	// An implementer returns the whole set in force, which the fixer's cap keeps within the limit.
	whole := append(slices.Clone(kept[:2]), extra)
	if report, err := f.s.checkResultDrafts(ctx, 7, config.RoleImplementer, whole, 3, nil); report != "" || err != nil {
		t.Errorf("implementer returning the set in force: report %q, err %v; want it accepted", report, err)
	}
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
	f.s.config().Slots = 1
	f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
	f.approvedPR(write(t, "a.txt"))
	f.repo.commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")

	ctx := context.Background()
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	if err := f.s.appendAttempt(ctx, 7, Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "h0", Started: started}); err != nil {
		t.Fatal(err)
	}
	f.postDrafts(started, named(tableDraft(), "one", "One"), named(budgetDraft(), "two", "Two"), named(tableDraft(), "three", "Three"))

	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(o.followUps) != 3 {
		t.Fatalf("%d follow-ups in force, want the 3 seeded", len(o.followUps))
	}
	if err := f.s.rebaseJob(ctx, o, action{}); err != nil {
		t.Fatal(err)
	}

	if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome == outcomeDone || fixer.Head != "" {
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
			drafts := []draft{}
			if *h.results == 2 {
				drafts = append(drafts, leaseDraft())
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
	f.s.config().Slots = 1
	f.s.config().Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
	f.approvedPR(write(t, "a.txt"))
	f.repo.commit("main", map[string]string{"a.txt": "main\n", ".gitignore": ".checked\n"}, "move base")

	ctx := context.Background()
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	if err := f.s.appendAttempt(ctx, 7, Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "h0", Started: started}); err != nil {
		t.Fatal(err)
	}
	f.postDrafts(started, named(tableDraft(), "one", "One"), named(budgetDraft(), "two", "Two"), named(tableDraft(), "three", "Three"))
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}

	if err := f.s.rebaseJob(ctx, o, action{}); err != nil {
		t.Fatal(err)
	}

	if fixer := f.lastAttempt(config.RoleFixer); fixer.Outcome != outcomeDone || fixer.Rounds != 2 || fixer.Head == "" {
		t.Errorf("fixer %+v; want done in 2 rounds with its fix pushed", fixer)
	}
}
