package filing_test

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Filing under the named parents: an implementation that files every draft
// under the source's parent leaves the second and third elsewhere, and one that
// labels an epic without setting its type leaves Type empty.
func TestFiledUnderNamedParent(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.addEpic(30)
	f.edit(func(st *githubtest.State) { st.Parent = 30 })
	epic := issue.Draft{Key: "scheduler", Title: "Deliver the scheduler rewrite", Kind: issue.DraftEpic, Body: filingtest.FormBody("Rewrite the scheduler so every slot is accounted for.", "every slot is accounted for.")}
	second, third := filingtest.LeaseDraft(), filingtest.TableDraft()
	second.ParentDraft, third.Parent = 1, 20

	got := f.mustFile(epic, second, third)

	e, a, b := got[0].Issue, got[1].Issue, got[2].Issue
	st := f.state().View(e.Number)
	if st.Type == nil || st.Type.Name != issue.TypeEpic || !st.HasLabel(issue.LabelEpic) {
		t.Errorf("epic %+v", st)
	}
	if f.parentOf(e.Number) != 30 || f.parentOf(a.Number) != e.Number || f.parentOf(b.Number) != 20 {
		t.Errorf("parents of %d, %d, %d: %d, %d, %d", e.Number, a.Number, b.Number, f.parentOf(e.Number), f.parentOf(a.Number), f.parentOf(b.Number))
	}
}

// A parentless design can group its tasks. Using the source's parent for
// ParentDraft would leave both tasks unparented.
func TestFileEpicDraftAndItsTasks(t *testing.T) {
	for name, parent := range map[string]int{"top level": 0, "child epic": 20} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t, "kind/design")
			f.addEpic(20)
			epic := issue.Draft{
				Key:    "scheduler",
				Title:  "Deliver the scheduler rewrite",
				Kind:   issue.DraftEpic,
				Parent: parent,
				Body:   filingtest.FormBody("Rewrite the scheduler so every slot is accounted for.", "every slot is accounted for."),
			}
			first, second := filingtest.LeaseDraft(), filingtest.TableDraft()
			first.ParentDraft, second.ParentDraft = 1, 1

			got := f.mustFile(epic, first, second)
			state := f.state()
			again := f.mustFile(epic, first, second)
			replayed := f.state()

			for k, wantParent := range []int{parent, got[0].Issue.Number, got[0].Issue.Number} {
				n := got[k].Issue.Number
				before, after := f.gh.ParentOf(state.View(n)), f.gh.ParentOf(replayed.View(n))
				if before != wantParent || after != wantParent {
					t.Errorf("parent of #%d before and after repeat = %d, %d, want %d", n, before, after, wantParent)
				}
				if other := again[k].Issue.Number; other != n {
					t.Errorf("repeated draft %d stands for #%d, want #%d", k+1, other, n)
				}
			}
			if before, after := len(state.All()), len(replayed.All()); after != before {
				t.Errorf("issue count after repeat = %d, want %d", after, before)
			}
		})
	}
}

// A draft that names no parent goes under the source's parent, and has none when
// the source has none.
func TestFiledUnderSourceParent(t *testing.T) {
	for name, parent := range map[string]int{"with a parent": 30, "without": 0} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			f.addEpic(30)
			f.edit(func(st *githubtest.State) { st.Parent = parent })

			got := f.mustFile(filingtest.LeaseDraft())

			if p := f.parentOf(got[0].Issue.Number); p != parent {
				t.Errorf("parent = %d, want %d", p, parent)
			}
			if got := f.writes("POST issues/30/sub_issues"); got != min(parent, 1) {
				t.Errorf("%d sub-issue writes", got)
			}
		})
	}
}

// An epic draft carries the epic type and label, a task the task labels with
// its areas, and none carries a state label.
func TestDraftLabels(t *testing.T) {
	f := newFiling(t)
	design, spike := filingtest.TableDraft(), filingtest.BudgetDraft()
	design.Kind, design.Areas = issue.DraftDesign, []string{"area/x"}
	spike.Kind = issue.DraftSpike
	task := filingtest.LeaseDraft()
	task.Areas = []string{"area/y", "area/x"}

	got := f.mustFile(task, design, spike)

	for k, want := range [][]string{
		{"area/x", "area/y", "kind/task", "kindling"},
		{"area/x", "kind/design"},
		{"kind/spike"},
	} {
		var labels []string
		for _, l := range f.state().View(got[k].Issue.Number).Labels {
			labels = append(labels, l.Name)
		}
		slices.Sort(labels)
		if !slices.Equal(labels, want) {
			t.Errorf("draft %d labels %q, want %q", k+1, labels, want)
		}
	}
}

// Anything but an open epic is refused, with no write: an implementation that
// accepts any issue as a parent files under a task.
func TestParentMustBeAnEpic(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 21, Title: "A task", Body: "Just a task"})
	f.add(github.Issue{Number: 22, Title: "A closed epic", Body: "Done", State: "closed", Type: &github.IssueType{Name: issue.TypeEpic}})
	f.add(github.Issue{Number: 23, Title: "A labelled epic", Body: "Done", Labels: []github.Label{{Name: issue.LabelEpic}}})
	byDraft, byNumber, closed, labelled := filingtest.TableDraft(), filingtest.LeaseDraft(), filingtest.BudgetDraft(), filingtest.TableDraft()
	byDraft.ParentDraft = 1
	byNumber.Parent = 21
	closed.Parent = 22
	labelled.Parent = 23
	for name, drafts := range map[string][]issue.Draft{
		"a task draft":   {filingtest.LeaseDraft(), byDraft},
		"an open task":   {byNumber},
		"a closed epic":  {closed},
		"a label only":   {labelled},
		"a later draft":  {func() issue.Draft { d := filingtest.LeaseDraft(); d.ParentDraft = 2; return d }(), filingtest.TableDraft()},
		"both parents":   {func() issue.Draft { d := filingtest.LeaseDraft(); d.Parent, d.ParentDraft = 20, 1; return d }()},
		"a missing epic": {func() issue.Draft { d := filingtest.LeaseDraft(); d.Parent = 99; return d }()},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := f.fileDrafts(drafts...)
			if !isRefusal(err) || len(f.state().Writes) != 0 {
				t.Errorf("err = %v, writes %q", err, f.state().Writes)
			}
		})
	}
}

