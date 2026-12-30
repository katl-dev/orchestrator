package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
)

const note = "_Opened by a test._"

// newFiling is a fixture for filing from issue 7, which has an ID so that
// issues can be linked to it.
func newFiling(t *testing.T, labels ...string) *fixture {
	t.Helper()
	return setupFiling(newFixture(t, labels...))
}

func newSerialFiling(t *testing.T, labels ...string) *fixture {
	t.Helper()
	return setupFiling(newSerialFixture(t, labels...))
}

func setupFiling(f *fixture) *fixture {
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Issues = config.Issues{Labels: []string{"kindling"}, DesignLabel: "kind/design", SpikeLabel: "kind/spike"}
	f.edit(func(st *ghState) { st.Issue.ID = 7000 })
	return f
}

// add puts an issue into the tracker, authored by kindling and open unless it
// says otherwise.
func (f *fixture) add(i github.Issue) {
	f.t.Helper()
	f.edit(func(st *ghState) {
		if i.ID == 0 {
			i.ID = int64(i.Number) * 1000
		}
		if i.State == "" {
			i.State = "open"
		}
		if i.User.Login == "" {
			i.User.Login = "me"
		}
		if st.Others == nil {
			st.Others = map[int]otherIssue{}
		}
		st.Others[i.Number] = otherIssue{Issue: i}
	})
}

func (f *fixture) addEpic(n int) {
	f.add(github.Issue{Number: n, Title: fmt.Sprintf("Epic %d about unrelated things", n), Body: "Group of work number " + strconv.Itoa(n), Type: &github.IssueType{Name: issue.TypeEpic}})
}

// fileDrafts files drafts from issue 7.
func (f *fixture) fileDrafts(drafts ...issue.Draft) ([]filing.Standing, error) {
	return f.s.filer.File(context.Background(), 7, 7, note, drafts)
}

