package filing_test

import (
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/roles"
)

// An accepted write is not a link or a parent, so the batch is not reported as
// filed.
func TestReportedOnlyAfterReadBack(t *testing.T) {
	t.Run("links", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 40, Title: "Forty", Body: "Waits"})
		f.edit(func(st *githubtest.State) { st.HideEdges = 40 })
		d := filingtest.LeaseDraft()
		d.Blocks = []int{40}
		_, err := f.fileDrafts(d)
		if err == nil || isRefusal(err) || len(f.state().Hidden[40]) != 1 {
			t.Errorf("err = %v, hidden %v", err, f.state().Hidden)
		}
	})
	t.Run("parents", func(t *testing.T) {
		f := newFiling(t)
		f.addEpic(30)
		f.edit(func(st *githubtest.State) { st.Parent, st.HideParent = 30, 30 })
		_, err := f.fileDrafts(filingtest.LeaseDraft())
		if err == nil || isRefusal(err) || f.writes("POST issues/30/sub_issues") != 1 {
			t.Errorf("err = %v, writes %q", err, f.state().Writes)
		}
	})
}

func TestDuplicateIsNotFiled(t *testing.T) {
	existing := filingtest.LeaseDraft()
	existing.Title = "Parse the lease file"
	t.Run("an open issue", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: existing.Title, Body: existing.Body})
		f.add(github.Issue{Number: 40, Title: "Forty", Body: "Waits for the lease parser"})
		d := filingtest.LeaseDraft()
		d.Blocks = []int{40}

		first := f.movedAFileAndPublish(d)
		written := len(f.state().Writes)
		second := f.movedAFileAndPublish(d)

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

// Reject filing that drops the workflow on a match, adds it to the acceptance
// section of a new issue, or places it inside an unclosed fence in the draft.
func TestDraftWorkflowIsPublished(t *testing.T) {
	d := filingtest.LeaseDraft()
	d.Body = "Read leases from disk.\n\n**Done when:** The command rejects a malformed lease."
	d.Workflow = &roles.OperatorWorkflow{
		Start:    "A runner with leases on disk",
		Commands: "seter-runner --check-leases",
		Progress: "Each malformed lease is named.",
		Errors:   "Remove the named lease and rerun.",
		End:      "Every lease parses.",
	}
	workflow := d.Workflow.Markdown()
	t.Run("matching open issue", func(t *testing.T) {
		f := newFiling(t)
		f.add(github.Issue{Number: 50, Title: d.Title, Body: d.Body})

		first := f.movedAFileAndPublish(d)
		written := len(f.state().Writes)
		second := f.movedAFileAndPublish(d)

		if !first[0].Matched || first[0].Issue.Number != 50 || second[0].Issue.Number != 50 || f.writes("POST issues") != 0 {
			t.Fatalf("standing %+v then %+v, writes %q", first[0], second[0], f.state().Writes)
		}
		if st := f.state(); st.View(50).Body != d.Body || len(st.Writes) != written {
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

// movedAFileAndPublish files d and posts the comments the filing left pending.
func (f *fixture) movedAFileAndPublish(d issue.Draft) []filing.Standing {
	f.t.Helper()
	got := f.mustFile(d)
	p := &publish.Publisher{Store: f.store, GitHub: f.gh, Log: slog.New(slog.DiscardHandler), Trusts: f.trusts}
	if err := p.Pending(f.t.Context(), 7); err != nil {
		f.t.Fatal(err)
	}
	return got
}