func TestDraftFieldsAreChecked(t *testing.T) {
	f := newFiling(t)
	for name, change := range map[string]func(*issue.Draft){
		"empty key":       func(d *issue.Draft) { d.Key = "" },
		"upper-case key":  func(d *issue.Draft) { d.Key = "Lease" },
		"hyphen at start": func(d *issue.Draft) { d.Key = "-lease" },
		"long key":        func(d *issue.Draft) { d.Key = strings.Repeat("a", 65) },
		"two lines":       func(d *issue.Draft) { d.Title = "one\ntwo" },
		"empty title":     func(d *issue.Draft) { d.Title = " " },
		"empty body":      func(d *issue.Draft) { d.Body = "\n" },
		"unknown kind":    func(d *issue.Draft) { d.Kind = "bug" },
		"not an area":     func(d *issue.Draft) { d.Areas = []string{"kind/task"} },
		"later after":     func(d *issue.Draft) { d.After = []int{1} },
		"closed blocker":  func(d *issue.Draft) { d.BlockedBy = []int{50} },
	} {
		t.Run(name, func(t *testing.T) {
			f.add(github.Issue{Number: 50, State: "closed", Title: "gone", Body: "gone"})
			d := filingtest.LeaseDraft()
			change(&d)
			if _, err := f.fileDrafts(d); !isRefusal(err) || len(f.state().Writes) != 0 {
				t.Errorf("err = %v, writes %q", err, f.state().Writes)
			}
		})
	}
	t.Run("a repeated key", func(t *testing.T) {
		a, b := filingtest.LeaseDraft(), filingtest.TableDraft()
		b.Key = a.Key
		if _, err := f.fileDrafts(a, b); !isRefusal(err) || len(f.state().Writes) != 0 {
			t.Errorf("err = %v, writes %q", err, f.state().Writes)
		}
	})
}

// Reject linking the completed blocker, losing either open link, and writing
// the issue or its links again on replay.
func TestFilingWithCompletedBlocker(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 27, State: "closed", StateReason: "completed"})
	f.add(github.Issue{Number: 28})
	f.add(github.Issue{Number: 67})
	d := filingtest.LeaseDraft()
	d.BlockedBy, d.Blocks = []int{27, 28}, []int{67}

	n := f.mustFile(d)[0].Issue.Number
	st := f.state()
	if got := st.Edges[n]; !slices.Equal(got, []int{28}) {
		t.Errorf("#%d blocked by %v, want #28 only", n, got)
	}
	if got := st.Edges[67]; !slices.Equal(got, []int{n}) {
		t.Errorf("#67 blocked by %v, want #%d", got, n)
	}
	if f.writes("POST issues") != 1 || f.writes(fmt.Sprintf("POST issues/%d/dependencies/blocked_by", n)) != 1 ||
		f.writes("POST issues/67/dependencies/blocked_by") != 1 {
		t.Errorf("want one issue and two link writes, got %q", st.Writes)
	}

	f.mustFile(d)
	if got := f.state().Writes; !slices.Equal(got, st.Writes) {
		t.Errorf("replay changed writes from %q to %q", st.Writes, got)
	}
}

// Reject treating any closed reference as a satisfied prerequisite.
func TestFilingRefusesInvalidBlocker(t *testing.T) {
	for _, tt := range []struct {
		name    string
		blocker github.Issue
	}{
		{"not planned", github.Issue{Number: 27, State: "closed", StateReason: "not_planned"}},
		{"duplicate", github.Issue{Number: 27, State: "closed", StateReason: "duplicate"}},
		{"no reason", github.Issue{Number: 27, State: "closed"}},
		{"pull request", github.Issue{Number: 27, State: "closed", StateReason: "completed", PullRequest: &github.IssuePR{}}},
		{"missing", github.Issue{}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			if tt.blocker.Number != 0 {
				f.add(tt.blocker)
			}
			f.add(github.Issue{Number: 28})
			f.add(github.Issue{Number: 67})
			d := filingtest.LeaseDraft()
			d.BlockedBy, d.Blocks = []int{27, 28}, []int{67}

			_, err := f.fileDrafts(d)
			if !isRefusal(err) || len(f.state().Writes) != 0 {
				t.Errorf("err = %v, writes %q", err, f.state().Writes)
			}
		})
	}
}

// Reject accepting a completed issue as a dependant or parent, even when it
// has already been accepted as a blocker in the same batch.
func TestFilingRefusesCompletedDependantOrParent(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 27, State: "closed", StateReason: "completed", Type: &github.IssueType{Name: issue.TypeEpic}})
	blocker, dependant, parent := filingtest.LeaseDraft(), filingtest.TableDraft(), filingtest.BudgetDraft()
	blocker.BlockedBy = []int{27}
	dependant.Blocks = []int{27}
	parent.Parent = 27
	both := dependant
	both.BlockedBy = []int{27}
	for _, tt := range []struct {
		name, field string
		drafts      []issue.Draft
	}{
		{"dependant", "blocks", []issue.Draft{dependant}},
		{"parent", "parent", []issue.Draft{parent}},
		{"cached dependant", "blocks", []issue.Draft{both}},
		{"cached parent", "parent", []issue.Draft{blocker, parent}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := f.fileDrafts(tt.drafts...)
			if !isRefusal(err) || !strings.Contains(err.Error(), ", "+tt.field+": #27") || len(f.state().Writes) != 0 {
				t.Errorf("err = %v, want refusal about %s #27, writes %q", err, tt.field, f.state().Writes)
			}
		})
	}
}