func (f *fixture) mustFile(drafts ...issue.Draft) []filing.Standing {
	f.t.Helper()
	got, err := f.fileDrafts(drafts...)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

// created returns the issues a test opened, by number.
func (f *fixture) created() []github.Issue {
	var found []github.Issue
	for _, i := range f.state().all() {
		if i.Number >= 100 {
			found = append(found, i)
		}
	}
	return found
}

func (f *fixture) writes(route string) int {
	n := 0
	for _, w := range f.state().Writes {
		if w == route {
			n++
		}
	}
	return n
}

// commentsOn returns the comments on issue n that hold text.
func (f *fixture) commentsOn(n int, text string) []string {
	var found []string
	for _, c := range f.state().Comments[n] {
		if strings.Contains(c.Body, text) {
			found = append(found, c.Body)
		}
	}
	return found
}

func isRefusal(err error) bool {
	var r filing.Refusal
	return errors.As(err, &r)
}

func formBody(what, done string) string {
	return what + "\n\n**Done when:** " + done + "\n\n**Design:** docs/design/issues.md\n"
}

// The three drafts below share no words, so none matches another.
func leaseDraft() issue.Draft {
	return issue.Draft{
		Key: "lease-parser", Title: "Parse the lease file", Kind: issue.DraftTask,
		Body: formBody("Read leases from disk and reject malformed entries before scheduling.", "the lease parser rejects a truncated entry."),
	}
}

func tableDraft() issue.Draft {
	return issue.Draft{
		Key: "status-table", Title: "Render the status table", Kind: issue.DraftTask,
		Body: formBody("Print attempts as columns in the terminal with a width limit.", "the table fits eighty columns."),
	}
}

func budgetDraft() issue.Draft {
	return issue.Draft{
		Key: "retry-budget", Title: "Bound the retry budget", Kind: issue.DraftTask,
		Body: formBody("Stop retrying a failed upload once the budget is spent.", "an exhausted budget ends the retries."),
	}
}

func (f *fixture) parentOf(n int) int { return f.s.gh.ParentOf(f.state().view(n)) }

// Filing under the named parents: an implementation that files every draft
// under the source's parent leaves the second and third elsewhere, and one that
// labels an epic without setting its type leaves Type empty.
func TestFiledUnderNamedParent(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.addEpic(30)
	f.edit(func(st *ghState) { st.Parent = 30 })
	epic := issue.Draft{Key: "scheduler", Title: "Deliver the scheduler rewrite", Kind: issue.DraftEpic, Body: formBody("Rewrite the scheduler so every slot is accounted for.", "every slot is accounted for.")}
	second, third := leaseDraft(), tableDraft()
	second.ParentDraft, third.Parent = 1, 20

	got := f.mustFile(epic, second, third)

	e, a, b := got[0].Issue, got[1].Issue, got[2].Issue
	st := f.state().view(e.Number)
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
				Key: "scheduler", Title: "Deliver the scheduler rewrite", Kind: issue.DraftEpic, Parent: parent,
				Body: formBody("Rewrite the scheduler so every slot is accounted for.", "every slot is accounted for."),
			}
			first, second := leaseDraft(), tableDraft()
			first.ParentDraft, second.ParentDraft = 1, 1

			got := f.mustFile(epic, first, second)
			state := f.state()
			again := f.mustFile(epic, first, second)
			replayed := f.state()

			for k, wantParent := range []int{parent, got[0].Issue.Number, got[0].Issue.Number} {
				n := got[k].Issue.Number
				before, after := f.s.gh.ParentOf(state.view(n)), f.s.gh.ParentOf(replayed.view(n))
				if before != wantParent || after != wantParent {
					t.Errorf("parent of #%d before and after repeat = %d, %d, want %d", n, before, after, wantParent)
				}
				if other := again[k].Issue.Number; other != n {
					t.Errorf("repeated draft %d stands for #%d, want #%d", k+1, other, n)
				}
			}
			if before, after := len(state.all()), len(replayed.all()); after != before {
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
			f.edit(func(st *ghState) { st.Parent = parent })

			got := f.mustFile(leaseDraft())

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
	design, spike := tableDraft(), budgetDraft()
	design.Kind, design.Areas = issue.DraftDesign, []string{"area/x"}
	spike.Kind = issue.DraftSpike
	task := leaseDraft()
	task.Areas = []string{"area/y", "area/x"}

	got := f.mustFile(task, design, spike)

	for k, want := range [][]string{
		{"area/x", "area/y", "kind/task", "kindling"},
		{"area/x", "kind/design"},
		{"kind/spike"},
	} {
		var labels []string
		for _, l := range f.state().view(got[k].Issue.Number).Labels {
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
	byDraft, byNumber, closed, labelled := tableDraft(), leaseDraft(), budgetDraft(), tableDraft()
	byDraft.ParentDraft = 1
	byNumber.Parent = 21
	closed.Parent = 22
	labelled.Parent = 23
	for name, drafts := range map[string][]issue.Draft{
		"a task draft":   {leaseDraft(), byDraft},
		"an open task":   {byNumber},
		"a closed epic":  {closed},
		"a label only":   {labelled},
		"a later draft":  {func() issue.Draft { d := leaseDraft(); d.ParentDraft = 2; return d }(), tableDraft()},
		"both parents":   {func() issue.Draft { d := leaseDraft(); d.Parent, d.ParentDraft = 20, 1; return d }()},
		"a missing epic": {func() issue.Draft { d := leaseDraft(); d.Parent = 99; return d }()},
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
			d := leaseDraft()
			change(&d)
			if _, err := f.fileDrafts(d); !isRefusal(err) || len(f.state().Writes) != 0 {
				t.Errorf("err = %v, writes %q", err, f.state().Writes)
			}
		})
	}
	t.Run("a repeated key", func(t *testing.T) {
		a, b := leaseDraft(), tableDraft()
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
	d := leaseDraft()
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
			d := leaseDraft()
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
	blocker, dependant, parent := leaseDraft(), tableDraft(), budgetDraft()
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
		a, b, c := leaseDraft(), tableDraft(), budgetDraft()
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
		f.edit(func(st *ghState) { st.Parent = 30 })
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
				f.edit(func(st *ghState) { st.FailAt, st.Lost = at, lost })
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
					i := st.view(got[k].Issue.Number)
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

func newMergedReviewFiling(t *testing.T, r issue.Review) *fixture {
	t.Helper()
	f := newFiling(t)
	f.edit(func(st *ghState) {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), r.Head
		st.PR = pr
	})
	f.record(implemented(r.Head, 1))
	f.seedReview(r)
	return f
}

func (f *fixture) filedReviewFollowUp(number int) issue.FiledReviewFollowUp {
	f.t.Helper()
	doc, err := f.s.store.Load(number)
	if err != nil || len(doc.FiledReviewFollowUps) != 1 {
		f.t.Fatalf("issue %d has review follow-ups %+v, want exactly one: %v", number, doc.FiledReviewFollowUps, err)
	}
	return doc.FiledReviewFollowUps[0]
}

// Reject re-creating a matched draft after intake loses the match, crediting
// a previously filed issue without creation evidence, or using edited text
// as the original revision after an interrupted create.
func TestMergedReviewFilingRecoversProvenance(t *testing.T) {
	for _, mode := range []string{"lost create", "unverified placement", "edited title", "edited body", "edited match", "pre-existing origin"} {
		t.Run(mode, func(t *testing.T) {
			finding, check := trialReviewFinding()
			r := storedReview(t, []templateFinding{finding}, []templateCheck{check}, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			f := newMergedReviewFiling(t, r)
			d := *r.Findings[0].Draft
			number, wantCreates, exclusion := 100, 1, ""
			switch mode {
			case "lost create", "edited title", "edited body":
				f.edit(func(st *ghState) { st.FailOn, st.Lost = "POST issues", true })
			case "unverified placement":
				f.addEpic(40)
				f.edit(func(st *ghState) { st.Parent, st.HideParent = 40, 40 })
			case "edited match":
				number, wantCreates, exclusion = 50, 0, "matched-issue"
				f.add(github.Issue{Number: number, Title: d.Title, Body: d.Body})
				f.edit(func(st *ghState) { st.FailOn, st.Lost = "POST issues/50/comments", true })
			case "pre-existing origin":
				number, wantCreates, exclusion = 50, 0, "unverified-creation"
				title, body, err := filing.DraftText(70, note, d)
				if err != nil {
					t.Fatal(err)
				}
				f.add(github.Issue{Number: number, Title: title, Body: body})
			}

			if mode != "pre-existing origin" {
				if err := f.reconcile(); err == nil || f.state().Issue.State != "open" {
					t.Fatalf("expected an interrupted filing: %v, writes %v", err, f.state().Writes)
				}
				if mode != "edited match" {
					i := f.state().view(number)
					mark, err := issue.OriginOf(i, f.s.trusts)
					if err != nil || mark == nil {
						t.Fatalf("expected the created issue to survive: %v, writes %v", err, f.state().Writes)
					}
					if claimed, err := f.s.store.ClaimEpic(number, mark.For, mark.DraftKey()); err != nil || claimed {
						t.Fatalf("created issue was released before filing completed: claim %t, %v", claimed, err)
					}
				}
			}
			original := f.state().view(number)
			f.reopenStore()
			f.edit(func(st *ghState) {
				st.HideParent = 0
				st.update(number, func(i *github.Issue) {
					if mode == "edited match" || mode == "edited title" {
						i.Title = "Rotate transport logs"
					}
					if mode == "edited match" || mode == "edited body" {
						i.Body = strings.Replace(i.Body, issue.StripMarkers(original.Body), "Rotate logs weekly.", 1)
					}
				})
			})
			if mode == "edited title" || mode == "edited body" {
				exclusion = "changed-revision"
			}
			f.must()
			f.reopenStore()
			f.must()
			if f.writes("POST issues") != wantCreates || f.state().Issue.State != "closed" {
				t.Fatalf("filing did not close using the original issue: %v", f.state().Writes)
			}
			if mode == "edited match" && len(f.commentsOn(number, issue.MarkerPrefix(issue.KindDraft))) != 1 {
				t.Fatal("the original match should get one comment")
			}
			got := f.filedReviewFollowUp(number)
			if got.SourcePR != 70 || got.Key != d.Key || got.Origin.At != finding.At || got.Exclusion != exclusion ||
				got.Revision != filing.Revision(original.Title, original.Body) {
				t.Fatalf("recovered provenance = %+v, want original revision and exclusion %q", got, exclusion)
			}
		})
	}
}

// Reject carrying a failed create's revision or another origin's filing into a
// new create, which would exclude the issue despite its intact review text.
func TestMergedReviewFilingReplacesStaleProvenance(t *testing.T) {
	for _, tc := range []struct {
		name    string
		retry   bool
		matched int
	}{
		{name: "failed create with changed note", retry: true},
		{name: "intent from another origin"},
		{name: "match from another origin", matched: 50},
	} {
		t.Run(tc.name, func(t *testing.T) {
			finding, check := trialReviewFinding()
			r := storedReview(t, []templateFinding{finding}, []templateCheck{check}, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			f := newMergedReviewFiling(t, r)
			d := *r.Findings[0].Draft
			key := d.FilingKey()
			origin := issue.ReviewFollowUpOrigin{Head: r.Head, Round: 1, Finding: 1, At: finding.At}
			if tc.retry {
				now := time.Now()
				closed := now.Add(-24 * time.Hour)
				f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, State: "closed", ClosedAt: &closed})
				f.edit(func(st *ghState) { st.FailOn = "POST issues" })
				if err := f.reconcile(); err == nil || len(f.created()) != 0 || f.state().Issue.State != "open" {
					t.Fatalf("expected a failed create with no new issue: %v, writes %v", err, f.state().Writes)
				}
				intent, ok := f.document().ReviewFilings[70][key]
				if !ok || intent.Matched != 0 || !intent.Origin.Equal(origin) || intent.Revision.Body == "" {
					t.Fatalf("expected a stored create intent, got %+v", intent)
				}
				f.reopenStore()
				older := now.Add(-31 * 24 * time.Hour)
				f.edit(func(st *ghState) {
					st.update(50, func(i *github.Issue) { i.ClosedAt = &older })
				})
			} else {
				stale := origin
				stale.Head = "earlier-head"
				if err := f.s.store.Edit(7, func(d *issue.Document) {
					if d.ReviewFilings == nil {
						d.ReviewFilings = map[int]map[string]issue.ReviewFiling{}
					}
					if d.ReviewFilings[70] == nil {
						d.ReviewFilings[70] = map[string]issue.ReviewFiling{}
					}
					d.ReviewFilings[70][key] = issue.ReviewFiling{
						Origin: stale, Matched: tc.matched, Revision: filing.Revision("Earlier title", "Earlier body"),
					}
				}); err != nil {
					t.Fatal(err)
				}
			}

			f.must()
			filed := f.created()
			if len(filed) != 1 || f.state().Issue.State != "closed" {
				t.Fatalf("expected one created issue and a closed source, writes %v", f.state().Writes)
			}
			if tc.retry && strings.Contains(filed[0].Body, "This resembles #50") {
				t.Errorf("filed body mentions the expired lookalike: %q", filed[0].Body)
			}
			got := f.filedReviewFollowUp(filed[0].Number)
			wantRevision := filing.Revision(filed[0].Title, filed[0].Body)
			if got.SourcePR != 70 || got.Key != key || !got.Origin.Equal(origin) || got.Exclusion != "" || got.Revision != wantRevision {
				t.Fatalf("filed provenance = %+v, want origin %+v, revision %+v and no exclusion", got, origin, wantRevision)
			}
		})
	}
}

// Reject trusting a stale listing or a binding in Filed, keeping the old pin
// through a new match or an interrupted create, and letting a comment on a
// deleted match prevent filing from checking the pin.
func TestMergedReviewFilingReplacesClosedMatch(t *testing.T) {
	for _, mode := range []string{"lost create", "saved standing only", "another match", "deleted match"} {
		t.Run(mode, func(t *testing.T) {
			finding, check := trialReviewFinding()
			r := storedReview(t, []templateFinding{finding}, []templateCheck{check}, nil)
			r.Head, r.ReviewerRole = "merged-head", config.RoleReviewer
			f := newMergedReviewFiling(t, r)
			d := *r.Findings[0].Draft
			f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body})
			failOn, reason := "POST issues/50/comments", "not_planned"
			if mode == "saved standing only" {
				failOn, reason = "POST issues/7/comments", "completed"
			}
			f.edit(func(st *ghState) { st.FailOn = failOn })
			if err := f.reconcile(); err == nil || f.state().Issue.State != "open" || f.state().FailOn != "" {
				t.Fatalf("expected filing to stop at %s: %v, writes %v", failOn, err, f.state().Writes)
			}
			if mode == "saved standing only" {
				if got := f.document().Filed[70][d.Key]; got != 50 {
					t.Fatalf("original standing = #%d, want #50", got)
				}
				f.seed(func(doc *issue.Document) { delete(doc.ReviewFilings[70], d.Key) })
			}
			f.edit(func(st *ghState) {
				if mode == "deleted match" {
					delete(st.Others, 50)
					st.DeletedIssue = 50
					return
				}
				st.setIssueState(50, "closed", reason)
				now := time.Now()
				st.update(50, func(i *github.Issue) { i.ClosedAt = &now })
				st.ListedOpen = map[int]bool{50: true}
			})

			number, wantCreates, exclusion := 100, 1, ""
			switch mode {
			case "lost create":
				f.edit(func(st *ghState) { st.FailOn, st.Lost = "POST issues", true })
				if err := f.reconcile(); err == nil || f.state().Issue.State != "open" || f.writes("POST issues") != 1 {
					t.Fatalf("expected an interrupted create: %v, writes %v", err, f.state().Writes)
				}
				if body := f.state().view(number).Body; strings.Count(body, "This resembles #50") != 1 {
					t.Fatalf("new issue should mention the recently closed match once: %q", body)
				}
				f.reopenStore()
				f.edit(func(st *ghState) {
					st.setIssueState(50, "open", "")
					st.update(50, func(i *github.Issue) { i.ClosedAt = nil })
				})
			case "another match":
				number, wantCreates, exclusion = 51, 0, "matched-issue"
				f.add(github.Issue{Number: number, Title: d.Title, Body: d.Body})
			}
			f.must()
			if mode == "deleted match" {
				f.reopenStore()
				f.must()
				if f.writes(failOn) != 1 {
					t.Errorf("duplicate comment was retried after its destination disappeared: %v", f.state().Writes)
				}
			}
			if f.writes("POST issues") != wantCreates || f.state().Issue.State != "closed" {
				t.Fatalf("filing did not complete with %d creates: %v", wantCreates, f.state().Writes)
			}
			closing := f.commentsOn(7, issue.MarkerPrefix(issue.KindClosing))
			isMatch := mode == "another match"
			if len(closing) != 1 || !strings.Contains(closing[0], fmt.Sprintf("- #%d ", number)) ||
				strings.Contains(closing[0], "an existing issue stands") != isMatch {
				t.Fatalf("closing comment should name #%d (matched %t): %q", number, isMatch, closing)
			}
			doc := f.document()
			if got := doc.Filed[70][d.Key]; got != number {
				t.Errorf("standing = #%d, want #%d", got, number)
			}
			if isMatch && doc.ReviewFilings[70][d.Key].Matched != number {
				t.Errorf("replayed filing did not pin #%d: %+v", number, doc.ReviewFilings[70][d.Key])
			}
			ghIssue := f.state().view(number)
			got := f.filedReviewFollowUp(number)
			if got.Exclusion != exclusion || got.Revision != filing.Revision(ghIssue.Title, ghIssue.Body) {
				t.Errorf("recovered provenance = %+v, want the issue's revision and exclusion %q", got, exclusion)
			}
		})
	}
}

func TestDuplicateIsNotFiled(t *testing.T) {
	existing := leaseDraft()
	existing.Title = "Parse the lease file"
	t.Run("an open issue", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: existing.Title, Body: existing.Body})
		f.add(github.Issue{Number: 40, Title: "Forty", Body: "Waits for the lease parser"})
		d := leaseDraft()
		d.Blocks = []int{40}

		first := f.mustFile(d)
		written := len(f.state().Writes)
		second := f.mustFile(d)

		st := f.state()
		if f.writes("POST issues") != 0 || !first[0].Matched || first[0].Issue.Number != 50 || second[0].Issue.Number != 50 {
			t.Errorf("standing %+v then %+v, writes %q", first[0], second[0], st.Writes)
		}
		if len(st.Writes) != written {
			t.Errorf("the second pass wrote %q", st.Writes[written:])
		}
		comments := f.commentsOn(50, "the lease parser rejects a truncated entry.")
		if len(comments) != 1 || strings.Contains(comments[0], "**Design:**") {
			t.Errorf("comments %q", comments)
		}
		if !slices.Equal(st.Edges[40], []int{50}) {
			t.Errorf("#40 blocked by %v", st.Edges[40])
		}
	})
}

