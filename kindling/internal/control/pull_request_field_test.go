package control

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const pullRequestFieldWrite = "POST issues/7/issue-field-values"

// Reject replacing the other fields, creating a closing reference, or writing
// again when the issue already shows the new pull request.
func TestPullRequestFieldAfterDelivery(t *testing.T) {
	f, _ := replanFixture(t, []string{planResult(t), replanDelivery}, "", "printf change > change.txt")
	f.edit(func(st *githubtest.State) {
		st.IncludePullRequestField = true
		st.Issue.FieldValues = githubtest.PriorityValue("p1")
	})
	f.replanStep(decide.ActPlan)
	f.replanStep(decide.ActImplement)
	if f.state().PR == nil {
		f.replanStep(decide.ActOpenPR)
	}
	st := f.state()
	if st.PR == nil || !strings.Contains(st.PRBody, "Kindling-Refs: #7") || field.HasClosingReference(st.PRBody) {
		t.Fatalf("opened pull request body = %q, want the bookkeeping trailer and no closing reference", st.PRBody)
	}
	if len(st.ClosingPRs[7]) != 0 {
		t.Fatalf("issue #7 has closing pull requests: %v", st.ClosingPRs[7])
	}
	f.edit(func(st *githubtest.State) { st.CIStatus = "in_progress" })
	f.must()
	st = f.state()
	if url, priority := st.Issue.FieldText("Pull request"), st.Issue.FieldOption("Priority"); url != "https://github.com/o/r/pull/70" || priority != "p1" {
		t.Fatalf("after delivery Pull request = %q and Priority = %q, want the URL and p1", url, priority)
	}
	if !slices.Contains(st.Writes, pullRequestFieldWrite) {
		t.Fatalf("no additive field write among %v", st.Writes)
	}

	before := len(st.Writes)
	f.must()
	f.edit(func(st *githubtest.State) { st.StripFieldNames = true })
	f.must()
	// Exercise the ID check when the observation has not resolved field names.
	unnamed := st.Issue
	for j := range unnamed.FieldValues {
		unnamed.FieldValues[j].FieldName = ""
	}
	f.s.display.ShowPullRequest(t.Context(), unnamed, st.PR)
	f.edit(func(st *githubtest.State) {
		st.StripFieldNames = false
		st.FailFieldLookup = true
	})
	f.must()
	for _, call := range f.state().Writes[before:] {
		if strings.HasSuffix(call, "/issue-field-values") {
			t.Errorf("repeated field write: %s", call)
		}
	}
	if got := f.s.snapshot().Warnings; len(got) != 0 {
		t.Errorf("warnings after matching the URL = %q, want none", got)
	}
}

// Reject filling the field only at creation, leaving a replaced URL in place,
// or withholding the link while the issue is held.
func TestPullRequestFieldForExistingAndReplacementPR(t *testing.T) {
	f := newFixture(t, issue.LabelTask, issue.LabelActionNeeded)
	f.addOpenPR()
	f.edit(func(st *githubtest.State) { st.IncludePullRequestField = true })
	f.must()
	if got := f.state().Issue.FieldText("Pull request"); got != "https://github.com/o/r/pull/70" {
		t.Fatalf("existing pull request URL = %q, want the URL of PR #70", got)
	}
	f.edit(func(st *githubtest.State) { st.PR.Number = 71 })
	f.must()
	if got := f.state().Issue.FieldText("Pull request"); got != "https://github.com/o/r/pull/71" {
		t.Fatalf("replacement pull request URL = %q, want the URL of PR #71", got)
	}
}

// Reject blocking a delivery step on the field, repeating the same warning
// each pass, or keeping it after retry succeeds or the issue is no longer worked.
func TestPullRequestFieldFailureDoesNotHoldDelivery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		setup  func(*githubtest.State)
		detail string
	}{
		{"missing", func(st *githubtest.State) { st.IncludePullRequestField = false }, `text issue field "Pull request" not found`},
		{"refused", func(st *githubtest.State) { st.RefuseFieldValues = true }, "field value refused"},
		{"dropped", func(st *githubtest.State) { st.DropFieldValues = true }, "did not confirm the value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := replanFixture(t, nil)
			f.approvedPR(write(t, "change.txt"))
			f.edit(func(st *githubtest.State) {
				st.IncludePullRequestField = true
				tc.setup(st)
			})
			var logs bytes.Buffer
			f.logs.capture(&logs, slog.LevelWarn)
			f.replanStep(decide.ActMerge)
			if !githubtest.MergeRequested(f.state()) {
				t.Fatal("delivery did not request a merge")
			}
			f.must()
			f.s.inflight.Wait()
			if got := f.s.snapshot().Warnings; len(got) != 1 || !strings.Contains(got[0], "Pull request issue field for #7") || !strings.Contains(got[0], tc.detail) {
				t.Fatalf("status warnings = %q, want one naming the field and failure", got)
			}
			if got := strings.Count(logs.String(), `msg="show issue field" field="Pull request"`); got != 1 {
				t.Errorf("logged the field failure %d times, want once, logs: %s", got, &logs)
			}

			if tc.name != "refused" {
				f.edit(func(st *githubtest.State) { st.SetIssueState(7, "closed", "completed") })
				f.must()
				f.s.finishUnselected(nil)
				if got := f.s.snapshot().Warnings; len(got) != 0 {
					t.Errorf("warnings for a finished issue = %q, want none", got)
				}
				return
			}
			f.edit(func(st *githubtest.State) { st.RefuseFieldValues = false })
			f.must()
			f.s.inflight.Wait()
			if got := f.state().Issue.FieldText("Pull request"); got != "https://github.com/o/r/pull/70" {
				t.Errorf("Pull request after retry = %q, want the URL", got)
			}
			if got := f.s.snapshot().Warnings; len(got) != 0 {
				t.Errorf("warnings after retry succeeded = %q, want none", got)
			}
		})
	}
}