// A failure at any write, whether or not it took effect, and a repeat end with
// one issue per draft carrying every label, parent and link. An implementation
// that looks only at open issues or at titles, or that parents and links only
// in the pass that created the issue, leaves one of them out.
func TestFilingSurvivesARestart(t *testing.T) {
	batch := func() []issue.Draft {
		a, b, c := filingtest.LeaseDraft(), filingtest.TableDraft(), filingtest.BudgetDraft()
		a.Areas, a.Blocks = []string{"area/a"}, []int{40}
		b.Areas, b.After, b.Blocks = []string{"area/b"}, []int{1}, []int{40}
		c.Areas, c.After, c.Blocks, c.BlockedBy = []string{"area/c"}, []int{2}, []int{41}, []int{42}
		return []issue.Draft{a, b, c}
	}
	setup := func(t *testing.T) *fixture {
		f := newFiling(t)
		f.addEpic(30)
		f.add(github.Issue{Number: 40, Title: "Forty", Body: "Wait for the first drafts"})
		f.add(github.Issue{Number: 41, Title: "Forty-one", Body: "Wait for the last draft"})
		f.add(github.Issue{Number: 42, Title: "Forty-two", Body: "Blocks the last draft"})
		f.edit(func(st *githubtest.State) { st.Parent = 30 })
		return f
	}
	clean := setup(t)
	clean.mustFile(batch()...)
	total := len(clean.state().Writes)
	if total != 3+3+6 {
		t.Fatalf("a clean pass made %d writes: %q", total, clean.state().Writes)
	}

	for at := 1; at <= total; at++ {
		for _, lost := range []bool{false, true} {
			t.Run(strconv.Itoa(at)+" lost="+strconv.FormatBool(lost), func(t *testing.T) {
				f := setup(t)
				f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = at, lost })
				if _, err := f.fileDrafts(batch()...); err == nil {
					t.Fatalf("write %d did not fail: %q", at, f.state().Writes)
				}
				got := f.mustFile(batch()...)
				written := len(f.state().Writes)
				f.mustFile(batch()...)

				st := f.state()
				if len(st.Writes) != written {
					t.Errorf("a third pass wrote %q", st.Writes[written:])
				}
				if len(f.created()) != 3 {
					t.Fatalf("%d issues filed: %+v", len(f.created()), f.created())
				}
				for k, area := range []string{"area/a", "area/b", "area/c"} {
					i := st.View(got[k].Issue.Number)
					if !i.HasLabel(area) || !i.HasLabel(issue.LabelTask) || f.parentOf(i.Number) != 30 {
						t.Errorf("draft %d: labels %v, parent %d", k+1, i.Labels, f.parentOf(i.Number))
					}
				}
				a, b, c := got[0].Issue.Number, got[1].Issue.Number, got[2].Issue.Number
				for waiting, blockers := range map[int][]int{40: {a, b}, 41: {c}, b: {a}, c: {b, 42}} {
					if got := slices.Sorted(slices.Values(st.Edges[waiting])); !slices.Equal(got, slices.Sorted(slices.Values(blockers))) {
						t.Errorf("#%d blocked by %v, want %v", waiting, got, blockers)
					}
				}
			})
		}
	}
}

// Matching a named prerequisite or dependant would lose the distinct work and
// could make the existing issue wait on its own dependant. Reject a filter
// that excludes only one link direction or discards a match after scoring,
// overlooking another strong match in the remaining corpus.
func TestDraftIsNotMatchedToItsLinkedIssue(t *testing.T) {
	a, b := filingtest.LeaseDraft(), filingtest.TableDraft()
	a.BlockedBy = []int{50, 51}
	b.Blocks = []int{60}
	t.Run("new issues", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: a.Title, Body: a.Body})
		f.add(github.Issue{Number: 51, Title: "Verify signatures", Body: "Check cryptographic signatures"})
		f.add(github.Issue{Number: 60, Title: b.Title, Body: b.Body})
		f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{51: {50}} })

		got := f.mustFile(a, b)

		st := f.state()
		if got[0].Matched || got[1].Matched || f.writes("POST issues") != 2 {
			t.Fatalf("standing %+v, writes %q", got, st.Writes)
		}
		if blockers := slices.Sorted(slices.Values(st.Edges[got[0].Issue.Number])); !slices.Equal(blockers, []int{50, 51}) {
			t.Errorf("#%d blocked by %v", got[0].Issue.Number, blockers)
		}
		if !slices.Contains(st.Edges[60], got[1].Issue.Number) {
			t.Errorf("#60 blocked by %v, want #%d", st.Edges[60], got[1].Issue.Number)
		}
		for _, n := range []int{50, 60} {
			if comments := f.commentsOn(n, issue.MarkerPrefix(issue.KindDraft)); len(comments) != 0 {
				t.Errorf("#%d draft comments %q", n, comments)
			}
		}
	})
	t.Run("another strong match", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: a.Title, Body: a.Body})
		f.add(github.Issue{Number: 51, Title: "Verify signatures", Body: "Check cryptographic signatures"})
		f.add(github.Issue{Number: 52, Title: "Handle " + a.Title, Body: a.Body})
		f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{51: {50}} })

		got := f.mustFile(a)

		if !got[0].Matched || got[0].Issue.Number != 52 || f.writes("POST issues") != 0 {
			t.Fatalf("standing %+v, writes %q", got[0], f.state().Writes)
		}
		if blockers := slices.Sorted(slices.Values(f.state().Edges[52])); !slices.Equal(blockers, []int{50, 51}) {
			t.Errorf("#52 blocked by %v", blockers)
		}
	})
	t.Run("completed prerequisite", func(t *testing.T) {
		f := newFiling(t)
		d := filingtest.LeaseDraft()
		d.BlockedBy = []int{50}
		closed := time.Now().Add(-24 * time.Hour)
		f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, State: "closed", StateReason: "completed", ClosedAt: &closed})

		got := f.mustFile(d)

		if got[0].Matched || f.writes("POST issues") != 1 {
			t.Fatalf("standing %+v, writes %q", got[0], f.state().Writes)
		}
		if body := f.issue(got[0].Issue.Number).Body; strings.Contains(body, "This resembles #50") {
			t.Errorf("body reports resemblance to its prerequisite: %q", body)
		}
	})
}