// Matching a named prerequisite or dependant would lose the distinct work and
// could make the existing issue wait on its own dependant. Reject a filter
// that excludes only one link direction or discards a match after scoring,
// overlooking another strong match in the remaining corpus.
func TestDraftIsNotMatchedToItsLinkedIssue(t *testing.T) {
	a, b := leaseDraft(), tableDraft()
	a.BlockedBy = []int{50, 51}
	b.Blocks = []int{60}
	t.Run("new issues", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: a.Title, Body: a.Body})
		f.add(github.Issue{Number: 51, Title: "Verify signatures", Body: "Check cryptographic signatures"})
		f.add(github.Issue{Number: 60, Title: b.Title, Body: b.Body})
		f.edit(func(st *ghState) { st.Edges = map[int][]int{51: {50}} })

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
		f.edit(func(st *ghState) { st.Edges = map[int][]int{51: {50}} })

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
		d := leaseDraft()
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

// Reject filing that drops the workflow on a match, adds it to the acceptance
// section of a new issue, or places it inside an unclosed fence in the draft.
func TestDraftWorkflowIsPublished(t *testing.T) {
	d := leaseDraft()
	d.Body = "Read leases from disk.\n\n**Done when:** The command rejects a malformed lease."
	d.Workflow = &roles.OperatorWorkflow{
		Start: "A runner with leases on disk", Commands: "seter-runner --check-leases",
		Progress: "Each malformed lease is named.", Errors: "Remove the named lease and rerun.", End: "Every lease parses.",
	}
	workflow := d.Workflow.Markdown()
	t.Run("matching open issue", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body})

		first := f.mustFile(d)
		written := len(f.state().Writes)
		second := f.mustFile(d)

		if !first[0].Matched || first[0].Issue.Number != 50 || second[0].Issue.Number != 50 || f.writes("POST issues") != 0 {
			t.Fatalf("standing %+v then %+v, writes %q", first[0], second[0], f.state().Writes)
		}
		if st := f.state(); st.view(50).Body != d.Body || len(st.Writes) != written {
			t.Errorf("matched issue changed or repeat wrote again: %q", st.Writes)
		}
		comments := f.commentsOn(50, issue.MarkerPrefix(issue.KindDraft))
		if len(comments) != 1 || !strings.Contains(comments[0], workflow+issue.DoneWhen(d.Body)) {
			t.Errorf("duplicate comments lack the workflow and acceptance criteria: %q", comments)
		}
	})
	for name, suffix := range map[string]string{"terminal acceptance section": "", "unclosed fence": "\n\n```text\nmalformed lease"} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			d := d
			d.Body += suffix
			got := f.mustFile(d)[0].Issue

			if !strings.HasPrefix(got.Body, workflow+d.Body) {
				t.Errorf("workflow must precede the submitted body:\n%s", got.Body)
			}
			want, _ := issues.Section(d.Body, issue.DoneWhenName)
			section, ok := issues.Section(got.Body, issue.DoneWhenName)
			if !ok || !strings.HasPrefix(section, want) || strings.Contains(section, "**Intended operator workflow**") {
				t.Errorf("filed acceptance section %q, want %q without the workflow", section, want)
			}
		})
	}
}

// Only recent closed issues count: an implementation that compares with every
// closed issue refuses to file again what was fixed long ago.
func TestOldClosedIssueIsNoMatch(t *testing.T) {
	f := newFiling(t)
	d := leaseDraft()
	old := time.Now().Add(-60 * 24 * time.Hour)
	f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, State: "closed", ClosedAt: &old})

	got := f.mustFile(d)

	if got[0].Matched || f.writes("POST issues") != 1 {
		t.Errorf("standing %+v, writes %q", got[0], f.state().Writes)
	}
}

// Two issues repeat the draft, the weaker under the draft's parent: that one
// matches. An implementation that ignores the parent takes the better score.
func TestSameParentComparedFirst(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	stale := issue.Draft{
		Key: "stale", Title: "Reject a stale head after a rebase", Kind: issue.DraftTask,
		Body: formBody("the checker reads the ledger and rejects a stale head after a rebase of internal/control/phase.go", "a stale head is rejected."),
	}
	f.add(github.Issue{Number: 51, Title: stale.Title, Body: stale.Body})
	f.add(github.Issue{Number: 52, Title: "Reject a stale head", Body: "checker ledger head rebase sandbox timeout budget scheduler network harness retries"})
	f.add(github.Issue{Number: 53, Title: "Other", Body: "render the status line in the terminal"})
	f.edit(func(st *ghState) { st.Parents = map[int]int{52: 20} })
	stale.Parent = 20

	got := f.mustFile(stale)

	if !got[0].Matched || got[0].Issue.Number != 52 {
		t.Errorf("standing %+v", got[0])
	}
	stale.Parent = 0
	f.edit(func(st *ghState) { st.Writes = nil })
	if got := f.mustFile(stale); got[0].Issue.Number != 51 {
		t.Errorf("without a parent: standing %+v", got[0])
	}
}

// An epic is compared only with epics and a task only with what is not one: an
// implementation that compares across them matches the task to the epic.
func TestTaskIsNotMatchedToItsEpic(t *testing.T) {
	d := leaseDraft()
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
	d := leaseDraft()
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
			f.s.self = "kindling-bot"
			f.s.authors = admittedAuthors(f.s.self, f.s.trusted)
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

func (f *fixture) triaged(started time.Time, action, title, body string) ledger.Attempt {
	return triageRow(ledger.Triage{Action: action, Title: title, Body: body, Reason: "needs it"}, withStarted(started))
}

var triageStart = time.Date(2026, 12, 5, 1, 2, 3, 456789000, time.UTC)

// Triage filed with a marker that has no key. A replay of the same triage entry
// finds that issue, though it is closed: an implementation that ignores markers
// from before keys files it again.
func TestTriageReplayFindsAnOldFiling(t *testing.T) {
	f := newFiling(t)
	old, err := issue.EncodeMarker(issue.KindOrigin, struct {
		For     int       `json:"for"`
		Started time.Time `json:"started"`
	}{7, triageStart})
	if err != nil {
		t.Fatal(err)
	}
	d := leaseDraft()
	f.add(github.Issue{Number: 60, Title: d.Title, Body: d.Body + "\n\n" + old, State: "closed"})
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))

	f.must()

	st := f.state()
	assertNoStatements(t, f)
	assertNotHeld(t, f)
	if f.writes("POST issues") != 0 || len(st.Edges[7]) != 0 {
		t.Errorf("writes %q, statements %q, labels %q", st.Writes, f.statements(), f.labels())
	}
	if next := f.next(); next.kind != actTriage || !strings.Contains(next.reason, "#60") || !strings.Contains(next.reason, "closed") {
		t.Errorf("next = %s, %q, want triage with the refusal", next.kind, next.reason)
	}
}

