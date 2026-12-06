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
	f.s.cfg.Models, f.s.cfg.Roles = independenceConfig()
	f.s.cfg.Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.s.cfg.Limits.AuthorFollowUps = 3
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
		f, _ := newImplementer(t, designResult(t, want...))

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
		if got, w := marshal(t, comments[0].Drafts), marshal(t, want); got != w {
			t.Errorf("recorded drafts\n%s\nwant\n%s", got, w)
		}
		if body := f.state().PRBody; !strings.HasPrefix(body, "Refs #7.") || strings.Contains(body, "Closes #7") {
			t.Errorf("pull request body %q, want a reference that does not close", body)
		}
	})

	t.Run("without follow-ups", func(t *testing.T) {
		f, _ := newImplementer(t, designResult(t))

		if err := f.runAuthor(); err != nil {
			t.Fatal(err)
		}

		if f.lastAttempt(config.RoleImplementer).Head == "" || len(f.draftComments()) != 0 {
			t.Errorf("ledger %q, %d drafts comments; want a head and no comment", f.outcomes(), len(f.draftComments()))
		}
		if body := f.state().PRBody; !strings.HasPrefix(body, "Refs #7.") || strings.Contains(body, "Closes #7") {
			t.Errorf("pull request body %q, want a reference that does not close", body)
		}
	})
}

// Wrong implementations: truncating the result to the cap, accepting four, or
// checking the cap only at merge.
func TestFollowUpsOverTheCapGoBackInTheTurn(t *testing.T) {
	four := []draft{leaseDraft(), tableDraft(), budgetDraft(), named(leaseDraft(), "extra-thing", "Extra")}
	three := four[:3]
	f, h := newImplementer(t, designResult(t, four...), designResult(t, three...))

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
	f.edit(func(st *ghState) { st.Comments = map[int][]github.Comment{} })
	f.approve(head)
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

			got, err := f.s.followUpsInForce(f.state().Comments[7], Ledger{Attempts: tt.attempts})
			if err != nil {
				t.Fatal(err)
			}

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
			f.s.cfg.Models, f.s.cfg.Roles = independenceConfig()
			f.s.cfg.Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
			f.s.cfg.Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			f.s.cfg.Limits.AuthorFollowUps = 3
			f.fakeDelivery(followUpDelivery{deliveryHarness{
				"c": "printf 'resolved\n' > a.txt",
				"d": tc.fix,
			}})
			f.s.cfg.Slots = 1
			f.s.cfg.Commands.Check = []string{"bash", "-ec", "if [ ! -e .checked ]; then : > .checked; exit 1; fi"}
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