// Only recent closed issues count: an implementation that compares with every
// closed issue refuses to file again what was fixed long ago.
func TestOldClosedIssueIsNoMatch(t *testing.T) {
	f := newFiling(t)
	d := filingtest.LeaseDraft()
	old := time.Now().Add(-60 * 24 * time.Hour)
	f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, State: "closed", ClosedAt: &old})

	got := f.mustFile(d)

	if got[0].Matched || f.writes("POST issues") != 1 {
		t.Fatalf("standing %+v, writes %q", got[0], f.state().Writes)
	}
	if body := f.issue(got[0].Issue.Number).Body; strings.Contains(body, "This resembles #50") {
		t.Errorf("body reports resemblance to an issue closed long ago: %q", body)
	}
}

// Two issues repeat the draft, the weaker under the draft's parent: that one
// matches. An implementation that ignores the parent takes the better score.
func TestSameParentComparedFirst(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	stale := issue.Draft{
		Key:   "stale",
		Title: "Reject a stale head after a rebase",
		Kind:  issue.DraftTask,
		Body:  filingtest.FormBody("the checker reads the ledger and rejects a stale head after a rebase of internal/control/phase.go", "a stale head is rejected."),
	}
	f.add(github.Issue{Number: 51, Title: stale.Title, Body: stale.Body})
	f.add(github.Issue{Number: 52, Title: "Reject a stale head", Body: "checker ledger head rebase sandbox timeout budget scheduler network harness retries"})
	f.add(github.Issue{Number: 53, Title: "Other", Body: "render the status line in the terminal"})
	f.edit(func(st *githubtest.State) { st.Parents = map[int]int{52: 20} })
	stale.Parent = 20

	got := f.mustFile(stale)

	if !got[0].Matched || got[0].Issue.Number != 52 {
		t.Errorf("standing %+v", got[0])
	}
	stale.Parent = 0
	f.edit(func(st *githubtest.State) { st.Writes = nil })
	if got := f.mustFile(stale); got[0].Issue.Number != 51 {
		t.Errorf("without a parent: standing %+v", got[0])
	}
}

// An epic is compared only with epics and a task only with what is not one: an
// implementation that compares across them matches the task to the epic.
func TestTaskIsNotMatchedToItsEpic(t *testing.T) {
	d := filingtest.LeaseDraft()
	for name, parent := range map[string]int{"under the epic": 21, "under another": 20, "with none": 0} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			d := d
			f.addEpic(20)
			f.add(github.Issue{Number: 21, Title: d.Title, Body: d.Body, Type: &github.IssueType{Name: issue.TypeEpic}})
			d.Parent = parent

			got := f.mustFile(d)

			if got[0].Matched || f.writes("POST issues") != 1 {
				t.Errorf("standing %+v", got[0])
			}
		})
	}
}

// Reading only open issues or accepting only one trusted login would repeat a
// filing. Trusting every author lets outsiders suppress it.
func TestKeyAlreadyFiled(t *testing.T) {
	marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: 7, Key: "lease-parser"})
	if err != nil {
		t.Fatal(err)
	}
	d := filingtest.LeaseDraft()
	for name, tt := range map[string]struct {
		author string
		state  string
		filed  bool
	}{
		"closed":                  {"kindling-bot", "closed", false},
		"open":                    {"kindling-bot", "open", false},
		"by first trusted login":  {"a", "open", false},
		"by second trusted login": {"b", "open", false},
		"by another login":        {"other", "open", true},
		"by another login closed": {"other", "closed", true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			f.self = "kindling-bot"
			f.add(github.Issue{Number: 60, Title: "Something else", Body: "Different words entirely.\n\n" + marker, State: tt.state, User: github.User{Login: tt.author}})

			got := f.mustFile(d)

			if filed := f.writes("POST issues") == 1; filed != tt.filed || (!tt.filed && (got[0].Matched || got[0].Issue.Number != 60)) {
				t.Errorf("standing %+v, writes %q", got[0], f.state().Writes)
			}
			if len(f.state().Comments[60]) != 0 {
				t.Errorf("comments on #60: %v", f.state().Comments[60])
			}
		})
	}
	t.Run("another source", func(t *testing.T) {
		f := newFiling(t)
		other, _ := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: 8, Key: "lease-parser"})
		f.add(github.Issue{Number: 60, Title: "Something else", Body: "Different words.\n\n" + other})
		if got := f.mustFile(d); f.writes("POST issues") != 1 || got[0].Matched {
			t.Errorf("standing %+v", got[0])
		}
	})
}

// The bound is checked before any write: an implementation that checks it while
// filing opens the drafts up to it first.
func TestBatchOverTheBound(t *testing.T) {
	f := newFiling(t)
	f.cfg.Limits.FiledDrafts = 2
	batch := []issue.Draft{filingtest.LeaseDraft(), filingtest.TableDraft(), filingtest.BudgetDraft()}

	if _, err := f.fileDrafts(batch...); !isRefusal(err) || len(f.state().Writes) != 0 {
		t.Errorf("err = %v, writes %q", err, f.state().Writes)
	}
	if got := f.mustFile(batch[:2]...); len(got) != 2 || len(f.created()) != 2 {
		t.Errorf("a batch at the bound: %d standing, %d filed", len(got), len(f.created()))
	}
}

// GitHub can accept the first link without showing it to the next walk.
func TestCycleThroughAnUnseenWrite(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 8, Title: "Eight", Body: "Between"})
	f.edit(func(st *githubtest.State) { st.HideEdges = 100 })
	d := filingtest.LeaseDraft()
	d.BlockedBy, d.Blocks = []int{8}, []int{8}

	_, err := f.fileDrafts(d)

	st := f.state()
	if !isRefusal(err) || !slices.Equal(st.Hidden[100], []int{8}) || len(st.Edges[8]) != 0 {
		t.Errorf("err = %v, hidden %v, edges %v", err, st.Hidden, st.Edges)
	}
}