// An accepted write is not a link or a parent, so the batch is not reported as
// filed, and triage records nothing.
func TestReportedOnlyAfterReadBack(t *testing.T) {
	t.Run("links", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 40, Title: "Forty", Body: "Waits"})
		f.edit(func(st *ghState) { st.HideEdges = 40 })
		d := leaseDraft()
		d.Blocks = []int{40}
		_, err := f.fileDrafts(d)
		if err == nil || isRefusal(err) || len(f.state().Hidden[40]) != 1 {
			t.Errorf("err = %v, hidden %v", err, f.state().Hidden)
		}
	})
	t.Run("parents", func(t *testing.T) {
		f := newFiling(t)
		f.addEpic(30)
		f.edit(func(st *ghState) { st.Parent, st.HideParent = 30, 30 })
		_, err := f.fileDrafts(leaseDraft())
		if err == nil || isRefusal(err) || f.writes("POST issues/30/sub_issues") != 1 {
			t.Errorf("err = %v, writes %q", err, f.state().Writes)
		}
	})
	t.Run("triage", func(t *testing.T) {
		f := newFiling(t)
		f.edit(func(st *ghState) { st.HideEdges = 7 })
		d := leaseDraft()
		f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))
		if err := f.reconcile(); err == nil {
			t.Fatal("reconcile reported the filing")
		}
		if slices.Contains(strings.Fields(f.outcomes()), ledger.OutcomeDeferred) || len(f.state().Edges[7]) != 0 {
			t.Errorf("ledger %q, edges %v", f.outcomes(), f.state().Edges)
		}
	})
}

// The bound is checked before any write: an implementation that checks it while
// filing opens the drafts up to it first.
func TestBatchOverTheBound(t *testing.T) {
	f := newFiling(t)
	f.s.config().Limits.FiledDrafts = 2
	batch := []issue.Draft{leaseDraft(), tableDraft(), budgetDraft()}

	if _, err := f.fileDrafts(batch...); !isRefusal(err) || len(f.state().Writes) != 0 {
		t.Errorf("err = %v, writes %q", err, f.state().Writes)
	}
	if got := f.mustFile(batch[:2]...); len(got) != 2 || len(f.created()) != 2 {
		t.Errorf("a batch at the bound: %d standing, %d filed", len(got), len(f.created()))
	}
}

// Checking only direct blockers would link 7 to 40 and close the cycle.
func TestTriageRefusesCycle(t *testing.T) {
	f := newFiling(t)
	d := leaseDraft()
	f.add(github.Issue{Number: 40, Title: d.Title, Body: d.Body})
	f.add(github.Issue{Number: 41, Title: "Forty-one", Body: "Between"})
	f.edit(func(st *ghState) { st.Edges = map[int][]int{40: {41}, 41: {7}} })
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))

	f.must()

	st := f.state()
	assertNotHeld(t, f)
	assertNoStatements(t, f)
	if len(st.Edges[7]) != 0 {
		t.Errorf("edges %v, labels %q, statements %q", st.Edges, f.labels(), f.statements())
	}
	if next := f.next(); next.kind != actTriage || !strings.Contains(next.reason, "cycle") {
		t.Errorf("next = %s, %q, want triage with the cycle", next.kind, next.reason)
	}
	if f.writes("POST issues") != 0 {
		t.Errorf("writes %q", st.Writes)
	}
}

// GitHub can accept the first link without showing it to the next walk.
func TestCycleThroughAnUnseenWrite(t *testing.T) {
	f := newFiling(t)
	f.add(github.Issue{Number: 8, Title: "Eight", Body: "Between"})
	f.edit(func(st *ghState) { st.HideEdges = 100 })
	d := leaseDraft()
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
	f.edit(func(st *ghState) {
		st.ForeignBlockers = map[int][]github.Issue{8: {{Number: 9, ID: 98765, State: "open", RepositoryURL: "https://api.github.com/repos/other/repo"}}}
	})
	d := leaseDraft()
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
	f.edit(func(st *ghState) {
		st.Parents = map[int]int{41: 40, 42: 41}
		st.SubIssues = map[int][]github.Issue{40: {st.view(41)}, 41: {st.view(42)}}
		st.Edges = map[int][]int{41: {7}}
	})
	st := f.state()
	links := []filing.Link{{Waiting: st.Issue, Blocker: st.view(40)}, {Waiting: st.Issue, Blocker: st.view(42)}}

	if err := f.s.filer.AddLinks(context.Background(), links, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.state().Edges[7]; !slices.Equal(got, []int{40, 42}) || f.writes(postPrerequisite) != 2 {
		t.Errorf("blockers = %v, writes = %d, want [40 42] and two writes", got, f.writes(postPrerequisite))
	}
}

// Triage opens its blocker through the operation: an implementation that still
// opens it itself has no key, no parent and no duplicate check.
func TestTriageFilesThroughTheOperation(t *testing.T) {
	f := newFiling(t, "area/x")
	f.addEpic(30)
	f.edit(func(st *ghState) { st.Parent = 30 })
	d := leaseDraft()
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))

	f.must()

	made := f.created()
	if len(made) != 1 {
		t.Fatalf("%d issues filed", len(made))
	}
	o, err := issue.OriginOf(made[0], f.s.trusts)
	if err != nil || o == nil || o.For != 7 || o.DraftKey() != fmt.Sprintf("triage-%d", triageStart.UnixNano()) {
		t.Errorf("origin %+v, %v", o, err)
	}
	i := f.state().view(made[0].Number)
	if !i.HasLabel(issue.LabelTask) || !i.HasLabel("area/x") || f.parentOf(i.Number) != 30 || !slices.Equal(f.state().Edges[7], []int{i.Number}) {
		t.Errorf("labels %v, parent %d, edges %v", i.Labels, f.parentOf(i.Number), f.state().Edges)
	}

	// A second triage that asks for the same work is a duplicate of the issue.
	f.record(append(f.ledger(), f.triaged(triageStart.Add(time.Hour), ledger.TriageTask, d.Title, d.Body))...)
	f.must()

	if len(f.created()) != 1 || !slices.Equal(f.state().Edges[7], []int{made[0].Number}) {
		t.Errorf("issues filed %d, edges %v, writes %q", len(f.created()), f.state().Edges, f.state().Writes)
	}
}

// A lost dependency-write response leaves the newly filed blocker excluded
// from selection. Its home must remain runnable to finish the filing.
func TestTriageFilingResumesThroughResync(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(30)
	f.edit(func(st *ghState) {
		st.Issue.User.Login = "me"
		st.Parent = 30
		st.FailOn, st.Lost = postPrerequisite, true
		st.ListGraph = true
	})
	d := leaseDraft()
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))
	if err := f.reconcile(); err == nil || !slices.Equal(f.state().Edges[7], []int{100}) {
		t.Fatalf("expected a lost dependency write: %v, edges %v", err, f.state().Edges)
	}
	f.reopenStore()
	f.s.resetScheduler()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if selected[100] || !f.s.queued(7) {
		t.Fatalf("unverified blocker selected or home idle: %v", selected)
	}
	f.must()
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || len(f.created()) != 1 {
		t.Fatalf("replay did not schedule the verified blocker: %v", selected)
	}
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending {
		t.Fatalf("destination reservation after replay = %t, %v", pending, err)
	}
}

// Reject keeping an abandoned triage registration after its home closes.
// The draft must become schedulable and the destination epic closable.
func TestResyncReleasesClosedHomeFiling(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(30)
	f.edit(func(st *ghState) {
		st.Issue.User.Login = "me"
		st.Parent = 30
		st.SubIssues = map[int][]github.Issue{30: {st.Issue}}
		st.FailOn = postPrerequisite
		st.ListGraph = true
	})
	d := leaseDraft()
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 30 {
		t.Fatalf("expected interrupted filing after placement: %v, writes %v", err, f.state().Writes)
	}
	ctx := context.Background()
	f.s.resync(ctx)
	o, err := f.s.observe(ctx, 30)
	selected := f.selection()
	if err != nil || parent(o).reason != "parent: waiting for filing to finish" || selected[100] {
		t.Fatalf("interrupted filing not reserved: %v, %v, selection %v", parent(o), err, selected)
	}
	f.edit(func(st *ghState) { st.Issue.State = "closed" })
	f.reopenStore()
	// Reject releasing an abandoned home before its state has been read.
	f.edit(func(st *ghState) { st.FailOn = "GET issues/7" })
	f.s.resync(ctx)
	if pending, err := f.s.store.PendingFiling(30); err != nil || !pending || f.state().FailOn != "" {
		t.Fatalf("reservation after failed home read = %t, %v, failure remaining %q", pending, err, f.state().FailOn)
	}
	// A failed recent PR page read must not prevent release of this home.
	f.edit(func(st *ghState) { st.FailOn = "GET pulls?state=closed&sort=updated&direction=desc&per_page=100" })
	f.s.resync(ctx)
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending || f.state().FailOn != "" {
		t.Fatalf("reservation after failed closed PR read = %t, %v, failure remaining %q", pending, err, f.state().FailOn)
	}
	f.s.resync(ctx)
	o, err = f.s.observe(ctx, 30)
	selected = f.selection()
	if err != nil || parent(o).reason == "parent: waiting for filing to finish" || !selected[100] {
		t.Fatalf("abandoned filing still reserved: %v, %v, selection %v", parent(o), err, selected)
	}
	f.edit(func(st *ghState) {
		st.update(100, func(i *github.Issue) { i.State = "closed" })
		st.SubIssues[30] = []github.Issue{st.Issue, st.view(100)}
	})
	if err := f.s.reconcile(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if f.state().view(30).State != "closed" {
		t.Fatal("epic did not close after all sub-issues closed")
	}
}

// Reject releasing every registration with a closed home. A merged pull
// request with unfinished filing must retain it until recovery verifies it.
func TestResyncPreservesClosedHomeFilingRecovery(t *testing.T) {
	t.Run("recent page", func(t *testing.T) { testResyncPreservesClosedHomeFilingRecovery(t, false) })
	t.Run("off page", func(t *testing.T) { testResyncPreservesClosedHomeFilingRecovery(t, true) })
}

// offPageGitHub hides the home's PR from the recent closed page while
// leaving it visible to branch-specific and full-history reads.
type offPageGitHub struct{ fakeGitHub }

func (g offPageGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls" && r.URL.Query().Get("state") == "closed" && r.URL.Query().Get("sort") == "updated" {
		// The page is filled by unrelated closed PRs.
		prs := make([]github.PR, 100)
		for i := range prs {
			prs[i].Number, prs[i].State = 200+i, "closed"
		}
		rec := httptest.NewRecorder()
		if err := json.NewEncoder(rec).Encode(prs); err != nil {
			return nil, err
		}
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	}
	return g.fakeGitHub.RoundTrip(r)
}