// An open blocker with the number of a local issue but another ID cannot be
// assumed to have that issue's dependencies, or none.
func TestEdgeWithAnUncheckableBlocker(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 8, Title: "Eight", Body: "Blocked from elsewhere"})
	f.add(github.Issue{Number: 9, Title: "Nine", Body: "Local"})
	f.edit(func(st *githubtest.State) {
		st.ForeignBlockers = map[int][]github.Issue{8: {{Number: 9, ID: 98765, State: "open", RepositoryURL: "https://api.github.com/repos/other/repo"}}}
	})
	d := filingtest.LeaseDraft()
	d.BlockedBy = []int{8}

	_, err := f.fileDrafts(d)

	if !isRefusal(err) || !strings.Contains(err.Error(), "#9 (issue ID 98765)") || f.writes("POST issues/100/dependencies/blocked_by") != 0 {
		t.Errorf("err = %v, writes %q", err, f.state().Writes)
	}
}

// A task's sub-issue links imply no waits in either direction.
func TestLinksAcrossTaskSubIssues(t *testing.T) {
	f := newFiling(t)
	for _, n := range []int{40, 41, 42} {
		f.add(github.Issue{Number: n, Type: &github.IssueType{Name: "Task"}})
	}
	f.edit(func(st *githubtest.State) {
		st.Parents = map[int]int{41: 40, 42: 41}
		st.SubIssues = map[int][]github.Issue{40: {st.View(41)}, 41: {st.View(42)}}
		st.Edges = map[int][]int{41: {7}}
	})
	st := f.state()
	links := []filing.Link{{Waiting: st.Issue, Blocker: st.View(40)}, {Waiting: st.Issue, Blocker: st.View(42)}}

	if err := f.filer.AddLinks(context.Background(), links, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.state().Edges[7]; !slices.Equal(got, []int{40, 42}) || f.writes(postPrerequisite) != 2 {
		t.Errorf("blockers = %v, writes = %d, want [40 42] and two writes", got, f.writes(postPrerequisite))
	}
}

func TestFilingStandsAloneUnderClosedDefaultEpic(t *testing.T) {
	f := newFiling(t)
	f.addEpic(30)
	f.edit(func(st *githubtest.State) {
		st.Parent = 30
		st.Update(30, func(i *github.Issue) { i.State = "closed" })
	})
	d := filingtest.LeaseDraft()
	f.mustFile(d)
	if f.parentOf(100) != 0 || f.writes("POST issues/30/sub_issues") != 0 {
		t.Fatal("draft was attached to a closed default epic")
	}
}

// An epic without an observable outcome must be refused before any write.
func TestEpicDraftNeedsDoneWhen(t *testing.T) {
	noDoneWhen := filingtest.SchedulerEpic()
	noDoneWhen.Body = "Rewrite the scheduler so every slot is accounted for."
	emptyDoneWhen := filingtest.SchedulerEpic()
	emptyDoneWhen.Body = "**Done when:**\n**Design:** docs/design/issues.md"

	for name, tt := range map[string]struct {
		drafts []issue.Draft
		want   string
	}{
		"no done when":    {[]issue.Draft{noDoneWhen}, "Done when"},
		"empty done when": {[]issue.Draft{emptyDoneWhen}, "Done when"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			f.addEpic(20)

			_, err := f.fileDrafts(tt.drafts...)

			if !isRefusal(err) || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want a refusal naming %q", err, tt.want)
			}
			if got := len(f.state().Writes); got != 0 {
				t.Errorf("%d writes %q before the refusal", got, f.state().Writes)
			}
		})
	}
}

// A heading-form epic must pass the same validation as a bold-form epic.
func TestEpicDraftHeadingDoneWhen(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	epic := filingtest.SchedulerEpic()
	epic.Body = "Rewrite the scheduler.\n\n## Done when\n\n- Every slot is accounted for."
	f.mustFile(epic)
}

// Membership alone must create no dependency, including in an epic whose
// former acceptance task has not been retired by the operator yet.
func TestLaterFilingLinksOnlyExplicitDependencies(t *testing.T) {
	f := newFiling(t)
	f.addEpic(40)
	legacy := github.Issue{Number: 41, ID: 41000, State: "open", Body: "Show the result.\n\n**Accepts:** #40"}
	f.add(legacy)
	f.add(github.Issue{Number: 42, Title: "Needs the parser"})
	f.edit(func(st *githubtest.State) {
		st.Parent = 40
		st.Parents = map[int]int{41: 40}
		st.SubIssues = map[int][]github.Issue{40: {legacy}}
	})
	d := filingtest.LeaseDraft()
	d.Blocks = []int{42}
	first := f.mustFile(d)[0].Issue.Number
	writes := len(f.state().Writes)
	f.mustFile(d)
	st := f.state()
	if f.parentOf(first) != 40 || len(st.Edges) != 1 || !slices.Equal(st.Edges[42], []int{first}) {
		t.Errorf("unexpected placement or dependency links: parents %v, edges %v", st.Parents, st.Edges)
	}
	body := st.View(first).Body
	if strings.Contains(body, "**Accepts:**") || !issue.HasDoneWhen(body) {
		t.Errorf("unexpected filed body: %s", body)
	}
	if o, err := issue.OriginOf(st.View(first), f.trusts); err != nil || o == nil || o.Key != d.Key {
		t.Errorf("origin %+v, %v; want the draft marker", o, err)
	}
	if len(st.Writes) != writes {
		t.Errorf("repeated filing wrote %v", st.Writes[writes:])
	}
}

// A closed issue cannot stand for a draft, since its links would be dropped and
// nothing would schedule the work. An implementation that treats it as a
// duplicate files nothing.
func TestClosedMatchIsFiledAsNewIssue(t *testing.T) {
	f := newFiling(t)
	d := filingtest.LeaseDraft()
	closed := time.Now().Add(-10 * 24 * time.Hour)
	f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, State: "closed", ClosedAt: &closed})
	f.add(github.Issue{Number: 40, Title: "Forty", Body: "Waits for the lease parser"})
	d.Blocks = []int{40}

	got := f.mustFile(d)
	again := f.mustFile(d)

	st := f.state()
	if got[0].Matched || got[0].Issue.Number == 50 || f.writes("POST issues") != 1 || again[0].Issue.Number != got[0].Issue.Number {
		t.Fatalf("standing %+v then %+v, writes %q", got[0], again[0], st.Writes)
	}
	if !slices.Equal(st.Edges[40], []int{got[0].Issue.Number}) {
		t.Errorf("#40 blocked by %v", st.Edges[40])
	}
	if body := f.issue(got[0].Issue.Number).Body; !strings.Contains(body, "#50") {
		t.Errorf("body does not name the closed issue: %q", body)
	}
}

// The drafts of a batch are distinct work: one that scores above the strong
// floor against an earlier draft is still filed.
func TestSiblingDraftsAreBothFiled(t *testing.T) {
	f := newFiling(t)
	first, second := filingtest.LeaseDraft(), filingtest.LeaseDraft()
	second.Key, second.Title = "lease-parser-again", "Another "+first.Title

	got := f.mustFile(first, second)

	if got[0].Matched || got[1].Matched || got[0].Issue.Number == got[1].Issue.Number || f.writes("POST issues") != 2 {
		t.Errorf("standing %+v, writes %q", got, f.state().Writes)
	}
}

// An open strong match stands for the draft even when a closed issue scores
// higher: an implementation that takes the single best match files a new issue.
func TestOpenMatchBeatsStrongerClosedMatch(t *testing.T) {
	f := newFiling(t)
	d := filingtest.LeaseDraft()
	closed := time.Now().Add(-24 * time.Hour)
	f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, State: "closed", ClosedAt: &closed})
	f.add(github.Issue{Number: 51, Title: "Handle " + d.Title, Body: d.Body})

	got := f.mustFile(d)

	if !got[0].Matched || got[0].Issue.Number != 51 || f.writes("POST issues") != 0 {
		t.Errorf("standing %+v, writes %q", got[0], f.state().Writes)
	}
}

// Classify the work described by each new issue. The source is the same for
// both drafts, and replay and duplicate matching must preserve existing labels.
func TestKindlingDraftPriorityOnCreation(t *testing.T) {
	f := newFiling(t)
	marked, ordinary, duplicate := filingtest.LeaseDraft(), filingtest.TableDraft(), filingtest.BudgetDraft()
	marked.Kind, marked.KindlingChange = issue.DraftDesign, true
	duplicate.KindlingChange = true
	f.add(github.Issue{Number: 50, Title: duplicate.Title, Body: duplicate.Body, Labels: []github.Label{{Name: "priority/p2"}}, FieldValues: githubtest.PriorityValue("p3")})

	filed := f.mustFile(marked, ordinary, duplicate)
	ctx := context.Background()
	check := func(n int, option string, want ...string) {
		t.Helper()
		i, err := f.gh.Issue(ctx, n)
		if err != nil {
			t.Fatal(err)
		}
		if got := i.FieldOption("Priority"); got != option {
			t.Errorf("#%d Priority = %q, want %q", n, got, option)
		}
		var got []string
		for _, l := range i.Labels {
			got = append(got, l.Name)
		}
		if !slices.Equal(got, want) {
			t.Errorf("#%d labels %v, want %v", n, got, want)
		}
	}
	n := filed[0].Issue.Number
	check(n, "p1", "kind/design")
	check(filed[1].Issue.Number, "", issue.LabelTask, "kindling")
	check(50, "p3", "priority/p2")

	// The maintainer may adjust a filed issue's priority before a replay.
	f.edit(func(st *githubtest.State) {
		st.Update(n, func(i *github.Issue) {
			i.FieldValues = githubtest.PriorityValue("p2")
		})
	})
	f.mustFile(marked, ordinary, duplicate)
	check(n, "p2", "kind/design")
	check(50, "p3", "priority/p2")
	if got := f.writes("POST issues"); got != 2 {
		t.Errorf("created %d issues, want just the two new drafts", got)
	}
}

func TestDraftPriorityForBlockersAndCheckFailures(t *testing.T) {
	const (
		ordinary   = 8
		acceptance = 9
		wrongEpic  = 10
	)
	tests := []struct {
		name     string
		kindling bool
		blocks   []int
		defect   string
		option   string
		want     []string
	}{
		{
			// Reject p1 for every kindling draft.
			name:     "ordinary blocker",
			kindling: true,
			blocks:   []int{ordinary},
			option:   "p0",
			want:     []string{issue.LabelTask, "kindling"},
		},
		{
			// Legacy markers must not exempt explicit dependants.
			name:     "legacy acceptance marker",
			kindling: true,
			blocks:   []int{acceptance},
			option:   "p0",
			want:     []string{issue.LabelTask, "kindling"},
		},
		{
			// Multiple explicit dependants also raise priority.
			name:     "acceptance task and ordinary issue",
			kindling: true,
			blocks:   []int{acceptance, ordinary},
			option:   "p0",
			want:     []string{issue.LabelTask, "kindling"},
		},
		{
			// A marker naming a different epic also leaves priority unchanged.
			name:     "Accepts names a different epic",
			kindling: true,
			blocks:   []int{wrongEpic},
			option:   "p0",
			want:     []string{issue.LabelTask, "kindling"},
		},
		{
			// Reject assigning a priority from blocks alone.
			name:   "ordinary change blocks an issue",
			blocks: []int{ordinary},
			want:   []string{issue.LabelTask, "kindling"},
		},
		{
			// Reject applying the ordinary kindling priority to a check failure.
			name:     "check failure",
			kindling: true,
			defect:   issue.DefectFailsCheck,
			option:   "p0",
			want:     []string{issue.LabelBug, issue.LabelTask, "kindling"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFiling(t)
			f.addEpic(40)
			f.addEpic(41)
			f.add(github.Issue{Number: ordinary, Title: "Other work"})
			f.add(github.Issue{Number: acceptance, Body: "Show the epic works.\n\n**Accepts:** #40\n"})
			f.add(github.Issue{Number: wrongEpic, Body: "Show the epic works.\n\n**Accepts:** #41\n"})
			f.edit(func(st *githubtest.State) {
				st.Parents = map[int]int{acceptance: 40, wrongEpic: 40}
			})
			d := filingtest.LeaseDraft()
			d.KindlingChange, d.Blocks, d.Defect = tt.kindling, tt.blocks, tt.defect

			filed := f.mustFile(d)
			githubtest.AssertPriority(t, filed[0].Issue, tt.option)

			if got := githubtest.LabelNames(filed[0].Issue); !slices.Equal(got, tt.want) {
				t.Errorf("filed labels %v, want %v", got, tt.want)
			}
		})
	}
}