func testResyncPreservesClosedHomeFilingRecovery(t *testing.T, offPage bool) {
	t.Helper()
	f := newFiling(t, "kind/design")
	a := designDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	d := leaseDraft()
	d.BlockedBy = []int{8}
	f.postDrafts(a.Started, d)
	f.closeBeforeFiling()
	f.edit(func(st *ghState) { st.FailOn = "POST issues/100/dependencies/blocked_by" })
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 40 {
		t.Fatalf("expected interrupted merged filing: %v, writes %v", err, f.state().Writes)
	}
	f.reopenStore()
	ctx := context.Background()
	if offPage {
		f.transport.use(offPageGitHub{f.fake()})
	} else {
		// The home's own observation keeps the reservation during a failed page read.
		f.edit(func(st *ghState) { st.FailOn = "GET pulls?state=closed&sort=updated&direction=desc&per_page=100" })
	}
	for range 3 {
		f.s.resetScheduler()
		f.s.resync(ctx)
		pending, err := f.s.store.PendingFiling(40)
		selected := f.selection()
		if err != nil || !pending || selected[100] || f.state().FailOn != "" {
			t.Fatalf("recovery reservation = %t, %v, selection %v, failure remaining %q", pending, err, selected, f.state().FailOn)
		}
		if !f.s.queued(7) {
			t.Fatal("resync did not queue the closed home")
		}
	}
	f.must()
	f.s.resync(ctx)
	pending, err := f.s.store.PendingFiling(40)
	selected := f.selection()
	if err != nil || pending || !selected[100] {
		t.Fatalf("completed recovery reservation = %t, %v, selection %v", pending, err, selected)
	}
	if len(f.created()) != 1 || len(f.closings()) != 1 || !slices.Equal(f.state().Edges[100], []int{8}) {
		t.Fatalf("recovery did not finish filing: %v", f.state().Writes)
	}
}

// Reject retaining a closed spike's grooming reservation just because its
// merged PR has no closing account and appears on the recent closed page.
func TestResyncReleasesClosedSpikeFiling(t *testing.T) {
	f := newFiling(t, "kind/spike")
	f.addEpic(30)
	f.add(github.Issue{Number: 10, Title: "Waiting issue"})
	pr := openPR("report-head", true)
	pr.Merged, pr.State, pr.Head.Ref = true, "closed", issue.BranchName(7)
	f.edit(func(st *ghState) {
		st.PR, st.Parent = pr, 30
		st.Edges = map[int][]int{10: {7}}
		st.FailOn = "POST issues/10/dependencies/blocked_by"
		st.ListGraph = true
	})
	a := doneRow(config.RoleInvestigator, withHead(pr.Head.SHA))
	a.Answer, a.Report = "answered", "docs/spikes/7-registry.md"
	a.Followups, a.Dependants = spikeFollowups()[:1], []int{10}
	f.record(a)
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 30 {
		t.Fatalf("expected interrupted grooming: %v, writes %v", err, f.state().Writes)
	}
	f.edit(func(st *ghState) { st.Issue.State = "closed" })
	ctx := context.Background()
	o, err := f.s.observe(ctx, 30)
	if err != nil || parent(o).reason != "parent: waiting for filing to finish" || f.document().Closing != nil {
		t.Fatalf("expected unfinished grooming reservation: %v, %v", parent(o), err)
	}
	f.s.resync(ctx)
	if membership, err := f.s.store.Membership(); err != nil || membership.Homes[7] {
		t.Fatalf("closed spike filing still active: %v, %v", membership.Homes, err)
	}
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending {
		t.Fatalf("closed spike reservation = %t, %v", pending, err)
	}
	o, err = f.s.observe(ctx, 30)
	if err != nil || parent(o).reason == "parent: waiting for filing to finish" {
		t.Fatalf("closed spike still holds epic: %v, %v", parent(o), err)
	}
}

// A triage refusal after creating and placing a task must not permanently
// exclude it from selection. A later decision may still adopt it as a match.
func TestTriageFilingReleasesRefusedDraft(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(20)
	f.add(github.Issue{Number: 40, Title: "Prerequisite"})
	f.edit(func(st *ghState) {
		st.Issue.User.Login = "me"
		st.Parent = 20
		st.Edges = map[int][]int{40: {7}}
		st.ListGraph = true
	})
	d := leaseDraft()
	first := f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body)
	first.Triage.BlockedBy = []int{40}
	f.record(first)
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeRefused || len(f.created()) != 1 || f.parentOf(100) != 20 {
		t.Fatalf("expected refusal after creating a draft: %s, %v", f.outcomes(), f.state().Writes)
	}
	assertNotHeld(t, f)
	f.reopenStore()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[100] {
		t.Fatal("refused triage draft remained unscheduled")
	}
	f.edit(func(st *ghState) { delete(st.Edges, 40) })
	f.record(append(f.ledger(), f.triaged(triageStart.Add(time.Hour), ledger.TriageTask, d.Title, d.Body))...)
	f.must()
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || len(f.created()) != 1 || !slices.Equal(f.state().Edges[7], []int{100}) {
		t.Fatalf("verified match remained unscheduled: %v, edges %v", selected, f.state().Edges)
	}
}

// A refusal after placing a new epic and its child task keeps both
// excluded while the source's filing hold stands. Reject either immediate
// retirement or permanent exclusion after a maintainer releases the hold
// on a home that no longer qualifies for ordinary work.
func TestFilingRefusedDraftsWaitForHoldRelease(t *testing.T) {
	f := newFiling(t, "kind/design")
	a := designDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.addEpic(20)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	f.add(github.Issue{Number: 9, Title: "Dependent work", Labels: []github.Label{{Name: "kindling"}}})
	d := underEpic(leaseDraft())
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	f.postDrafts(a.Started, schedulerEpic(), d)
	f.edit(func(st *ghState) {
		st.Issue.User.Login = "me"
		st.Edges = map[int][]int{9: {7}}
		st.ListGraph, st.TrackPR = true, true
	})
	f.must()
	assertHeld(t, f)
	if len(f.created()) != 2 || f.parentOf(100) != 20 || f.parentOf(101) != 100 {
		t.Fatalf("expected refusal after placement: %v", f.state().Writes)
	}
	f.reopenStore()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[7] {
		t.Fatal("the dependent work should select the design during the hold")
	}
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected during the hold: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || claimed {
		t.Fatalf("refused epic claim during hold = %t, %v", claimed, err)
	}
	f.drain()
	f.edit(func(st *ghState) { delete(st.Edges, 9) })
	f.removeLabel(issue.LabelActionNeeded)
	f.s.resync(ctx)
	selected = f.selection()
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected before the ledger recorded release: %v", selected)
	}
	if selected[7] || !f.s.queued(7) {
		t.Fatalf("expected release-only reconciliation for the unselected home: %v", selected)
	}
	// The fresh reconcile must respect a hold that reappears after listing.
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.must()
	if !f.document().Ledger.Escalated() {
		t.Fatalf("recorded release despite fresh hold: %s", f.outcomes())
	}
	// Reject skipping a late pull request hold during an unselected home's
	// resync or reconciliation. Its label still holds the drafts after closure.
	f.addOpenPR()
	f.edit(func(st *ghState) { st.addPRLabel(issue.LabelActionNeeded, "a") })
	f.removeLabel(issue.LabelActionNeeded)
	f.drain()
	f.s.resync(ctx)
	selected = f.selection()
	if selected[7] || !f.s.queued(7) {
		t.Fatalf("expected the unselected home to be queued to record the PR hold: %v", selected)
	}
	f.must()
	f.closePR()
	f.must()
	if !f.document().Ledger.Escalated() {
		t.Fatalf("recorded release despite the labelled closed pull request: %s", f.outcomes())
	}
	f.removePRLabel(issue.LabelActionNeeded)
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeReleased {
		t.Fatalf("expected recorded release: %s", f.outcomes())
	}
	f.s.resync(ctx)
	selected = f.selection()
	if selected[7] {
		t.Fatal("recording release reselected the design for ordinary work")
	}
	if !selected[101] || !selected[100] {
		t.Fatalf("refused drafts remained excluded after release: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || !claimed {
		t.Fatalf("refused epic claim after hold = %t, %v", claimed, err)
	}
}