// Reject failing the filing when GitHub cannot set priority, repeating
// a refused create with the field, or treating an omitted name as a lost value.
func TestFilingReportsUnsetPriorityOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*githubtest.State)
		want  string
		posts int
	}{
		{"set without name in response", func(*githubtest.State) {}, "p1", 1},
		{"dropped", func(st *githubtest.State) { st.DropFieldValues = true }, "", 1},
		{"refused", func(st *githubtest.State) { st.RefuseFieldValues = true }, "", 2},
		{"field missing", func(st *githubtest.State) { st.OmitPriorityField = true }, "", 1},
		{"option missing", func(st *githubtest.State) { st.OmitPriorityOption = "p1" }, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t)
			f.edit(tc.setup)
			var logs bytes.Buffer
			f.logs.capture(&logs, slog.LevelError)
			d := filingtest.LeaseDraft()
			d.KindlingChange = true

			n := f.mustFile(d)[0].Issue.Number
			if got := f.mustFile(d)[0].Issue.Number; got != n || f.writes("POST issues") != tc.posts || len(f.created()) != 1 {
				t.Fatalf("repeated filing returned #%d, originally #%d, writes %v", got, n, f.state().Writes)
			}
			githubtest.AssertPriority(t, f.state().View(n), tc.want)
			if tc.want != "" {
				if logs.Len() != 0 {
					t.Errorf("successful field write logged an error: %s", &logs)
				}
				return
			}
			want := fmt.Sprintf("issue=%d field=Priority option=p1", n)
			if strings.Count(logs.String(), want) != 1 {
				t.Errorf("logs %q, want one error containing %q", logs.String(), want)
			}
		})
	}
}

// Reject treating a rate-limited create as a refusal and retrying without priority.
func TestFilingReturnsPriorityRateLimit(t *testing.T) {
	f := newFiling(t)
	f.edit(func(st *githubtest.State) {
		st.RefuseFieldValues = true
		st.FieldRateLimited = true
	})
	d := filingtest.LeaseDraft()
	d.KindlingChange = true
	if _, err := f.fileDrafts(d); err == nil || !strings.Contains(err.Error(), "secondary rate limit") {
		t.Fatalf("filing error = %v, want secondary rate limit", err)
	}
	if posted, created := f.writes("POST issues"), len(f.created()); posted != 1 || created != 0 {
		t.Fatalf("posted %d times and created %d issues, want one post and no issue", posted, created)
	}
}

// An accepted placement or link write is insufficient to release the home
// and destination. Reject an implementation that clears the registration
// after creation or placement instead of after the whole batch's read-back.
func TestFilingKeepsRegistrationUntilReadBack(t *testing.T) {
	for _, missing := range []string{"placement", "link"} {
		t.Run(missing, func(t *testing.T) {
			f := newFiling(t)
			f.addEpic(20)
			f.add(github.Issue{Number: 40, Title: "Dependant", State: "open"})
			f.edit(func(st *githubtest.State) {
				st.Parent = 20
				if missing == "placement" {
					st.HideParent = 20
				} else {
					st.HideEdges = 40
				}
			})
			d := filingtest.LeaseDraft()
			d.Blocks = []int{40}
			if _, err := f.fileDrafts(d); err == nil || isRefusal(err) {
				t.Fatalf("unverified filing = %v, want a retry", err)
			}
			f.reopenStore()
			for _, n := range []int{7, 20, 100} {
				if claimed, err := f.store.ClaimEpic(n, 0, ""); err != nil || claimed {
					t.Fatalf("claim #%d during filing = %t, %v", n, claimed, err)
				}
			}
			f.edit(func(st *githubtest.State) { st.HideParent, st.HideEdges = 0, 0 })
			f.mustFile(d)
			for _, n := range []int{7, 20, 100} {
				if pending, err := f.store.PendingFiling(n); err != nil || pending {
					t.Fatalf("pending filing at #%d = %t, %v", n, pending, err)
				}
			}
			if len(f.created()) != 1 || f.parentOf(100) != 20 || !slices.Contains(f.state().Edges[40], 100) {
				t.Fatal("replay did not verify the original draft's placement and link")
			}
		})
	}
}

// Closure transfers change bodies and dependency links, without moving
// members. A refusal in either hook must release the epic reservation.
func TestFilingReleasesRegistrationAfterRefusedTransfer(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	ctx := context.Background()
	destination := f.state().View(20)
	hook := filing.Hooks{
		Destinations: []github.Issue{destination},
		Before: func() error {
			if err := f.gh.SetIssueBody(ctx, 20, "Transferred scope", destination.Body); err != nil {
				return err
			}
			return filing.Refusal("another destination changed")
		},
	}
	if _, err := f.filer.File(ctx, 7, 7, note, nil, hook); !isRefusal(err) {
		t.Fatalf("partial transfer = %v, want refusal", err)
	}
	f.reopenStore()
	if claimed, err := f.store.ClaimEpic(20, 0, ""); err != nil || !claimed {
		t.Fatalf("claim after partial transfer refusal = %t, %v", claimed, err)
	}
	if err := f.store.ReleaseEpic(20, false); err != nil {
		t.Fatal(err)
	}
	hook.Before = nil
	hook.Verify = func([]filing.Standing) error { return filing.Refusal("another transfer is unverified") }
	if _, err := f.filer.File(ctx, 7, 7, note, nil, hook); !isRefusal(err) {
		t.Fatalf("unverified transfer = %v, want refusal", err)
	}
	if claimed, err := f.store.ClaimEpic(20, 0, ""); err != nil || !claimed {
		t.Fatalf("claim after unverified transfer refusal = %t, %v", claimed, err)
	}
	if err := f.store.ReleaseEpic(20, false); err != nil {
		t.Fatal(err)
	}
	hook.Verify = nil
	if _, err := f.filer.File(ctx, 7, 7, note, nil, hook); err != nil {
		t.Fatal(err)
	}
	if pending, err := f.store.PendingFiling(20); err != nil || pending {
		t.Fatalf("pending transfer after verification = %t, %v", pending, err)
	}
}