// Reject retiring a closed recovery home's refused drafts before release, or
// relying on the recent closed-PR page to queue that release.
func TestFilingRefusedDraftsWaitForClosedRecoveryHomeRelease(t *testing.T) {
	f := newFiling(t, "kind/design")
	a := designDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	d := leaseDraft()
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	f.postDrafts(a.Started, d)
	f.closeBeforeFiling()
	f.edit(func(st *ghState) { st.TrackPR = true })
	f.must()
	assertHeld(t, f)
	if !f.document().Ledger.Escalated() {
		t.Fatalf("expected recorded hold: %s", f.outcomes())
	}
	if len(f.created()) != 1 || f.parentOf(100) != 40 || len(f.closings()) != 0 {
		t.Fatalf("expected refusal after placement with closing pending: %v", f.state().Writes)
	}

	f.transport.use(offPageGitHub{f.fake()})
	ctx := context.Background()
	for _, labelRemoved := range []bool{false, true} {
		if labelRemoved {
			f.drain()
			f.removeLabel(issue.LabelActionNeeded)
		}
		f.s.resync(ctx)
		m, err := f.s.store.Membership()
		selected := f.selection()
		if err != nil || !m.RefusedHomes[7] || !m.Pending[100] || selected[100] {
			t.Fatalf("refused draft before release (label removed = %t): retained=%t, selected=%t, err=%v",
				labelRemoved, m.Pending[100], selected[100], err)
		}
	}
	if !f.s.queued(7) {
		t.Fatal("resync did not queue the closed home for release")
	}
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeReleased {
		t.Fatalf("expected recorded release: %s", f.outcomes())
	}
	f.s.resync(ctx)
	m, err := f.s.store.Membership()
	selected := f.selection()
	if err != nil || m.RefusedHomes[7] || m.Pending[100] || !selected[100] {
		t.Fatalf("refused draft after release: retained=%t, selected=%t, err=%v", m.Pending[100], selected[100], err)
	}
}

// Reject keeping refused drafts reserved after the maintainer closes their
// held home, even though no merged PR can bring the home back into reconcile.
func TestFilingRefusedDraftsRetireWhenHeldHomeCloses(t *testing.T) {
	f := newFiling(t, "kind/design")
	f.addEpic(40)
	f.addEpic(20)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	f.add(github.Issue{Number: 9, Title: "Dependent work", Labels: []github.Label{{Name: "kindling"}}})
	f.edit(func(st *ghState) {
		st.Issue.User.Login = "me"
		st.Parent = 40
		st.Edges = map[int][]int{9: {7}}
		st.ListGraph, st.TrackPR = true, true
	})
	d := underEpic(leaseDraft())
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	// File from the issue itself, as closure-mode filing does without a PR.
	_, err := f.fileDrafts(schedulerEpic(), d)
	if !isRefusal(err) || len(f.created()) != 2 || f.parentOf(100) != 20 || f.parentOf(101) != 100 {
		t.Fatalf("expected refusal after placement: %v, writes %v", err, f.state().Writes)
	}
	ctx := context.Background()
	if err := f.s.handOver(ctx, observed{Snapshot: issue.Snapshot{Issue: f.state().Issue}}, fixedStatement(ledger.CauseTriage, err.Error())); err != nil {
		t.Fatal(err)
	}
	assertHeld(t, f)
	f.reopenStore()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[7] || !f.document().Ledger.Escalated() {
		t.Fatalf("expected selected home with a recorded hold: %v, %s", selected, f.outcomes())
	}
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected during the hold: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || claimed {
		t.Fatalf("refused epic claim during hold = %t, %v", claimed, err)
	}
	f.edit(func(st *ghState) { st.Issue.State = "closed" })
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || !selected[101] {
		t.Fatalf("refused drafts remained excluded after home closed: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || !claimed {
		t.Fatalf("refused epic claim after home closed = %t, %v", claimed, err)
	}
	if !f.document().Ledger.Escalated() || slices.ContainsFunc(f.ledger(), func(a ledger.Attempt) bool { return a.Outcome == ledger.OutcomeReleased }) {
		t.Fatalf("closing the home changed its hold ledger: %s", f.outcomes())
	}
}

func TestFilingStandsAloneUnderClosedDefaultEpic(t *testing.T) {
	f := newFiling(t)
	f.addEpic(30)
	f.edit(func(st *ghState) {
		st.Parent = 30
		st.update(30, func(i *github.Issue) { i.State = "closed" })
	})
	d := leaseDraft()
	f.mustFile(d)
	if f.parentOf(100) != 0 || f.writes("POST issues/30/sub_issues") != 0 {
		t.Fatal("draft was attached to a closed default epic")
	}
}

// A split whose marker cannot fit is refused before any filing effects.
// The abandoned triage must not leave a reservation on the parent epic.
func TestTriageSplitRefusalLeavesNoRegistration(t *testing.T) {
	f := newFiling(t)
	f.addEpic(30)
	f.edit(func(st *ghState) {
		st.Parent = 30
		st.Issue.Body = strings.Repeat("x", issue.MaxCommentBody)
	})
	f.record(triageRow(replanDecision(ledger.TriageSplit, ""), func(a *ledger.Attempt) {
		a.TriageTarget = &ledger.TriageTarget{}
	}))
	f.must()
	last := f.document().Ledger.Last()
	if last.Outcome != ledger.OutcomeRefused || !strings.Contains(last.Detail, "no room to record the pending split") {
		t.Fatalf("expected marker size refusal, got %+v", last)
	}
	f.reopenStore()
	if claimed, err := f.s.store.ClaimEpic(30, 0, ""); err != nil || !claimed {
		t.Fatalf("refused split still reserves the parent: %t, %v", claimed, err)
	}
	if f.writes("POST issues") != 0 || f.writes("PATCH issues/7") != 0 {
		t.Fatalf("refused split made filing writes: %v", f.state().Writes)
	}
}

// triagedDefect is a triage entry for the action that says what kind of defect
// the issue it files fixes.
func (f *fixture) triagedDefect(action, defect string) ledger.Attempt {
	d := leaseDraft()
	a := f.triaged(triageStart, action, d.Title, d.Body)
	a.Triage.Defect = defect
	return a
}

// createdLabels is the sorted label set of the one issue a test's triage opened.
func (f *fixture) createdLabels() []string {
	f.t.Helper()
	made := f.created()
	if len(made) != 1 {
		f.t.Fatalf("%d issues filed", len(made))
	}
	var names []string
	for _, l := range f.state().view(made[0].Number).Labels {
		names = append(names, l.Name)
	}
	slices.Sort(names)
	return names
}

// assertFiledPriority also checks the complete label set for migrated writes.
func assertFiledPriority(t *testing.T, i github.Issue, want string) {
	t.Helper()
	if got := i.FieldOptionByID(fakePriorityID); got != want {
		t.Errorf("#%d Priority = %q, want %q", i.Number, got, want)
	}
	for _, l := range i.Labels {
		if strings.HasPrefix(l.Name, "priority/") {
			t.Errorf("#%d has priority label %q", i.Number, l.Name)
		}
	}
}

// Rejects misclassifying a defect or assigning the top priority to every defect.
func TestTriageLabelsADefect(t *testing.T) {
	for name, tt := range map[string]struct {
		action, defect, option string
		want                   []string
	}{
		"none":                  {ledger.TriageTask, issue.DefectNone, "", []string{"kind/task", "kindling"}},
		"a ledger entry before": {ledger.TriageTask, "", "", []string{"kind/task", "kindling"}},
		"merged":                {ledger.TriageTask, issue.DefectMerged, "", []string{"bug", "kind/task", "kindling"}},
		"fails a check":         {ledger.TriageTask, issue.DefectFailsCheck, "p0", []string{"bug", "kind/task", "kindling"}},
		"a design that fails":   {ledger.TriageDesign, issue.DefectFailsCheck, "p0", []string{"bug", "kind/design"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFiling(t)
			f.record(f.triagedDefect(tt.action, tt.defect))

			f.must()

			if got := f.createdLabels(); !slices.Equal(got, tt.want) {
				t.Errorf("labels %v, want %v", got, tt.want)
			}
			assertFiledPriority(t, f.created()[0], tt.option)
		})
	}
}

// Rejects adding the labels to whatever issue stands for the draft, which would
// overrule a priority the maintainer set.
func TestRepeatedDefectKeepsItsLabels(t *testing.T) {
	f := newFiling(t)
	d := leaseDraft()
	f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body, Labels: []github.Label{{Name: "priority/p1"}}, FieldValues: fakePriorityValue("p3")})
	f.record(f.triagedDefect(ledger.TriageTask, issue.DefectFailsCheck))

	f.must()

	st := f.state()
	if got := st.view(50).FieldOption("Priority"); got != "p3" {
		t.Errorf("matched issue Priority = %q, want p3", got)
	}
	var labels []string
	for _, l := range st.view(50).Labels {
		labels = append(labels, l.Name)
	}
	if len(f.created()) != 0 || !slices.Equal(st.Edges[7], []int{50}) || !slices.Equal(labels, []string{"priority/p1"}) {
		t.Errorf("created %d, edges %v, labels %v", len(f.created()), st.Edges, labels)
	}
	for _, w := range st.Writes {
		if strings.Contains(w, "issues/50/labels") {
			t.Errorf("wrote %q", w)
		}
	}
}

// schedulerEpic is an epic draft under epic 20.
func schedulerEpic() issue.Draft {
	return issue.Draft{Key: "scheduler", Title: "Deliver the scheduler rewrite", Kind: issue.DraftEpic, Parent: 20, Body: formBody("Rewrite the scheduler so every slot is accounted for.", "every slot is accounted for.")}
}

// underEpic places d under the first draft, an epic.
func underEpic(d issue.Draft) issue.Draft {
	d.ParentDraft = 1
	return d
}

// An epic without an observable outcome must be refused before any write.
func TestEpicDraftNeedsDoneWhen(t *testing.T) {
	noDoneWhen := schedulerEpic()
	noDoneWhen.Body = "Rewrite the scheduler so every slot is accounted for."
	emptyDoneWhen := schedulerEpic()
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
	epic := schedulerEpic()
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
	f.edit(func(st *ghState) {
		st.Parent = 40
		st.Parents = map[int]int{41: 40}
		st.SubIssues = map[int][]github.Issue{40: {legacy}}
	})
	d := leaseDraft()
	d.Blocks = []int{42}
	first := f.mustFile(d)[0].Issue.Number
	writes := len(f.state().Writes)
	f.mustFile(d)
	st := f.state()
	if f.parentOf(first) != 40 || len(st.Edges) != 1 || !slices.Equal(st.Edges[42], []int{first}) {
		t.Errorf("unexpected placement or dependency links: parents %v, edges %v", st.Parents, st.Edges)
	}
	body := st.view(first).Body
	if strings.Contains(body, "**Accepts:**") || !issue.HasDoneWhen(body) {
		t.Errorf("unexpected filed body: %s", body)
	}
	if o, err := issue.OriginOf(st.view(first), f.s.trusts); err != nil || o == nil || o.Key != d.Key {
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
	d := leaseDraft()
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
	first, second := leaseDraft(), leaseDraft()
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
	d := leaseDraft()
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
	marked, ordinary, duplicate := leaseDraft(), tableDraft(), budgetDraft()
	marked.Kind, marked.KindlingChange = issue.DraftDesign, true
	duplicate.KindlingChange = true
	f.add(github.Issue{Number: 50, Title: duplicate.Title, Body: duplicate.Body, Labels: []github.Label{{Name: "priority/p2"}}, FieldValues: fakePriorityValue("p3")})

	filed := f.mustFile(marked, ordinary, duplicate)
	ctx := context.Background()
	check := func(n int, option string, want ...string) {
		t.Helper()
		i, err := f.s.gh.Issue(ctx, n)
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
	f.edit(func(st *ghState) {
		st.update(n, func(i *github.Issue) {
			i.FieldValues = fakePriorityValue("p2")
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
			name: "ordinary blocker", kindling: true, blocks: []int{ordinary},
			option: "p0",
			want:   []string{issue.LabelTask, "kindling"},
		},
		{
			// Legacy markers must not exempt explicit dependants.
			name: "legacy acceptance marker", kindling: true, blocks: []int{acceptance},
			option: "p0",
			want:   []string{issue.LabelTask, "kindling"},
		},
		{
			// Multiple explicit dependants also raise priority.
			name: "acceptance task and ordinary issue", kindling: true, blocks: []int{acceptance, ordinary},
			option: "p0",
			want:   []string{issue.LabelTask, "kindling"},
		},
		{
			// A marker naming a different epic also leaves priority unchanged.
			name: "Accepts names a different epic", kindling: true, blocks: []int{wrongEpic},
			option: "p0",
			want:   []string{issue.LabelTask, "kindling"},
		},
		{
			// Reject assigning a priority from blocks alone.
			name: "ordinary change blocks an issue", blocks: []int{ordinary},
			want: []string{issue.LabelTask, "kindling"},
		},
		{
			// Reject applying the ordinary kindling priority to a check failure.
			name: "check failure", kindling: true, defect: issue.DefectFailsCheck,
			option: "p0",
			want:   []string{issue.LabelBug, issue.LabelTask, "kindling"},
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
			f.edit(func(st *ghState) {
				st.Parents = map[int]int{acceptance: 40, wrongEpic: 40}
			})
			d := leaseDraft()
			d.KindlingChange, d.Blocks, d.Defect = tt.kindling, tt.blocks, tt.defect

			filed := f.mustFile(d)
			assertFiledPriority(t, filed[0].Issue, tt.option)

			if got := labelNames(filed[0].Issue); !slices.Equal(got, tt.want) {
				t.Errorf("filed labels %v, want %v", got, tt.want)
			}
		})
	}
}

func TestKindlingTriagePriorityOnCreation(t *testing.T) {
	f := newFiling(t)
	a := f.triagedDefect(ledger.TriageTask, issue.DefectMerged)
	a.Triage.KindlingChange = true
	f.record(a)

	f.must()

	if got, want := f.createdLabels(), []string{issue.LabelBug, issue.LabelTask, "kindling"}; !slices.Equal(got, want) {
		t.Errorf("triage labels %v, want %v", got, want)
	}
	assertFiledPriority(t, f.created()[0], "p0")
}

// Reject failing the filing when GitHub cannot set priority, repeating
// a refused create with the field, or treating an omitted name as a lost value.
func TestFilingReportsUnsetPriorityOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*ghState)
		want  string
		posts int
	}{
		{"set without name in response", func(*ghState) {}, "p1", 1},
		{"dropped", func(st *ghState) { st.DropFieldValues = true }, "", 1},
		{"refused", func(st *ghState) { st.RefuseFieldValues = true }, "", 2},
		{"field missing", func(st *ghState) { st.OmitPriorityField = true }, "", 1},
		{"option missing", func(st *ghState) { st.OmitPriorityOption = "p1" }, "", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFiling(t)
			f.edit(tc.setup)
			var logs bytes.Buffer
			f.logs.capture(&logs, slog.LevelError)
			d := leaseDraft()
			d.KindlingChange = true

			n := f.mustFile(d)[0].Issue.Number
			if got := f.mustFile(d)[0].Issue.Number; got != n || f.writes("POST issues") != tc.posts || len(f.created()) != 1 {
				t.Fatalf("repeated filing returned #%d, originally #%d, writes %v", got, n, f.state().Writes)
			}
			assertFiledPriority(t, f.state().view(n), tc.want)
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
	f.edit(func(st *ghState) {
		st.RefuseFieldValues = true
		st.FieldRateLimited = true
	})
	d := leaseDraft()
	d.KindlingChange = true
	if _, err := f.fileDrafts(d); err == nil || !strings.Contains(err.Error(), "secondary rate limit") {
		t.Fatalf("filing error = %v, want secondary rate limit", err)
	}
	if posted, created := f.writes("POST issues"), len(f.created()); posted != 1 || created != 0 {
		t.Fatalf("posted %d times and created %d issues, want one post and no issue", posted, created)
	}
}

// Reject an all-closed observation that wins over an interrupted filing from
// another home, even when the new issue's creation response was lost.
func TestFilingExcludesStaleEpicCloseAcrossRestart(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.edit(func(st *ghState) {
		st.SubIssues = map[int][]github.Issue{20: {subIssue(21, "closed", "completed")}}
		st.FailOn, st.Lost = "POST issues", true
	})
	ctx := context.Background()
	o, err := f.s.observe(ctx, 20)
	if err != nil || parent(o).kind != actCloseParent {
		t.Fatalf("initial observation: %+v, %v", o, err)
	}
	d := leaseDraft()
	d.Parent = 20
	if _, err := f.fileDrafts(d); err == nil {
		t.Fatal("expected lost response to create")
	}
	f.reopenStore()
	if err := f.s.closeParent(ctx, o); err != nil {
		t.Fatal(err)
	}
	if f.state().view(20).State != "open" || f.writes("POST issues/20/comments") != 0 {
		t.Fatal("stale observation closed epic during filing")
	}
	f.edit(func(st *ghState) { st.ListGraph = true })
	f.s.resync(ctx)
	selected := f.selection()
	if selected[100] {
		t.Fatal("new issue was selected before placement was verified")
	}
	f.mustFile(d)
	if err := f.s.closeParent(ctx, o); err != nil {
		t.Fatal(err)
	}
	if f.state().view(20).State != "open" || f.parentOf(100) != 20 {
		t.Fatal("stale observation ignored the newly placed open child")
	}
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] {
		t.Fatal("verified issue did not join selection")
	}
}

// Reject a registration that accepts a destination while its closure is
// claimed, or that attaches to it after the claim has completed.
func TestFilingCannotAttachToClaimedEpic(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.edit(func(st *ghState) { st.SubIssues = map[int][]github.Issue{20: {subIssue(21, "closed", "completed")}} })
	ctx := context.Background()
	if claimed, err := f.s.store.ClaimEpic(20, 0, ""); err != nil || !claimed {
		t.Fatalf("claim = %t, %v", claimed, err)
	}
	f.reopenStore()
	d := leaseDraft()
	d.Parent = 20
	if _, err := f.fileDrafts(d); err == nil || isRefusal(err) || len(f.state().Writes) != 0 {
		t.Fatalf("filing did not wait for claim: %v, writes %v", err, f.state().Writes)
	}
	if err := f.s.reconcile(ctx, 20); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.writes("POST issues") != 0 || f.writes("POST issues/20/sub_issues") != 0 {
		t.Fatalf("filing attached to closed epic: %v, writes %v", err, f.state().Writes)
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
			f.edit(func(st *ghState) {
				st.Parent = 20
				if missing == "placement" {
					st.HideParent = 20
				} else {
					st.HideEdges = 40
				}
			})
			d := leaseDraft()
			d.Blocks = []int{40}
			if _, err := f.fileDrafts(d); err == nil || isRefusal(err) {
				t.Fatalf("unverified filing = %v, want a retry", err)
			}
			f.reopenStore()
			for _, n := range []int{7, 20, 100} {
				if claimed, err := f.s.store.ClaimEpic(n, 0, ""); err != nil || claimed {
					t.Fatalf("claim #%d during filing = %t, %v", n, claimed, err)
				}
			}
			f.edit(func(st *ghState) { st.HideParent, st.HideEdges = 0, 0 })
			f.mustFile(d)
			for _, n := range []int{7, 20, 100} {
				if pending, err := f.s.store.PendingFiling(n); err != nil || pending {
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
	destination := f.state().view(20)
	hook := filing.Hooks{
		Destinations: []github.Issue{destination},
		Before: func() error {
			if err := f.s.gh.SetIssueBody(ctx, 20, "Transferred scope", destination.Body); err != nil {
				return err
			}
			return filing.Refusal("another destination changed")
		},
	}
	if _, err := f.s.filer.File(ctx, 7, 7, note, nil, hook); !isRefusal(err) {
		t.Fatalf("partial transfer = %v, want refusal", err)
	}
	f.reopenStore()
	if claimed, err := f.s.store.ClaimEpic(20, 0, ""); err != nil || !claimed {
		t.Fatalf("claim after partial transfer refusal = %t, %v", claimed, err)
	}
	if err := f.s.store.ReleaseEpic(20, false); err != nil {
		t.Fatal(err)
	}
	hook.Before = nil
	hook.Verify = func([]filing.Standing) error { return filing.Refusal("another transfer is unverified") }
	if _, err := f.s.filer.File(ctx, 7, 7, note, nil, hook); !isRefusal(err) {
		t.Fatalf("unverified transfer = %v, want refusal", err)
	}
	if claimed, err := f.s.store.ClaimEpic(20, 0, ""); err != nil || !claimed {
		t.Fatalf("claim after unverified transfer refusal = %t, %v", claimed, err)
	}
	if err := f.s.store.ReleaseEpic(20, false); err != nil {
		t.Fatal(err)
	}
	hook.Verify = nil
	if _, err := f.s.filer.File(ctx, 7, 7, note, nil, hook); err != nil {
		t.Fatal(err)
	}
	if pending, err := f.s.store.PendingFiling(20); err != nil || pending {
		t.Fatalf("pending transfer after verification = %t, %v", pending, err)
	}
}

// Reject cleanup that only runs for fresh registrations or only after
// placement. A retry can refuse a previously created, now closed draft.
func TestFilingReleasesRegistrationOnRefusedRetry(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.addEpic(30)
	f.edit(func(st *ghState) {
		st.Parent = 30
		st.FailOn = "POST issues/20/sub_issues"
	})
	d := leaseDraft()
	d.Parent, d.OriginKey = 20, "closure-lease"
	if _, err := f.fileDrafts(d, tableDraft()); err == nil || isRefusal(err) {
		t.Fatalf("expected interrupted placement, got %v", err)
	}
	if len(f.created()) != 2 {
		t.Fatalf("expected both drafts created before interruption: %v", f.state().Writes)
	}
	f.reopenStore()
	for _, n := range []int{7, 20, 30} {
		if claimed, err := f.s.store.ClaimEpic(n, 0, ""); err != nil || claimed {
			t.Fatalf("claim #%d during filing = %t, %v", n, claimed, err)
		}
	}
	f.edit(func(st *ghState) {
		st.update(100, func(i *github.Issue) { i.State = "closed" })
	})
	if _, err := f.fileDrafts(d, tableDraft()); !isRefusal(err) || !strings.Contains(err.Error(), "has since closed") {
		t.Fatalf("expected closed-draft refusal, got %v", err)
	}
	f.reopenStore()
	m, err := f.s.store.Membership()
	if err != nil || m.Homes[7] || !m.Pending[100] || !m.Pending[101] {
		t.Fatalf("membership after refusal = %+v, %v", m, err)
	}
	for _, n := range []int{7, 20, 30} {
		if claimed, err := f.s.store.ClaimEpic(n, 0, ""); err != nil || !claimed {
			t.Fatalf("claim #%d after refusal = %t, %v", n, claimed, err)
		}
	}
}

// fillBlockers reproduces the relation in issue 1133, with 83 closed blockers
// and the requested number of open blockers. The links survive closure.
func (f *fixture) fillBlockers(waiting, open int) {
	f.t.Helper()
	f.edit(func(st *ghState) {
		if st.Edges == nil {
			st.Edges = map[int][]int{}
		}
		if st.Others == nil {
			st.Others = map[int]otherIssue{}
		}
		for k := range 83 + open {
			n := 200 + k
			state := "closed"
			if k >= 83 {
				state = "open"
			}
			st.Others[n] = otherIssue{Issue: github.Issue{Number: n, ID: int64(n) * 1000, State: state, Title: fmt.Sprintf("Blocker %d", n)}}
			st.Edges[waiting] = append(st.Edges[waiting], n)
		}
	})
}

// Reject counting only open blockers, double-counting visible batch additions,
// or allowing two pending additions to consume the same final place.
func TestDependencyCapacity(t *testing.T) {
	for _, mode := range []string{"sequential", "batch", "hidden"} {
		t.Run(mode, func(t *testing.T) {
			f := newFiling(t)
			f.fillBlockers(7, 16)
			f.add(github.Issue{Number: 30})
			f.add(github.Issue{Number: 31})
			st := f.state()
			a, b := filing.Link{Waiting: st.Issue, Blocker: st.view(30)}, filing.Link{Waiting: st.Issue, Blocker: st.view(31)}
			ctx := context.Background()
			switch mode {
			case "batch":
				err := f.s.filer.AddLinks(ctx, []filing.Link{a, a, b}, nil)
				if !isRefusal(err) || !strings.Contains(err.Error(), "#31: 100 blockers, limit 100") || f.writes(postPrerequisite) != 0 {
					t.Fatalf("overfull batch: %v, writes %v", err, f.state().Writes)
				}
			case "hidden":
				f.edit(func(st *ghState) { st.HideEdges = 7 })
				err := f.s.filer.ApplyLinks(ctx, []filing.Link{a, b})
				if !isRefusal(err) || !strings.Contains(err.Error(), "#31: 100 blockers, limit 100") || f.writes(postPrerequisite) != 1 {
					t.Fatalf("hidden addition: %v, writes %v", err, f.state().Writes)
				}
			case "sequential":
				if err := f.s.filer.ApplyLinks(ctx, []filing.Link{a, a}); err != nil {
					t.Fatal(err)
				}
				if err := f.s.filer.AddLinks(ctx, []filing.Link{a}, nil); err != nil {
					t.Fatal(err)
				}
				err := f.s.filer.AddLinks(ctx, []filing.Link{b}, nil)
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
			f.fillBlockers(7, 16)
			f.add(github.Issue{Number: 30})
			f.add(github.Issue{Number: 31})
			f.edit(func(st *ghState) {
				st.RefuseLink, st.LinkVisibleOnRefusal = postPrerequisite, mode == "visible"
				if mode == "capacity race" {
					st.BlockerOnRefusal = 31
				}
			})
			st := f.state()
			err := f.s.filer.ApplyLinks(context.Background(), []filing.Link{{Waiting: st.Issue, Blocker: st.view(30)}})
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

// Reject repeatedly raising a filing hold after its release or closing a
// merged source without its required dependency.
func TestMergedDependencyRefusalSettles(t *testing.T) {
	for _, mode := range []string{"capacity", "422", "repaired"} {
		t.Run(mode, func(t *testing.T) {
			f := newFiling(t, "kind/design")
			a := designDone("h1")
			a.Started = time.Now()
			mergedDesign(f, a)
			f.add(github.Issue{Number: 10, Title: "Waiting issue"})
			d := leaseDraft()
			d.Blocks = []int{10}
			f.postDrafts(a.Started, d)
			const write = "POST issues/10/dependencies/blocked_by"
			if mode == "422" {
				f.fillBlockers(10, 16)
				f.edit(func(st *ghState) { st.RefuseLink = write })
			} else {
				f.fillBlockers(10, 17)
			}
			f.must()
			assertHeld(t, f)
			f.removeLabel(issue.LabelActionNeeded)
			if mode == "repaired" {
				f.edit(func(st *ghState) { st.Edges[10] = st.Edges[10][:99] })
			}
			f.must() // records release
			f.reopenStore()
			f.must() // revalidates the filing
			f.reopenStore()
			f.must()
			f.must()
			if mode == "repaired" {
				if f.state().Issue.State != "closed" || f.writes(write) != 1 {
					t.Fatalf("repaired filing: %v", f.state().Writes)
				}
				return
			}
			want := 0
			if mode == "422" {
				want = 2 // initial refusal and explicit release's single retry
			}
			last := f.document().Ledger.Last()
			if last.Outcome != ledger.OutcomeFilingRefused || len(f.statements()) != 1 || f.writes(write) != want ||
				f.state().Issue.State != "open" || f.writes("POST issues") != 1 {
				t.Fatalf("unsettled refusal: %+v, writes %v", last, f.state().Writes)
			}
			assertNotHeld(t, f)
		})
	}
}