// Reject cleanup that only runs for fresh registrations or only after
// placement. A retry can refuse a previously created, now closed draft.
func TestFilingReleasesRegistrationOnRefusedRetry(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.addEpic(30)
	f.edit(func(st *githubtest.State) {
		st.Parent = 30
		st.FailOn = "POST issues/20/sub_issues"
	})
	d := filingtest.LeaseDraft()
	d.Parent, d.OriginKey = 20, "closure-lease"
	if _, err := f.fileDrafts(d, filingtest.TableDraft()); err == nil || isRefusal(err) {
		t.Fatalf("expected interrupted placement, got %v", err)
	}
	if len(f.created()) != 2 {
		t.Fatalf("expected both drafts created before interruption: %v", f.state().Writes)
	}
	f.reopenStore()
	for _, n := range []int{7, 20, 30} {
		if claimed, err := f.store.ClaimEpic(n, 0, ""); err != nil || claimed {
			t.Fatalf("claim #%d during filing = %t, %v", n, claimed, err)
		}
	}
	f.edit(func(st *githubtest.State) {
		st.Update(100, func(i *github.Issue) { i.State = "closed" })
	})
	if _, err := f.fileDrafts(d, filingtest.TableDraft()); !isRefusal(err) || !strings.Contains(err.Error(), "has since closed") {
		t.Fatalf("expected closed-draft refusal, got %v", err)
	}
	f.reopenStore()
	m, err := f.store.Membership()
	if err != nil || m.Homes[7] || !m.Pending[100] || !m.Pending[101] {
		t.Fatalf("membership after refusal = %+v, %v", m, err)
	}
	for _, n := range []int{7, 20, 30} {
		if claimed, err := f.store.ClaimEpic(n, 0, ""); err != nil || !claimed {
			t.Fatalf("claim #%d after refusal = %t, %v", n, claimed, err)
		}
	}
}

// Reject counting only open blockers, double-counting visible batch additions,
// or allowing two pending additions to consume the same final place.
func TestDependencyCapacity(t *testing.T) {
	for _, mode := range []string{"sequential", "batch", "hidden"} {
		t.Run(mode, func(t *testing.T) {
			f := newFiling(t)
			f.edit(func(st *githubtest.State) { st.FillBlockers(7, 16) })
			f.add(github.Issue{Number: 30})
			f.add(github.Issue{Number: 31})
			st := f.state()
			a, b := filing.Link{Waiting: st.Issue, Blocker: st.View(30)}, filing.Link{Waiting: st.Issue, Blocker: st.View(31)}
			ctx := context.Background()
			switch mode {
			case "batch":
				err := f.filer.AddLinks(ctx, []filing.Link{a, a, b}, nil)
				if !isRefusal(err) || !strings.Contains(err.Error(), "#31: 100 blockers, limit 100") || f.writes(postPrerequisite) != 0 {
					t.Fatalf("overfull batch: %v, writes %v", err, f.state().Writes)
				}
			case "hidden":
				f.edit(func(st *githubtest.State) { st.HideEdges = 7 })
				err := f.filer.ApplyLinks(ctx, []filing.Link{a, b})
				if !isRefusal(err) || !strings.Contains(err.Error(), "#31: 100 blockers, limit 100") || f.writes(postPrerequisite) != 1 {
					t.Fatalf("hidden addition: %v, writes %v", err, f.state().Writes)
				}
			case "sequential":
				if err := f.filer.ApplyLinks(ctx, []filing.Link{a, a}); err != nil {
					t.Fatal(err)
				}
				if err := f.filer.AddLinks(ctx, []filing.Link{a}, nil); err != nil {
					t.Fatal(err)
				}
				err := f.filer.AddLinks(ctx, []filing.Link{b}, nil)
				if !isRefusal(err) || !strings.Contains(err.Error(), "#7 cannot be recorded as blocked by #31: 100 blockers, limit 100") ||
					f.writes(postPrerequisite) != 1 || len(f.state().Edges[7]) != 100 {
					t.Fatalf("missing 101st: %v, writes %v", err, f.state().Writes)
				}
			}
			for _, w := range f.state().Writes {
				if strings.HasPrefix(w, "DELETE ") {
					t.Fatalf("capacity caused deletion: %s", w)
				}
			}
		})
	}
}

// Reject treating every 422 as capacity, retrying a visible racing write,
// or returning an unrelated permanent refusal as a transient failure.
func TestDependencyWriteRefusal(t *testing.T) {
	for _, mode := range []string{"visible", "capacity race", "unrelated"} {
		t.Run(mode, func(t *testing.T) {
			f := newFiling(t)
			f.edit(func(st *githubtest.State) { st.FillBlockers(7, 16) })
			f.add(github.Issue{Number: 30})
			f.add(github.Issue{Number: 31})
			f.edit(func(st *githubtest.State) {
				st.RefuseLink, st.LinkVisibleOnRefusal = postPrerequisite, mode == "visible"
				if mode == "capacity race" {
					st.BlockerOnRefusal = 31
				}
			})
			st := f.state()
			err := f.filer.ApplyLinks(context.Background(), []filing.Link{{Waiting: st.Issue, Blocker: st.View(30)}})
			switch mode {
			case "visible":
				if err != nil || len(f.state().Edges[7]) != 100 {
					t.Fatalf("visible refused link: %v", err)
				}
			case "capacity race":
				if !isRefusal(err) || !strings.Contains(err.Error(), "#30: 100 blockers, limit 100") {
					t.Fatalf("capacity race: %v", err)
				}
			case "unrelated":
				if !isRefusal(err) || !strings.Contains(err.Error(), "injected dependency validation refusal") || !strings.Contains(err.Error(), "99 blockers, limit 100") {
					t.Fatalf("unrelated refusal: %v", err)
				}
			}
			if f.writes(postPrerequisite) != 1 {
				t.Fatalf("dependency POSTs: %v", f.state().Writes)
			}
		})
	}
}
